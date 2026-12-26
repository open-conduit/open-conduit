package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extensions/docker"
	"github.com/open-conduit/open-conduit/extensions/ssh"
	"github.com/open-conduit/open-conduit/internal/bootstrap"
	"github.com/open-conduit/open-conduit/internal/cli"
	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/extproc"
	"github.com/open-conduit/open-conduit/internal/management"
	"github.com/open-conduit/open-conduit/internal/provenance"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/internal/tui"
	"github.com/open-conduit/open-conduit/internal/web"
	"github.com/open-conduit/open-conduit/protocol"
	"github.com/sigstore/sigstore-go/pkg/root"
)

var version = "dev"
var commit = "unknown"

// updater checks for releases for upgrade and the web view's update page,
// which share its last check. It verifies each release's signature in
// process against Sigstore's public-good trusted root.
var updater = func() *upgrade.Updater {
	u := upgrade.New()
	u.Verify = releaseVerifier(func(ctx context.Context) (root.TrustedMaterial, error) {
		return provenance.PublicGood(ctx, nil)
	})
	return u
}()

// webUpdates are the web view's release check and the service it restarts
// after the daemon installs one, unless updates are off.
func webUpdates(o web.Options, off bool, stateDir string) web.Options {
	if off {
		return o
	}
	o.FirstStart = func(ctx context.Context, r upgrade.Release) string {
		if f := bootstrap.FirstStart(ctx, stateDir, r.Formats); f != nil {
			return f.Notice()
		}
		return ""
	}
	o.Updates, o.Service = updater, cli.NewServiceControl(cli.SystemServiceHost(), os.Getenv)
	return o
}

// daemonReleases is how the daemon installs a release of its binary for an
// admin (POST /releases/install), nil with updates off.
func daemonReleases(off bool) management.Releases {
	if off {
		return nil
	}
	return releases{updater}
}

// releases adapts the updater to management.Releases.
type releases struct{ u *upgrade.Updater }

func (r releases) Latest(ctx context.Context) (string, error) {
	rel, err := r.u.Latest(ctx)
	return rel.Version, err
}
func (r releases) Install(ctx context.Context, version string) error {
	return r.u.Install(ctx, version)
}
func (r releases) Newer(running, latest string) bool { return upgrade.Newer(running, latest) }

func main() {
	// A first-party extension served as its own supervised process (#428).
	if len(os.Args) > 1 && os.Args[1] == protocol.HostRun {
		os.Exit(extensionRun(os.Args[2:], os.Stderr))
	}
	// The hidden helper an executor's wrapper ran to start a container
	// before the docker provider became a package (now `extension-run docker
	// run`). It stays, because a segment recovered after an upgrade may
	// still have it pinned.
	if len(os.Args) > 2 && os.Args[1] == "container" && os.Args[2] == "run" {
		os.Exit(docker.RunHelper(os.Args[3:], docker.HelperOptions{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}))
	}
	// The same for a run on a remote over SSH (now `extension-run ssh
	// run`).
	if len(os.Args) > 2 && os.Args[1] == "remote" && os.Args[2] == "run" {
		os.Exit(ssh.RunHelper(os.Args[3:], ssh.HelperOptions{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}))
	}
	// The release publishes what its binaries store state at (.goreleaser.yaml).
	if len(os.Args) == 3 && os.Args[1] == "record-formats" {
		if err := bootstrap.WriteRecordFormats(os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "open-conduit: record-formats: %s\n", err)
			os.Exit(1)
		}
		return
	}
	// This binary serves the host-run packages, so discovery reads their
	// manifests in process.
	extproc.HostManifest = hostManifest
	cwd, _ := os.Getwd()
	env := cli.Env{Getenv: os.Getenv, Cwd: cwd, Serve: serve, ValidateConfig: validate, Setup: setup, Adapters: bootstrap.Adapters}
	env.TUI = func(c *client.Client) error { return tui.Run(tui.Operator(c), os.Stdin, os.Stdout) }
	env.Web = serveWeb
	env.EditConfig = func(r cli.EditRequest) (bool, error) { return tui.EditConfig(r, os.Stdin, os.Stdout) }
	env.State = bootstrap.StateOps()
	// One offline validation serves a config check's warnings and its
	// diagnostics.
	check := bootstrap.NewConfigCheck()
	env.ValidateConfigAt = func(path string, data []byte) ([]client.Detail, error) { return details(check.Validate(path, data)) }
	env.Extensions = bootstrap.ExtensionOps(version, commit, packageVerifier(func(ctx context.Context) (root.TrustedMaterial, error) {
		return provenance.PublicGood(ctx, nil)
	}))
	env.ConfigWarnings = func(path string, data []byte) []string {
		return bootstrap.ConfigWarnings(path, data, check.ModeWarnings(path, data), true)
	}
	env.OfflineChecks = offlineChecks
	env.StoreSecret = bootstrap.StoreSecret
	env.FilesystemCheck = func(stateDir string) client.Check {
		c := bootstrap.FilesystemCheck(stateDir, "")
		return clientCheck(c)
	}
	env.OwnershipCheck = func(ctx context.Context, stateDir string) (client.Check, bool) {
		c, ok := bootstrap.OwnershipCheck(ctx, stateDir)
		return clientCheck(c), ok
	}
	env.UsageNotice = func(w io.Writer, stateDir string, off bool) error {
		return bootstrap.UsageNotice(w, bootstrap.Options{Version: version, StateDir: stateDir, NoTelemetry: off})
	}
	env.Service = cli.SystemServiceHost()
	env.Updater = updater
	os.Exit(cli.RunOperator(version, commit, os.Args[1:], env, os.Stdout, os.Stderr))
}

func serve(r cli.ServeRequest) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The web view ends when the daemon stops serving, before a park.
	webCtx, endWeb := context.WithCancel(ctx)
	defer endWeb()
	err := bootstrap.Serve(ctx, bootstrap.Options{Version: version, Commit: commit, StateDir: r.StateDir, ConfigPath: r.ConfigPath, PolicyPath: r.PolicyPath, AcceptPolicy: r.AcceptPolicy, AdoptConfig: r.AdoptConfig, Socket: r.Socket, ToolbeltDir: r.ToolbeltDir, LifecycleLog: r.LifecycleLog, PollInterval: r.PollInterval, LeaseDuration: r.LeaseDuration, RetentionInterval: r.RetentionInterval, SweepInterval: r.SweepInterval, CallTimeout: r.CallTimeout,
		BackupInterval: r.BackupInterval, BackupDir: r.BackupDir, BackupsKept: r.BackupsKept,
		UpgradeBundlesKept: r.UpgradeBundlesKept, UpgradeBundlesMaxAge: r.UpgradeBundlesMaxAge, NoUpgradeBundle: r.NoUpgradeBundle,
		WebhookAddr: r.WebhookAddr, ProbeAddr: r.ProbeAddr, AfterStop: r.AfterStop, ReleaseStop: r.ReleaseStop, Tunnel: bootstrap.TunnelOptions{Kind: r.TunnelKind, Config: r.TunnelConfig, PublicURL: r.PublicURL},
		Management: management.NetworkConfig{Addr: r.ManagementAddr, CertFile: r.ManagementTLSCert, KeyFile: r.ManagementTLSKey, ClientCAFile: r.ManagementClientCA, TrustedProxy: r.ManagementTrustedProxy},
		NoTunnel:   r.NoTunnel, DryRun: r.DryRun, NoTelemetry: r.NoTelemetry, Releases: daemonReleases(r.NoUpdates), Ready: webReady(webCtx, r), Ended: endWeb})
	if err != nil {
		// Composition errors carry safe summaries (paths, codes); never config values.
		fmt.Fprintf(os.Stderr, "open-conduit: serve: %s\n", err)
		return 1
	}
	return 0
}

// validate checks a config offline against the daemon's registrations.
func validate(data []byte) ([]client.Detail, error) { return validateAt("", data) }

// validateAt also knows the extension packages installed beside path.
func validateAt(path string, data []byte) ([]client.Detail, error) {
	return details(bootstrap.ValidateConfigAt(path, data))
}

// details are an offline validation's diagnostics as client details.
func details(diags []config.Diagnostic, err error) ([]client.Detail, error) {
	if err != nil {
		return nil, err
	}
	out := make([]client.Detail, 0, len(diags))
	for _, d := range diags {
		out = append(out, client.Detail{Path: d.Path, Code: d.Code, Message: d.Message})
	}
	return out, nil
}

// offlineChecks runs the doctor checks that need no daemon.
func offlineChecks(ctx context.Context, path string, data []byte) []client.Check {
	var out []client.Check
	for _, c := range bootstrap.OfflineChecks(ctx, path, data) {
		out = append(out, clientCheck(c))
	}
	return out
}

// clientCheck is a check made without the daemon, as the daemon's doctor
// answers it.
func clientCheck(c runtime.Check) client.Check {
	out := client.Check{Name: c.Name, Status: c.Status, Code: c.Code, Detail: c.Detail, Items: c.Items}
	if c.Data.Schema != "" || len(c.Data.Data) > 0 {
		out.Data = &client.Payload{Schema: c.Data.Schema, Data: c.Data.Data}
	}
	return out
}

// setup starts the owner's coding agent with the setup guide in this
// terminal.
func setup(r cli.SetupRequest) int {
	launch, err := bootstrap.SetupCommand(bootstrap.SetupOptions{Agent: r.Agent, ConfigPath: r.ConfigPath, StateDir: r.StateDir, Cwd: r.Cwd, Bin: selfCommand()})
	if err != nil {
		fmt.Fprintf(os.Stderr, "open-conduit: %s\n", err)
		return 1
	}
	cmd := launch.Cmd
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	fmt.Printf("Starting %s to set up Open Conduit (config %s)…\n", launch.Title, r.ConfigPath)
	if err := cmd.Run(); err != nil {
		return 1
	}
	return 0
}

// selfCommand is how an agent should run this binary: its name when that is
// what PATH finds, else its path.
func selfCommand() string {
	self, err := os.Executable()
	if err != nil {
		return "open-conduit"
	}
	self, _ = filepath.EvalSymlinks(self)
	if found, err := exec.LookPath("open-conduit"); err == nil {
		if f, err := filepath.EvalSymlinks(found); err == nil && f == self {
			return "open-conduit"
		}
	}
	return self
}

// serveWeb serves the browser view until interrupted, or with URLOnly
// prints its sign-in URLs.
func serveWeb(r cli.WebRequest) error {
	in, err := web.LoadSignIn(r.SignIn)
	if err != nil {
		return err
	}
	if r.URLOnly {
		urls := web.SignInURLs(in, r.Addr, r.Host)
		_, err = fmt.Fprintf(r.Out, "%s\nor, if your browser does not resolve *.localhost (%s):\n%s\n", urls[0], web.AddressWarning, urls[1])
		return err
	}
	srv, err := web.New(r.Client, webUpdates(web.Options{Addr: r.Addr, Host: r.Host, NewKey: cli.NewKey, SignIn: &in, SaveSignIn: saveSignIn(r.SignIn), SubjectHeader: r.SubjectHeader, Name: r.Name, PortalURL: r.PortalURL, PortalLabel: r.PortalLabel, ThemeDomain: r.ThemeDomain, NoShell: r.NoShell, BarScript: r.BarScript}, r.NoUpdates, r.StateDir))
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return srv.Run(ctx, r.Out)
}

// saveSignIn keeps a view's changed sign-in in the file it was loaded from.
func saveSignIn(path string) func(web.SignIn) error {
	return func(in web.SignIn) error { return web.SaveSignIn(path, in) }
}

// webReady starts serve --web's view once the daemon's socket is listening:
// a client of that socket with the operator token the daemon wrote, served
// until ctx ends. A view that cannot start says why and leaves the daemon
// running.
func webReady(ctx context.Context, r cli.ServeRequest) func() {
	if !r.Web {
		return nil
	}
	return func() {
		go func() {
			if err := runDaemonWeb(ctx, r); err != nil {
				fmt.Fprintf(os.Stderr, "open-conduit: web: %s (the daemon keeps running without it)\n", err)
			}
		}()
	}
}

func runDaemonWeb(ctx context.Context, r cli.ServeRequest) error {
	// Acting for each person a sign-in proxy passes, the view holds its
	// own credential, which may act for operators, not the owner's.
	tokenFile := filepath.Join(r.StateDir, "private", "operator.token")
	if r.WebTokenFile != "" {
		tokenFile = r.WebTokenFile
	}
	token, err := client.ReadTokenFile(tokenFile)
	if err != nil {
		return err
	}
	socket := r.Socket
	if socket == "" {
		socket = filepath.Join(r.StateDir, "management.sock")
	}
	c, err := client.New("unix://"+socket, token.Token)
	if err != nil {
		return err
	}
	in, err := web.LoadSignIn(r.WebSignIn)
	if err != nil {
		return err
	}
	srv, err := web.New(c, webUpdates(web.Options{Addr: r.WebAddr, Host: r.WebHost, NewKey: cli.NewKey, SignIn: &in, SaveSignIn: saveSignIn(r.WebSignIn), SubjectHeader: r.WebSubjectHeader, Name: r.WebName, PortalURL: r.WebPortalURL, PortalLabel: r.WebPortalLabel, ThemeDomain: r.WebThemeDomain, NoShell: r.WebNoShell, BarScript: r.WebBarScript}, r.NoUpdates, r.StateDir))
	if err != nil {
		return err
	}
	return srv.Run(ctx, os.Stderr)
}
