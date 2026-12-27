package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/open-conduit/open-conduit/internal/cli/upgrade"
)

// Updates checks for releases (an *upgrade.Updater). Installing one is
// the daemon's (Source.InstallRelease), which checks the admin role and
// records it in the operator trail.
type Updates interface {
	// Cached is the last release found, never waiting on the network.
	Cached() (upgrade.Release, bool)
	// Latest asks for the latest release now.
	Latest(ctx context.Context) (upgrade.Release, error)
	// Homebrew says whether brew owns the install.
	Homebrew() bool
}

// Service is the background service the daemon may run under (a
// *cli.ServiceControl).
type Service interface {
	Running() bool
	// Restart restarts it on the installed binary; it may stop this process.
	Restart() error
}

// installTimeout bounds the daemon's downloading and installing a release.
const installTimeout = 5 * time.Minute

// updateView is the update page.
type updateView struct {
	Running    string
	Latest     upgrade.Release
	Newer      bool
	Homebrew   bool
	Brew       string
	CheckErr   string
	Restarting string
	// FirstStart is what the release's first start does that takes a while.
	FirstStart string
	// Manual says nothing restarts the daemon here: no service runs it.
	Manual bool
	// Note is what an update came to when its own answer was lost.
	Note string
}

// updating is the update this view has under way, and what the last one
// came to when nobody was left to tell.
type updating struct {
	// installing counts the installs asked for and not yet answered.
	installing int
	// restarting is the version the service was asked to restart on, until
	// the daemon runs it.
	restarting string
	// outcome is for the next update page: a restart that couldn't be asked
	// for, or an install whose answer reached nobody.
	outcome *flashNote
}

// updateStatus is what the update page's script (static/update.js) reads.
// The page stays open through the restart and asks for this until it is
// over, because a page loaded meanwhile would be the browser's error, or
// that of the reverse proxy in front of the view.
type updateStatus struct {
	// Running is the daemon's version, empty while it doesn't answer.
	Running string `json:"running"`
	// State is "installing", "restarting" or, with nothing under way, empty.
	State string `json:"state"`
}

// wantsJSON says r is a script's, which reads the answer rather than
// showing it as a page.
func wantsJSON(r *http.Request) bool { return r.URL.Query().Get("format") == "json" }

// answerUpdate sends st whole, so a restart that follows can't cut it short.
func answerUpdate(w http.ResponseWriter, st updateStatus) {
	b, _ := json.Marshal(st)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	_, _ = w.Write(b)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// updateStatus is the update under way, given the version the daemon runs.
func (s *Server) updateStatus(running string) updateStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if running != "" && running == s.updating.restarting {
		s.updating.restarting = ""
	}
	st := updateStatus{Running: running}
	switch {
	case s.updating.restarting != "":
		st.State = "restarting"
	case s.updating.installing > 0:
		st.State = "installing"
	}
	return st
}

// available is the release the status line offers, when the daemon runs
// an older one.
func (s *Server) available(running string) *upgrade.Release {
	if s.opts.Updates == nil {
		return nil
	}
	r, ok := s.opts.Updates.Cached()
	if !ok || !upgrade.Newer(running, r.Version) {
		return nil
	}
	return &r
}

// updatePage shows the running and latest versions and, when a newer
// release is out, how to install it. With updates off there is no update
// page.
func (s *Server) updatePage(w http.ResponseWriter, r *http.Request) {
	if s.opts.Updates == nil {
		http.Error(w, "this view has updates off", http.StatusNotFound)
		return
	}
	p := &page{Title: "Update", Tab: "status"}
	v := updateView{Brew: upgrade.BrewCommand, Restarting: r.URL.Query().Get("restarting")}
	ctx, cancel := call(r)
	defer cancel()
	if h, err := s.src.Health(ctx); err == nil {
		v.Running = h.Version
	}
	if wantsJSON(r) {
		answerUpdate(w, s.updateStatus(v.Running))
		return
	}
	rel, err := s.opts.Updates.Latest(ctx)
	if err != nil {
		v.CheckErr = errText(err)
	}
	v.Latest, v.Homebrew = rel, s.opts.Updates.Homebrew()
	v.Newer = upgrade.Newer(v.Running, rel.Version)
	if v.Newer && s.opts.FirstStart != nil {
		v.FirstStart = s.opts.FirstStart(ctx, rel)
	}
	v.Manual = s.opts.Service == nil || !s.opts.Service.Running()
	if v.Restarting != "" && v.Running == v.Restarting {
		v.Restarting = ""
	}
	s.mu.Lock()
	if o := s.updating.outcome; o != nil {
		s.updating.outcome, v.Restarting = nil, ""
		if o.Err {
			p.Err = o.Text
		} else {
			v.Note = o.Text
		}
	}
	s.mu.Unlock()
	s.render(w, r, "update", p, v)
}

// update asks the daemon to install the release the page offered, as the
// person signed in, and restarts the background service after answering,
// since the restart may stop this process. The daemon refuses anyone
// without the admin role, and a page that offered a release that is no
// longer the latest.
//
// Once asked for, the update is seen through even if the request is not: a
// reverse proxy may give up on it long before a slow download ends.
func (s *Server) update(w http.ResponseWriter, r *http.Request) {
	if s.opts.Updates == nil {
		http.Error(w, "this view has updates off", http.StatusNotFound)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), installTimeout)
	defer cancel()
	s.mu.Lock()
	s.updating.installing++
	s.updating.outcome = nil
	s.mu.Unlock()
	rel, err := s.src.InstallRelease(ctx, r.PostFormValue("version"), s.opts.NewKey())
	// over is what the update came to when nothing restarts.
	var over *flashNote
	switch {
	case err != nil:
		over = &flashNote{Text: "Update failed: " + errText(err), Err: true}
	case s.opts.Service == nil || !s.opts.Service.Running():
		how := "Restart open-conduit serve to run it."
		if s.opts.NoShell {
			how = "The daemon runs it once it restarts."
		}
		over = &flashNote{Text: "Installed " + rel.Version + ". " + how}
	}
	s.mu.Lock()
	s.updating.installing--
	if over == nil {
		s.updating.restarting = rel.Version
	} else if r.Context().Err() != nil {
		// The request has gone, so its answer would reach nobody.
		s.updating.outcome = over
	}
	s.mu.Unlock()
	if over != nil {
		flashWith(w, *over)
		if wantsJSON(r) {
			answerUpdate(w, updateStatus{})
		} else {
			http.Redirect(w, r, "/update", http.StatusSeeOther)
		}
		return
	}
	if wantsJSON(r) {
		answerUpdate(w, updateStatus{State: "restarting"})
	} else {
		http.Redirect(w, r, "/update?restarting="+rel.Version, http.StatusSeeOther)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	svc := s.opts.Service
	go func() {
		if err := svc.Restart(); err != nil {
			s.restartFailed(err)
		}
	}()
}

// restartFailed is called when a restart couldn't be asked for; the page
// keeps saying it is restarting until the daemon reports the new version,
// so it is noted for the next page instead.
func (s *Server) restartFailed(err error) {
	text := "Restarting the service failed: " + errText(err) + "."
	if !s.opts.NoShell {
		text += " Run open-conduit service stop, then open-conduit service start."
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updating.restarting, s.updating.outcome = "", &flashNote{Text: text, Err: true}
}
