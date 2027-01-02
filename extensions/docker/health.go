package docker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/extension"
)

// Health is what doctor reports for one Docker context: whether a
// container binding can run on it, and why not.
type Health struct {
	// Status is ok, warn (a gateway image the provider pulls itself before
	// the next launch) or fail; Code names the first problem.
	Status, Code, Detail string
	// Daemon is the ID of the daemon the context reaches.
	Daemon string
	Items  []string
	// err is what a failed check failed with, for a launch to tell an engine
	// that didn't answer.
	err error
}

// Health checks the context reaches a Docker daemon (and reports its ID),
// that the daemon is Engine 28 or later, that a file the image writes
// under --user into dir, a host directory shared as workspaces are, is
// the operator's on the host, that the gateway image is there by digest,
// and the preflight (Preflight). Any failure blocks the provider, whatever
// the Docker; a missing gateway image that the provider pulls itself is a
// warning, and the preflight waits for it. With cached, a pass in the last
// ten minutes stands. Health only looks: it never pulls the gateway image
// (EnsureGateway does).
func (p *Provider) Health(ctx context.Context, dctx, image, dir string, cached bool) Health {
	h := p.assess(ctx, dctx, image, dir, cached, false)
	if h.Code != "docker_unreachable" {
		h.Items = append(h.Items, p.held(ctx, dctx))
	}
	return h
}

// held is doctor's count of what this daemon has made on a context: its
// containers (gateways among them) and how many have stopped, and its
// networks. The daemon removes those of ended runs as it reconciles, so a
// count that grows run after run means that removal is failing.
func (p *Provider) held(ctx context.Context, dctx string) string {
	filter := "label=" + extension.ContainerLabelHost + "=" + p.o.Host
	out, err := p.docker(ctx, dctx, "ps", "--all", "--filter", filter, "--format", "{{.State}}")
	if err != nil {
		return fmt.Sprintf("could not count Open Conduit's containers on context %s: %v", dctx, err)
	}
	containers, stopped := 0, 0
	for _, state := range strings.Fields(string(out)) {
		containers++
		if state != "running" {
			stopped++
		}
	}
	networks, err := p.objects(ctx, dctx, objectNetwork, filter)
	if err != nil {
		return fmt.Sprintf("could not count Open Conduit's networks on context %s: %v", dctx, err)
	}
	n := 0
	for _, o := range networks {
		if o.labels[extension.ContainerLabelExecution] != "" {
			n++
		}
	}
	return fmt.Sprintf("this daemon's on context %s: %d containers (%d stopped) and %d networks; it removes those of ended runs as it reconciles "+
		"(docker --context %s ps --all --filter %s lists them)", dctx, containers, stopped, n, dctx, filter)
}

// assess is Health, pulling a missing gateway image first with pull (a
// launch's plan).
func (p *Provider) assess(ctx context.Context, dctx, image, dir string, cached, pull bool) Health {
	key := dctx + "\x00" + image
	if cached {
		p.mu.Lock()
		at, ok := p.health[key]
		p.mu.Unlock()
		if ok && p.o.Now().Sub(at) < healthTTL {
			return Health{Status: "ok", Code: "ok"}
		}
	}
	h := p.check(ctx, dctx, image, dir, pull)
	p.mu.Lock()
	defer p.mu.Unlock()
	if h.Status == "ok" {
		p.health[key] = p.o.Now()
	} else {
		// An earlier pass no longer stands: the next launch checks again,
		// and pulls the gateway image doctor found missing.
		delete(p.health, key)
	}
	return h
}

func (p *Provider) check(ctx context.Context, dctx, image, dir string, pull bool) Health {
	out, err := p.docker(ctx, dctx, "info", "--format", "{{.ID}}|{{.ServerVersion}}|{{.OperatingSystem}}")
	if err != nil {
		return Health{Status: "fail", Code: "docker_unreachable", Detail: fmt.Sprintf("no Docker daemon on context %s: %v%s", dctx, err, p.envHint()), err: err}
	}
	parts := strings.SplitN(strings.TrimSpace(string(out)), "|", 3)
	for len(parts) < 3 {
		parts = append(parts, "")
	}
	id, version, system := parts[0], parts[1], parts[2]
	if id == "" {
		return Health{Status: "fail", Code: "docker_unreachable", Detail: "the daemon on context " + dctx + " reported no ID", err: engineOutage(dctx, "docker info reported no daemon ID")}
	}
	h := Health{Status: "ok", Code: "ok", Daemon: id, Detail: fmt.Sprintf("Docker %s on context %s (%s), daemon %s", version, dctx, system, id)}
	major, _ := strconv.Atoi(strings.SplitN(version, ".", 2)[0])
	if major < MinServerMajor {
		h.Status, h.Code, h.Detail = "fail", "docker_too_old", fmt.Sprintf("Docker %s on context %s is older than %d", version, dctx, MinServerMajor)
		return h
	}
	if strings.Contains(system, "Docker Desktop") {
		h.Items = append(h.Items, "Docker Desktop has not been verified: run make container-test on it")
	}
	if image == "" {
		return h
	}
	if err := p.sharedPath(ctx, dctx, image, dir); err != nil {
		h.Status, h.Code, h.Detail, h.err = "fail", "shared_path_failed", fmt.Sprintf("context %s: %v", dctx, err), err
		return h
	}
	present := p.gatewayPresent
	if pull {
		present = p.ensureGateway
	}
	if code, err := present(ctx, dctx); err != nil {
		h.Status, h.Code, h.Detail, h.err = "fail", code, fmt.Sprintf("context %s: %v", dctx, err), err
		// A launch has had its pull by now, so only doctor's look warns. The
		// preflight runs the image, which would make docker pull it.
		var due pullDue
		if !pull && errors.As(err, &due) {
			h.Status = "warn"
			h.Items = append(h.Items, "the internal-network check on context "+dctx+" did not run: it needs the gateway image")
		}
		return h
	}
	if code, err := p.Preflight(ctx, dctx); err != nil {
		h.Status, h.Code, h.Detail, h.err = "fail", code, fmt.Sprintf("context %s: %v", dctx, err), err
	}
	return h
}

// pullDue is the error for a missing gateway image that a pull brings with
// nobody stepping in: one is under way, or the next launch starts one.
type pullDue struct{ error }

// gatewayPresent checks the build has a gateway image pinned by digest and
// that the context's daemon has it. A missing one's error says how it gets
// there: pulled by the provider (a pullDue, unless its last pull failed), or,
// with pulls off or nothing to pull from, by the operator.
func (p *Provider) gatewayPresent(ctx context.Context, dctx string) (string, error) {
	gw := p.o.Gateway
	switch {
	case gw == "":
		return "gateway_unset", fmt.Errorf("this build has no gateway image: set OPEN_CONDUIT_GATEWAY_IMAGE to one pinned by digest (make gateway-image builds one)")
	case !gatewayRef.MatchString(gw):
		return "gateway_unpinned", fmt.Errorf("the gateway image %s is not pinned by digest", gw)
	}
	if _, err := p.docker(ctx, dctx, "image", "inspect", "--format", "{{.Id}}", gw); err == nil {
		return "", nil
	} else if errors.Is(err, extension.ErrOutage) {
		// That says nothing of the image, and no pull would get further.
		return "docker_unreachable", err
	}
	var how string
	switch {
	case !p.pullable():
		if strings.Contains(gw, "@") {
			how = fmt.Sprintf(": pulls are off (OPEN_CONDUIT_GATEWAY_PULL=off), so run docker --context %s pull %s", dctx, gw)
		} else {
			how = ": it is a local image ID, so build it there (make gateway-image)"
		}
	default:
		p.mu.Lock()
		f := p.pulls[dctx]
		p.mu.Unlock()
		switch {
		case f != nil && !f.finished():
			return "gateway_missing", pullDue{fmt.Errorf("the gateway image %s is not there; Open Conduit is pulling it now, and the next run waits for it", gw)}
		case f == nil || f.err == nil:
			// Never pulled, or removed since the last pull (docker image
			// prune takes it: pulled by digest, it has no tag).
			return "gateway_missing", pullDue{fmt.Errorf("the gateway image %s is not there; Open Conduit pulls it before the next run", gw)}
		}
		how = fmt.Sprintf("; Open Conduit's last pull failed (%v) and is tried again before a run, or run docker --context %s pull %s", f.err, dctx, gw)
	}
	return "gateway_missing", fmt.Errorf("the gateway image %s is not there%s", gw, how)
}

// pullable is whether a missing gateway image is pulled: pulls are on and
// the image names a repository (a local image ID can't be pulled).
func (p *Provider) pullable() bool {
	return !p.o.NoPull && strings.Contains(p.o.Gateway, "@")
}

// pull is one pull of the gateway image on a context; done closes once err
// is set.
type pull struct {
	done chan struct{}
	err  error
}

func (f *pull) finished() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// EnsureGateway makes sure the context's daemon has the gateway image,
// pulling it by digest when it is missing and pulls are on, and logging
// the pull. A pull already in flight on the context is joined, not
// repeated, and runs to its own deadline (PullTimeout) even if the caller
// stops waiting. A caller whose check found the image missing before another
// caller's pull succeeded looks again instead of pulling. A failed pull is
// tried again on the next call: before the next launch, or the next time the
// daemon applies its config.
func (p *Provider) EnsureGateway(ctx context.Context, dctx string) error {
	_, err := p.ensureGateway(ctx, dctx)
	return err
}

func (p *Provider) ensureGateway(ctx context.Context, dctx string) (string, error) {
	for {
		before := p.finishedPull(dctx)
		code, err := p.gatewayPresent(ctx, dctx)
		if code != "gateway_missing" || !p.pullable() {
			return code, err
		}
		p.mu.Lock()
		f := p.pulls[dctx]
		if f != nil && f != before && f.finished() && f.err == nil {
			// A pull succeeded after this check began, so its answer is
			// stale: look again rather than pull again.
			p.mu.Unlock()
			continue
		}
		if f == nil || f.finished() {
			f = &pull{done: make(chan struct{})}
			p.pulls[dctx] = f
			go p.pull(context.WithoutCancel(ctx), dctx, f)
		}
		p.mu.Unlock()
		select {
		case <-f.done:
		case <-ctx.Done():
			return "gateway_missing", fmt.Errorf("the gateway image %s is not there yet: %w", p.o.Gateway, ctx.Err())
		}
		return p.gatewayPresent(ctx, dctx)
	}
}

// finishedPull is the context's latest pull if it has finished, else nil.
func (p *Provider) finishedPull(dctx string) *pull {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.pulls[dctx]; f != nil && f.finished() {
		return f
	}
	return nil
}

func (p *Provider) pull(ctx context.Context, dctx string, f *pull) {
	defer close(f.done)
	ctx, cancel := context.WithTimeout(ctx, p.o.PullTimeout)
	defer cancel()
	gw := p.o.Gateway
	p.o.Log(fmt.Sprintf("pulling the gateway image %s on docker context %s", gw, dctx))
	if _, err := p.docker(ctx, dctx, "pull", "--quiet", gw); err != nil {
		f.err = err
		p.o.Log(fmt.Sprintf("could not pull the gateway image %s on docker context %s: %v", gw, dctx, err))
		return
	}
	p.o.Log(fmt.Sprintf("pulled the gateway image %s on docker context %s", gw, dctx))
}

// Preflight makes a network as an execution's internal one is made, and
// checks from inside it, with the gateway image's probe, that the gateway
// alias resolves, no outside name does, and neither the network's bridge
// address, the default bridge's nor host.docker.internal reaches a port the
// host is listening on. It fails if the daemon gives the network IPv6. It
// removes what it made, and what an earlier one cut short left.
func (p *Provider) Preflight(ctx context.Context, dctx string) (string, error) {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "oc-preflight-" + hex.EncodeToString(b)
	p.sweepPreflights(ctx, dctx)
	labels := map[string]string{extension.ContainerLabelHost: p.o.Host, labelPreflight: strconv.FormatInt(p.o.Now().Unix(), 10)}
	if err := p.createNetwork(ctx, dctx, networkArgs(name, labels, true)); err != nil {
		return "preflight_failed", fmt.Errorf("could not make an internal network: %w", err)
	}
	cleanup := context.WithoutCancel(ctx)
	defer func() { _, _ = p.docker(cleanup, dctx, "network", "rm", name) }()
	out, err := p.docker(ctx, dctx, "network", "inspect", "--format", "{{.EnableIPv6}}|{{range .IPAM.Config}}{{.Subnet}} {{.Gateway}};{{end}}", name)
	if err != nil {
		return "preflight_failed", err
	}
	v6, ipam, _ := strings.Cut(strings.TrimSpace(string(out)), "|")
	if v6 == "true" || strings.Contains(ipam, ":") {
		return "ipv6_gateway", fmt.Errorf("the daemon gives an internal network IPv6 (%s), which the gateway can't hold: turn off its default IPv6 networks", strings.TrimSuffix(ipam, ";"))
	}
	// A host listener the probe must not reach: loopback on macOS (what
	// Docker's VM forwards), every interface elsewhere (the bridges).
	addr := "0.0.0.0:0"
	if runtime.GOOS == "darwin" {
		addr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "preflight_failed", err
	}
	defer ln.Close()
	var reached atomic.Bool
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			reached.Store(true)
			c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	targets := []string{net.JoinHostPort("host.docker.internal", port)}
	bridges := ipam
	if out, err := p.docker(ctx, dctx, "network", "inspect", "--format", "{{range .IPAM.Config}}_ {{.Gateway}};{{end}}", "bridge"); err == nil {
		bridges += string(out)
	}
	for _, entry := range strings.Split(bridges, ";") {
		if f := strings.Fields(entry); len(f) == 2 && net.ParseIP(f[1]) != nil && !strings.Contains(f[1], ":") {
			targets = append(targets, net.JoinHostPort(f[1], port))
		}
	}
	user := fmt.Sprintf("%d:%d", p.o.UID, p.o.GID)
	hard := []string{"--rm", "--network", name, "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--user", user}
	for _, k := range sortedKeys(labels) {
		hard = append(hard, "--label", k+"="+labels[k])
	}
	if _, err := p.docker(ctx, dctx, append(append([]string{"run", "-d", "--name", name + "-gw", "--network-alias", GatewayAlias}, hard...), p.o.Gateway, "serve", "--listen", ":"+GatewayPort)...); err != nil {
		return "preflight_failed", fmt.Errorf("could not start the gateway image: %w", err)
	}
	defer func() { _ = p.removeContainer(cleanup, dctx, name+"-gw") }()
	out, err = p.docker(ctx, dctx, append(append([]string{"run"}, hard...), p.o.Gateway, "probe", "--alias", GatewayAlias,
		"--outside", "example.com", "--unreachable", strings.Join(targets, ","))...)
	if errors.Is(err, extension.ErrOutage) {
		return "docker_unreachable", err
	}
	if err != nil {
		var fails []string
		for _, line := range strings.Split(string(out), "\n") {
			if f, ok := strings.CutPrefix(line, "fail "); ok {
				fails = append(fails, f)
			}
		}
		if len(fails) == 0 {
			fails = append(fails, err.Error())
		}
		return "preflight_failed", fmt.Errorf("an internal network is not closed: %s", strings.Join(fails, "; "))
	}
	if reached.Load() {
		return "preflight_failed", fmt.Errorf("an internal network is not closed: a container reached a host port")
	}
	return "", nil
}

// sweepPreflights removes this host's preflight containers and networks that
// a preflight cut short (its process killed) left behind. A failure is left
// for the next preflight: it says nothing about whether this one passes.
func (p *Provider) sweepPreflights(ctx context.Context, dctx string) {
	stale := func(stamp string) bool {
		at, err := strconv.ParseInt(stamp, 10, 64)
		return err == nil && p.o.Now().Sub(time.Unix(at, 0)) > preflightStale
	}
	for _, host := range p.hostLabels() {
		out, err := p.docker(ctx, dctx, "ps", "--all", "--filter", "label="+extension.ContainerLabelHost+"="+host, "--filter", "label="+labelPreflight,
			"--format", "{{.ID}}|{{.Label \""+labelPreflight+"\"}}")
		if err != nil {
			return
		}
		for _, line := range strings.Fields(string(out)) {
			if id, stamp, _ := strings.Cut(line, "|"); stale(stamp) {
				_ = p.removeContainer(ctx, dctx, id)
			}
		}
	}
	networks, err := p.objects(ctx, dctx, objectNetwork, "label="+labelPreflight)
	if err != nil {
		return
	}
	for _, n := range networks {
		if p.hosts().Owns(n.labels[extension.ContainerLabelHost]) && stale(n.labels[labelPreflight]) {
			_, _ = p.docker(ctx, dctx, "network", "rm", n.name)
		}
	}
}

// sharedPath writes a file into dir from a container running as the
// operator and checks the host sees it as the operator's.
func (p *Provider) sharedPath(ctx context.Context, dctx, image, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	file := filepath.Join(dir, ".open-conduit-probe-"+hex.EncodeToString(b))
	defer os.Remove(file)
	_, err := p.docker(ctx, dctx, "run", "--rm", "--network", "none", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--user", fmt.Sprintf("%d:%d", p.o.UID, p.o.GID), "--mount", mountArg(Mount{Target: dir}),
		"--entrypoint", "/bin/sh", image, "-c", `echo open-conduit > "$1"`, "probe", file)
	if err != nil {
		return fmt.Errorf("a container could not write the shared path %s: %w", dir, err)
	}
	fi, err := os.Stat(file)
	if err != nil {
		return fmt.Errorf("a file written in a container under %s is not on the host", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && (int(st.Uid) != p.o.UID) {
		return fmt.Errorf("a file written in a container under %s is owned by uid %d on the host, not %d", dir, st.Uid, p.o.UID)
	}
	return nil
}

// probeTimeout bounds a version probe, which may pull the image.
const probeTimeout = 2 * time.Minute

// Probe runs an executor's version probe (extension.VersionProber) in a
// container from image on the context, as the operator, with no network,
// mounts or capabilities, a read-only root and a scratch /tmp as its home,
// and returns the first line of its output.
func (p *Provider) Probe(ctx context.Context, dctx, image string, argv, env []string) (string, error) {
	if len(argv) == 0 {
		return "", fmt.Errorf("no command to probe")
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	args := []string{"run", "--rm", "--network", "none", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--tmpfs", "/tmp:rw,nosuid,nodev,mode=1777", "--user", fmt.Sprintf("%d:%d", p.o.UID, p.o.GID), "--env", "HOME=/tmp"}
	for _, kv := range env {
		args = append(args, "--env", kv)
	}
	args = append(append(args, "--entrypoint", argv[0], image), argv[1:]...)
	out, err := p.docker(ctx, dctx, args...)
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if len(line) > 120 {
		line = line[:120]
	}
	return line, nil
}
