package extproc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/protocol/jsonrpc"
)

// Toolbelt files over the protocol (extension.ToolbeltFiles). The toolbelt
// verifies that a file a call names is one its caller holds and passes it
// to the handler in the call's context (extension.CallFiles). While the
// extension serves that call, and only then, artifact.read reads the
// file's content; nothing the extension sends grants a read. The other
// way, a file an operation hands back must be content the extension wrote
// itself (artifact.commit) lately, so it can't hand the caller content it
// was never given.

// writtenFor is how long content an extension committed stays one it may
// hand back as a file: far longer than an operation takes between writing
// a file and answering with it.
const writtenFor = time.Hour

// readGrant is a file the calls the extension is serving name, with how
// many name it and the reader of its last read, kept open so reading a
// file in order reads it once.
type readGrant struct {
	ref   domain.ArtifactRef
	calls int

	mu sync.Mutex
	r  io.ReadCloser
	at int64
}

func (g *readGrant) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.r != nil {
		_ = g.r.Close()
		g.r = nil
	}
}

// grantReads lets the extension read files while it serves a call that
// names them; the returned func ends that call's grant.
func (s *Service) grantReads(files []extension.File) func() {
	if len(files) == 0 {
		return func() {}
	}
	s.mu.Lock()
	if s.reads == nil {
		s.reads = map[string]*readGrant{}
	}
	for _, f := range files {
		g := s.reads[f.ID]
		if g == nil {
			g = &readGrant{ref: f.Ref()}
			s.reads[f.ID] = g
		}
		g.calls++
	}
	s.mu.Unlock()
	return func() {
		var ended []*readGrant
		s.mu.Lock()
		for _, f := range files {
			if g := s.reads[f.ID]; g != nil {
				if g.calls--; g.calls <= 0 {
					delete(s.reads, f.ID)
					ended = append(ended, g)
				}
			}
		}
		s.mu.Unlock()
		for _, g := range ended {
			g.close()
		}
	}
}

// endReads ends every read grant (the process died).
func (s *Service) endReads() {
	s.mu.Lock()
	reads := s.reads
	s.reads = nil
	s.mu.Unlock()
	for _, g := range reads {
		g.close()
	}
}

// readArtifact serves artifact.read.
func (s *Service) readArtifact(ctx context.Context, raw json.RawMessage) (any, error) {
	var p protocol.ArtifactReadParams
	if err := jsonrpc.Params(raw, &p); err != nil {
		return nil, err
	}
	if p.Offset < 0 || p.Length <= 0 || p.Length > protocol.MaxChunkBytes {
		return nil, invalid(fmt.Sprintf("read 1 to %d bytes from a non-negative offset", protocol.MaxChunkBytes))
	}
	if s.deps.Artifacts == nil {
		return nil, protocol.Errorf(protocol.CodeUnsupported, "artifacts")
	}
	s.mu.Lock()
	g := s.reads[p.Artifact.ID]
	s.mu.Unlock()
	if g == nil {
		return nil, unauthorized("artifact.read reads only a file a call the extension is serving names")
	}
	want := p.Artifact.Domain()
	if want.Size != g.ref.Size || want.MediaType != g.ref.MediaType || want.SHA256 != "" && want.SHA256 != g.ref.SHA256 {
		return nil, invalid("the artifact reference doesn't match the file the call names")
	}
	if p.Offset > g.ref.Size {
		return nil, invalid("offset is past the file's end")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.r == nil || g.at != p.Offset {
		if g.r != nil {
			_ = g.r.Close()
			g.r = nil
		}
		// The reader outlives this request: the next chunk continues it.
		r, err := s.deps.Artifacts.Open(context.WithoutCancel(ctx), g.ref)
		if err != nil {
			return nil, err
		}
		if _, err = io.CopyN(io.Discard, r, p.Offset); err != nil {
			_ = r.Close()
			return nil, err
		}
		g.r, g.at = r, p.Offset
	}
	buf := make([]byte, min(int64(p.Length), g.ref.Size-p.Offset))
	n, err := io.ReadFull(g.r, buf)
	g.at += int64(n)
	if err == nil && g.at == g.ref.Size {
		// The store checks the content against its digest at its end, so
		// the last chunk is answered only once that check passes.
		var one [1]byte
		_, err = g.r.Read(one[:])
	}
	if err != nil && !errors.Is(err, io.EOF) {
		_ = g.r.Close()
		g.r = nil
		return nil, err
	}
	return protocol.ArtifactReadResult{Chunk: buf[:n], EOF: g.at >= g.ref.Size}, nil
}

// wrote records content the extension committed, as content it may hand
// back as a file for writtenFor.
func (s *Service) wrote(ref domain.ArtifactRef) {
	now := s.deps.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.written == nil {
		s.written = map[string]writtenArtifact{}
	}
	for id, w := range s.written {
		if now.Sub(w.at) > writtenFor {
			delete(s.written, id)
		}
	}
	s.written[ref.ID] = writtenArtifact{ref: ref, at: now}
}

type writtenArtifact struct {
	ref domain.ArtifactRef
	at  time.Time
}

// handedFile checks a file an operation's output hands back: it must be
// content the extension wrote lately, and the output carries it as the
// host stored it. Any other output passes unchanged.
func (s *Service) handedFile(out domain.Payload) (domain.Payload, error) {
	f, ok, err := extension.OutputFile(out)
	if err != nil {
		return domain.Payload{}, invalid(err.Error())
	}
	if !ok {
		return out, nil
	}
	now := s.deps.Now()
	s.mu.Lock()
	w, wrote := s.written[f.ID]
	if wrote {
		delete(s.written, f.ID)
	}
	s.mu.Unlock()
	if !wrote || now.Sub(w.at) > writtenFor {
		return domain.Payload{}, invalid("an operation hands back only a file the extension wrote (artifact.commit) for it")
	}
	data, err := extension.WithFile(out.Data, extension.FileOf(w.ref, f.Name))
	if err != nil {
		return domain.Payload{}, invalid(err.Error())
	}
	out.Data = data
	return out, nil
}
