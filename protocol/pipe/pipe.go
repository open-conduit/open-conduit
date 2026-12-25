// Package pipe carries lines between processes without letting one that has
// gone quiet hold the other up.
//
// Writer writes to a process that may have stopped reading. A pipe takes a
// line only as fast as its reader does, and a write already under way can't
// be taken back, so each write runs apart from the caller waiting for it:
// the caller leaves when its context ends, and the line goes on in its turn.
//
// Reader waits for a process that may send nothing more, without stopping
// the rest of its own.
package pipe

import (
	"context"
	"io"
	"os"
	"sync"
)

// maxAnswers bounds the answers waiting to be written.
const maxAnswers = 256

// Writer writes whole lines to a pipe, one at a time and never interleaved.
// It is safe for concurrent use.
type Writer struct {
	w       io.Writer
	failed  func()
	turn    chan struct{} // held by the line being written
	answers chan struct{}
	done    chan struct{}
	once    sync.Once
	err     error
}

// NewWriter returns a Writer on w, which Close closes if it is an
// io.Closer. A write that fails may have cut a line short, so it closes the
// Writer, and then calls failed (which may be nil).
func NewWriter(w io.Writer, failed func()) *Writer {
	return &Writer{w: w, failed: failed, turn: make(chan struct{}, 1), answers: make(chan struct{}, maxAnswers), done: make(chan struct{})}
}

// Write writes line and a newline, waiting until the pipe has taken them,
// ctx ends or the Writer closes. When it fails, begun says whether the line
// may still reach the reader: false means none of it was written or will
// be. With begun, a line ctx gave up on is still written whole, before any
// later one, once the reader reads.
func (p *Writer) Write(ctx context.Context, line []byte) (begun bool, err error) {
	select {
	case p.turn <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	case <-p.done:
		return false, os.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		<-p.turn
		return false, err
	}
	written := make(chan error, 1)
	go func() { written <- p.put(line) }()
	select {
	case err := <-written:
		return true, err
	case <-ctx.Done():
		return true, ctx.Err()
	case <-p.done:
		return true, os.ErrClosed
	}
}

// Post writes line without waiting for it. It goes before any line written
// after Post returns, unless others were already waiting.
func (p *Writer) Post(line []byte) { p.post(line, func() {}) }

// Answer is Post for a reader answering what it reads: it waits while too
// many answers are unwritten, so a peer that sends without reading is read
// no further rather than answered into memory without bound.
func (p *Writer) Answer(line []byte) {
	select {
	case p.answers <- struct{}{}:
		p.post(line, func() { <-p.answers })
	case <-p.done:
	}
}

// Reply is Write for the answer to a request that holds something, such as a
// slot, that limits how many answers can wait here. It calls free once: when
// the answer's turn comes and none of it is written yet, so that whoever has
// the answer always finds it free, or when the Writer closes before that. One
// line has the turn at a time, so at most one unread answer holds nothing.
func (p *Writer) Reply(line []byte, free func()) {
	select {
	case p.turn <- struct{}{}:
		free()
		_ = p.put(line)
	case <-p.done:
		free()
	}
}

func (p *Writer) post(line []byte, after func()) {
	select {
	case p.turn <- struct{}{}:
		go func() { defer after(); _ = p.put(line) }()
	default:
		go func() {
			defer after()
			select {
			case p.turn <- struct{}{}:
				_ = p.put(line)
			case <-p.done:
			}
		}()
	}
}

// put writes line and gives the turn up.
func (p *Writer) put(line []byte) error {
	defer func() { <-p.turn }()
	select {
	case <-p.done:
		return os.ErrClosed
	default:
	}
	_, err := p.w.Write(append(line[:len(line):len(line)], '\n'))
	if err != nil {
		_ = p.Close()
		if p.failed != nil {
			p.failed()
		}
	}
	return err
}

// Close closes the pipe and ends every wait. A line not yet taken is lost.
func (p *Writer) Close() error {
	p.once.Do(func() {
		close(p.done)
		if c, ok := p.w.(io.Closer); ok {
			p.err = c.Close()
		}
	})
	return p.err
}
