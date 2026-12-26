package inprocsdk

import (
	"io"
	"log/slog"
)

// LogTo writes the extension's log to w in place of the process's stderr.
func (b *Bridge) LogTo(w io.Writer) { b.log = slog.New(slog.NewJSONHandler(w, nil)) }
