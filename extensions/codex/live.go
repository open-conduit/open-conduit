package codex

import (
	"context"
	"os"
	"path/filepath"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/extensions/modelprovider"
)

// Live implements extension.LiveExecutor: the running segment's activity so
// far, codex's own events, the conversation in them and its stderr, the outputs
// its result will publish as artifacts. A segment that has recorded its result
// is not live.
func (e *Executor) Live(ctx context.Context, id domain.ID, tail int64) ([]extension.LiveOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rn, err := e.liveSegment(id)
	if err != nil {
		return nil, err
	}
	said := rn.conversation()
	transcript, err := modelprovider.TailedFile("transcript", TranscriptMediaType, filepath.Join(rn.records, eventsFile), tail)
	if err != nil {
		return nil, err
	}
	log, err := modelprovider.TailedFile("stderr", LogMediaType, filepath.Join(rn.records, errFile), tail)
	if err != nil {
		return nil, err
	}
	return []extension.LiveOutput{
		modelprovider.Tailed("activity", modelprovider.ActivityMediaType, []byte(modelprovider.RenderActivity(string(said))), tail),
		transcript,
		modelprovider.Tailed("conversation", extension.ConversationMediaType, said, tail),
		log,
	}, nil
}

// liveSegment is the execution's newest segment with no recorded result. One an
// older version launched is not shown: its output is where the run can write, so
// a link the run put there could show an operator any file of the host's.
func (e *Executor) liveSegment(id domain.ID) (*run, error) {
	nonces, err := segments(filepath.Join(e.o.StateDir, "runs", executionKey(id)))
	if err != nil {
		return nil, err
	}
	var live *run
	var newest int64
	for _, nonce := range nonces {
		rn := e.segment(id, nonce)
		if rn.older() || exists(filepath.Join(rn.records, "result.json")) {
			continue
		}
		info, err := os.Stat(rn.records)
		if err != nil {
			continue
		}
		if t := info.ModTime().UnixNano(); live == nil || t > newest {
			live, newest = rn, t
		}
	}
	if live == nil {
		return nil, extension.ErrNotLive
	}
	return live, nil
}
