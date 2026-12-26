package claudecode

import (
	"context"
	"os"
	"path/filepath"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// Live implements extension.LiveExecutor: the running segment's activity so
// far, its raw transcript and its stderr, the outputs its result will
// publish as artifacts. A segment that has recorded its result is not live.
func (e *Executor) Live(ctx context.Context, id domain.ID, tail int64) ([]extension.LiveOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	records, err := e.liveSegment(id)
	if err != nil {
		return nil, err
	}
	activity := []byte(modelprovider.RenderActivity(readText(filepath.Join(records, "out.jsonl"))))
	out := []extension.LiveOutput{modelprovider.Tailed("activity", modelprovider.ActivityMediaType, activity, tail)}
	for _, f := range []struct{ name, file, media string }{{"transcript", "out.jsonl", TranscriptMediaType}, {"stderr", "err.log", LogMediaType}} {
		o, err := modelprovider.TailedFile(f.name, f.media, filepath.Join(records, f.file), tail)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

// liveSegment is the records of the execution's newest segment with no
// recorded result.
func (e *Executor) liveSegment(id domain.ID) (string, error) {
	nonces, err := segments(filepath.Join(e.o.StateDir, "runs", hashKey(string(id))))
	if err != nil {
		return "", err
	}
	var dir string
	var newest int64
	for _, nonce := range nonces {
		d := e.segment(id, nonce).records
		if exists(filepath.Join(d, "result.json")) {
			continue
		}
		info, err := os.Stat(d)
		if err != nil {
			continue
		}
		if t := info.ModTime().UnixNano(); dir == "" || t > newest {
			dir, newest = d, t
		}
	}
	if dir == "" {
		return "", extension.ErrNotLive
	}
	return dir, nil
}
