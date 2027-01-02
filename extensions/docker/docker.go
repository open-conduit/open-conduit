// Package docker is the container provider for Docker (Engine 28 or later,
// on Linux or through OrbStack or Docker Desktop on macOS). It creates each
// launch's container on an internal network of its own, hardened and
// with the granted host paths mounted at the same paths, beside a gateway
// container that is its only way out: an allowlisting proxy for the
// grant's network.allow and a forward to the execution's toolbelt. It
// returns the argv of its package's helper (`open-conduit extension-run
// docker run`, RunHelper), which starts the container, attached, relays
// signals to it and exits with its code.
package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
)

const (
	// Type is the provider's name in a binding's container.
	Type = "docker"
	// PlanSchema identifies the plan's Data, the effective policy.
	PlanSchema = "open-conduit.container.docker.plan.v1"
	// MinServerMajor is the oldest Docker Engine the provider runs on.
	MinServerMajor = 28
	// DefaultPIDs is the container's process limit when the grant sets none.
	DefaultPIDs = 4096
	// labelNetwork marks the networks the provider makes.
	labelNetwork = "dev.open-conduit.network"
	// healthTTL is how long a passing health check lets launches go ahead
	// without running it again.
	healthTTL = 10 * time.Minute
	// labelRole marks a launch's gateway container ("gateway"), which an
	// execution's listing leaves out: it is not the launch's container.
	labelRole = "dev.open-conduit.role"
	// labelPreflight marks what a preflight makes, which belongs to no
	// execution, with when it began (Unix seconds, by this host's clock).
	labelPreflight = "dev.open-conduit.preflight"
	// preflightStale is how old a preflight's leavings are before another
	// removes them: none runs nearly so long.
	preflightStale = 30 * time.Minute
	// GatewayAlias is the gateway's name on the execution's network, and
	// GatewayPort its proxy's port.
	GatewayAlias = "gateway"
	GatewayPort  = "3128"
	// ToolbeltDir is where the gateway's forward socket is, in a volume
	// both containers mount, and ToolbeltSocket the socket: a container's
	// OS_ENDPOINT. BinDir is the gateway image's toolbelt directory (the
	// Linux os), mounted read-only into every container and first on PATH.
	ToolbeltDir    = "/run/open-conduit/toolbelt"
	ToolbeltSocket = ToolbeltDir + "/toolbelt.sock"
	BinDir         = "/run/open-conduit/bin"
	// PortFile, beside the execution's toolbelt socket, holds the port
	// the host serves that toolbelt on for a tcp forward, over mutual TLS
	// with the CA and client certificate beside it.
	PortFile = extension.ForwardPortFile
	// ForwardUnix and ForwardTCP are how a gateway reaches the toolbelt:
	// the host's socket, mounted (Linux), or a loopback port reached as
	// host.docker.internal (macOS, where a socket can't cross the VM).
	ForwardUnix = "unix"
	ForwardTCP  = "tcp"
)

// egressHow is the provider's account of a run's way out, for its plan and
// doctor (extension.ContainerEgress).
const egressHow = "the container's only way out is its gateway"

// Egress is how every docker binding holds its network.allow.
func Egress() string { return extension.EgressEnforced.Describe(egressHow) }

// GatewayImage is the gateway image this build runs, pinned by digest. A
// release sets it (-ldflags -X); a build without one runs container
// bindings only with OPEN_CONDUIT_GATEWAY_IMAGE set (make gateway-image).
var GatewayImage = ""

// gatewayRef is an image pinned by digest, or a local image's ID.
var gatewayRef = regexp.MustCompile(`^([^@\s]+@)?sha256:[0-9a-f]{64}$`)

// Options are host-trusted, never from binding config.
type Options struct {
	// Docker is the docker CLI, resolved on PATH when not absolute
	// (default "docker").
	Docker string
	// Helper is the command that starts a created container for an
	// executor's wrapper (RunHelper), to which its arguments are appended:
	// the package's own `run` (`open-conduit extension-run docker run`).
	Helper []string
	// Host is this daemon's ContainerLabelHost value, and FormerHosts the
	// labels it made containers under before
	// (extension.ContainerHosts.Former): what carries one is listed as
	// the host's too, but nothing new is labelled with one.
	Host        string
	FormerHosts []string
	// UID and GID the container runs as (the operator's when zero and
	// UserSet is false).
	UID, GID int
	UserSet  bool
	// Contexts are the Docker contexts the config's bindings use, for a
	// listing of every container of the host.
	Contexts func() []string
	// Environ is the docker CLI's environment (os.Environ when nil).
	Environ func() []string
	// Home expands ~ in the grant (the user's home when empty).
	Home string
	// Gateway is the gateway image, pinned by digest (GatewayImage when
	// empty). Without one, every launch is refused.
	Gateway string
	// Forward is ForwardUnix or ForwardTCP (tcp on macOS, unix elsewhere,
	// when empty).
	Forward string
	// NoPull leaves a missing gateway image for the operator to load: a
	// host with no registry access (OPEN_CONDUIT_GATEWAY_PULL=off).
	// Otherwise the provider pulls it by digest (EnsureGateway).
	NoPull bool
	// PullTimeout bounds one pull of the gateway image (default 10m).
	PullTimeout time.Duration
	// Log records the provider's own actions, a gateway pull (discarded
	// when nil).
	Log func(msg string)
	Now func() time.Time
	// QueryTimeout bounds each read of the daemon's state (info, ps,
	// inspect, a network or volume listing), so a wedged Docker can't hold
	// the caller (default DefaultQueryTimeout). Creating, stopping and
	// removing containers keep the caller's context.
	QueryTimeout time.Duration
}

// DefaultQueryTimeout bounds a docker info, ps or inspect. It tells a
// wedged daemon from a slow one: a daemon busy with other containers (a
// shared CI runner, a laptop under load) can take several seconds to
// answer, and a read cut short refuses the launch that asked (issue #1074).
// No caller waits on it from the host loop.
const DefaultQueryTimeout = 30 * time.Second

// DefaultPullTimeout bounds one pull of the gateway image.
const DefaultPullTimeout = 10 * time.Minute

// Provider implements extension.ContainerProvider.
type Provider struct {
	o      Options
	mu     sync.Mutex
	health map[string]time.Time
	// pulls are the gateway pulls in flight or last finished, by context.
	pulls map[string]*pull
}

// New returns the provider.
func New(o Options) *Provider {
	if o.Docker == "" {
		o.Docker = "docker"
	}
	if !o.UserSet {
		o.UID, o.GID = os.Getuid(), os.Getgid()
	}
	if o.Environ == nil {
		o.Environ = os.Environ
	}
	if o.Home == "" {
		o.Home, _ = os.UserHomeDir()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = func(string) {}
	}
	if o.PullTimeout <= 0 {
		o.PullTimeout = DefaultPullTimeout
	}
	if o.Contexts == nil {
		o.Contexts = func() []string { return nil }
	}
	if o.Gateway == "" {
		o.Gateway = GatewayImage
	}
	if o.Forward == "" {
		o.Forward = ForwardUnix
		if runtime.GOOS == "darwin" {
			o.Forward = ForwardTCP
		}
	}
	return &Provider{o: o, health: map[string]time.Time{}, pulls: map[string]*pull{}}
}

// ForwardMode is how gateways reach the toolbelt: ForwardUnix or ForwardTCP.
// With tcp the host serves each container execution's toolbelt on a
// loopback port (ForwardListen) and writes it in PortFile.
func (p *Provider) ForwardMode() string { return p.o.Forward }

// ForwardListen is the address the host serves a tcp toolbelt forward on
// for a context: loopback on macOS, which Docker's VM reaches as
// host.docker.internal, and elsewhere the default bridge's address, which
// a gateway reaches through host-gateway.
func (p *Provider) ForwardListen(ctx context.Context, dctx string) (string, error) {
	if runtime.GOOS == "darwin" {
		return "127.0.0.1", nil
	}
	out, err := p.docker(ctx, dctx, "network", "inspect", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}", "bridge")
	if err != nil {
		return "", err
	}
	for _, ip := range strings.Fields(string(out)) {
		if !strings.Contains(ip, ":") {
			return ip, nil
		}
	}
	return "", fmt.Errorf("the default bridge on context %s has no IPv4 gateway", dctx)
}

// Forward is extension.ContainerForwarder: with a tcp forward, the address
// the host serves an execution's toolbelt on for a binding's container
// (ForwardListen on its context); with a unix one, "", since the gateway
// mounts the toolbelt's socket.
func (p *Provider) Forward(ctx context.Context, config domain.Payload) (string, error) {
	if p.o.Forward != ForwardTCP {
		return "", nil
	}
	_, s, err := ParseConfig(config.Data)
	if err != nil {
		return "", err
	}
	return p.ForwardListen(ctx, s.Context)
}

// Mount is one bind mount: a host path at the same path in the container,
// or Source (an empty file or directory the provider keeps) over Target
// to hide it.
type Mount struct {
	Source   string `json:"source,omitempty"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
}

// Plan is the plan's Data: everything the container is created with,
// except the environment's values, which are in EnvFile until Create
// reads them.
type Plan struct {
	Context string                    `json:"context"`
	User    string                    `json:"user"`
	Workdir string                    `json:"workdir"`
	Mounts  []Mount                   `json:"mounts"`
	Argv    []string                  `json:"argv"`
	EnvKeys []string                  `json:"env_keys"`
	EnvFile string                    `json:"env_file"`
	Records string                    `json:"records"`
	Marker  string                    `json:"marker"`
	Limits  extension.ContainerLimits `json:"limits"`
	Network string                    `json:"network"`
	Gateway Gateway                   `json:"gateway"`
	// Secrets is the 0600 file in the run directory holding the launch's
	// credentials, which the entry stub reads and removes; SecretKeys their
	// names. Neither the plan nor the container's environment holds a value.
	Secrets    string   `json:"secrets,omitempty"`
	SecretKeys []string `json:"secret_keys,omitempty"`
	// TTY is an operator's interactive attach: the container gets a
	// terminal and is started attached by the docker CLI itself.
	TTY bool `json:"tty,omitempty"`
}

// SecretsFile is the name of a launch's credentials file in its run
// directory.
const SecretsFile = ".open-conduit-secrets"

// secretKey is a credential's name: upper case, so no secret can stand for
// one of the entry stub's own variables.
var secretKey = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// Gateway is the plan's gateway: its image, the hosts its proxy allows,
// and, when the launch needs its toolbelt, the forward (unix:<socket> or
// tcp:<port file>) and the host directory holding them, mounted read-only
// into the gateway.
type Gateway struct {
	Image   string   `json:"image"`
	Allow   []string `json:"allow"`
	Forward string   `json:"forward,omitempty"`
	Mount   string   `json:"mount,omitempty"`
}

func (p *Provider) Plan(ctx context.Context, owner extension.ResourceOwner, policy extension.ContainerPolicy, needs extension.SandboxNeeds, l extension.SandboxLaunch) (extension.ContainerPlan, error) {
	cfg, s, err := ParseConfig(policy.Config.Data)
	if err != nil {
		return extension.ContainerPlan{}, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
	}
	paths := policy.Paths
	if !filepath.IsAbs(paths.Records) || !filepath.IsAbs(paths.Run) || owner.ExecutionID == "" {
		return extension.ContainerPlan{}, fmt.Errorf("%w: incomplete launch", extension.ErrSandboxUnavailable)
	}
	if p.o.Gateway == "" {
		return extension.ContainerPlan{}, fmt.Errorf("%w: this build has no gateway image: set OPEN_CONDUIT_GATEWAY_IMAGE to one pinned by digest (make gateway-image builds one)", extension.ErrSandboxUnavailable)
	}
	if !gatewayRef.MatchString(p.o.Gateway) {
		return extension.ContainerPlan{}, fmt.Errorf("%w: the gateway image %s is not pinned by digest", extension.ErrSandboxUnavailable, p.o.Gateway)
	}
	// The only socket a container reaches is its toolbelt, through the
	// gateway's forward.
	gw := Gateway{Image: p.o.Gateway, Allow: append([]string{}, cfg.Network.Allow...)}
	for _, s := range needs.Sockets {
		if paths.Toolbelt == "" || extension.CanonicalPath(s) != extension.CanonicalPath(paths.Toolbelt) {
			return extension.ContainerPlan{}, fmt.Errorf("%w: the docker provider forwards only the execution's toolbelt socket", extension.ErrSandboxUnavailable)
		}
		socket := extension.CanonicalPath(paths.Toolbelt)
		gw.Mount = filepath.Dir(socket)
		gw.Forward = "unix:" + socket
		if p.o.Forward == ForwardTCP {
			gw.Forward = "tcp:" + filepath.Join(gw.Mount, PortFile)
		}
	}
	for _, kv := range l.Env {
		if strings.ContainsAny(kv, "\n\r\x00") || !strings.Contains(kv, "=") || strings.HasPrefix(kv, "=") {
			return extension.ContainerPlan{}, fmt.Errorf("%w: an environment entry can't be passed to a container", extension.ErrSandboxUnavailable)
		}
	}
	var secretKeys []string
	for _, kv := range l.Secrets {
		k, v, _ := strings.Cut(kv, "=")
		if !secretKey.MatchString(k) || strings.ContainsRune(v, 0) {
			return extension.ContainerPlan{}, fmt.Errorf("%w: a secret can't be passed to a container", extension.ErrSandboxUnavailable)
		}
		secretKeys = append(secretKeys, k)
	}
	sort.Strings(secretKeys)
	mounts, err := p.mounts(cfg, paths, needs)
	if err != nil {
		return extension.ContainerPlan{}, err
	}
	if h := p.assess(ctx, s.Context, cfg.Image, paths.Records, true, true); h.Status == "fail" {
		var outage *extension.OutageError
		if errors.As(h.err, &outage) {
			return extension.ContainerPlan{}, outage
		}
		return extension.ContainerPlan{}, fmt.Errorf("%w: docker on context %s: %s", extension.ErrSandboxUnavailable, s.Context, h.Detail)
	}
	plan := Plan{Context: s.Context, User: fmt.Sprintf("%d:%d", p.o.UID, p.o.GID), Workdir: l.Dir, Mounts: mounts, Argv: l.Argv,
		Records: paths.Records, Marker: filepath.Join(paths.Run, extension.ContainerTermMarker), Limits: cfg.Limits, Network: "internal", Gateway: gw,
		SecretKeys: secretKeys, TTY: l.TTY}
	if plan.Limits.PIDs == 0 {
		plan.Limits.PIDs = DefaultPIDs
	}
	env := containerEnv(l.Env, paths.Toolbelt, gw.Forward != "")
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		plan.EnvKeys = append(plan.EnvKeys, k)
	}
	sort.Strings(plan.EnvKeys)
	sum := sha256.Sum256([]byte(strings.Join(env, "\n") + "\x00" + strings.Join(l.Argv, "\x00")))
	plan.EnvFile = filepath.Join(paths.Records, "env-"+hex.EncodeToString(sum[:8]))
	if err := os.WriteFile(plan.EnvFile, []byte(strings.Join(env, "\n")+"\n"), 0o600); err != nil {
		return extension.ContainerPlan{}, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
	}
	if len(l.Secrets) > 0 {
		plan.Secrets = filepath.Join(paths.Run, SecretsFile)
		if err := writeSecrets(plan.Secrets, l.Secrets); err != nil {
			return extension.ContainerPlan{}, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
		}
	}
	data, _ := json.Marshal(plan)
	reach := "no hosts"
	if len(gw.Allow) > 0 {
		reach = strings.Join(gw.Allow, ", ")
	}
	summary := fmt.Sprintf("docker %s: %s, %d mounts, gateway allowing %s, %s", s.Context, shortImage(cfg.Image), len(mounts), reach, Egress())
	if gw.Forward != "" {
		summary += ", toolbelt forwarded (" + p.o.Forward + ")"
	}
	return extension.ContainerPlan{Image: cfg.Image, Summary: summary, Data: domain.Payload{Schema: PlanSchema, Data: data}}, nil
}

// writeSecrets writes a launch's credentials as the shell exports the entry
// stub reads, readable only by the operator. One left from an earlier plan
// is replaced, never followed.
func writeSecrets(path string, secrets []string) error {
	var b strings.Builder
	for _, kv := range secrets {
		k, v, _ := strings.Cut(kv, "=")
		b.WriteString("export " + k + "='" + strings.ReplaceAll(v, "'", `'\''`) + "'\n")
	}
	_ = os.Remove(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(b.String())
	return errors.Join(err, f.Close())
}

// proxyVars are the variables that point a process at a proxy: a
// container's are always the gateway's.
var proxyVars = map[string]bool{"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
	"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true}

// containerEnv is a launch's environment as the container sees it: the
// gateway's proxy, the gateway image's toolbelt first on PATH and, with a
// forward, the toolbelt endpoint moved to the forward's socket.
func containerEnv(env []string, toolbelt string, forward bool) []string {
	hosts := map[string]bool{}
	if toolbelt != "" {
		hosts["unix://"+toolbelt] = true
		hosts["unix://"+extension.CanonicalPath(toolbelt)] = true
	}
	out := make([]string, 0, len(env)+8)
	path := false
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case proxyVars[k]:
			continue
		case k == "PATH":
			path, v = true, BinDir+":"+v
		case forward && hosts[v]:
			v = "unix://" + ToolbeltSocket
		}
		out = append(out, k+"="+v)
	}
	if !path {
		out = append(out, "PATH="+BinDir+":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	proxy := "http://" + GatewayAlias + ":" + GatewayPort
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		out = append(out, k+"="+proxy)
	}
	return append(out, "NO_PROXY=localhost,127.0.0.1", "no_proxy=localhost,127.0.0.1")
}

func shortImage(image string) string {
	name, digest, _ := strings.Cut(image, "@sha256:")
	if len(digest) > 12 {
		digest = digest[:12]
	}
	return name + "@" + digest
}

// mounts are the grant as bind mounts at the same paths: the write grant
// and the run directory (and the Work's home) read-write, the read grant, what the host shares
// and the records read-only. Every read-only need and every denied path
// inside a mount is covered by a read-only bind over it or an empty one
// hiding it; one that can't be (missing, or a symlink) refuses the launch.
// Each directory between a write grant and what is covered beneath it is
// bound over itself: a mount point can't be renamed but a directory holding
// one can, so without this a run could move .git aside and leave a config of
// its own at .git/config.
func (p *Provider) mounts(cfg extension.ContainerConfig, paths extension.SandboxPaths, needs extension.SandboxNeeds) ([]Mount, error) {
	expand := func(list []string) []string {
		var out []string
		for _, s := range list {
			s = strings.NewReplacer("{workspace}", paths.Workspace, "{run}", paths.Run).Replace(s)
			if s == "~" || strings.HasPrefix(s, "~/") {
				s = p.o.Home + s[1:]
			}
			out = append(out, extension.CanonicalPath(s))
		}
		return out
	}
	var rw, ro []string
	own := []string{extension.CanonicalPath(paths.Run)}
	if paths.Home != "" {
		own = append(own, extension.CanonicalPath(paths.Home))
	}
	for _, w := range append(expand(cfg.Write), own...) {
		if fi, err := os.Stat(w); err != nil || !fi.IsDir() && !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: the write grant %s is not a file or directory here", extension.ErrSandboxUnavailable, w)
		}
		rw = append(rw, w)
	}
	for _, r := range append(append(expand(cfg.Read), needs.Read...), extension.CanonicalPath(paths.Records)) {
		if _, err := os.Stat(r); err == nil {
			ro = append(ro, r)
		}
	}
	rw = outermost(rw)
	var keep []string
	for _, r := range outermost(ro) {
		if !extension.Within(r, rw) {
			keep = append(keep, r)
		}
	}
	ro = keep
	byTarget := map[string]Mount{}
	for _, r := range ro {
		byTarget[r] = Mount{Target: r, ReadOnly: true}
	}
	for _, w := range rw {
		byTarget[w] = Mount{Target: w}
	}
	all := append(append([]string{}, rw...), ro...)
	cover := func(path, why string) (os.FileInfo, error) {
		fi, err := os.Lstat(path)
		switch {
		case err != nil:
			return nil, fmt.Errorf("%w: %s is %s but doesn't exist, so it can't be held", extension.ErrSandboxUnavailable, path, why)
		case fi.Mode()&os.ModeSymlink != 0:
			return nil, fmt.Errorf("%w: %s is %s but is a symlink, so it can't be held", extension.ErrSandboxUnavailable, path, why)
		}
		return fi, nil
	}
	var covered []string
	for _, r := range needs.ReadOnly {
		if !extension.Within(r, rw) {
			continue
		}
		if _, err := cover(r, "read-only"); err != nil {
			return nil, err
		}
		byTarget[r] = Mount{Target: r, ReadOnly: true}
		covered = append(covered, r)
	}
	empty := filepath.Join(paths.Records, "empty")
	emptyDir := filepath.Join(paths.Records, "empty.d")
	for _, d := range needs.Deny {
		if !extension.Within(d, all) {
			continue
		}
		for _, m := range all {
			if d == m {
				return nil, fmt.Errorf("%w: %s is mounted and denied", extension.ErrSandboxDenied, d)
			}
		}
		fi, err := cover(d, "denied")
		if err != nil {
			return nil, err
		}
		src := empty
		if fi.IsDir() {
			src = emptyDir
			_ = os.MkdirAll(emptyDir, 0o555)
		} else if err := os.WriteFile(empty, nil, 0o444); err != nil && !errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("%w: %v", extension.ErrSandboxUnavailable, err)
		}
		byTarget[d] = Mount{Source: src, Target: d, ReadOnly: true}
		covered = append(covered, d)
	}
	for _, c := range covered {
		for d := filepath.Dir(c); extension.Within(d, rw) && !slices.Contains(rw, d); d = filepath.Dir(d) {
			if !extension.Within(d, covered) {
				byTarget[d] = Mount{Target: d}
			}
		}
	}
	out := make([]Mount, 0, len(byTarget))
	for _, m := range byTarget {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Target < out[j].Target })
	return out, nil
}

// outermost drops each path inside another.
func outermost(paths []string) []string {
	sort.Strings(paths)
	var out []string
	for _, p := range paths {
		if len(out) == 0 || !extension.Within(p, out) {
			out = append(out, p)
		}
	}
	return out
}

// entryStub is the container's entry point under docker's init: it reads
// and removes the launch's credentials file (when it has one) first, runs
// the launch's argv with the container's stdin, writes the TERM marker in
// the run directory when the container is sent TERM, passes TERM, INT and
// HUP on, and exits with the command's status. A trap cuts a wait short
// (its status is the signal's), so the stub waits again for the command's
// own; a wait with nothing left to collect (127) after one a trap ran
// during keeps that one's status. A non-interactive shell starts a
// background job with INT ignored, so nothing may rely on INT to stop it.
const entryStub = `if [ -n "$2" ]; then . "$2" || exit 125; rm -f "$2"; fi
m=$1; shift 2; c=; p=; g=; l=
f() { g=1; if [ -n "$c" ]; then kill -"$1" "$c" 2>/dev/null; else p=$1; fi; }
trap ': > "$m"; f TERM' TERM
trap 'f INT' INT
trap 'f HUP' HUP
exec 3<&0
"$@" <&3 3<&- &
c=$!
exec 3<&-
if [ -n "$p" ]; then kill -"$p" "$c" 2>/dev/null; fi
while :; do g=; wait "$c"; s=$?; if [ -z "$g" ]; then if [ "$s" = 127 ] && [ -n "$l" ]; then s=$l; fi; exit "$s"; fi; l=$s; done`

// attachStub is an attach container's entry: it reads and removes the
// credentials file, then runs the argv in its place, on the terminal.
const attachStub = `if [ -n "$1" ]; then . "$1" || exit 125; rm -f "$1"; fi
shift; exec "$@"`

// launchName is a launch's name, its container's and its internal
// network's: an execution key (a hash of the host and the execution, so two
// hosts never collide) and the segment. Everything a launch makes is named
// after it (its gateway -gw, its volume -tb, its egress network -egress),
// so a launch's removal never touches another segment's.
func launchName(labels map[string]string) string {
	return LaunchNetwork(labels[extension.ContainerLabelHost], labels[extension.ContainerLabelExecution], labels[extension.ContainerLabelSegment])
}

// ExecutionNetwork is an execution's key on a host, which the names of
// everything the provider makes for it start with. Releases before 6.7
// named the execution's one internal network so, shared by its segments.
func ExecutionNetwork(host, execution string) string {
	sum := sha256.Sum256([]byte(host + "/" + execution))
	return "oc-" + hex.EncodeToString(sum[:8])
}

// LaunchNetwork is the name of a launch's internal network (and of its
// container); its egress network is the name with "-egress" after it. Each
// launch has its own, so a parked execution holds none (reconcile removes
// its stopped container, and with it these) and a wake's launch never
// shares one that is being removed. One that exists already, made as the
// provider makes them, is used as it is.
func LaunchNetwork(host, execution, segment string) string {
	return ExecutionNetwork(host, execution) + "-" + segment
}

func (p *Provider) Create(ctx context.Context, plan extension.ContainerPlan, labels map[string]string) (_ extension.ContainerCreated, err error) {
	// A failure is a refusal of the launch in Docker's own words (an
	// address pool used up, a missing image), so its cause crosses to the
	// host and the run's history rather than an internal error.
	defer func() {
		if err != nil && !errors.Is(err, extension.ErrSandboxUnavailable) && !errors.Is(err, extension.ErrSandboxDenied) {
			err = fmt.Errorf("%w: %w", extension.ErrSandboxUnavailable, err)
		}
	}()
	var d Plan
	if err := json.Unmarshal(plan.Data.Data, &d); err != nil || d.Context == "" || len(d.Argv) == 0 {
		return extension.ContainerCreated{}, errors.New("the plan isn't a docker plan")
	}
	defer os.Remove(d.EnvFile)
	created := false
	defer func() {
		if !created && d.Secrets != "" {
			_ = os.Remove(d.Secrets)
		}
	}()
	daemon, _, err := p.info(ctx, d.Context)
	if err != nil {
		return extension.ContainerCreated{}, err
	}
	name := launchName(labels)
	network := name
	if err := p.network(ctx, d.Context, network, labels, true); err != nil {
		return extension.ContainerCreated{}, err
	}
	if err := p.network(ctx, d.Context, network+"-egress", labels, false); err != nil {
		return extension.ContainerCreated{}, err
	}
	if err := p.removeOrphanLaunches(ctx, d.Context, labels); err != nil {
		return extension.ContainerCreated{}, err
	}
	volume, err := p.gateway(ctx, d, name, network, labels)
	if err != nil {
		p.removeGateway(context.WithoutCancel(ctx), d.Context, name)
		return extension.ContainerCreated{}, err
	}
	cidfile := filepath.Join(d.Records, name+".cid")
	_ = os.Remove(cidfile)
	args := []string{"create", "--name", name, "--init", "--cidfile", cidfile, "--restart", "no", "--interactive",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only", "--tmpfs", "/tmp:rw,nosuid,nodev,mode=1777",
		"--user", d.User, "--network", network, "--workdir", d.Workdir, "--env-file", d.EnvFile,
		"--pids-limit", strconv.Itoa(d.Limits.PIDs)}
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	if d.TTY {
		args = append(args, "--tty")
	}
	if d.Limits.CPUs > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(d.Limits.CPUs, 'f', -1, 64))
	}
	if d.Limits.Memory != "" {
		args = append(args, "--memory", d.Limits.Memory)
	}
	for _, m := range d.Mounts {
		args = append(args, "--mount", mountArg(m))
	}
	// The gateway's forward socket, and the gateway image's toolbelt (the
	// Linux os), both read-only.
	args = append(args, "--mount", "type=volume,source="+volume+",target="+ToolbeltDir+",readonly",
		"--mount", "type=image,source="+d.Gateway.Image+",target="+BinDir+",image-subpath=toolbelt")
	if d.TTY {
		args = append(args, "--entrypoint", "/bin/sh", plan.Image, "-c", attachStub, "open-conduit-attach", d.Secrets)
	} else {
		args = append(args, "--entrypoint", "/bin/sh", plan.Image, "-c", entryStub, "open-conduit-entry", d.Marker, d.Secrets)
	}
	args = append(args, d.Argv...)
	out, err := p.docker(ctx, d.Context, args...)
	id := strings.TrimSpace(string(out))
	if err != nil {
		// A container docker made before failing is removed by the ID it
		// wrote.
		if raw, rerr := os.ReadFile(cidfile); rerr == nil && len(bytes.TrimSpace(raw)) > 0 {
			_ = p.removeContainer(context.WithoutCancel(ctx), d.Context, strings.TrimSpace(string(raw)))
		}
		p.removeGateway(context.WithoutCancel(ctx), d.Context, name)
		return extension.ContainerCreated{}, err
	}
	created = true
	ref := extension.ContainerRef{ID: d.Context + "/" + id, Labels: labels}
	argv := append(slices.Clone(p.o.Helper), "--records", d.Records, ref.ID)
	if d.TTY {
		// The operator's terminal drives an attach directly: the helper
		// would put the CLI in a process group of its own, off the terminal.
		argv = []string{p.o.Docker, "--context", d.Context, "start", "--attach", "--interactive", id}
	}
	return extension.ContainerCreated{Ref: ref, Daemon: daemon, Argv: argv, Env: p.cliEnv()}, nil
}

func mountArg(m Mount) string {
	src := m.Source
	if src == "" {
		src = m.Target
	}
	fields := []string{"type=bind", "source=" + src, "target=" + m.Target}
	if m.ReadOnly {
		fields = append(fields, "readonly")
	}
	var b strings.Builder
	w := csv.NewWriter(&b)
	_ = w.Write(fields)
	w.Flush()
	return strings.TrimSuffix(b.String(), "\n")
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// network makes one of the execution's networks. The internal one, which
// its containers join, has no route out, no IPv4 on the bridge (so a Linux
// host's ports aren't reachable through it) and no IPv6. The egress one
// only the gateway joins. One already there must be the same.
func (p *Provider) network(ctx context.Context, dctx, name string, labels map[string]string, internal bool) error {
	want := "true false true"
	if !internal {
		want = "false false "
	}
	out, err := p.docker(ctx, dctx, "network", "inspect", "--format", "{{.Internal}} {{.EnableIPv6}} {{index .Options \"com.docker.network.bridge.inhibit_ipv4\"}}", name)
	if err == nil {
		if strings.TrimSpace(string(out)) != strings.TrimSpace(want) {
			return fmt.Errorf("network %s exists but isn't what the provider makes", name)
		}
		return nil
	}
	if !notFound(err) {
		return err
	}
	return p.createNetwork(ctx, dctx, networkArgs(name, labels, internal))
}

// createNetwork runs docker network create. When Docker has no address
// space left for another network, the error says how many networks Open
// Conduit made are on the context, since leftovers of ended runs are the
// likely cause, and how to see them.
func (p *Provider) createNetwork(ctx context.Context, dctx string, args []string) error {
	_, err := p.docker(ctx, dctx, append([]string{"network", "create"}, args...)...)
	if err == nil || !addressSpaceExhausted(err) {
		return err
	}
	ours, all := "some", "?"
	if made, lerr := p.objects(ctx, dctx, objectNetwork, "label="+labelNetwork); lerr == nil {
		n := 0
		for _, o := range made {
			if p.hosts().Owns(o.labels[extension.ContainerLabelHost]) {
				n++
			}
		}
		ours = fmt.Sprintf("%d (%d of them this daemon's)", len(made), n)
	}
	if out, lerr := p.docker(ctx, dctx, "network", "ls", "--quiet"); lerr == nil {
		all = strconv.Itoa(len(strings.Fields(string(out))))
	}
	return fmt.Errorf("%w: Docker on context %s has no address space left for another network; %s of its %s networks are Open Conduit's, "+
		"two for each run in progress, and leftovers of ended or waiting runs are the likely cause. The daemon removes its own as it reconciles; "+
		"see them with docker --context %s network ls --filter label=%s", err, dctx, ours, all, dctx, labelNetwork)
}

// addressSpaceExhausted is whether a network create failed because the
// daemon's address pools are used up.
func addressSpaceExhausted(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "fully subnetted") || strings.Contains(s, "could not find an available, non-overlapping")
}

func networkArgs(name string, labels map[string]string, internal bool) []string {
	args := []string{"--driver", "bridge", "--ipv6=false"}
	role := "egress"
	if internal {
		args = append(args, "--internal", "-o", "com.docker.network.bridge.inhibit_ipv4=true")
		role = "execution"
	}
	for _, k := range sortedKeys(labels) {
		if k == extension.ContainerLabelHost || k == extension.ContainerLabelExecution || k == extension.ContainerLabelSegment || k == labelPreflight {
			args = append(args, "--label", k+"="+labels[k])
		}
	}
	return append(args, "--label", labelNetwork+"="+role, name)
}

// gateway creates and starts the launch's gateway (name-gw) and the
// volume its forward socket is in (name-tb), and returns the volume. The
// gateway joins the egress network, then the execution's as "gateway". It
// runs hardened as the operator, with the toolbelt's host directory
// read-only when it forwards.
func (p *Provider) gateway(ctx context.Context, d Plan, name, network string, labels map[string]string) (string, error) {
	gw, volume := name+"-gw", name+"-tb"
	// What a create that failed half way left goes first.
	p.removeGateway(ctx, d.Context, name)
	vargs := []string{"volume", "create", "--driver", "local", "--opt", "type=tmpfs", "--opt", "device=tmpfs",
		"--opt", fmt.Sprintf("o=size=1m,uid=%d,gid=%d,mode=0700", p.o.UID, p.o.GID)}
	for _, k := range sortedKeys(labels) {
		vargs = append(vargs, "--label", k+"="+labels[k])
	}
	if _, err := p.docker(ctx, d.Context, append(vargs, volume)...); err != nil {
		return "", err
	}
	args := []string{"create", "--name", gw, "--restart", "no", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--user", d.User, "--pids-limit", "256", "--memory", "256m", "--network", network + "-egress",
		"--add-host", "host.docker.internal:host-gateway", "--label", labelRole + "=gateway",
		"--mount", "type=volume,source=" + volume + ",target=" + ToolbeltDir}
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	if d.Gateway.Mount != "" {
		args = append(args, "--mount", mountArg(Mount{Target: d.Gateway.Mount, ReadOnly: true}))
	}
	args = append(args, d.Gateway.Image, "serve", "--listen", ":"+GatewayPort, "--allow", strings.Join(d.Gateway.Allow, ","))
	if d.Gateway.Forward != "" {
		args = append(args, "--socket", ToolbeltSocket, "--forward", d.Gateway.Forward)
	}
	if _, err := p.docker(ctx, d.Context, args...); err != nil {
		return "", err
	}
	if _, err := p.docker(ctx, d.Context, "network", "connect", "--alias", GatewayAlias, network, gw); err != nil {
		return "", err
	}
	if _, err := p.docker(ctx, d.Context, "start", gw); err != nil {
		return "", err
	}
	// A gateway that exits at once (a bad flag, a socket it can't make)
	// fails the launch with what it said.
	time.Sleep(100 * time.Millisecond)
	out, err := p.docker(ctx, d.Context, "inspect", "--type", "container", "--format", "{{.State.Running}}", gw)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(out)) != "true" {
		logs, _ := exec.CommandContext(ctx, p.o.Docker, "--context", d.Context, "logs", "--tail", "5", gw).CombinedOutput()
		return "", fmt.Errorf("the gateway did not start: %s", strings.TrimSpace(string(logs)))
	}
	return volume, nil
}

// removeOrphanLaunches removes the execution's gateways that have lost
// their launch's container, with their launch's networks: what a launch
// cut short (the daemon stopped between the gateway and the container) or
// a removal cut short left. A segment's launch removes every other
// segment's; an attach's, only those that have stopped, since a segment's
// launch may be between its gateway and its container. Each holds two of
// Docker's networks, and a stopped one is never used again.
func (p *Provider) removeOrphanLaunches(ctx context.Context, dctx string, labels map[string]string) error {
	filters := []string{"--filter", "label=" + extension.ContainerLabelHost + "=" + labels[extension.ContainerLabelHost],
		"--filter", "label=" + extension.ContainerLabelExecution + "=" + labels[extension.ContainerLabelExecution]}
	out, err := p.docker(ctx, dctx, append([]string{"ps", "--all", "--format", "{{.Names}}|{{.State}}|{{.Label \"" + labelRole + "\"}}"}, filters...)...)
	if err != nil {
		return err
	}
	type gw struct {
		name    string
		running bool
	}
	containers := map[string]bool{}
	var gateways []gw
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.SplitN(line, "|", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[2] == "gateway" {
			gateways = append(gateways, gw{parts[0], parts[1] == "running"})
		} else {
			containers[parts[0]] = true
		}
	}
	own := launchName(labels)
	attach := labels[extension.ContainerLabelSegment] == extension.ContainerSegmentAttach
	var errs []error
	for _, g := range gateways {
		launch := strings.TrimSuffix(g.name, "-gw")
		if launch == own || containers[launch] || attach && g.running {
			continue
		}
		errs = append(errs, p.removeLaunch(ctx, dctx, launch))
	}
	return errors.Join(errs...)
}

// removeLaunch removes what a launch made beside its container: its
// gateway and volume, then its networks. Any being gone is not an error,
// nor is a volume or network something still uses.
func (p *Provider) removeLaunch(ctx context.Context, dctx, name string) error {
	if err := p.removeGateway(ctx, dctx, name); err != nil {
		return err
	}
	for _, n := range []string{name, name + "-egress"} {
		if _, err := p.docker(ctx, dctx, "network", "rm", n); err != nil && !notFound(err) && !inUse(err) {
			return err
		}
	}
	return nil
}

// removeContainer removes a container by name or ID, killing it if it runs,
// with the anonymous volumes its image declares: a forced rm without
// --volumes leaves those behind for good, even when the container was run
// with --rm. It never takes a named volume. Every container the provider
// removes goes through here. One that something else is removing at the
// same moment (two passes overlap) is not an error (#1729): it is on its
// way out, not yet gone, so it may still hold its volume and networks.
func (p *Provider) removeContainer(ctx context.Context, dctx, container string) error {
	_, err := p.docker(ctx, dctx, "rm", "--force", "--volumes", container)
	if beingRemoved(err) {
		return nil
	}
	return err
}

// removeGateway removes a launch's gateway and its volume. Either being
// gone is not an error, nor is a volume a container still uses, such as one
// still being removed: whatever removes that container takes the volume
// next, or a later reconcile pass does.
func (p *Provider) removeGateway(ctx context.Context, dctx, name string) error {
	if err := p.removeContainer(ctx, dctx, name+"-gw"); err != nil && !notFound(err) {
		return err
	}
	if _, err := p.docker(ctx, dctx, "volume", "rm", "--force", name+"-tb"); err != nil && !notFound(err) && !inUse(err) {
		return err
	}
	return nil
}

// failed gives the operator the reason a container already made couldn't be
// dealt with, in Docker's own words (#1810): without it only "internal error"
// leaves the package's process.
func failed(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", extension.ErrContainerFailed, err)
}

func (p *Provider) Signal(ctx context.Context, ref extension.ContainerRef, signal string) (err error) {
	defer func() { err = failed(err) }()
	dctx, id, err := splitRef(ref.ID)
	if err != nil {
		return err
	}
	_, err = p.docker(ctx, dctx, "kill", "--signal", signal, id)
	return err
}

func (p *Provider) Stop(ctx context.Context, ref extension.ContainerRef, grace time.Duration) (err error) {
	defer func() { err = failed(err) }()
	dctx, id, err := splitRef(ref.ID)
	if err != nil {
		return err
	}
	_, err = p.docker(ctx, dctx, "stop", "--timeout", strconv.Itoa(int(grace.Seconds())), id)
	if notFound(err) {
		return nil
	}
	return err
}

func (p *Provider) Inspect(ctx context.Context, ref extension.ContainerRef) (_ extension.ContainerState, err error) {
	defer func() { err = failed(err) }()
	dctx, id, err := splitRef(ref.ID)
	if err != nil {
		return extension.ContainerState{}, err
	}
	daemon, _, err := p.info(ctx, dctx)
	if err != nil {
		return extension.ContainerState{}, err
	}
	st, err := p.inspect(ctx, dctx, id)
	if notFound(err) {
		return extension.ContainerState{Ref: ref, Daemon: daemon, Gone: true}, nil
	}
	st.Daemon = daemon
	return st, err
}

// inspected is what the provider reads of `docker inspect`.
type inspected struct {
	ID     string
	Config struct {
		Image  string
		Labels map[string]string
	}
	State struct {
		Running   bool
		ExitCode  int
		StartedAt time.Time
		Error     string
	}
	Mounts []struct{ Source string }
}

func (p *Provider) inspect(ctx context.Context, dctx, id string) (extension.ContainerState, error) {
	out, err := p.docker(ctx, dctx, "inspect", "--type", "container", id)
	if err != nil {
		return extension.ContainerState{}, err
	}
	var got []inspected
	if err := json.Unmarshal(out, &got); err != nil || len(got) != 1 {
		return extension.ContainerState{}, fmt.Errorf("docker inspect %s: unreadable output", id)
	}
	c := got[0]
	st := extension.ContainerState{Ref: extension.ContainerRef{ID: dctx + "/" + c.ID, Labels: c.Config.Labels}, Image: c.Config.Image,
		Running: c.State.Running, ExitCode: c.State.ExitCode}
	if c.State.StartedAt.Year() > 1 {
		st.StartedAt = c.State.StartedAt
	}
	for _, m := range c.Mounts {
		st.Mounts = append(st.Mounts, m.Source)
	}
	return st, nil
}

// hosts are the host labels this provider lists as the host's.
func (p *Provider) hosts() extension.ContainerHosts {
	return extension.ContainerHosts{Host: p.o.Host, Former: p.o.FormerHosts}
}

// hostLabels are the host's labels, its own first: a filter takes one, as
// Docker ANDs a key's filters.
func (p *Provider) hostLabels() []string {
	out := []string{p.o.Host}
	for _, f := range p.o.FormerHosts {
		if f != "" && f != p.o.Host {
			out = append(out, f)
		}
	}
	return out
}

func (p *Provider) List(ctx context.Context, owner extension.ResourceOwner) (_ []extension.ContainerState, err error) {
	defer func() { err = failed(err) }()
	seen := map[string]bool{}
	var out []extension.ContainerState
	for _, dctx := range p.o.Contexts() {
		if seen[dctx] {
			continue
		}
		seen[dctx] = true
		daemon, _, err := p.info(ctx, dctx)
		if err != nil {
			return nil, err
		}
		var ids []string
		for _, host := range p.hostLabels() {
			filters := []string{"--filter", "label=" + extension.ContainerLabelHost + "=" + host}
			if owner.ExecutionID != "" {
				filters = append(filters, "--filter", "label="+extension.ContainerLabelExecution+"="+string(owner.ExecutionID))
			}
			out, err := p.docker(ctx, dctx, append([]string{"ps", "--all", "--quiet", "--no-trunc"}, filters...)...)
			if err != nil {
				return nil, err
			}
			ids = append(ids, strings.Fields(string(out))...)
		}
		for _, id := range ids {
			st, err := p.inspect(ctx, dctx, id)
			if notFound(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			// An execution's gateways are not its containers; the host's
			// whole listing has them, so reconcile removes them.
			if owner.ExecutionID != "" && st.Ref.Labels[labelRole] == "gateway" {
				continue
			}
			st.Daemon = daemon
			out = append(out, st)
		}
		if owner.ExecutionID == "" {
			// What the provider made for an execution beside its containers
			// (its toolbelt volumes, then its networks, which hold Docker's
			// address space) is listed after them, so reconcile removes what
			// a launch or removal cut short left once the execution is over.
			made, err := p.made(ctx, dctx, daemon)
			if err != nil {
				return nil, err
			}
			out = append(out, made...)
		}
	}
	return out, nil
}

// Kinds of object, besides containers, a host-wide listing reports: a
// ContainerRef ID of <context>/<kind>:<name>, with its labels and the role
// label set to the kind.
const (
	objectNetwork = "network"
	objectVolume  = "volume"
)

// made lists this host's execution volumes and networks on a context as
// stopped entries, volumes first: one Remove takes each.
func (p *Provider) made(ctx context.Context, dctx, daemon string) ([]extension.ContainerState, error) {
	var out []extension.ContainerState
	for _, kind := range []string{objectVolume, objectNetwork} {
		var objects []object
		for _, host := range p.hostLabels() {
			made, err := p.objects(ctx, dctx, kind, "label="+extension.ContainerLabelHost+"="+host)
			if err != nil {
				return nil, err
			}
			objects = append(objects, made...)
		}
		for _, o := range objects {
			if o.labels[extension.ContainerLabelExecution] == "" {
				continue
			}
			labels := map[string]string{labelRole: kind}
			for _, k := range []string{extension.ContainerLabelHost, extension.ContainerLabelExecution, extension.ContainerLabelSegment} {
				if v := o.labels[k]; v != "" {
					labels[k] = v
				}
			}
			out = append(out, extension.ContainerState{Ref: extension.ContainerRef{ID: dctx + "/" + kind + ":" + o.name, Labels: labels}, Daemon: daemon})
		}
	}
	return out, nil
}

// object is a network or volume: its name and labels.
type object struct {
	name   string
	labels map[string]string
}

// objects lists the networks or volumes on a context that match a filter,
// with their labels. A listing that fails is an error.
func (p *Provider) objects(ctx context.Context, dctx, kind, filter string) ([]object, error) {
	out, err := p.docker(ctx, dctx, kind, "ls", "--quiet", "--filter", filter)
	if err != nil {
		return nil, err
	}
	names := strings.Fields(string(out))
	if len(names) == 0 {
		return nil, nil
	}
	raw, err := p.docker(ctx, dctx, append([]string{kind, "inspect", "--format", "{{json .Name}} {{json .Labels}}"}, names...)...)
	if err != nil && !notFound(err) {
		return nil, err
	}
	var objects []object
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		name, labels, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		var o object
		if json.Unmarshal([]byte(name), &o.name) != nil || json.Unmarshal([]byte(labels), &o.labels) != nil || o.name == "" {
			return nil, fmt.Errorf("docker %s inspect: unreadable output", kind)
		}
		objects = append(objects, o)
	}
	return objects, nil
}

// removeObject removes a network or volume a host-wide listing reported,
// once it is proved this host's and an execution's. One that is gone is
// not an error, and nor is one still in use (an operator's attach running
// beside a finished execution is still on its networks and volume): the
// next reconcile pass removes it once nothing uses it.
func (p *Provider) removeObject(ctx context.Context, dctx, kind, name string) error {
	objects, err := p.objects(ctx, dctx, kind, "name="+name)
	if err != nil {
		return err
	}
	for _, o := range objects {
		if o.name != name {
			continue
		}
		if !p.hosts().Owns(o.labels[extension.ContainerLabelHost]) || o.labels[extension.ContainerLabelExecution] == "" {
			return fmt.Errorf("%s %s is not one this host made for an execution", kind, name)
		}
		args := []string{kind, "rm", name}
		if kind == objectVolume {
			args = []string{kind, "rm", "--force", name}
		}
		if _, err := p.docker(ctx, dctx, args...); err != nil && !notFound(err) && !inUse(err) {
			return err
		}
	}
	return nil
}

// inUse is whether a network or volume rm failed because a container still
// uses it.
func inUse(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "active endpoints") || strings.Contains(s, "volume is in use")
}

func (p *Provider) Remove(ctx context.Context, ref extension.ContainerRef) (err error) {
	defer func() { err = failed(err) }()
	dctx, id, err := splitRef(ref.ID)
	if err != nil {
		return err
	}
	for _, kind := range []string{objectNetwork, objectVolume} {
		if name, ok := strings.CutPrefix(id, kind+":"); ok {
			return p.removeObject(ctx, dctx, kind, name)
		}
	}
	labels := ref.Labels
	if labels[extension.ContainerLabelExecution] == "" {
		st, err := p.inspect(ctx, dctx, id)
		if err != nil && !notFound(err) {
			return err
		}
		labels = st.Ref.Labels
	}
	if err := p.removeContainer(ctx, dctx, id); err != nil && !notFound(err) {
		return err
	}
	if labels[extension.ContainerLabelExecution] == "" {
		return nil
	}
	// The launch's gateway, volume and networks go with it.
	return p.removeLaunch(ctx, dctx, launchName(labels))
}

func splitRef(ref string) (dctx, id string, err error) {
	dctx, id, ok := strings.Cut(ref, "/")
	if !ok || !contextPattern.MatchString(dctx) || id == "" {
		return "", "", fmt.Errorf("%q is not a docker container reference", ref)
	}
	return dctx, id, nil
}

// info is the daemon's ID and server version on a context.
func (p *Provider) info(ctx context.Context, dctx string) (id, version string, err error) {
	out, err := p.docker(ctx, dctx, "info", "--format", "{{.ID}}|{{.ServerVersion}}|{{.OperatingSystem}}")
	if err != nil {
		return "", "", err
	}
	parts := strings.Split(strings.TrimSpace(string(out)), "|")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		// The CLI exits 0 when what stands in for an engine that isn't up
		// (Docker Desktop's proxy) answers with an error.
		return "", "", engineOutage(dctx, "docker info reported no daemon ID")
	}
	return parts[0], parts[1], nil
}

// dockerError is a docker CLI failure, with what it said.
type dockerError struct {
	args   []string
	stderr string
	err    error
	// timeout is the read's deadline when the read was killed at it, and
	// elapsed how long it had run, so a slow daemon reads as one rather
	// than as "signal: killed".
	timeout, elapsed time.Duration
	// outage is set when it was the engine that didn't answer.
	outage *extension.OutageError
}

func (e *dockerError) Error() string {
	cmd := "docker " + strings.Join(e.args[:min(len(e.args), 2)], " ")
	if e.timeout > 0 {
		return fmt.Sprintf("%s: no answer within the %s query deadline (killed after %s)", cmd, e.timeout, e.elapsed.Round(time.Millisecond))
	}
	msg := strings.Join(strings.Fields(e.stderr), " ") // one line, for a log or doctor
	if msg == "" {
		msg = e.err.Error()
	}
	return cmd + ": " + msg
}

func (e *dockerError) Unwrap() []error {
	causes := []error{e.err}
	if e.timeout > 0 {
		causes = append(causes, context.DeadlineExceeded)
	}
	if e.outage != nil {
		causes = append(causes, e.outage)
	}
	return causes
}

// unreached is how the CLI, of this release and earlier ones, words an engine
// it couldn't reach or that cut it off, and misconfigured what such a failure
// says when the engine, or the remote it is on, did answer and refused the CLI,
// or has no docker: that stays until somebody changes the setup.
var (
	unreached     = regexp.MustCompile(`Cannot connect to the Docker daemon|failed to connect to the docker API|error during connect:`)
	misconfigured = regexp.MustCompile(`(?i)permission denied|x509:|tls:|host key verification failed|exit status 12[67]\b`)
)

// unanswered reports whether a failed command's stderr says the engine couldn't
// be reached.
func unanswered(stderr string) bool {
	return unreached.MatchString(stderr) && !misconfigured.MatchString(stderr)
}

// engineOutage is the outage of the engine on a context (extension.OutageError).
func engineOutage(dctx, reason string) *extension.OutageError {
	service := "Docker"
	if dctx != "default" {
		service += " (context " + dctx + ")"
	}
	return &extension.OutageError{Service: service, Reason: reason}
}

func notFound(err error) bool {
	var d *dockerError
	if !errors.As(err, &d) {
		return false
	}
	s := strings.ToLower(d.stderr)
	return strings.Contains(s, "no such container") || strings.Contains(s, "no such object") || strings.Contains(s, "not found")
}

// beingRemoved is whether a container rm failed because another removal of
// the same container hasn't finished.
func beingRemoved(err error) bool {
	var d *dockerError
	if !errors.As(err, &d) {
		return false
	}
	s := strings.ToLower(d.stderr)
	return strings.Contains(s, "removal of container") && strings.Contains(s, "already in progress")
}

// docker runs the CLI on a context and returns its stdout.
func (p *Provider) docker(ctx context.Context, dctx string, args ...string) ([]byte, error) {
	read := len(args) > 0 && (args[0] == "info" || args[0] == "ps" || args[0] == "inspect") ||
		len(args) > 1 && (args[0] == "network" || args[0] == "volume") && (args[1] == "ls" || args[1] == "inspect")
	parent := ctx
	var timeout time.Duration
	if read {
		timeout = p.o.QueryTimeout
		if timeout <= 0 {
			timeout = DefaultQueryTimeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	start := time.Now()
	cmd := exec.CommandContext(ctx, p.o.Docker, append([]string{"--context", dctx}, args...)...)
	// A docker that leaves a child holding its output must not hold the
	// call past its context either.
	cmd.WaitDelay = time.Second
	cmd.Env = p.cliEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		e := &dockerError{args: args, stderr: stderr.String(), err: err}
		// Killed at the read's own deadline, not the caller's.
		if read && errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
			e.timeout, e.elapsed = timeout, time.Since(start)
		}
		if e.timeout > 0 || unanswered(e.stderr) {
			e.outage = engineOutage(dctx, e.Error())
		}
		return out, e
	}
	return out, nil
}

// envHint is what a docker CLI that can't reach its daemon may lack out of
// process: a variable of the daemon's environment the operator hasn't
// granted the package (settings.extensions.docker.pass_env).
func (p *Provider) envHint() string {
	have := map[string]bool{}
	for _, kv := range p.o.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		have[name] = true
	}
	var missing []string
	for _, name := range []string{"DOCKER_CONFIG", "XDG_RUNTIME_DIR"} {
		if !have[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf(" (the docker provider's environment has no %s: if the docker CLI needs it, name it in settings.extensions.docker.pass_env)", strings.Join(missing, " or "))
}

// cliEnv is the docker CLI's environment: what it needs to find itself
// and its config, without a DOCKER_HOST or DOCKER_CONTEXT that would
// override the context named.
func (p *Provider) cliEnv() []string {
	var out []string
	for _, kv := range p.o.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "PATH", "HOME", "DOCKER_CONFIG", "XDG_RUNTIME_DIR", "TMPDIR":
			out = append(out, kv)
		}
	}
	return out
}
