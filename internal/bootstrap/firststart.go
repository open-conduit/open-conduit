package bootstrap

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
	"github.com/open-conduit/open-conduit/internal/storage/postgres"
	"github.com/open-conduit/open-conduit/internal/storage/sqlite"
	"github.com/open-conduit/open-conduit/storage"
)

// recordFormats is what this binary stores each built-in backend's state at.
func recordFormats() (upgrade.Formats, error) {
	out := upgrade.Formats{}
	for _, name := range []string{sqlite.Name, postgres.Name} {
		b, err := storage.LookupBackend(name)
		if err != nil {
			return nil, err
		}
		out[name] = formatOf(b)
	}
	return out, nil
}

func formatOf(b storage.Backend) upgrade.Format {
	w := b.Writes()
	return upgrade.Format{Schema: w.Schema, Records: w.Records}
}

// WriteRecordFormats writes recordFormats to path, for the release to publish
// as upgrade.FormatsAsset.
func WriteRecordFormats(path string) error {
	formats, err := recordFormats()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(formats, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// FirstStart is what the first start of a release storing state at formats
// will do to the state in stateDir, nil when it raises nothing, there is no
// state, or the release doesn't say. It goes by the format this binary writes,
// which is what the state it serves is at.
func FirstStart(ctx context.Context, stateDir string, formats upgrade.Formats) *cli.FirstStart {
	c, err := coordinationOf(stateDir)
	if err != nil {
		return nil
	}
	name := c.name
	if name == "" {
		name = sqlite.Name
	}
	to, known := formats[name]
	now := formatOf(c.backend)
	if !known || !now.Newer(to) {
		return nil
	}
	if present, err := c.backend.Present(ctx, c.location); err != nil || !present {
		return nil
	}
	f := &cli.FirstStart{RecordFormat: now.Records, ToRecordFormat: to.Records}
	if size, whole := bundleSize(stateDir, c); whole {
		f.Bytes = size
	}
	return f
}
