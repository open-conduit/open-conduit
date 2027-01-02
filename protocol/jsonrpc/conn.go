// Package jsonrpc is the protocol version 1 transport (07-02): JSON-RPC 2.0
// over a pair of byte streams, one JSON object per line, standard library
// only. The connection is symmetric: either side sends requests, which is
// how an extension calls the host (KV, artifacts, delivery) while serving a
// host request.
//
// Hardened from the 07-01 prototype:
//   - the reader never blocks: over MaxInflight concurrently served requests
//     a request is refused with "overloaded", because the reader also carries
//     the responses nested callbacks wait for. Options.Lane exempts requests
//     that stay open for a host-bounded lifetime and reserves capacity for
//     control requests;
//   - a line longer than protocol.MaxMessageBytes, invalid JSON or a
//     truncated final line (a partial response before a crash) is a protocol
//     error that closes the connection, failing every pending call with
//     protocol.ErrTransport, never a hang or an authored error;
//   - authored errors cross as -32000 with data.code and decode to the
//     public sentinels (protocol.Decode); unauthored errors cross as
//     "internal" with no detail;
//   - "$/cancel" cancels the peer's handler context, however closely it
//     follows its request; the canceller returns context.Canceled at once
//     and discards a late response;
//   - a handler that panics fails only the message it was serving, as an
//     unauthored error marked data.panicked, and its stack is logged;
//   - a peer that stops reading holds up no call past its context
//     (protocol/pipe): a call not yet written is withdrawn, and one partly
//     written is finished and cancelled when the peer reads again.
package jsonrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/pipe"
)

const (
	codeParse          = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternal       = -32603
	codeCancelled      = -32800 // LSP RequestCancelled
	codeApplication    = -32000
	// CancelMethod is the cancellation notification either side may send.
	CancelMethod = "$/cancel"
)

// Handler serves one inbound request or notification.
type Handler func(ctx context.Context, method string, params json.RawMessage) (any, error)

type wireError struct {
	Code    int      `json:"code"`
	Message string   `json:"message"`
	Data    *errData `json:"data,omitempty"`
}

type errData struct {
	Code string `json:"code"`
	// Own marks a code of the sender's own (protocol.Error.Own).
	Own     bool       `json:"own,omitempty"`
	ResetAt *time.Time `json:"reset_at,omitempty"`
	// InUse is a capacity refusal's (protocol.Error.InUse).
	InUse bool `json:"in_use,omitempty"`
	// ReasonCode and EndsAt are a capacity refusal's too
	// (protocol.Error.ReasonCode).
	ReasonCode string     `json:"reason_code,omitempty"`
	EndsAt     *time.Time `json:"ends_at,omitempty"`
	// Service is an outage's (protocol.Error.Service).
	Service string `json:"service,omitempty"`
	// Panicked marks the sender's own panic (protocol.Error.Panicked).
	Panicked bool `json:"panicked,omitempty"`
	// Diagnostics are a config refusal's (protocol.Error.Diagnostics).
	Diagnostics []protocol.ConfigDiagnostic `json:"diagnostics,omitempty"`
}

type message struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *wireError       `json:"error,omitempty"`
}

// Options bound a connection. Zero values take the protocol limits.
type Options struct {
	MaxMessage  int
	MaxInflight int
	// Lane, when set, classifies inbound requests (protocol.LaneOf). An
	// extension sets it; the host leaves it nil, so nothing an extension
	// sends escapes the bound.
	Lane func(method string) protocol.Lane
	// OnProtocolError, when set, receives the reason a malformed stream
	// closed the connection (for the side's own diagnostic log).
	OnProtocolError func(error)
	// OnUnauthored, when set, receives a handler's error that crosses as
	// internal with no detail, so the side that failed can log why. It also
	// receives a handler's panic, with its stack, whether or not the peer
	// is still there to be answered; unset, a panic goes to the standard
	// logger, so none is ever lost.
	OnUnauthored func(method string, err error)
}

// Conn is one JSON-RPC peer.
type Conn struct {
	handler Handler
	opts    Options
	w       *pipe.Writer

	mu      sync.Mutex
	next    int64
	pending map[string]chan message
	cancels map[string]context.CancelFunc
	err     error
	done    chan struct{}
	slots   chan struct{}
	control chan struct{}
}

// NewConn starts reading r. A read failure, a protocol error or Close ends
// the connection. If w is also an io.Closer, the end closes it, which tells
// a peer process reading it to exit. A pipe opened in blocking mode, such as
// os.Stdin, is read through Go's poller (pipe.Reader) and belongs to the
// connection from here on.
func NewConn(r io.Reader, w io.Writer, h Handler, o Options) *Conn {
	if o.MaxMessage == 0 {
		o.MaxMessage = protocol.MaxMessageBytes
	}
	if o.MaxInflight == 0 {
		o.MaxInflight = protocol.MaxInflight
	}
	c := &Conn{handler: h, opts: o, pending: map[string]chan message{}, cancels: map[string]context.CancelFunc{}, done: make(chan struct{}), slots: make(chan struct{}, o.MaxInflight), control: make(chan struct{}, protocol.MaxControlInflight)}
	c.w = pipe.NewWriter(w, func() { c.shutdown(protocol.ErrTransport) })
	go c.read(pipe.Reader(r))
	return c
}

// Done is closed when the connection ends.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err returns why the connection ended (nil while open).
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close ends the connection; pending calls fail with protocol.ErrTransport.
func (c *Conn) Close() error {
	c.shutdown(protocol.ErrTransport)
	return nil
}

func (c *Conn) shutdown(err error) {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return
	}
	c.err = err
	for _, cancel := range c.cancels {
		cancel()
	}
	close(c.done)
	c.mu.Unlock()
	_ = c.w.Close()
}

func (c *Conn) encode(m message) ([]byte, error) {
	m.JSONRPC = "2.0"
	data, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if len(data) >= c.opts.MaxMessage {
		return nil, protocol.Errorf(protocol.CodeInvalid, "message exceeds the protocol bound")
	}
	return data, nil
}

// write sends m, waiting until the peer takes it or the connection ends.
func (c *Conn) write(m message) error {
	data, err := c.encode(m)
	if err != nil {
		return err
	}
	if _, err = c.w.Write(context.Background(), data); err != nil {
		return protocol.ErrTransport
	}
	return nil
}

func (c *Conn) protocolError(err error) {
	if c.opts.OnProtocolError != nil {
		c.opts.OnProtocolError(err)
	}
	c.shutdown(protocol.ErrTransport)
}

func (c *Conn) read(r io.Reader) {
	s := bufio.NewScanner(r)
	// The bound is the larger of max and the initial buffer's capacity.
	s.Buffer(make([]byte, 0, min(64<<10, c.opts.MaxMessage)), c.opts.MaxMessage)
	for s.Scan() {
		line := s.Bytes()
		if len(line) == 0 {
			continue
		}
		var m message
		if err := json.Unmarshal(line, &m); err != nil || m.JSONRPC != "2.0" {
			// Includes a truncated final line: a partial response before
			// the peer died is a protocol error, not a result.
			c.protocolError(errors.New("malformed message"))
			return
		}
		switch {
		case m.Method == CancelMethod:
			var p struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.Unmarshal(m.Params, &p)
			c.mu.Lock()
			if cancel := c.cancels[string(p.ID)]; cancel != nil {
				cancel()
			}
			c.mu.Unlock()
		case m.Method != "" && m.ID != nil:
			// Never block the reader: it also delivers the responses that
			// in-flight handlers wait for (nested callbacks), so blocking
			// here deadlocks. Over the bound, refuse explicitly instead.
			release, ok := c.admit(m.Method)
			if !ok {
				if data, err := c.encode(message{ID: m.ID, Error: &wireError{Code: codeApplication, Message: "too many requests in flight", Data: &errData{Code: protocol.CodeOverloaded}}}); err == nil {
					c.w.Answer(data)
				}
				continue
			}
			// The request can be cancelled from here on: its $/cancel may
			// be the next message.
			ctx, cancel := context.WithCancel(context.Background())
			c.mu.Lock()
			if c.err != nil {
				c.mu.Unlock()
				cancel()
				release()
				continue
			}
			c.cancels[string(*m.ID)] = cancel
			c.mu.Unlock()
			go c.serve(ctx, cancel, m, release)
		case m.Method != "":
			// Other notifications are served without a reply.
			go func() { _, _ = c.handle(context.Background(), m) }()
		case m.ID != nil:
			c.mu.Lock()
			ch := c.pending[string(*m.ID)]
			delete(c.pending, string(*m.ID))
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		default:
			c.protocolError(errors.New("message is neither request nor response"))
			return
		}
	}
	if err := s.Err(); err != nil && !errors.Is(err, io.EOF) {
		if errors.Is(err, bufio.ErrTooLong) {
			c.protocolError(errors.New("message exceeds the protocol bound"))
			return
		}
	}
	c.shutdown(protocol.ErrTransport)
}

// admit takes the capacity method is served from, without blocking, and
// returns how to give it back.
func (c *Conn) admit(method string) (release func(), ok bool) {
	lane := protocol.LaneBounded
	if c.opts.Lane != nil {
		lane = c.opts.Lane(method)
	}
	switch lane {
	case protocol.LaneHeld:
		return func() {}, true
	case protocol.LaneControl:
		select {
		case c.control <- struct{}{}:
			return func() { <-c.control }, true
		default:
		}
	}
	select {
	case c.slots <- struct{}{}:
		return func() { <-c.slots }, true
	default:
		return nil, false
	}
}

// panicked is a handler's panic. It is unauthored and wraps nothing, so the
// peer learns only that the handler panicked, never why, even when the panic's
// value is an error the handler could have returned.
type panicked struct {
	value any
	stack []byte
}

func (p *panicked) Error() string { return fmt.Sprintf("panic: %v\n%s", p.value, p.stack) }

// handle runs the handler on m. One that panics fails m alone: this process
// serves other calls too, and theirs must not end with it.
func (c *Conn) handle(ctx context.Context, m message) (result any, err error) {
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		result, err = nil, &panicked{value: v, stack: debug.Stack()}
		if c.opts.OnUnauthored != nil {
			c.opts.OnUnauthored(m.Method, err)
		} else {
			log.Printf("jsonrpc: %s failed: %v", m.Method, err)
		}
	}()
	return c.handler(ctx, m.Method, m.Params)
}

// serve answers m. Its slot is free by the time the peer can have the answer,
// so a peer at the bound may send its next request at once; until the
// answer's turn to be written it keeps the slot, which is what limits the
// answers waiting for a peer that doesn't read.
func (c *Conn) serve(ctx context.Context, cancel context.CancelFunc, m message, release func()) {
	var result any
	err := ctx.Err() // cancelled already: there is nothing to serve
	if err == nil {
		result, err = c.handle(ctx, m)
	}
	c.mu.Lock()
	delete(c.cancels, string(*m.ID))
	c.mu.Unlock()
	cancelled := ctx.Err() != nil
	cancel()
	reply := message{ID: m.ID}
	if err == nil {
		if reply.Result, err = json.Marshal(result); err != nil {
			reply.Error = &wireError{Code: codeInternal, Message: "unencodable result", Data: &errData{Code: protocol.CodeInternal}}
		}
	} else {
		reply.Error = encodeError(err, cancelled)
		var p *panicked // logged already
		if d := reply.Error.Data; d != nil && d.Code == protocol.CodeInternal && !d.Own && c.opts.OnUnauthored != nil && !errors.As(err, &p) {
			c.opts.OnUnauthored(m.Method, err)
		}
	}
	data, err := c.encode(reply)
	if err != nil && reply.Error == nil {
		// An oversized result is refused rather than closing the stream.
		data, err = c.encode(message{ID: m.ID, Error: encodeError(err, false)})
	}
	if err != nil {
		release()
		return
	}
	c.w.Reply(data, release)
}

func encodeError(err error, cancelled bool) *wireError {
	if cancelled || errors.Is(err, context.Canceled) {
		return &wireError{Code: codeCancelled, Message: "request cancelled", Data: &errData{Code: protocol.CodeCancelled}}
	}
	e := protocol.Encode(err)
	code := codeApplication
	switch {
	case e.Own:
	case e.Code == protocol.CodeMethodNotFound:
		code = codeMethodNotFound
	case e.Code == protocol.CodeInternal:
		code = codeInternal
	}
	// From the panic itself, not e: an error this side was given by another
	// peer may say that peer panicked, and this side's handler didn't.
	var p *panicked
	return &wireError{Code: code, Message: e.Message, Data: &errData{Code: e.Code, Own: e.Own, ResetAt: e.ResetAt, InUse: e.InUse, ReasonCode: e.ReasonCode, EndsAt: e.EndsAt, Service: e.Service, Panicked: errors.As(err, &p), Diagnostics: e.Diagnostics}}
}

// Call sends a request and decodes its result into out (which may be nil).
// It waits for the response, ctx or the end of the connection. When ctx ends
// it returns ctx.Err() at once, even if the peer isn't reading: a request
// not yet written is never sent, and one that was is followed by $/cancel
// and its late response discarded.
func (c *Conn) Call(ctx context.Context, method string, params, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return protocol.Errorf(protocol.CodeInvalid, "unencodable params")
	}
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return c.err
	}
	c.next++
	id := json.RawMessage(strconv.FormatInt(c.next, 10))
	ch := make(chan message, 1)
	c.pending[string(id)] = ch
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.pending, string(id))
		c.mu.Unlock()
	}
	cancelled := func() error {
		forget()
		params, _ := json.Marshal(map[string]json.RawMessage{"id": id})
		if data, err := c.encode(message{Method: CancelMethod, Params: params}); err == nil {
			c.w.Post(data)
		}
		return ctx.Err()
	}
	data, err := c.encode(message{ID: &id, Method: method, Params: raw})
	if err != nil {
		forget()
		return err
	}
	if begun, err := c.w.Write(ctx, data); err != nil {
		switch {
		case ctx.Err() == nil:
			forget()
			return protocol.ErrTransport
		case begun:
			return cancelled()
		}
		forget()
		return ctx.Err()
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return decodeError(m.Error)
		}
		if out != nil {
			if err := json.Unmarshal(m.Result, out); err != nil {
				return protocol.Errorf(protocol.CodeInvalid, "malformed result")
			}
		}
		return nil
	case <-ctx.Done():
		return cancelled()
	case <-c.done:
		return protocol.ErrTransport
	}
}

// Notify sends a notification (no response).
func (c *Conn) Notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.write(message{Method: method, Params: raw})
}

func decodeError(e *wireError) error {
	switch {
	case e.Code == codeCancelled:
		return context.Canceled
	case e.Data != nil && e.Data.Code != "":
		return protocol.DecodeError(protocol.Error{Code: e.Data.Code, Message: e.Message, Own: e.Data.Own, ResetAt: e.Data.ResetAt, InUse: e.Data.InUse, ReasonCode: e.Data.ReasonCode, EndsAt: e.Data.EndsAt, Service: e.Data.Service, Panicked: e.Data.Panicked, Diagnostics: e.Data.Diagnostics})
	case e.Code == codeMethodNotFound:
		return protocol.Errorf(protocol.CodeMethodNotFound, e.Message)
	case e.Code == codeInvalidParams || e.Code == codeInvalidRequest || e.Code == codeParse:
		return protocol.Errorf(protocol.CodeInvalid, e.Message)
	}
	return protocol.Errorf(protocol.CodeInternal, "internal error")
}

// Params decodes request params strictly enough for a handler: malformed
// params are an authored "invalid" refusal.
func Params(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return protocol.Errorf(protocol.CodeInvalid, "malformed params")
	}
	return nil
}
