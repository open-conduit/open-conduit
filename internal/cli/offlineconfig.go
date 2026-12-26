package cli

import (
	"fmt"
	"os"
	"slices"

	"github.com/open-conduit/open-conduit/client"
)

// cutOffline reports whether args are a config export or apply with
// --offline, and what follows the subcommand without that flag.
func cutOffline(args []string) (bool, []string) {
	if args[0] != "export" && args[0] != "apply" {
		return false, nil
	}
	named := func(a string) bool { return a == "--offline" || a == "-offline" }
	if !slices.ContainsFunc(args[1:], named) {
		return false, nil
	}
	return true, slices.DeleteFunc(slices.Clone(args[1:]), named)
}

// offlineConfig reads or replaces the stored config generation with no daemon
// serving it, for a daemon that refuses the one it has. export writes the
// stored document whole, not the config file text the online export writes: it
// holds the scopes included folders and submitted includes brought in, any of
// which may be what the daemon refuses.
func (o *operator) offlineConfig(sub string, args []string) int {
	const store = " [--database-location LOC [--database-backend NAME] [--database-password-command PATH [--database-password-arg ARG]... | --database-password-file PATH]]"
	if o.env.State == nil || o.env.State.ExportConfig == nil || o.env.State.ApplyConfig == nil {
		return usageError(o.errOut, "offline state commands are not available in this binary")
	}
	names := []string{"database-backend", "database-location", "database-password-command", "database-password-file"}
	usage := "expected config export --offline FILE" + store + " (FILE - prints it)"
	if sub == "apply" {
		names = append(names, "generation", "config")
		usage = "expected config apply --offline FILE [--generation N] [--config PATH]" + store
	}
	f := newFlags("config "+sub, names...)
	passwordArgs := f.repeated("database-password-arg")
	pos, err := f.parse(args)
	if err != nil || len(pos) != 1 {
		return usageError(o.errOut, usage)
	}
	at := StoreLocation{Backend: f.get("database-backend"), Location: f.get("database-location"), Password: passwordSource(f.get("database-password-command"), o.abs(f.get("database-password-file")), *passwordArgs)}
	if at.Location == "" && (at.Backend != "" || at.Password != nil) {
		return usageError(o.errOut, "--database-backend and the password flags go with --database-location")
	}
	cx, cancel := offlineCtx()
	defer cancel()
	if sub == "export" {
		path := pos[0]
		if path != "-" {
			path = o.abs(path)
			if _, err := os.Stat(path); err == nil {
				return o.emit(nil, fmt.Errorf("%s exists; export to another file (or - to print it), or move it aside first", path))
			}
		}
		stored, err := o.env.State.ExportConfig(cx, o.stateDir(), at)
		if err != nil {
			return o.emit(nil, err)
		}
		if path == "-" {
			_, _ = o.out.Write(stored.Text)
			return 0
		}
		if err := writePrivate(path, stored.Text); err != nil {
			return o.emit(nil, fmt.Errorf("could not write %s: %w", path, err))
		}
		fmt.Fprintf(o.out, "wrote stored generation %s to %s\n", stored.Generation, path)
		return 0
	}
	data, err := os.ReadFile(o.abs(pos[0]))
	if err != nil {
		return o.emit(nil, fmt.Errorf("config file unreadable"))
	}
	applied, err := o.env.State.ApplyConfig(cx, o.stateDir(), at, data, OfflineApply{ConfigPath: o.configPath(f.get("config")), PolicyPath: o.abs(o.env.Getenv("OPEN_CONDUIT_POLICY")), Generation: f.get("generation")}, func(works []client.EndedWork) { o.sayEnds("This apply", works) })
	if err == nil && len(applied.Problems) > 0 {
		for _, p := range applied.Problems {
			fmt.Fprintf(o.errOut, "  %s  %s  %s\n", p.Path, p.Code, p.Message)
		}
		fmt.Fprintln(o.errOut, "open-conduit: not applied; the stored configuration is unchanged")
		return 1
	}
	return o.emit(applied, err)
}
