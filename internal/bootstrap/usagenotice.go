package bootstrap

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// usageNotice is what the person who starts a daemon is told about its usage
// reports. The telemetry page (site/src/content/docs/reference/telemetry.md)
// is the full list it points at, and usagenotice_test.go holds the two to
// what is sent.
const usageNotice = `Open Conduit sends anonymous usage reports, and they are on.
  They hold:    the version and operating system, a random install ID, how many scopes,
                Work items and runs there are, and which built-in extensions are in use.
  Never sent:   anything about your code, repositories, issues or prompts.
  They go to:   PostHog, in the EU, which sees your IP address as any server does.
  Turn off:     open-conduit serve --no-telemetry, or for the background service
                open-conduit service install --no-telemetry. Setting
                OPEN_CONDUIT_NO_TELEMETRY=1 or DO_NOT_TRACK=1 does the same.
  Full list:    https://open-conduit.github.io/open-conduit/reference/telemetry/
This is shown once.
`

// usageNoticeFile, in the state directory, holds the notice once it has been
// shown. It isn't the install ID's file: service install shows the notice
// before the daemon has made an ID, and an install that was reporting before
// there was a notice has an ID and was never told.
const usageNoticeFile = "telemetry-notice"

// UsageNotice writes the usage notice to w, once for each state directory,
// when a daemon started with these options would send reports. Whatever
// starts a daemon calls it where the person starting it is looking, before
// the daemon runs; Serve calls it too, before it sends anything, for a start
// nothing else announced.
func UsageNotice(w io.Writer, o Options) error {
	if _, key := usageTarget(o); key == "" {
		return nil
	}
	path := filepath.Join(o.StateDir, usageNoticeFile)
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := io.WriteString(w, "\n"+usageNotice+"\n"); err != nil {
		return err
	}
	if err := os.MkdirAll(o.StateDir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(usageNotice), 0o600)
}
