package web

import (
	"cmp"
	"context"
	"errors"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
)

// LogTail bounds how much of an output the view fetches.
const LogTail = 64 << 10

// page is what every page template gets: the shell's status line and
// counts as well as the page's own title and errors.
type page struct {
	Title string
	Nav   string
	CSRF  string
	// SignOut offers signing out every browser, which only the view's own
	// sign-in has: behind a sign-in proxy, the proxy signs people out.
	SignOut  bool
	Back     string
	Flash    *flashNote
	FlashErr bool
	Err      string
	// Status is the page's HTTP status when it isn't 200.
	Status int
	// Down says the daemon did not answer: the page shows the steps to
	// bring it back instead of its content.
	Down     bool
	Health   *client.Health
	Bar      *statusBar
	NeedsYou int
	// Update is a newer release than the daemon runs, when one is out.
	Update *upgrade.Release
	// Pages are the pages extensions contribute, for the navigation.
	Pages []navPage
	// Name names the deployment and PortalURL, labelled PortalLabel,
	// links back to the portal in front of the view (Options.Name).
	Name, PortalURL, PortalLabel string
	// ThemeDomain is the domain the theme choice is shared over, for
	// theme.js (Options.ThemeDomain).
	ThemeDomain string
	// BarScript draws the host's bar (Options.BarScript). Tab is the
	// page's own among GroupTabs, when it is in that group.
	BarScript, Tab string
}

// ConfigPage is the first extension page that can change configuration, nil
// when none can: what a page links to for a change, never just any
// extension's page.
func (p *page) ConfigPage() *navPage {
	for i := range p.Pages {
		if p.Pages[i].Config {
			return &p.Pages[i]
		}
	}
	return nil
}

// Here is the name of the navigation item the page is under, which the
// narrow screen's menu shows; a page under none goes by its own title.
func (p *page) Here() string {
	switch p.Nav {
	case "runs":
		return "Work"
	case "attention":
		return "Needs you"
	case "spend":
		return "Spend"
	case "config":
		return "Configuration"
	case "admin":
		return "Admin"
	}
	for _, x := range p.Pages {
		if p.Nav == "page:"+x.ID {
			return x.Title
		}
	}
	return p.Title
}

// pageNames are the page templates; each is parsed with the shared ones.
var pageNames = []string{"terminal", "fresh", "view", "config", "page", "output", "confirm", "update", "admin", "start", "status", "spend"}

// shared are the templates every page can use.
var shared = []string{"templates/layout.html", "templates/panels.html", "templates/conversation.html", "templates/actions.html"}

func (s *Server) parse() error {
	now := func() time.Time { return s.opts.Now() }
	funcs := template.FuncMap{
		"ago":      func(ts string) string { return ago(ts, now()) },
		"plural":   plural,
		"markdown": markdown,
		"size":     size,
		"mark":     markSVG,
		"viewJSON": viewJSON,
		"since":    func(t time.Time) string { return since(t, now()) },
		"at":       func(t time.Time) string { return clockTime(t, now()) },
		"poolName": poolName,
		// shell says whether to suggest commands (Options.NoShell).
		"shell":       func() bool { return !s.opts.NoShell },
		"source":      s.sources(context.Background()).label,
		"now":         now,
		"maxOpening":  func() int { return extension.MaxActionOpening },
		"pageHref":    pageHref,
		"sessionHref": sessionHref,
	}
	for k, v := range actionFuncs {
		funcs[k] = v
	}
	for k, f := range workFuncs {
		funcs[k] = f
	}
	s.pages = map[string]*template.Template{}
	for _, name := range pageNames {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(assets, append(shared, "templates/"+name+".html")...)
		if err != nil {
			return err
		}
		s.pages[name] = t
	}
	return nil
}

// template is the page's template for drawing r: a copy whose "source"
// calls the daemon under r's context, so they act for the person
// r is for and stop with it. The parsed templates are only ever copied,
// never executed (html/template copies only one that hasn't run).
func (s *Server) template(name string, r *http.Request) *template.Template {
	t, err := s.pages[name].Clone()
	if err != nil {
		panic("web: page template " + name + " executed: " + err.Error())
	}
	return t.Funcs(template.FuncMap{"source": s.sources(r.Context()).label})
}

// render draws a page in the shell. The status line reads the daemon's
// health and slots; when the daemon does not answer, the page is the
// unreachable page with status 502.
func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, p *page, data any) {
	p.CSRF, p.Back = s.formToken(r), r.URL.RequestURI()
	p.SignOut = s.opts.SubjectHeader == ""
	p.Name, p.PortalURL, p.PortalLabel = s.opts.Name, s.opts.PortalURL, s.opts.PortalLabel
	p.ThemeDomain = s.opts.ThemeDomain
	p.BarScript = s.opts.BarScript
	p.Flash, p.FlashErr = takeFlash(w, r)
	s.shell(r.Context(), p)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if p.Down {
		w.WriteHeader(http.StatusBadGateway)
	} else if p.Status != 0 {
		w.WriteHeader(p.Status)
	}
	if err := s.template(name, r).Execute(w, map[string]any{"Page": p, "Data": data}); err != nil {
		http.Error(w, "render failed", http.StatusInternalServerError)
	}
}

// shell fills in the status line and the Needs you count.
func (s *Server) shell(ctx context.Context, p *page) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	h, bar, err := s.status(ctx)
	if err != nil {
		p.Down = true
		if p.Err == "" {
			p.Err = errText(err)
		}
		return
	}
	p.Health, p.Bar = &h, bar
	p.Update = s.available(h.Version)
	if p.NeedsYou == 0 {
		p.NeedsYou = s.needsYou(ctx)
	}
	p.Pages = s.navPages(ctx)
}

// statusBar is what the status bar says of the daemon.
type statusBar struct {
	Ready      bool       `json:"ready"`
	Daemon     string     `json:"daemon"`
	Generation string     `json:"generation"`
	Slots      []slotsBar `json:"slots,omitempty"`
}

// slotsBar is one capacity pool: "agent slots 1/2 · 3 waiting", with InUse
// apart from the Rest after it.
type slotsBar struct {
	Pool    string `json:"pool"`
	Setting string `json:"-"`
	InUse   int    `json:"in_use"`
	Rest    string `json:"rest"`
}

// status reads the status bar: the daemon's health and its slots.
func (s *Server) status(ctx context.Context) (client.Health, *statusBar, error) {
	h, err := s.src.Health(ctx)
	if err != nil {
		return h, nil, err
	}
	b := &statusBar{Ready: h.State == "ready", Daemon: "daemon " + h.State + " · v" + h.Version, Generation: "generation " + cmp.Or(h.ConfigGeneration, "—")}
	if c, err := s.src.Capacity(ctx); err == nil {
		for _, p := range c.Pools {
			rest := "/∞"
			if p.Limit > 0 {
				rest = "/" + itoa(p.Limit)
			}
			if p.Waiting > 0 {
				rest += " · " + itoa(p.Waiting) + " waiting"
			}
			b.Slots = append(b.Slots, slotsBar{Pool: p.Name, Setting: p.Setting, InUse: p.InUse, Rest: rest})
		}
	}
	return h, b, nil
}

// poolName is a capacity pool's name on the status line.
func poolName(name string) string {
	if name == "agents" {
		return "agent"
	}
	return strings.TrimSuffix(name, "s")
}

func call(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), callTimeout)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func actionsErr(err error) string {
	if tooOld(err) {
		return "this daemon does not offer actions; upgrade it to answer and claim from here"
	}
	return errText(err)
}

// tooOld reports a daemon without the route asked for.
func tooOld(err error) bool {
	var e *client.Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound && e.Code == "not_found"
}

func statusOf(err error) int {
	var e *client.Error
	if errors.As(err, &e) && e.Status >= 400 {
		return e.Status
	}
	return http.StatusBadGateway
}

func back(r *http.Request) string {
	b := r.PostFormValue("back")
	if !strings.HasPrefix(b, "/") || strings.HasPrefix(b, "//") || strings.HasPrefix(b, "/\\") {
		return "/"
	}
	return b
}

func (s *Server) done(w http.ResponseWriter, r *http.Request, text string, err error) {
	if err != nil {
		flash(w, errText(err), true)
	} else {
		flash(w, text, false)
	}
	http.Redirect(w, r, back(r), http.StatusSeeOther)
}

const reason = "operator (web)"

// workControl runs one control against the Work's current revision.
