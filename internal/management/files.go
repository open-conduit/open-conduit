package management

import (
	"io"
	"mime"
	"net/http"
	"strconv"
)

// Toolbelt files (extension.ToolbeltFiles). An execution's client sends a
// file's content as the body of POST /v1/toolbelt/files, streamed into the
// host's artifact store rather than read whole, and names the File the
// host answers in an operation call's input. It reads a file it holds (one
// it sent, or one an operation handed back) with GET
// /v1/toolbelt/files/{id}, streamed the same way. Neither body is bounded
// by a mutation's 1 MiB: the host's own bound on a file applies
// (runtime.DefaultMaxFileBytes).

// toolbeltFilePut stores the request body as a file the execution holds.
// The file's name is the `name` query parameter and its media type the
// request's Content-Type.
func (s *Server) toolbeltFilePut(c *call) (int, any, error) {
	q := c.r.URL.Query()
	for key := range q {
		if key != "name" {
			return 0, nil, fail(400, "invalid_filter", "this endpoint takes only a name")
		}
	}
	mediaType := "application/octet-stream"
	if ct := c.r.Header.Get("Content-Type"); ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil {
			return 0, nil, fail(415, "unsupported_media_type", "Content-Type is not a media type")
		}
		mediaType = mt
	}
	f, err := s.o.Toolbelt.PutFile(c.ctx, c.who.token, q.Get("name"), mediaType, c.r.Body)
	if err != nil {
		return 0, nil, err
	}
	return 201, map[string]any{"file": f}, nil
}

// toolbeltFileGet streams a file the execution holds.
func (s *Server) toolbeltFileGet(c *call) (int, any, error) {
	if err := noQuery(c); err != nil {
		return 0, nil, err
	}
	f, r, err := s.o.Toolbelt.OpenFile(c.ctx, c.who.token, c.params[0])
	if err != nil {
		return 0, nil, err
	}
	defer r.Close()
	c.written = true
	h := c.w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.FormatInt(f.Size, 10))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	c.w.WriteHeader(http.StatusOK)
	// The store checks the content against its digest at its end; content
	// that fails the check ends the response short of Content-Length, so
	// the client sees a broken transfer rather than a whole file.
	if _, err := io.Copy(c.w, r); err != nil {
		panic(http.ErrAbortHandler)
	}
	return 0, nil, nil
}
