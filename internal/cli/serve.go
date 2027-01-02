package cli

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ServeRequest carries resolved daemon paths and tuning to the composition
// root. The open-conduit entrypoint supplies Env.Serve, so this package (and
// the os binary) never links the runtime implementation.
type ServeRequest struct {
	StateDir, ConfigPath, Socket, ToolbeltDir, LifecycleLog string
	// PolicyPath is the operator's policy above the config (--policy,
	// OPEN_CONDUIT_POLICY); empty is none.
	PolicyPath string
	// AcceptPolicy accepts running shared state under a policy other than
	// the one it last ran under: this policy's digest, or "none".
	AcceptPolicy string
	// AdoptConfig is --adopt-config: the stored generation of shared state to
	// replace with the config file, when it doesn't validate on this host.
	AdoptConfig                                    uint64
	PollInterval, LeaseDuration, RetentionInterval time.Duration
	// SweepInterval paces the spare-workspace sweep (default 6h).
	SweepInterval time.Duration
	// CallTimeout bounds a route's decision and a container runtime's
	// list and inspect (default 5s).
	CallTimeout time.Duration
	// BackupInterval paces the scheduled backups into BackupDir, keeping
	// BackupsKept (24h, StateDir/backups and 7 by default); negative turns
	// them off.
	BackupInterval time.Duration
	BackupDir      string
	BackupsKept    int
	// UpgradeBundlesKept and UpgradeBundlesMaxAge bound the bundles taken
	// before a start raises the stored format (3, and no age limit, by
	// default). NoUpgradeBundle starts without taking one, deliberately.
	UpgradeBundlesKept   int
	UpgradeBundlesMaxAge time.Duration
	NoUpgradeBundle      bool
	// WebhookAddr enables the webhook listener; TunnelKind (a tunnel type
	// a package declares) with its opaque TunnelConfig, or PublicURL,
	// expose it. Empty values fall back to the config's settings.webhooks.
	WebhookAddr, TunnelKind, PublicURL string
	TunnelConfig                       json.RawMessage
	// ProbeAddr enables the probe listener (/livez and /readyz, no
	// credential) on a TCP address (--probe-addr); off when empty.
	ProbeAddr string
	// AfterStop is what the daemon does once it stops while quiescent
	// (--after-stop): exit 0 ("exit", the default) or let go of everything
	// and park until the process is ended ("park"), for a service manager
	// that restarts a process whatever its exit status.
	AfterStop string
	// ReleaseStop is --release-stop: the instance whose stop while
	// quiescent this start releases, running instead of parking on it.
	ReleaseStop      string
	NoTunnel, DryRun bool
	// NoTelemetry turns off the anonymous usage reports: --no-telemetry,
	// or OPEN_CONDUIT_NO_TELEMETRY or DO_NOT_TRACK set in the environment.
	NoTelemetry bool
	// NoUpdates leaves installing releases out, for a binary managed some
	// other way (a package manager, an image, a fleet): the daemon answers
	// updates_off and the web view has no update page (--no-updates).
	NoUpdates bool
	// Web serves the web view from the daemon's process on WebAddr, named
	// WebHost (the web command's defaults when empty), signed in through
	// WebSignIn. WebSubjectHeader makes it act for the person a sign-in
	// proxy passes the credential of in that header, with the credential
	// in WebTokenFile, which may act for operators, in place of the
	// owner's (web.Options.SubjectHeader).
	Web                         bool
	WebAddr, WebHost, WebSignIn string
	// ManagementAddr opens the management listener on a TCP address, with
	// its TLS certificate and key, an optional client CA for mutual TLS,
	// or, on a loopback address only, ManagementTrustedProxy for a local
	// proxy that terminates TLS. Off unless ManagementAddr is set.
	ManagementAddr, ManagementTLSCert, ManagementTLSKey, ManagementClientCA string
	ManagementTrustedProxy                                                  bool
	WebSubjectHeader                                                        string
	WebTokenFile                                                            string
	// WebName names the deployment in the view's header, and
	// WebPortalURL, labelled WebPortalLabel, links back to the portal in
	// front of it (web.Options.Name, PortalURL and PortalLabel).
	WebName, WebPortalURL, WebPortalLabel string
	// WebThemeDomain is the domain the view shares its light or dark choice
	// over (web.Options.ThemeDomain).
	WebThemeDomain string
	// WebNoShell says the people who use the view can't run commands on the
	// daemon's machine (web.Options.NoShell).
	WebNoShell bool
	// WebBarScript is the path of a script the host serves on the view's
	// origin to draw its own bar (web.Options.BarScript).
	WebBarScript string
	// Restore is a bundle to restore into StateDir in place before
	// serving, once (serve --restore): a container restores from a mounted
	// bundle with no shell and no separate job.
	Restore string
	// RestoreArtifacts and RestoreArtifactsLocation are --restore's
	// artifact store, as backup restore's --artifacts and
	// --artifacts-location.
	RestoreArtifacts, RestoreArtifactsLocation string
	// RestoreArtifactsCommand and RestoreArtifactsArgs are --restore's
	// --artifacts-command and --artifacts-arg.
	RestoreArtifactsCommand string
	RestoreArtifactsArgs    []string
	// RestoreDatabaseLocation is --restore's database location, as backup
	// restore's --database-location.
	RestoreDatabaseLocation string
	// RestoreArchive and RestoreArchiveLocation are --restore's event
	// archive, as backup restore's --archive and --archive-location.
	RestoreArchive, RestoreArchiveLocation string
	// RestoreDatabasePassword and RestoreArchivePassword are --restore's
	// password sources for those locations, as backup restore's.
	RestoreDatabasePassword, RestoreArchivePassword *PasswordSource
	// RestoreStartConfig is --restore-start-config: the config to start on
	// in place of the bundle's generation, published by the restore itself.
	RestoreStartConfig string
	// RestoreTrustKeys and RestoreAcceptUnsigned are --restore's
	// --restore-trust-key and --restore-accept-unsigned.
	RestoreTrustKeys      []string
	RestoreAcceptUnsigned bool
	// RestoreReplica is a raw database replica to restore into StateDir
	// before serving, only when it holds no database, so a restart never
	// replaces what the daemon has committed (serve --restore-replica).
	// RestoreArtifactsFrom and RestoreArchiveFrom are where copies of the
	// file artifact store and event archive survive.
	RestoreReplica, RestoreArtifactsFrom, RestoreArchiveFrom string
}

// tunnelType is a tunnel type's name, as a manifest declares it.
var tunnelType = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

// retiredTunnelFlags are the per-type tunnel flags serve took before a
// tunnel's config became its package's, each with its replacement.
var retiredTunnelFlags = map[string]string{
	"tunnel-domain":   `use --tunnel ngrok --tunnel-config '{"domain": "…"}'`,
	"tunnel-name":     `use --tunnel cloudflared --tunnel-config '{"name": "…", "hostname": "…"}'`,
	"tunnel-hostname": `use --tunnel cloudflared --tunnel-config '{"name": "…", "hostname": "…"}'`,
	"tunnel-binary":   `put the executable in the tunnel's config: --tunnel-config '{"binary": "…"}'`,
}

func defaultConfigPath(env Env) string {
	if v := env.Getenv("XDG_CONFIG_HOME"); v != "" {
		return filepath.Join(v, "open-conduit", "config.json")
	}
	return filepath.Join(env.Getenv("HOME"), ".config", "open-conduit", "config.json")
}

// serve resolves B05 path precedence: --config → OPEN_CONDUIT_CONFIG →
// default; --data-dir → OPEN_CONDUIT_DATA_DIR → default; --socket →
// OPEN_CONDUIT_SOCKET → <state>/management.sock.
func (o *operator) serve(args []string) int {
	r, code := o.parseServe(args)
	if code >= 0 {
		return code
	}
	if o.env.Serve == nil {
		fmt.Fprintln(o.errOut, "open-conduit: serve is not available in this binary")
		return 1
	}
	restored := (r.Restore == "" || o.restoreBeforeServe(r)) && (r.RestoreReplica == "" || o.restoreReplicaBeforeServe(r))
	// A signal while it restored was for the daemon this would start.
	if by, code := o.stoppedCode(); code != 0 {
		fmt.Fprintf(o.errOut, "open-conduit: serve: %s before it served\n", by)
		return code
	}
	if !restored {
		return 1
	}
	return o.env.Serve(r)
}

// restoreBeforeServe restores serve --restore's bundle into the state
// directory in place, under the same lock the daemon then takes, and
// reports what it did on stderr. A failed restore, or a restored directory
// whose state check finds problems, stops the start.
func (o *operator) restoreBeforeServe(r ServeRequest) bool {
	if o.env.State == nil || o.env.State.RestoreInPlace == nil {
		fmt.Fprintln(o.errOut, "open-conduit: serve --restore: offline state commands are not available in this binary")
		return false
	}
	cx, cancel := o.offline()
	defer cancel()
	info, err := o.env.State.RestoreInPlace(cx, r.Restore, r.StateDir, RestoreOptions{ConfigPath: r.ConfigPath, PolicyPath: r.PolicyPath, DatabaseLocation: r.RestoreDatabaseLocation, DatabasePassword: r.RestoreDatabasePassword, ArchivePassword: r.RestoreArchivePassword, ArchiveBackend: r.RestoreArchive, ArchiveLocation: r.RestoreArchiveLocation, ArtifactBackend: r.RestoreArtifacts, ArtifactLocation: r.RestoreArtifactsLocation, ArtifactCommand: r.RestoreArtifactsCommand, ArtifactArgs: r.RestoreArtifactsArgs, StartConfig: r.RestoreStartConfig, Ending: o.startEnds, Once: true, TrustKeys: r.RestoreTrustKeys, AcceptUnsigned: r.RestoreAcceptUnsigned})
	if err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: serve --restore: %s\n", err)
		return false
	}
	report, _ := json.Marshal(info)
	fmt.Fprintf(o.errOut, "open-conduit: serve --restore: %s\n", report)
	if p := info.InPlace; p != nil && p.Check != nil && !p.Check.OK {
		fmt.Fprintln(o.errOut, "open-conduit: serve --restore: the restored state directory has problems (in_place.check); not serving it")
		return false
	}
	return true
}

// restoreReplicaBeforeServe restores serve --restore-replica's replica into a
// state directory holding no database, and reports what it did on stderr. A
// failed restore, or a restored directory with problems, stops the start.
func (o *operator) restoreReplicaBeforeServe(r ServeRequest) bool {
	if o.env.State == nil || o.env.State.RestoreReplicaInPlace == nil {
		fmt.Fprintln(o.errOut, "open-conduit: serve --restore-replica: offline state commands are not available in this binary")
		return false
	}
	cx, cancel := o.offline()
	defer cancel()
	info, err := o.env.State.RestoreReplicaInPlace(cx, r.RestoreReplica, r.StateDir, ReplicaOptions{RestoreOptions: RestoreOptions{ConfigPath: r.ConfigPath, PolicyPath: r.PolicyPath, ArtifactBackend: r.RestoreArtifacts, ArtifactLocation: r.RestoreArtifactsLocation, ArtifactCommand: r.RestoreArtifactsCommand, ArtifactArgs: r.RestoreArtifactsArgs, StartConfig: r.RestoreStartConfig, Ending: o.startEnds, Once: true}, ArtifactsFrom: r.RestoreArtifactsFrom, ArchiveFrom: r.RestoreArchiveFrom})
	if err != nil {
		fmt.Fprintf(o.errOut, "open-conduit: serve --restore-replica: %s\n", err)
		return false
	}
	report, _ := json.Marshal(info)
	fmt.Fprintf(o.errOut, "open-conduit: serve --restore-replica: %s\n", report)
	if p := info.InPlace; p != nil && p.Check != nil && !p.Check.OK {
		fmt.Fprintln(o.errOut, "open-conduit: serve --restore-replica: the restored state directory has problems (in_place.check); not serving it")
		return false
	}
	return true
}

// servePathFlags are serve's flags that name a file or directory. parseServe
// resolves each against the current directory, and service install writes
// the resolved path, since the service runs from another directory.
var servePathFlags = []string{"config", "policy", "toolbelt-dir", "lifecycle-log", "backup-dir", "restore", "restore-database-password-file", "restore-archive-password-file", "restore-start-config", "restore-replica", "restore-artifacts-from", "restore-archive-from", "management-tls-cert", "management-tls-key", "management-client-ca", "web-token-file"}

// parseServe resolves serve's flags; code is the exit code when they are
// invalid, else -1.
func (o *operator) parseServe(args []string) (ServeRequest, int) {
	r, _, code := o.parseServeFlags(args)
	return r, code
}

// parseServeFlags is parseServe with the parsed flags, their paths resolved,
// for service install.
func (o *operator) parseServeFlags(args []string) (ServeRequest, *flags, int) {
	fs := newFlags("serve", append(slices.Clone(servePathFlags), "accept-policy", "adopt-config", "restore-database-location", "restore-archive", "restore-archive-location", "restore-database-password-command", "restore-archive-password-command", "restore-artifacts", "restore-artifacts-location", "restore-artifacts-command", "restore-trust-key", "webhook-addr", "tunnel", "tunnel-config", "public-url", "web-addr", "web-host", "management-addr", "web-subject-header", "web-name", "web-portal-url", "web-portal-label", "web-theme-domain", "web-bar-script", "probe-addr", "after-stop", "release-stop")...)
	restoreArtifactsArgs := fs.repeated("restore-artifacts-arg")
	restoreDatabasePasswordArgs := fs.repeated("restore-database-password-arg")
	restoreArchivePasswordArgs := fs.repeated("restore-archive-password-arg")
	trustedProxy := fs.fs.Bool("management-trusted-proxy", false, "")
	noTunnel := fs.fs.Bool("no-tunnel", false, "")
	dryRun := fs.fs.Bool("dry-run", false, "")
	// --claude-usage is retired: a claude-code binding sets usage.
	usage := fs.fs.Bool("claude-usage", false, "")
	noTelemetry := fs.fs.Bool("no-telemetry", false, "")
	noUpdates := fs.fs.Bool("no-updates", false, "")
	web := fs.fs.Bool("web", false, "")
	webNoShell := fs.fs.Bool("web-no-shell", false, "")
	poll := fs.fs.Duration("poll-interval", time.Second, "")
	lease := fs.fs.Duration("lease-duration", time.Minute, "")
	retention := fs.fs.Duration("retention-interval", 10*time.Minute, "")
	sweep := fs.fs.Duration("sweep-interval", 6*time.Hour, "")
	call := fs.fs.Duration("call-timeout", 5*time.Second, "")
	restoreAcceptUnsigned := fs.fs.Bool("restore-accept-unsigned", false, "")
	backups := fs.fs.Duration("backup-interval", 24*time.Hour, "")
	kept := fs.fs.Int("backups-kept", 7, "")
	upgradeKept := fs.fs.Int("upgrade-bundles-kept", 3, "")
	upgradeAge := fs.fs.Duration("upgrade-bundles-max-age", 0, "")
	noUpgradeBundle := fs.fs.Bool("no-upgrade-bundle", false, "")
	for _, a := range args {
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if msg, ok := retiredTunnelFlags[name]; ok && strings.HasPrefix(a, "-") {
			return ServeRequest{}, nil, usageError(o.errOut, "--"+name+" is retired: "+msg)
		}
	}
	if pos, err := fs.parse(args); err != nil || len(pos) != 0 || *poll <= 0 || *lease <= 0 || *retention <= 0 || *sweep <= 0 || *call <= 0 || *backups < 0 || *kept < 1 || *upgradeKept < 1 || *upgradeAge < 0 {
		return ServeRequest{}, nil, usageError(o.errOut, "invalid serve flags")
	}
	for _, name := range servePathFlags {
		*fs.values[name] = o.abs(fs.get(name))
	}
	switch fs.get("after-stop") {
	case "", "exit", "park":
	default:
		return ServeRequest{}, nil, usageError(o.errOut, "--after-stop is exit or park")
	}
	if fs.get("release-stop") != "" && fs.get("after-stop") != "park" {
		return ServeRequest{}, nil, usageError(o.errOut, "--release-stop goes with --after-stop park: no other start parks on a stop")
	}
	kind, rawConfig := fs.get("tunnel"), fs.get("tunnel-config")
	var tunnelConfig json.RawMessage
	switch {
	case kind == "static":
		return ServeRequest{}, nil, usageError(o.errOut, "--tunnel static is retired: give --public-url alone for a URL that already reaches the listener")
	case kind != "" && !tunnelType.MatchString(kind):
		return ServeRequest{}, nil, usageError(o.errOut, "--tunnel is a tunnel type an installed or bundled package provides, such as ngrok or cloudflared")
	case rawConfig != "" && kind == "":
		return ServeRequest{}, nil, usageError(o.errOut, "--tunnel-config is the config of the --tunnel type: give --tunnel too")
	case kind != "" && fs.get("public-url") != "":
		return ServeRequest{}, nil, usageError(o.errOut, "--public-url is a static URL the operator already routes to the listener; give it or --tunnel, not both")
	case rawConfig != "":
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(rawConfig), &obj) != nil || obj == nil {
			return ServeRequest{}, nil, usageError(o.errOut, `--tunnel-config is a JSON object, for example '{"domain": "hooks.example.ngrok.app"}'`)
		}
		tunnelConfig = json.RawMessage(rawConfig)
	}
	r := ServeRequest{StateDir: o.stateDir(), ConfigPath: fs.get("config"), Socket: o.abs(o.socket), ToolbeltDir: fs.get("toolbelt-dir"), LifecycleLog: fs.get("lifecycle-log"), PollInterval: *poll, LeaseDuration: *lease, RetentionInterval: *retention, SweepInterval: *sweep, CallTimeout: *call,
		WebhookAddr: fs.get("webhook-addr"), TunnelKind: kind, TunnelConfig: tunnelConfig, PublicURL: fs.get("public-url"), ProbeAddr: fs.get("probe-addr"), AfterStop: fs.get("after-stop"), ReleaseStop: fs.get("release-stop"), NoTunnel: *noTunnel, DryRun: *dryRun}
	if *usage {
		fmt.Fprintln(o.errOut, `open-conduit: --claude-usage is retired and does nothing: set "usage": true in a claude-code binding's config`)
	}
	// --backup-interval 0 turns the scheduled backups off.
	r.BackupInterval, r.BackupDir, r.BackupsKept = *backups, fs.get("backup-dir"), *kept
	if r.BackupInterval == 0 {
		r.BackupInterval = -1
	}
	r.UpgradeBundlesKept, r.UpgradeBundlesMaxAge, r.NoUpgradeBundle = *upgradeKept, *upgradeAge, *noUpgradeBundle
	// --web-addr or --web-host alone also turn the view on.
	r.WebAddr, r.WebHost = fs.get("web-addr"), fs.get("web-host")
	r.WebSubjectHeader, r.WebTokenFile = fs.get("web-subject-header"), fs.get("web-token-file")
	if (r.WebSubjectHeader == "") != (r.WebTokenFile == "") {
		return ServeRequest{}, nil, usageError(o.errOut, "--web-subject-header and --web-token-file go together: the view acts for the person the proxy passes, with a credential issued --act-for operator")
	}
	r.WebName, r.WebPortalURL, r.WebPortalLabel = fs.get("web-name"), fs.get("web-portal-url"), fs.get("web-portal-label")
	if r.WebPortalLabel != "" && r.WebPortalURL == "" {
		return ServeRequest{}, nil, usageError(o.errOut, "--web-portal-label names the link --web-portal-url makes: give the URL too")
	}
	r.WebNoShell = *webNoShell
	r.WebThemeDomain = fs.get("web-theme-domain")
	r.WebBarScript = fs.get("web-bar-script")
	r.Web = *web || r.WebNoShell || r.WebAddr != "" || r.WebHost != "" || r.WebSubjectHeader != "" || r.WebName != "" || r.WebPortalURL != "" || r.WebThemeDomain != "" || r.WebBarScript != ""
	r.ManagementAddr, r.ManagementTrustedProxy = fs.get("management-addr"), *trustedProxy
	r.ManagementTLSCert, r.ManagementTLSKey, r.ManagementClientCA = fs.get("management-tls-cert"), fs.get("management-tls-key"), fs.get("management-client-ca")
	r.WebSignIn = WebSignInPath(r.StateDir)
	r.NoUpdates = *noUpdates
	r.Restore = fs.get("restore")
	r.RestoreArtifacts, r.RestoreArtifactsLocation = fs.get("restore-artifacts"), fs.get("restore-artifacts-location")
	r.RestoreArtifactsCommand, r.RestoreArtifactsArgs = fs.get("restore-artifacts-command"), *restoreArtifactsArgs
	r.RestoreDatabaseLocation = fs.get("restore-database-location")
	r.RestoreArchive, r.RestoreArchiveLocation = fs.get("restore-archive"), fs.get("restore-archive-location")
	if r.Restore == "" && (r.RestoreArchive != "" || r.RestoreArchiveLocation != "") {
		return ServeRequest{}, nil, usageError(o.errOut, "--restore-archive and --restore-archive-location go with --restore BUNDLE")
	}
	r.RestoreDatabasePassword = passwordSource(fs.get("restore-database-password-command"), fs.get("restore-database-password-file"), *restoreDatabasePasswordArgs)
	r.RestoreArchivePassword = passwordSource(fs.get("restore-archive-password-command"), fs.get("restore-archive-password-file"), *restoreArchivePasswordArgs)
	if r.Restore == "" && (r.RestoreDatabasePassword != nil || r.RestoreArchivePassword != nil) {
		return ServeRequest{}, nil, usageError(o.errOut, "--restore-database-password-command, --restore-database-password-file, --restore-archive-password-command and --restore-archive-password-file (and their -arg) go with --restore BUNDLE")
	}
	r.RestoreReplica = fs.get("restore-replica")
	r.RestoreArtifactsFrom, r.RestoreArchiveFrom = fs.get("restore-artifacts-from"), fs.get("restore-archive-from")
	if r.Restore != "" && r.RestoreReplica != "" {
		return ServeRequest{}, nil, usageError(o.errOut, "--restore and --restore-replica are alternatives: give one")
	}
	if r.RestoreReplica == "" && (r.RestoreArtifactsFrom != "" || r.RestoreArchiveFrom != "") {
		return ServeRequest{}, nil, usageError(o.errOut, "--restore-artifacts-from and --restore-archive-from go with --restore-replica DATABASE")
	}
	if r.RestoreReplica != "" && r.RestoreDatabaseLocation != "" {
		return ServeRequest{}, nil, usageError(o.errOut, "--restore-database-location doesn't apply to --restore-replica, which restores into the state directory")
	}
	if r.Restore == "" && r.RestoreReplica == "" && (r.RestoreArtifacts != "" || r.RestoreArtifactsLocation != "" || r.RestoreArtifactsCommand != "" || len(r.RestoreArtifactsArgs) > 0 || r.RestoreDatabaseLocation != "") {
		return ServeRequest{}, nil, usageError(o.errOut, "--restore-database-location, --restore-artifacts, --restore-artifacts-location, --restore-artifacts-command and --restore-artifacts-arg go with --restore BUNDLE or --restore-replica DATABASE")
	}
	if v := fs.get("restore-start-config"); v != "" {
		if r.Restore == "" && r.RestoreReplica == "" {
			return ServeRequest{}, nil, usageError(o.errOut, "--restore-start-config goes with --restore BUNDLE or --restore-replica DATABASE")
		}
		r.RestoreStartConfig = v
	}
	r.RestoreTrustKeys, r.RestoreAcceptUnsigned = splitKeys(fs.get("restore-trust-key")), *restoreAcceptUnsigned
	if r.Restore == "" && (len(r.RestoreTrustKeys) > 0 || r.RestoreAcceptUnsigned) {
		return ServeRequest{}, nil, usageError(o.errOut, "--restore-trust-key and --restore-accept-unsigned go with --restore BUNDLE")
	}
	r.NoTelemetry = *noTelemetry || o.usageOptOut()
	if r.ConfigPath == "" {
		r.ConfigPath = o.abs(o.env.Getenv("OPEN_CONDUIT_CONFIG"))
	}
	if r.ConfigPath == "" {
		r.ConfigPath = defaultConfigPath(o.env)
	}
	if r.Socket == "" {
		r.Socket = o.abs(o.env.Getenv("OPEN_CONDUIT_SOCKET"))
	}
	r.PolicyPath = fs.get("policy")
	if r.PolicyPath == "" {
		r.PolicyPath = o.abs(o.env.Getenv("OPEN_CONDUIT_POLICY"))
	}
	r.AcceptPolicy = fs.get("accept-policy")
	if v := fs.get("adopt-config"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil || n == 0 {
			return ServeRequest{}, nil, usageError(o.errOut, "--adopt-config takes the stored generation to replace")
		}
		r.AdoptConfig = n
	}
	return r, fs, -1
}

// usageOptOut reports whether the environment turns the usage reports off.
func (o *operator) usageOptOut() bool {
	return optedOut(o.env.Getenv("OPEN_CONDUIT_NO_TELEMETRY")) || optedOut(o.env.Getenv("DO_NOT_TRACK"))
}

// optedOut reads an opt-out variable: set to anything but "", "0" or
// "false" (the DO_NOT_TRACK convention).
func optedOut(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && v != "0" && !strings.EqualFold(v, "false")
}
