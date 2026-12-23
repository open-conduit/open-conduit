package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
)

const upgradeHelp = `Usage: open-conduit upgrade [--check] [--version VERSION [--allow-unsigned]] [--no-restart] [--json]

Installs the latest release in place of this open-conduit and the os beside
it, then restarts the background service so the daemon runs the new version.
The release's checksums.txt must carry a signature made by its release
workflow on main, and the archive must match checksums.txt; otherwise
nothing is installed. When the release changes the stored record format, it
says how long its first start will take to back up the state.

  --check           only say whether a newer release is out
  --version V       install release V (for example 2.0.0) instead of the latest
  --allow-unsigned  with --version, allow a release from before v` + upgrade.FirstSigned + `,
                    which has no signature, on its checksums alone
  --no-restart      leave the background service running the old version
  --json            print the result as JSON

A Homebrew install is upgraded with brew: ` + upgrade.BrewCommand + `.
`

// upgradeResult is what upgrade --json prints.
type upgradeResult struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"`
	URL       string `json:"url,omitempty"`
	Newer     bool   `json:"newer"`
	Homebrew  bool   `json:"homebrew,omitempty"`
	Installed string `json:"installed,omitempty"`
	Restarted bool   `json:"restarted,omitempty"`
	// FirstStart is set when the release changes the stored format, so its
	// first start is slow.
	FirstStart *FirstStart `json:"first_start,omitempty"`
}

func (o *operator) selfUpgrade(args []string) int {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(o.errOut)
	check := fs.Bool("check", false, "")
	want := fs.String("version", "", "")
	allowUnsigned := fs.Bool("allow-unsigned", false, "")
	noRestart := fs.Bool("no-restart", false, "")
	asJSON := fs.Bool("json", false, "")
	fs.Usage = func() { fmt.Fprint(o.out, upgradeHelp) }
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return usageError(o.errOut, "expected upgrade [--check] [--version VERSION [--allow-unsigned]] [--no-restart] [--json]")
	}
	if *allowUnsigned && *want == "" {
		return usageError(o.errOut, "--allow-unsigned needs --version: the latest release is always signed")
	}
	u := o.env.Updater
	if u == nil {
		fmt.Fprintln(o.errOut, "open-conduit: upgrade is not available in this binary")
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	res := upgradeResult{Current: o.version, Homebrew: u.Homebrew()}
	rel, err := u.Latest(ctx)
	if err != nil && *want == "" {
		fmt.Fprintf(o.errOut, "open-conduit: upgrade: %s\n", err)
		return 1
	}
	res.Latest, res.URL = rel.Version, rel.URL
	res.Newer = upgrade.Newer(o.version, rel.Version)
	// firstStart notes, and says, what the release's first start will do.
	firstStart := func(formats upgrade.Formats) {
		if o.env.State == nil || o.env.State.FirstStart == nil {
			return
		}
		res.FirstStart = o.env.State.FirstStart(ctx, o.stateDir(), formats)
		if res.FirstStart != nil && !*asJSON {
			fmt.Fprintln(o.out, res.FirstStart.Notice())
		}
	}
	print := func() int {
		if *asJSON {
			enc := json.NewEncoder(o.out)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
		}
		return 0
	}
	if *check {
		if !*asJSON {
			switch {
			case res.Newer && res.Homebrew:
				fmt.Fprintf(o.out, "open-conduit %s; %s is out (%s)\nrun %s\n", o.version, rel.Version, rel.URL, upgrade.BrewCommand)
			case res.Newer:
				fmt.Fprintf(o.out, "open-conduit %s; %s is out (%s)\nrun open-conduit upgrade\n", o.version, rel.Version, rel.URL)
			default:
				fmt.Fprintf(o.out, "open-conduit %s is up to date (latest release %s)\n", o.version, rel.Version)
			}
		}
		if res.Newer {
			firstStart(rel.Formats)
		}
		return print()
	}
	target := *want
	if target == "" {
		if !res.Newer {
			if !*asJSON {
				fmt.Fprintf(o.out, "open-conduit %s is up to date (latest release %s)\n", o.version, rel.Version)
			}
			return print()
		}
		target = rel.Version
	}
	if target == rel.Version {
		firstStart(rel.Formats)
	} else {
		firstStart(u.Formats(ctx, target))
	}
	install := u.Install
	if *allowUnsigned {
		install = u.InstallUnsigned
	}
	if err := install(ctx, target); err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: upgrade: %s\n", err)
		if errors.Is(err, upgrade.ErrUnsigned) {
			fmt.Fprintln(o.errOut, "pass --allow-unsigned to install it on its checksums alone")
		}
		return 1
	}
	res.Installed = target
	if !*asJSON {
		fmt.Fprintf(o.out, "installed open-conduit %s in %s\n", target, filepath.Dir(u.Executable))
	}
	if *noRestart {
		if !*asJSON {
			fmt.Fprintln(o.out, "a running daemon keeps the old version until it restarts")
		}
		return print()
	}
	restarted, err := o.restartIfRunning()
	if err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: upgrade: restarting the service: %s\n", err)
		return 1
	}
	res.Restarted = restarted
	if !*asJSON {
		if restarted {
			fmt.Fprintf(o.out, "restarted the background service on %s\n", target)
			if res.FirstStart != nil {
				fmt.Fprintln(o.out, "follow its first start with open-conduit service status")
			}
		} else {
			fmt.Fprintln(o.out, "no background service is running: restart open-conduit serve, if it runs, to use the new version")
		}
	}
	return print()
}

// restartIfRunning restarts the background service when it is installed
// and running, and says whether it did.
func (o *operator) restartIfRunning() (bool, error) {
	h := o.env.Service
	if h == nil || (h.GOOS != "darwin" && h.GOOS != "linux") {
		return false, nil
	}
	s, err := o.serviceQuery(h)
	if err != nil || !s.Installed || !s.Running {
		return false, err
	}
	return true, o.serviceRestart(h)
}

// ServiceControl lets the web view restart the background service once an
// update is installed.
type ServiceControl struct{ o *operator }

// NewServiceControl is a ServiceControl for host, reading HOME and the
// other locations from getenv.
func NewServiceControl(host *ServiceHost, getenv func(string) string) *ServiceControl {
	return &ServiceControl{o: &operator{out: io.Discard, errOut: io.Discard, env: Env{Getenv: getenv, Service: host}}}
}

// Running says whether the background service is installed and running.
func (c *ServiceControl) Running() bool {
	h := c.o.env.Service
	if h == nil || (h.GOOS != "darwin" && h.GOOS != "linux") {
		return false
	}
	s, err := c.o.serviceQuery(h)
	return err == nil && s.Installed && s.Running
}

// Restart restarts the background service, which may be the process
// calling it.
func (c *ServiceControl) Restart() error {
	_, err := c.o.restartIfRunning()
	return err
}
