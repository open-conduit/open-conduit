package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/runview"
)

var runFilters = []string{"scope-id", "work-id", "state", "executor-binding", "executor", "work-kind", "outcome"}

// runs implements the unified history: list/get JSON records, a table view
// and log access, identical for every executor.
func (o *operator) runs(args []string) int {
	if len(args) == 0 {
		return usageError(o.errOut, "missing runs subcommand")
	}
	switch args[0] {
	case "get":
		return o.listOrGet(args, runFilters, nil, nil, func(c *client.Client, id string) (any, error) {
			cx, cancel := ctx()
			defer cancel()
			return c.Run(cx, id)
		})
	case "list", "table":
		// table is the old name for what list prints by default.
		f := newFlags(args[0], append(runFilters, "limit", "cursor")...)
		asJSON := f.fs.Bool("json", false, "")
		if pos, err := f.parse(args[1:]); err != nil || len(pos) != 0 {
			return usageError(o.errOut, "invalid runs "+args[0]+" flags")
		}
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		cx, cancel := ctx()
		defer cancel()
		page, err := c.Runs(cx, f.query(runFilters...))
		if err != nil || *asJSON {
			return o.emit(page, err)
		}
		now := time.Now()
		fmt.Fprintln(o.out, runview.Header)
		for _, r := range page.Items {
			fmt.Fprintln(o.out, runview.Row(r, now))
		}
		if page.NextCursor != "" {
			fmt.Fprintf(o.out, "next cursor: %s\n", page.NextCursor)
		}
		return 0
	case "log":
		return o.runLog(args[1:])
	}
	return usageError(o.errOut, "expected runs list|get|table|log")
}

// doctor prints health checks and exits 1 when any check fails.
func (o *operator) doctor(args []string) int {
	fs := newFlags("doctor")
	checkSecrets := fs.fs.Bool("check-secrets", false, "")
	asJSON := fs.fs.Bool("json", false, "")
	if pos, err := fs.parse(args); err != nil || len(pos) != 0 {
		return usageError(o.errOut, "invalid doctor flags")
	}
	cx, cancel := ctx()
	defer cancel()
	c, _, err := o.client()
	var d client.Doctor
	if err == nil {
		d, err = c.Doctor(cx, *checkSecrets)
	}
	if nr, ok := daemonDown(err); ok {
		d, err = o.offlineDoctor(cx, nr), nil
	}
	if err != nil {
		return o.emit(nil, err)
	}
	// What only this machine shows, whichever daemon answered.
	for _, check := range []func() (client.Check, bool){o.leftoverCheck, o.serviceCheck} {
		c, ok := check()
		if !ok {
			continue
		}
		// Offline, it follows the daemon's own check.
		at := len(d.Checks)
		if len(d.Checks) > 0 && d.Checks[0].Name == "daemon" {
			at = 1
		}
		d.Checks = append(d.Checks[:at], append([]client.Check{c}, d.Checks[at:]...)...)
		if c.Status == "warn" && d.State == "ok" {
			d.State = "warn"
		}
	}
	if *asJSON {
		if code := o.emit(d, nil); code != 0 {
			return code
		}
	} else {
		w := tabwriter.NewWriter(o.out, 0, 2, 2, ' ', 0)
		for _, ch := range d.Checks {
			// A check with no detail of its own shows its first item in
			// the detail column, not an empty row over an indented line.
			detail, items := ch.Detail, ch.Items
			if detail == "" && len(items) > 0 {
				detail, items = items[0], items[1:]
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", strings.ToUpper(ch.Status), ch.Name, ch.Code, detail)
			for _, item := range items {
				fmt.Fprintf(w, "\t\t\t%s\n", item)
			}
		}
		_ = w.Flush()
		fmt.Fprintf(o.out, "overall: %s\n", d.State)
	}
	if d.State == "fail" {
		return 1
	}
	return 0
}

// offlineDoctor runs the checks that need no daemon (the config file, its
// bindings, the agent CLIs) and reports the daemon's own as skipped.
func (o *operator) offlineDoctor(cx context.Context, nr *notRunningError) client.Doctor {
	d := client.Doctor{Checks: []client.Check{{Name: "daemon", Status: "warn", Code: "not_running", Detail: nr.Error()}}}
	if o.env.FilesystemCheck != nil {
		d.Checks = append(d.Checks, o.env.FilesystemCheck(o.stateDir()))
	}
	if o.env.OwnershipCheck != nil {
		if c, ok := o.env.OwnershipCheck(cx, o.stateDir()); ok {
			d.Checks = append(d.Checks, c)
		}
	}
	path := o.configPath("")
	if data, err := os.ReadFile(path); err != nil {
		d.Checks = append(d.Checks, client.Check{Name: "config", Status: "fail", Code: "missing", Detail: fmt.Sprintf("no config at %s; create one with open-conduit init", path)})
	} else if o.env.OfflineChecks != nil {
		// The entrypoint's checks end with the daemon's own, as skipped.
		d.Checks = append(d.Checks, o.env.OfflineChecks(cx, path, data)...)
	} else if !json.Valid(data) {
		d.Checks = append(d.Checks, client.Check{Name: "config", Status: "fail", Code: "invalid", Detail: path + " is not valid JSON"})
	}
	if last := d.Checks[len(d.Checks)-1]; last.Name != "skipped" {
		d.Checks = append(d.Checks, client.Check{Name: "skipped", Status: "info", Code: "daemon_not_running", Detail: "the checks that need a running daemon"})
	}
	d.State = "warn"
	for _, ch := range d.Checks {
		if ch.Status == "fail" {
			d.State = "fail"
		}
	}
	return d
}

// tui opens the interactive run history view on the controlling terminal.
func (o *operator) tui(args []string) int {
	if len(args) != 0 {
		return usageError(o.errOut, "tui takes no arguments")
	}
	c, _, err := o.client()
	if err != nil {
		return o.emit(nil, err)
	}
	if o.env.TUI == nil {
		fmt.Fprintln(o.errOut, "open-conduit: tui is not available in this binary")
		return 1
	}
	if err = o.env.TUI(c); err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: tui: %s\n", err)
		return 1
	}
	return 0
}

// WebRequest is what open-conduit web serves: the view over Client on the
// loopback Addr, named Host, with its sign-in URLs written to Out. SignIn
// is the file that keeps the sign-in across restarts. With URLOnly it only
// writes the sign-in URLs, and Client is nil.
type WebRequest struct {
	Client  *client.Client
	Addr    string
	Host    string
	SignIn  string
	URLOnly bool
	Out     io.Writer
	// SubjectHeader is the header a sign-in proxy passes each person's
	// credential in, which the view then acts for
	// (web.Options.SubjectHeader).
	SubjectHeader string
	// Name names the deployment in the header, and PortalURL, labelled
	// PortalLabel, links back to the portal in front of the view
	// (web.Options.Name, PortalURL and PortalLabel).
	Name, PortalURL, PortalLabel string
	// ThemeDomain is the domain the view shares its light or dark choice
	// over (web.Options.ThemeDomain).
	ThemeDomain string
	// NoShell says the people who use the view can't run commands on the
	// daemon's machine (web.Options.NoShell).
	NoShell bool
	// BarScript is the path of a script the host serves on the view's
	// origin to draw its own bar (web.Options.BarScript).
	BarScript string
	// NoUpdates leaves the update page out (--no-updates), for a binary
	// managed some other way.
	NoUpdates bool
	// StateDir is the local daemon's state directory, which the update page
	// sizes a first start from.
	StateDir string
}

// WebSignInPath is where the web view keeps its sign-in, beside the
// operator token.
func WebSignInPath(stateDir string) string {
	return filepath.Join(stateDir, "private", "web.signin")
}

// web serves the browser view until interrupted; web url prints its
// sign-in URLs.
func (o *operator) web(args []string) int {
	f := newFlags("web", "addr", "host", "subject-header", "name", "portal-url", "portal-label", "theme-domain", "bar-script")
	noUpdates := f.fs.Bool("no-updates", false, "")
	noShell := f.fs.Bool("no-shell", false, "")
	rest, err := f.parse(args)
	urlOnly := len(rest) == 1 && rest[0] == "url"
	if err != nil || (len(rest) != 0 && !urlOnly) {
		return usageError(o.errOut, "web takes only url, --addr HOST:PORT, --host NAME, --subject-header HEADER, --name NAME, --portal-url URL, --portal-label LABEL, --theme-domain DOMAIN, --no-shell, --bar-script PATH and --no-updates")
	}
	addr, host := f.get("addr"), f.get("host")
	if addr == "" {
		addr = o.env.Getenv("OPEN_CONDUIT_WEB_ADDR")
	}
	if host == "" {
		host = o.env.Getenv("OPEN_CONDUIT_WEB_HOST")
	}
	if o.env.Web == nil {
		fmt.Fprintln(o.errOut, "open-conduit: web is not available in this binary")
		return 1
	}
	r := WebRequest{Addr: addr, Host: host, SignIn: WebSignInPath(o.stateDir()), URLOnly: urlOnly, Out: o.out, SubjectHeader: f.get("subject-header"), Name: f.get("name"), PortalURL: f.get("portal-url"), PortalLabel: f.get("portal-label"), ThemeDomain: f.get("theme-domain"), NoShell: *noShell, BarScript: f.get("bar-script"), NoUpdates: *noUpdates, StateDir: o.stateDir()}
	if r.PortalLabel != "" && r.PortalURL == "" {
		return usageError(o.errOut, "--portal-label names the link --portal-url makes: give the URL too")
	}
	if !urlOnly {
		c, _, err := o.client()
		if err != nil {
			return o.emit(nil, err)
		}
		r.Client = c
	}
	if err = o.env.Web(r); err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: web: %s\n", err)
		return 1
	}
	return 0
}
