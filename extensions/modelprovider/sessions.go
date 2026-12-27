package modelprovider

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/storage"
)

// Session is a conversation an agent CLI keeps in a file of its own: its ID,
// and the directory the CLI kept its state in when it had it.
type Session struct {
	ID   string `json:"id"`
	Home string `json:"home"`
}

// sessionsPrefix keys the sessions of each Work in an executor's namespace.
const sessionsPrefix = "sessions/"

// NoteSessions records that the Work's conversations are these too. What an
// executor resumes a Work from goes once the Work ends, and the CLI's files
// stay, so this is what finds them when the Work is erased.
func NoteSessions(tx storage.Tx, namespace string, work domain.ID, sessions ...Session) error {
	kept, err := Sessions(tx, namespace, work)
	if err != nil {
		return err
	}
	before := len(kept)
	for _, s := range sessions {
		if s.ID != "" && s.Home != "" && !slices.Contains(kept, s) {
			kept = append(kept, s)
		}
	}
	if len(kept) == before {
		return nil
	}
	value, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	return tx.Put(namespace, sessionsPrefix+string(work), value)
}

// Sessions are the Work's conversations (NoteSessions).
func Sessions(tx storage.Tx, namespace string, work domain.ID) ([]Session, error) {
	var out []Session
	value, err := tx.Get(namespace, sessionsPrefix+string(work))
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err == nil {
		err = json.Unmarshal(value, &out)
	}
	return out, err
}

// RemoveFiles removes what the session has at patterns under its home, each a
// slash-separated glob with {id} for the session's ID. An ID that could name
// more than its own files names none.
func (s Session) RemoveFiles(patterns ...string) error {
	if len(s.ID) < 8 || strings.ContainsAny(s.ID, `/\*?[`) || !filepath.IsAbs(s.Home) {
		return nil
	}
	var errs []error
	for _, pattern := range patterns {
		found, err := filepath.Glob(filepath.Join(globQuote(s.Home), filepath.FromSlash(strings.ReplaceAll(pattern, "{id}", s.ID))))
		if err != nil {
			errs = append(errs, err)
		}
		for _, path := range found {
			errs = append(errs, os.RemoveAll(path))
		}
	}
	return errors.Join(errs...)
}

// globQuote is path as a pattern that matches only itself.
func globQuote(path string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(path)
}
