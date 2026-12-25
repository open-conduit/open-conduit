package bootstrap

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/config"
	"github.com/open-conduit/open-conduit/internal/runtime"
	"github.com/open-conduit/open-conduit/protocol"
)

// Webhook exposure (03-05). Webhooks are an accelerator: reconcile always
// runs, so without a listener the daemon is reconcile-only and loses only
// latency. When enabled, a separate HTTP server on its own TCP address
// serves only the routes registered entries name, each verified by its own
// adapter before anything is accepted:
//   - POST /github/<scope>/<entry> for a GitHub entry with a webhook_secret;
//   - POST /<extension>/..., served by a package's webhook.handle:
//     a schedule job's signed URL /schedule/<scope>/<entry>/<job>/<token>
//     (05-01), /slack/<scope>/<entry> for a Slack entry with receiver http
//     (04-01), and /linear|jira|bitbucket/<scope>/<entry> for tracker and
//     code-host entries (06-01);
//   - the paths an installed extension package registers at configure (07-02, 07-03).
// Anything else is 404. It never mounts /v1, never sees management
// credentials and never forwards to the management socket. An optional
// tunnel exposes only that listener; entries with manage_webhook point the
// service's webhook at it. A tunnel type (ngrok, cloudflared, or any an
// installed package declares) is provided by its package (manifest
// tunnels, extension.TunnelProvider), which checks the tunnel's config and
// runs it as written: the host holds its run open for the daemon's life,
// takes each public URL it reports, and starts it again with a growing
// wait when it stops. A static
// public URL is one the operator already routes to the listener, so nothing
// runs for it.
//
// A provider's word that the tunnel is up is not proof that anything gets
// through it (a cloudflared quick tunnel can keep running while its URL
// answers nothing), so the host checks the whole path itself: every
// tunnelProbeEvery it requests a path only its own listener answers
// (probePath and a token per daemon) through the public URL. After
// tunnelProbeFailures probes in a row fail it raises tunnel_unreachable (a
// diagnostic, a warning in the log and a telemetry event) and, for a
// provider's tunnel, ends the run so it starts again with a new URL, which
// the extensions' managed hooks then follow. A static URL is the operator's
// to fix, so the host only reports it, and keeps probing until it answers;
// settings.webhooks.probe false turns its probe off, for a route the
// operator watches itself. A forwarder in front of the listener is
// forwarder.go's.

// TunnelOptions select webhook exposure.
type TunnelOptions struct {
	// Kind is a tunnel type a package declares, or static for PublicURL
	// ("" with PublicURL means static).
	Kind string
	// Config is the tunnel's config, opaque to the host: the providing
	// package checks it and runs it as written. Empty means {}.
	Config json.RawMessage
	// PublicURL is a URL the operator already routes to the listener.
	PublicURL string
}

// set says whether any tunnel option is given.
func (t TunnelOptions) set() bool {
	return t.Kind != "" || len(t.Config) > 0 || t.PublicURL != ""
}

type webhookState struct {
	// inflight counts the deliveries being served, which a stop while
	// quiescent waits out, and serving is done once there are none, which
	// any stop waits for (settleAtStop).
	inflight  atomic.Int64
	serving   sync.WaitGroup
	mu        sync.Mutex
	listening string // bound address, "" when reconcile-only
	public    string // current public URL, "" while down or none
	tunnel    string // provider kind
	// listenFrom and tunnelFrom name where the address and tunnel came from:
	// fromFlags or fromSettings ("" for no tunnel).
	listenFrom, tunnelFrom string
	// stored is the settings.webhooks the listener started from; the
	// listener never follows a reload, so doctor flags a change.
	stored config.Webhooks
	// tunnelErr is the code of the run's last failure ("" once it reports
	// a URL), tunnelCause its message; starts and failures count runs.
	tunnelErr, tunnelCause string
	starts, failures       int
	server                 *http.Server
	// options is the tunnel serve runs ("" Kind for none), which the
	// providing package's check sees.
	options TunnelOptions
	// providers are the packages' tunnel types (manifest tunnels).
	providers map[string]extension.TunnelProvider
	// probeToken is the path segment only this daemon's listener answers
	// under probePath; probe checks the public URL with it (probePublic,
	// or a test's).
	probeToken string
	probe      func(ctx context.Context, public, token string) error
	// probed is when a probe through the current public URL last
	// answered; probeFails counts the probes that have failed in a row
	// since, and probeCause says why the last one did.
	probed     time.Time
	probeFails int
	probeCause string
	// delivered is when a request last reached a package's webhook route.
	delivered time.Time
	// noProbe is set when the operator turned the probe of a static public
	// URL off (settings.webhooks.probe).
	noProbe bool
	// forwarder is settings.webhooks.forwarder when the listener started
	// with one; forwarded and forwardRefused count the requests it
	// authenticated and those refused since, forwardLast why the last one
	// was.
	forwarder                 *config.Forwarder
	forwarded, forwardRefused int
	forwardLast               string
	// forwardReported is when a refusal was last logged and recorded;
	// forwardUnreported counts those refused since.
	forwardReported   time.Time
	forwardUnreported int
	// oversized is the requests refused for their size since each mount's
	// last report (oversized.go); oversizedCount counts them all, and
	// oversizedLast is the last one's mount.
	oversized      map[string]*oversized
	oversizedCount int
	oversizedLast  string
}

// address is the listener's current public address, "" while it has none.
func (h *webhookState) address() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.public
}

// staticTunnel is settings.webhooks' tunnel for a public URL the operator
// already routes to the listener (public_url): the host publishes it, and no
// package runs.
const staticTunnel = "static"

// tunnelBackoff is the first wait before a stopped tunnel starts again; it
// doubles to tunnelMaxBackoff and resets once a run reports a URL.
var tunnelBackoff, tunnelMaxBackoff = 5 * time.Second, 5 * time.Minute

// The probe of the public URL: one every tunnelProbeEvery, each given
// tunnelProbeTimeout, and tunnelProbeFailures in a row make the URL
// unreachable. The first probe comes a full interval after the URL does,
// so a new quick tunnel's name has time to resolve.
var (
	tunnelProbeEvery    = time.Minute
	tunnelProbeTimeout  = 15 * time.Second
	tunnelProbeFailures = 3
	// probeTicker paces the probes; tests replace it with a channel they
	// fire themselves.
	probeTicker = func(every time.Duration) (<-chan time.Time, func()) {
		//duty:tunnel_probe
		t := time.NewTicker(every)
		return t.C, t.Stop
	}
)

// probePath is where the listener answers the host's own probe, followed by
// the daemon's token. No package is named ".open-conduit", so it is never a
// package's route.
const probePath = ".open-conduit/probe/"

// addTunnel registers a package's tunnel type.
// setTunnels replaces the tunnel providers with the running packages'.
func (h *webhookState) setTunnels(providers map[string]extension.TunnelProvider) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.providers = providers
}

// tunnelConfig is the provider's config for t: the operator's object as
// written.
func tunnelConfig(t TunnelOptions) domain.Payload {
	data := t.Config
	if len(data) == 0 {
		data = json.RawMessage("{}")
	}
	return domain.Payload{Schema: extension.TunnelConfigSchema, Data: data}
}

// Where the effective listener and tunnel came from, as doctor names them.
const (
	fromFlags    = "serve flags"
	fromSettings = "settings.webhooks"
)

// exposure resolves the listener address and tunnel from the serve flags
// over the stored settings.webhooks. The address and the tunnel override
// separately, and a tunnel flag replaces the whole stored tunnel, so one
// type's stored config never leaks into a run of another.
func exposure(o Options, stored config.Webhooks) (addr, addrFrom string, t TunnelOptions, tunnelFrom string) {
	addr, t = o.WebhookAddr, o.Tunnel
	if addr != "" {
		addrFrom = fromFlags
	} else if stored.Addr != "" {
		addr, addrFrom = stored.Addr, fromSettings
	}
	if t.set() {
		tunnelFrom = fromFlags
	} else if stored.Tunnel != nil || stored.PublicURL != "" {
		t = TunnelOptions{PublicURL: stored.PublicURL}
		if stored.Tunnel != nil {
			t.Kind, t.Config = stored.Tunnel.Provider, stored.Tunnel.Config
		}
		tunnelFrom = fromSettings
	}
	if t.Kind == "" && t.PublicURL != "" {
		t.Kind = staticTunnel
	}
	return addr, addrFrom, t, tunnelFrom
}

// bindError explains a failed webhook listener bind: why it failed, where
// the address came from, and that any free local port works.
func bindError(addr, from string, err error) error {
	var why string
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		why = "the address is already in use"
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		why = "permission denied"
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		why = "the address is not available on this machine"
	default:
		why = err.Error()
	}
	return errors.New("webhook listener: cannot bind " + addr + " (from " + from + "): " + why +
		"; choose another free local port with settings.webhooks.addr or --webhook-addr (for example 127.0.0.1:8788)")
}

// takesWebhooks reports whether this serve has a webhook listener. It is
// asked before startWebhooks binds one, when the first sources register, so
// it answers from what the serve started with (hooks.stored); a listener that
// can't bind ends the serve.
func (d *daemon) takesWebhooks() bool {
	if d.o.NoTunnel {
		return false
	}
	d.hooks.mu.Lock()
	stored := d.hooks.stored
	d.hooks.mu.Unlock()
	addr, _, _, _ := exposure(d.o, stored)
	return addr != ""
}

// losesWebhooks reports whether a webhook sent while this daemon is down is
// lost: it takes them, and no forwarder in front of it holds them until it is
// back (forwarder.go). Like takesWebhooks, it answers from what the serve
// started with.
func (d *daemon) losesWebhooks() bool {
	d.hooks.mu.Lock()
	held := d.hooks.stored.Forwarder != nil
	d.hooks.mu.Unlock()
	return !held && d.takesWebhooks()
}

// startWebhooks binds the listener and starts the tunnel. It returns a stop
// function; with no address in the flags or settings.webhooks, or with
// --no-tunnel, nothing starts.
func (d *daemon) startWebhooks(ctx context.Context, stored config.Webhooks) (func(), error) {
	d.hooks.mu.Lock()
	d.hooks.stored = stored
	d.hooks.mu.Unlock()
	if d.o.NoTunnel {
		return func() {}, nil
	}
	addr, addrFrom, t, tunnelFrom := exposure(d.o, stored)
	if addr == "" {
		if t.Kind != "" {
			return nil, errors.New("webhook listener: a tunnel exposes the webhook listener: add --webhook-addr (for example 127.0.0.1:8787) or settings.webhooks.addr")
		}
		return func() {}, nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, bindError(addr, addrFrom, err)
	}
	token := make([]byte, 16)
	_, _ = rand.Read(token)
	d.hooks.mu.Lock()
	d.hooks.probeToken = hex.EncodeToString(token)
	d.hooks.mu.Unlock()
	srv := &http.Server{Handler: d.webhookHandler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, WriteTimeout: webhookAnswerTimeout, MaxHeaderBytes: 64 << 10}
	d.hooks.mu.Lock()
	d.hooks.forwarder = stored.Forwarder
	d.hooks.listening = ln.Addr().String()
	d.hooks.listenFrom, d.hooks.tunnelFrom = addrFrom, tunnelFrom
	d.hooks.server = srv
	d.hooks.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	d.log.Info("webhook listener serving", "address", ln.Addr().String())
	tctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	if t.Kind != "" {
		w := config.Webhooks{PublicURL: t.PublicURL}
		switch {
		case t.Kind != staticTunnel:
			w.Tunnel = &config.Tunnel{Provider: t.Kind, Config: t.Config}
		case len(t.Config) > 0:
			cancel()
			_ = srv.Close()
			return nil, errors.New("webhook tunnel (from " + tunnelFrom + "): a static public URL takes no tunnel config")
		}
		if problems := w.TunnelProblems(); len(problems) > 0 {
			cancel()
			_ = srv.Close()
			return nil, errors.New("webhook tunnel (from " + tunnelFrom + "): " + problems[0].Message)
		}
		d.hooks.mu.Lock()
		d.hooks.tunnel, d.hooks.options = t.Kind, t
		d.hooks.mu.Unlock()
		if t.Kind == staticTunnel {
			// The operator already routes this URL to the listener: there
			// is nothing to run.
			d.publicURL(t.Kind, t.PublicURL)
			if stored.NoProbe {
				// The operator watches the route; the daemon makes no
				// request through it.
				d.hooks.mu.Lock()
				d.hooks.noProbe = true
				d.hooks.mu.Unlock()
				return stop(cancel, &wg, srv), nil
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				d.watchPublic(tctx, t.Kind, nil, func(string) {})
			}()
			return stop(cancel, &wg, srv), nil
		}
		run := extension.TunnelRun{Addr: ln.Addr().String(), Config: tunnelConfig(t)}
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.superviseTunnel(tctx, t.Kind, run)
		}()
	}
	return stop(cancel, &wg, srv), nil
}

// stop ends the tunnel's run, then shuts the listener down.
func stop(cancel context.CancelFunc, wg *sync.WaitGroup, srv *http.Server) func() {
	return func() {
		cancel()
		wg.Wait()
		shutdown, done := context.WithTimeout(context.Background(), 3*time.Second)
		defer done()
		_ = srv.Shutdown(shutdown)
	}
}

// superviseTunnel keeps the tunnel of type kind running until ctx ends: it
// starts the provider's run, takes each URL it reports, and when the run
// stops records the failure and starts it again after a growing wait. A
// config the provider refuses, or a type no package provides, is not
// started again: doctor's webhooks check says why. A type whose package
// failed to start is waited for as a tunnel that stopped is.
func (d *daemon) superviseTunnel(ctx context.Context, kind string, run extension.TunnelRun) {
	backoff := tunnelBackoff
	for {
		d.hooks.mu.Lock()
		p := d.hooks.providers[kind]
		if p != nil {
			d.hooks.starts++
		}
		d.hooks.mu.Unlock()
		var err error
		var reported, answered atomic.Bool
		var unreachable atomic.Pointer[string]
		if p == nil {
			err = errors.New("no installed or bundled package provides tunnel type " + kind)
		} else {
			d.log.Info("tunnel started", "provider", kind, "listener", run.Addr)
			// The run lasts until its URL stops answering the host's
			// probe, too: the provider's process may still be running.
			rctx, end := context.WithCancel(ctx)
			watched := make(chan struct{})
			go func() {
				defer close(watched)
				d.watchPublic(rctx, kind, &answered, func(cause string) {
					unreachable.Store(&cause)
					end()
				})
			}()
			err = p.Run(rctx, run, func(u string) {
				if u != "" {
					reported.Store(true)
				}
				d.publicURL(kind, u)
			})
			end()
			<-watched
		}
		d.publicURL(kind, "")
		if ctx.Err() != nil {
			return
		}
		cause := unreachable.Load()
		// A run whose URL never answered doesn't reset the wait, so a
		// machine that can't be reached doesn't restart its tunnel every
		// few minutes for ever.
		if answered.Load() || reported.Load() && cause == nil {
			backoff = tunnelBackoff
		}
		code := "tunnel_failed"
		switch {
		case p == nil && d.tunnelAwaited(kind):
			err = errors.New("the package that provides tunnel type " + kind + " hasn't started yet")
		case p == nil:
			code = "tunnel_unavailable"
		case cause != nil:
			code, err = "tunnel_unreachable", errors.New(*cause)
		case errors.Is(err, extension.ErrTunnelConfig):
			code = "tunnel_invalid"
		case err == nil:
			err = errors.New("the tunnel stopped")
		}
		d.hooks.mu.Lock()
		d.hooks.tunnelErr, d.hooks.tunnelCause = code, err.Error()
		d.hooks.failures++
		d.hooks.mu.Unlock()
		d.report("tunnel", domain.ID(kind), code, err.Error())
		if code != "tunnel_failed" && code != "tunnel_unreachable" {
			d.log.Error("tunnel not started", "provider", kind, "code", code, "cause", err.Error())
			return
		}
		d.log.Warn("tunnel stopped; restarting", "provider", kind, "code", code, "cause", err.Error(), "wait", backoff.String())
		select {
		case <-ctx.Done():
			return
		//duty:tunnel_restart
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, tunnelMaxBackoff)
	}
}

// tunnelAwaited reports whether a package that provides the tunnel type kind
// failed to start and is being tried again.
func (d *daemon) tunnelAwaited(kind string) bool {
	d.external.mu.Lock()
	defer d.external.mu.Unlock()
	for name, a := range d.external.absent {
		if !a.next.IsZero() && slices.ContainsFunc(d.external.found[name].Manifest.Provides.Tunnels, func(t protocol.TunnelDecl) bool { return t.Type == kind }) {
			return true
		}
	}
	return false
}

// publicURL takes a URL the tunnel reported ("" while it is down). A
// change reaches the extensions' next configure through the loop.
func (d *daemon) publicURL(kind, u string) {
	u = strings.TrimRight(u, "/")
	if u != "" && extension.CheckPublicURL(u) != nil {
		// Never point webhooks at it; the wire refuses one already, and
		// this holds for any provider.
		d.log.Warn("tunnel reported an unusable public URL; ignored", "provider", kind)
		return
	}
	d.hooks.mu.Lock()
	changed := d.hooks.public != u
	d.hooks.public = u
	if changed {
		d.hooks.probed, d.hooks.probeFails, d.hooks.probeCause = time.Time{}, 0, ""
	}
	if u != "" {
		d.hooks.tunnelErr, d.hooks.tunnelCause = "", ""
	}
	d.hooks.mu.Unlock()
	if u != "" {
		d.report("tunnel", domain.ID(kind), "")
	}
	if changed {
		d.log.Info("webhook public URL", "provider", kind, "url", u)
		d.poke()
	}
}

// watchPublic probes the public URL every tunnelProbeEvery until ctx ends.
// When tunnelProbeFailures probes in a row have failed it reports the URL
// unreachable and calls dead with why, once until the URL changes or
// answers again; a probe that answers sets answered (when given).
func (d *daemon) watchPublic(ctx context.Context, kind string, answered *atomic.Bool, dead func(cause string)) {
	tick, stop := probeTicker(tunnelProbeEvery)
	defer stop()
	var last string
	fails := 0
	// failingSince is when the current run of failed probes began.
	var failingSince time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
		d.hooks.mu.Lock()
		public, token, probe := d.hooks.public, d.hooks.probeToken, d.hooks.probe
		d.hooks.mu.Unlock()
		if public != last {
			last, fails = public, 0
		}
		if public == "" {
			continue
		}
		if probe == nil {
			probe = probePublic
		}
		pctx, cancel := context.WithTimeout(ctx, tunnelProbeTimeout)
		err := probe(pctx, public, token)
		cancel()
		if ctx.Err() != nil {
			return
		}
		d.hooks.mu.Lock()
		current := d.hooks.public == public
		delivered := d.hooks.delivered
		if current && err == nil {
			d.hooks.probed, d.hooks.probeFails, d.hooks.probeCause = d.now(), 0, ""
		} else if current {
			d.hooks.probeFails, d.hooks.probeCause = fails+1, err.Error()
		}
		d.hooks.mu.Unlock()
		if !current {
			continue
		}
		if err == nil {
			if answered != nil {
				answered.Store(true)
			}
			if fails >= tunnelProbeFailures {
				d.log.Info("webhook public URL answering again", "provider", kind, "url", public)
				d.report("tunnel", domain.ID(kind), "")
				d.capture(ctx, "webhooks.public_url_answering", map[string]any{"provider": kind, "url": public})
			}
			fails = 0
			continue
		}
		if fails == 0 {
			failingSince = d.now()
		}
		fails++
		if fails != tunnelProbeFailures {
			continue
		}
		if !delivered.Before(failingSince) {
			// A delivery reached a route while the probes were failing,
			// so the path works and the probe is what fails (this
			// machine's DNS or egress, say). Restarting would only lose
			// deliveries, so start counting again.
			d.log.Info("webhook probe failing while deliveries arrive; not treated as unreachable", "provider", kind, "url", public, "cause", err.Error())
			fails = 0
			continue
		}
		cause := "public URL " + public + " is not answering: " + strconv.Itoa(fails) + " probes in a row failed (last: " + err.Error() + ")"
		attrs := []any{"provider", kind, "url", public, "probes", fails, "cause", err.Error()}
		if kind != staticTunnel {
			attrs = append(attrs, "action", "restarting the tunnel")
		}
		d.log.Warn("webhook public URL unreachable", attrs...)
		d.report("tunnel", domain.ID(kind), "tunnel_unreachable", cause)
		dead(cause)
		d.capture(ctx, "webhooks.public_url_unreachable", map[string]any{"provider": kind, "url": public, "probes": fails, "cause": err.Error()})
	}
}

// probeClient sends the host's probes; a redirect is an answer from
// somewhere else, so it is never followed.
var probeClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// probePublic requests probePath with token through public and succeeds
// only when this daemon's listener answered it.
func probePublic(ctx context.Context, public, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, public+"/"+probePath+token, nil)
	if err != nil {
		return err
	}
	resp, err := probeClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return errors.New("no answer within " + tunnelProbeTimeout.String())
		}
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("answered %d", resp.StatusCode)
	}
	if string(body) != token {
		return errors.New("answered, but not from this daemon's webhook listener")
	}
	return nil
}

// captureTimeout bounds a telemetry event's capture, since every sink is a
// package that may be slow when the network is in trouble.
const captureTimeout = 2 * time.Second

// capture records a host telemetry event about the machine. It outlives
// ctx (the watch that records an outage has just ended it) but never
// takes longer than captureTimeout.
func (d *daemon) capture(ctx context.Context, name string, props map[string]any) {
	if d.telemetry.primary == nil {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), captureTimeout)
	defer cancel()
	_ = d.telemetry.Capture(cctx, "", name, d.now(), props)
}

// webhookHandler serves only the registered routes listed above, and the
// host's own probe. Behind a forwarder (forwarder.go) a request must carry
// its MAC before any route is looked up; either way the package gets the
// request with its receipt (extension.WebhookReceipt).
func (d *daemon) webhookHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w = &answerWriter{ResponseWriter: w}
		// A superseded instance can persist nothing, so it must not
		// acknowledge a delivery or answer for the public URL. The sender's
		// retry or the next reconcile reaches the holder.
		if d.health.superseded.Load() {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "this instance no longer holds the state", http.StatusServiceUnavailable)
			return
		}
		// A daemon stopping while quiescent takes nothing more: the
		// sender's retry reaches it after its next start. The count comes
		// first, so the stop either sees this delivery or it sees the stop.
		d.hooks.inflight.Add(1)
		d.hooks.serving.Add(1)
		defer d.hooks.serving.Done()
		defer d.hooks.inflight.Add(-1)
		if d.health.stopped.Load() {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "this instance is stopping", http.StatusServiceUnavailable)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/")
		d.hooks.mu.Lock()
		token, forwarder := d.hooks.probeToken, d.hooks.forwarder
		d.hooks.mu.Unlock()
		if token != "" && r.Method == http.MethodGet && name == probePath+token {
			w.Header().Set("Cache-Control", "no-store")
			_, _ = io.WriteString(w, token)
			return
		}
		receipt, ok := d.receive(w, r, forwarder)
		if !ok {
			return
		}
		r = r.WithContext(extension.WithWebhookReceipt(r.Context(), receipt))
		if h := d.packageWebhook(name); h != nil {
			d.hooks.mu.Lock()
			d.hooks.delivered = d.now()
			d.hooks.mu.Unlock()
			defer d.requestServed()
			h.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
}

// webhookCheck reports the listener and tunnel; each extension's check
// lists its own entries' routes and hooks.
func (d *daemon) webhookCheck(context.Context) (check runtime.Check) {
	d.hooks.mu.Lock()
	listening, public, kind, terr, cause := d.hooks.listening, d.hooks.public, d.hooks.tunnel, d.hooks.tunnelErr, d.hooks.tunnelCause
	starts, failures := d.hooks.starts, d.hooks.failures
	probed, probeFails, probeCause, delivered := d.hooks.probed, d.hooks.probeFails, d.hooks.probeCause, d.hooks.delivered
	listenFrom, tunnelFrom, stored := d.hooks.listenFrom, d.hooks.tunnelFrom, d.hooks.stored
	noProbe, forwarder, forwarded, refused, refusedLast := d.hooks.noProbe, d.hooks.forwarder, d.hooks.forwarded, d.hooks.forwardRefused, d.hooks.forwardLast
	oversizedCount, oversizedLast := d.hooks.oversizedCount, d.hooks.oversizedLast
	d.hooks.mu.Unlock()
	check = runtime.Check{Name: "webhooks", Status: runtime.CheckOK, Code: "listening"}
	var current *config.Snapshot
	if d.configs != nil {
		current, _ = d.configs.Current()
	}
	if current != nil && !current.Settings.Webhooks.Equal(stored) {
		defer func() {
			check.Status, check.Code = runtime.CheckWarn, "restart_required"
			check.Detail += "; settings.webhooks changed since serve started: restart serve to use it"
		}()
	}

	if listening == "" {
		why, fix := "", "; store settings.webhooks (or start serve with --webhook-addr) to add webhooks"
		if d.o.NoTunnel {
			why, fix = " (serve --no-tunnel)", ""
		}
		check.Status, check.Code, check.Detail = runtime.CheckInfo, "reconcile_only", "no webhook listener"+why+": events arrive when each source is reconciled, as often as reconcile_lag lists; settings.reconcile_seconds or an entry's own interval changes that"+fix
		return check
	}
	check.Detail = "listener " + listening + " (from " + listenFrom + ")"
	switch {
	case kind == "":
		check.Detail += "; no tunnel (forward a public URL to the listener, or set settings.webhooks.tunnel)"
	case terr != "":
		check.Status, check.Code = runtime.CheckWarn, terr
		check.Detail += "; tunnel " + kind + " (from " + tunnelFrom + ") stopped: " + cause
		switch terr {
		case "tunnel_failed", "tunnel_unreachable":
			check.Detail += "; restarting (" + strconv.Itoa(failures) + " stopped of " + strconv.Itoa(starts) + " started)"
		case "tunnel_unavailable":
			check.Status = runtime.CheckFail
			check.Detail += "; install a package that provides it (open-conduit extension list)"
		case "tunnel_invalid":
			check.Status = runtime.CheckFail
			check.Detail += "; fix settings.webhooks (or the serve flags) and restart serve"
		}
	case public == "":
		check.Status, check.Code = runtime.CheckWarn, "tunnel_down"
		check.Detail += "; tunnel " + kind + " (from " + tunnelFrom + ") has no public URL yet"
	default:
		check.Detail += "; public " + public + " (" + kind + ", from " + tunnelFrom + ")"
		switch {
		case noProbe:
			check.Detail += "; not probed (settings.webhooks.probe is false)"
		case probeFails >= tunnelProbeFailures:
			check.Status, check.Code = runtime.CheckWarn, "tunnel_unreachable"
			check.Detail += "; not answering: the last " + strconv.Itoa(probeFails) + " probes through it failed (" + probeCause + "), so webhooks are not arriving"
			if kind == staticTunnel {
				check.Detail += "; check what routes it to the listener"
			} else {
				check.Detail += "; restarting the tunnel"
			}
		case probeFails > 0:
			check.Detail += "; the last probe through it failed (" + probeCause + ")"
		case !probed.IsZero():
			check.Detail += "; answered a probe at " + probed.UTC().Format(time.RFC3339)
		default:
			check.Detail += "; not probed yet"
		}
	}
	if forwarder != nil {
		check.Detail += "; only forwarder " + forwarder.Name + " is accepted (" + strconv.Itoa(forwarded) + " forwarded, " + strconv.Itoa(refused) + " refused"
		if refused > 0 {
			check.Detail += ", last for " + refusedLast
		}
		check.Detail += ")"
	}
	if oversizedCount > 0 {
		check.Detail += "; " + strconv.Itoa(oversizedCount) + " refused as too large, last to " + oversizedLast
	}
	if delivered.IsZero() {
		check.Detail += "; no deliveries since serve started"
	} else {
		check.Detail += "; last delivery " + delivered.UTC().Format(time.RFC3339)
	}
	sort.Strings(check.Items)
	return check
}
