package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-conduit/open-conduit/protocol"
	"github.com/open-conduit/open-conduit/storage"
)

// GitHub sends a webhook once. One that finds the daemon stopped, or is lost
// on its way in, leaves no trace here, but GitHub keeps every try to deliver
// to a repository's hook for three days and sends one again when asked. So
// the webhooks task reads the tries made to each entry's own hook and has
// each event that never got through sent again, once: GitHub's list says
// which were, whoever asked. A delivery sent again keeps its GUID, so one
// that had arrived after all is a duplicate here and adds nothing.
//
// Only a repository's webhook is read. The one webhook of an App or an
// organisation (a connection's) has a list of its own, which nothing here
// asks for.

const (
	// redeliverBack is how far back a hook is read the first time.
	redeliverBack = time.Hour
	// redeliverOverlap is how much of what was read is read again: a try is
	// listed once it ends, so one that timed out can turn up behind others
	// that began after it.
	redeliverOverlap = time.Minute
	// deliveryPages bounds one read, of 100 tries each.
	deliveryPages = 10
	// deliveriesKept is how long GitHub keeps a try and can repeat it.
	deliveriesKept = 72 * time.Hour
	// At most redeliverBatch are asked for in one pass over every hook, and
	// passes are redeliverPace apart, so that making up for a long outage
	// stays well within what GitHub lets a token write in a minute.
	redeliverBatch = 30
	redeliverPace  = time.Minute
	// redeliverTries is how often a request GitHub fails to answer is made
	// before its delivery is given up, and how many refusals in a row say the
	// token may not ask at all.
	redeliverTries = 3
	// ownHookEvery is how often a hook the operator looks after is read. The
	// extension does nothing else for it, so the task names no time for it
	// (recoveryDue), and it never wakes a stopped daemon: the host runs the
	// task by protocol.MaxTaskSleep, which finds it due.
	ownHookEvery = protocol.MaxTaskSleep - 5*time.Minute
)

// The codes of a hook whose failed deliveries aren't looked for.
const (
	codeHookDenied   = "hook_permission_denied" // CallCode's
	codeHookNotFound = "hook_not_found"
)

// hookTry is one try GitHub made to deliver an event to a hook. Another try
// at the same event has the same GUID.
type hookTry struct {
	ID    int64     `json:"id"`
	GUID  string    `json:"guid"`
	At    time.Time `json:"delivered_at"`
	Again bool      `json:"redelivery"`
	// Code is what the hook's URL answered; GitHub doesn't document what it
	// is for a try that got no answer.
	Code  int    `json:"status_code"`
	Event string `json:"event"`
	// asked counts the requests to repeat it that GitHub didn't answer.
	asked int
}

func (t hookTry) through() bool { return t.Code >= 200 && t.Code < 300 }

// final reports an answer of the webhook route (RoutedHandler) that another
// try would get too: the delivery is malformed, too large, for no configured
// entry or invalid. A refused signature isn't one, as the secret may have been
// put right since.
func (t hookTry) final() bool {
	switch t.Code {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusMisdirectedRequest, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// answered reports a try the webhook route dealt with one way or the other, so
// the hook's URL reaches the daemon. One refused for its signature doesn't
// count: the next would be too.
func (t hookTry) answered() bool { return t.through() || t.final() }

// lostTries are the tries, of those given newest first, whose event never got
// through and hasn't been sent again, oldest first.
func lostTries(tries []hookTry) []hookTry {
	done := map[string]bool{}
	for _, t := range tries {
		if t.Again || t.through() || t.final() || t.Event == "ping" {
			done[t.GUID] = true
		}
	}
	var lost []hookTry
	for _, t := range slices.Backward(tries) {
		if !done[t.GUID] {
			done[t.GUID] = true
			lost = append(lost, t)
		}
	}
	return lost
}

// hookTries reads the tries to deliver to a hook since then, newest first.
// all is false when there were more than deliveryPages hold.
func (c *Client) hookTries(ctx context.Context, repo, hook string, since time.Time) (tries []hookTry, all bool, err error) {
	path := repoPath(repo, "/hooks/%s/deliveries?per_page=100", url.PathEscape(hook))
	cursor := ""
	for range deliveryPages {
		var page []hookTry
		res, err := c.call(ctx, false, repo, http.MethodGet, path+cursor, nil, &page)
		if err != nil {
			return nil, false, err
		}
		for _, t := range page {
			if t.At.Before(since) {
				return tries, true, nil
			}
			tries = append(tries, t)
		}
		next := nextLink.FindStringSubmatch(res.Header.Get("Link"))
		if next == nil {
			return tries, true, nil
		}
		// Only the cursor is taken from the link, so the token goes nowhere
		// but the connection's own API.
		u, err := url.Parse(next[1])
		if err != nil || u.Query().Get("cursor") == "" {
			return nil, false, fmt.Errorf("%w: the next page of a hook's deliveries", errUnreadable)
		}
		cursor = "&cursor=" + url.QueryEscape(u.Query().Get("cursor"))
	}
	return tries, false, nil
}

// redeliver has GitHub make a try again. It needs hook administration, as
// EnsureWebhook does.
func (c *Client) redeliver(ctx context.Context, repo, hook string, try int64) error {
	_, err := c.call(ctx, false, repo, http.MethodPost, repoPath(repo, "/hooks/%s/deliveries/%d/attempts", url.PathEscape(hook), try), nil, nil)
	return err
}

// hookAt is the ID of the repository's active webhook for url, "" when it has
// none.
func (c *Client) hookAt(ctx context.Context, repo, url string) (string, error) {
	hooks, err := all[rawHook](ctx, c, repo, repoPath(repo, "/hooks"))
	if err != nil {
		return "", err
	}
	for _, h := range hooks {
		if h.Active && h.Config.URL == url {
			return strconv.FormatInt(h.ID, 10), nil
		}
	}
	return "", nil
}

// recovery is how far the deliveries GitHub couldn't make to an entry's hook
// have been made up for. Only the webhooks task changes one, under the
// registry's lock, for doctor to read.
type recovery struct {
	hook string // its ID, "" while it isn't known
	// since is where the next read begins, by GitHub's clock, and saved what
	// the store has of it. The store learns of it once everything before it
	// has been sent again, so a restart part way goes over the rest.
	since, saved time.Time
	// lost are to be sent again, oldest first. asked are the GUIDs that have
	// been, and when, for as long as GitHub's list might not show it yet.
	lost  []hookTry
	asked map[string]time.Time
	// tested says the hook has been sent a ping, since its newest try failed.
	tested bool
	// next is when to read the hook, and timed that the task is to run by
	// then rather than whenever it next does.
	next  time.Time
	timed bool
	// refused counts the requests to repeat a try refused in a row, and
	// barred says there were enough to take it that the token may not ask.
	refused int
	barred  bool
	// code is why failed deliveries can't be looked for, "" when they can.
	code string
	sent int
	last time.Time
}

// recoverDeliveries looks for what GitHub couldn't deliver to each entry's own
// hook, and has it sent again. A dry run asks GitHub for nothing.
func (x *Extension) recoverDeliveries(ctx context.Context, public string) {
	r := x.own
	for _, e := range x.list() {
		s := e.ingress.Settings()
		r.mu.Lock()
		shared, st, rec := e.shared, r.hooks[s.Namespace], r.recoveries[s.Namespace]
		hook := ""
		if st != nil && st.code == "ok" {
			hook = st.id
		}
		r.mu.Unlock()
		if s.WebhookSecret == "" || shared || x.svc().DryRun || s.Projection.DryRun || s.ManageWebhook && hook == "" {
			continue
		}
		if rec == nil || s.ManageWebhook && rec.hook != hook {
			// A hook just written has been sent a ping, which says whether
			// its URL answers.
			rec = &recovery{hook: hook, next: x.now().Add(hookPingWait), timed: true}
			r.mu.Lock()
			r.recoveries[s.Namespace] = rec
			r.mu.Unlock()
			continue
		}
		if ctx.Err() == nil && len(rec.lost) == 0 && !x.now().Before(rec.next) {
			if at := e.client.spareFrom(ctx, s.Repo); !at.IsZero() {
				r.mu.Lock()
				rec.next = at // GitHub keeps them for longer than any limit lasts
				r.mu.Unlock()
				continue
			}
			x.findLost(ctx, e, rec, public+"/"+e.name)
		}
	}
	x.sendAgain(ctx)
}

// findLost reads the tries made to an entry's hook since the last read, and
// notes those to be made again. An event is sent again only once, so while the
// newest try failed, and the URL may still reach nobody, a ping tells first.
func (x *Extension) findLost(ctx context.Context, e *entry, rec *recovery, target string) {
	r, s := x.own, e.ingress.Settings()
	ctx, cancel := context.WithTimeout(ctx, hookCallTimeout)
	defer cancel()
	hook, tries, all, err := x.readTries(ctx, e, rec, target)
	var lost []hookTry
	for _, t := range lostTries(tries) {
		if _, on := rec.asked[t.GUID]; !on {
			lost = append(lost, t)
		}
	}
	unsure := err == nil && len(lost) > 0 && !tries[0].answered()
	ping := unsure && !rec.tested
	if ping {
		err = e.client.PingWebhook(ctx, s.Repo, hook)
	}
	if err != nil {
		x.log().Warn("github deliveries that failed not looked for", "name", e.name, "code", CallCode(err))
	} else if !all && !unsure && hook != "" {
		x.log().Warn("github deliveries that failed before those read aren't sent again: there are too many", "name", e.name, "read", len(tries))
	}
	now := x.now()
	r.mu.Lock()
	rec.tested, rec.code = ping && err == nil, ""
	rec.next, rec.timed = now.Add(hookCheckEvery), true
	if !s.ManageWebhook {
		rec.next, rec.timed = now.Add(ownHookEvery), false
	}
	switch {
	case err != nil:
		rec.code = CallCode(err)
		if IsStatus(err, http.StatusNotFound) && rec.hook != "" && !s.ManageWebhook {
			// Gone, perhaps for another: the next read finds which.
			rec.hook, rec.next, rec.timed = "", now.Add(hookPingWait), true
		} else if rec.code == codeHookDenied {
			rec.next, rec.timed = now.Add(ownHookEvery), false
		}
	case hook == "":
		rec.code = codeHookNotFound
	default:
		rec.hook = hook
		switch {
		case ping:
			rec.next, rec.timed = now.Add(hookPingWait), true
		case !unsure:
			rec.lost = lost
			if len(tries) > 0 {
				if at := tries[0].At.Add(-redeliverOverlap); at.After(rec.since) {
					rec.since = at
				}
			}
		}
		for guid, at := range rec.asked {
			if now.Sub(at) > time.Hour {
				delete(rec.asked, guid)
			}
		}
	}
	r.mu.Unlock()
	x.saveRecovery(ctx, e, rec)
}

// readTries reads the tries made to an entry's hook since the last read,
// finding the hook by its URL when it isn't known.
func (x *Extension) readTries(ctx context.Context, e *entry, rec *recovery, target string) (hook string, tries []hookTry, all bool, err error) {
	s := e.ingress.Settings()
	if hook = rec.hook; hook == "" {
		if hook, err = e.client.hookAt(ctx, s.Repo, target); err != nil || hook == "" {
			return hook, nil, false, err
		}
	}
	if rec.since.IsZero() || rec.hook != hook {
		since, saved, err := x.loadRecovery(ctx, s.Namespace, hook)
		if err != nil {
			return hook, nil, false, err
		}
		x.own.mu.Lock()
		rec.since, rec.saved, rec.asked = since, saved, map[string]time.Time{}
		x.own.mu.Unlock()
	}
	tries, all, err = e.client.hookTries(ctx, s.Repo, hook, rec.since)
	return hook, tries, all, err
}

// sendAgain asks GitHub for the deliveries noted as lost, redeliverBatch at a
// time.
func (x *Extension) sendAgain(ctx context.Context) {
	r := x.own
	r.mu.Lock()
	wait := x.now().Before(r.resend)
	r.mu.Unlock()
	if wait {
		return
	}
	left := redeliverBatch
	for _, e := range x.list() {
		ns := e.ingress.Settings().Namespace
		r.mu.Lock()
		rec := r.recoveries[ns]
		r.mu.Unlock()
		if rec == nil || len(rec.lost) == 0 {
			continue
		}
		var sent []string
		for left > 0 && len(rec.lost) > 0 && ctx.Err() == nil {
			t := rec.lost[0]
			if x.now().Sub(t.At) < deliveriesKept {
				left--
				cx, cancel := context.WithTimeout(ctx, hookCallTimeout)
				err := e.client.redeliver(cx, e.ingress.Settings().Repo, rec.hook, t.ID)
				cancel()
				if !x.settled(rec, err) {
					break
				}
				if err == nil {
					sent = append(sent, t.GUID)
				} else {
					x.log().Warn("github won't send a delivery again", "name", e.name, "delivery", t.GUID, "error", err.Error())
				}
			}
			r.mu.Lock()
			if len(rec.lost) > 0 {
				rec.lost = rec.lost[1:]
			}
			r.mu.Unlock()
		}
		if len(sent) > 0 {
			r.mu.Lock()
			for _, guid := range sent {
				rec.asked[guid] = x.now()
			}
			rec.sent, rec.last = rec.sent+len(sent), x.now()
			r.mu.Unlock()
			x.log().Info("github sends again deliveries that didn't get through", "name", e.name, "count", len(sent), "left", len(rec.lost), "deliveries", strings.Join(sent, ","))
		}
		x.saveRecovery(ctx, e, rec)
	}
	if left < redeliverBatch {
		r.mu.Lock()
		r.resend = x.now().Add(redeliverPace)
		r.mu.Unlock()
	}
}

// settled takes GitHub's answer to a request to repeat the first of
// rec.lost, and reports whether it is done with. One GitHub couldn't answer
// is asked for again on a later pass. Refusals in a row are of the token, not
// of any one delivery, so they end the lot.
func (x *Extension) settled(rec *recovery, err error) bool {
	x.own.mu.Lock()
	defer x.own.mu.Unlock()
	if err == nil {
		rec.refused, rec.barred, rec.code = 0, false, ""
		return true
	}
	var limit *RateLimitError
	var status *StatusError
	switch {
	case errors.As(err, &limit), errors.Is(err, context.Canceled):
		return false
	case errors.Is(err, ErrCredential), IsStatus(err, http.StatusUnauthorized):
		rec.code = CallCode(err)
		return false
	case !errors.As(err, &status) || status.Status >= 500:
		rec.lost[0].asked++
		return rec.lost[0].asked >= redeliverTries
	}
	if CallCode(err) == codeHookDenied {
		if rec.refused++; rec.refused >= redeliverTries {
			rec.refused, rec.barred, rec.lost = 0, true, nil
			rec.next, rec.timed = x.now().Add(ownHookEvery), false
		}
	}
	return true
}

// recoveryNamespace is the durable KV namespace of each entry's recoveryMark.
const recoveryNamespace = "github.redeliveries"

// recoveryMark is how far one hook's deliveries have been made up for.
type recoveryMark struct {
	Hook  string    `json:"hook"`
	Since time.Time `json:"since"`
}

// loadRecovery is where to begin reading an entry's hook: where it had got to,
// so that nothing sent while the daemon was stopped is passed over, or
// redeliverBack ago for a hook never read. saved is what the store has, zero
// for that one.
func (x *Extension) loadRecovery(ctx context.Context, namespace, hook string) (since, saved time.Time, err error) {
	since = x.now().Add(-redeliverBack).UTC()
	store := x.svc().Store
	if store == nil {
		return since, saved, nil
	}
	err = storage.View(ctx, store, x.now(), func(tx storage.Tx) error {
		data, err := tx.Get(recoveryNamespace, url.PathEscape(namespace))
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		var m recoveryMark
		if err == nil {
			err = json.Unmarshal(data, &m)
		}
		if err == nil && m.Hook == hook {
			since, saved = m.Since, m.Since
		}
		return err
	})
	return since, saved, err
}

// saveRecovery stores how far rec has got once nothing before it is left to
// send. One the store can't take now is stored at the next read.
func (x *Extension) saveRecovery(ctx context.Context, e *entry, rec *recovery) {
	store := x.svc().Store
	if store == nil || len(rec.lost) > 0 || rec.hook == "" || rec.since.Equal(rec.saved) {
		return
	}
	data, err := json.Marshal(recoveryMark{Hook: rec.hook, Since: rec.since})
	if err == nil {
		err = store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error {
			return tx.Put(recoveryNamespace, url.PathEscape(e.ingress.Settings().Namespace), data)
		})
	}
	if err == nil {
		rec.saved = rec.since
	}
}

// recoveryDue is when the webhooks task is next needed for lost deliveries, if
// anything names a time.
func (x *Extension) recoveryDue() (due time.Time, any bool) {
	sooner := func(t time.Time) {
		if !any || t.Before(due) {
			due, any = t, true
		}
	}
	entries := x.list()
	r := x.own
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range entries {
		switch rec := r.recoveries[e.ingress.Settings().Namespace]; {
		case rec == nil:
		case len(rec.lost) > 0:
			sooner(r.resend)
		case rec.timed:
			sooner(rec.next)
		}
	}
	return due, any
}

func (x *Extension) log() *slog.Logger {
	if l := x.svc().Log; l != nil {
		return l
	}
	return slog.New(slog.DiscardHandler)
}

// recoveryItem is what doctor says of the deliveries GitHub couldn't make to
// an entry's own webhook, "" when there is nothing to say. The registry's lock
// is held.
func (r *registry) recoveryItem(e *entry) string {
	s := e.ingress.Settings()
	const not = "failed deliveries aren't sent again: "
	if r.public == "" {
		if s.ManageWebhook {
			return ""
		}
		return not + "there is no public URL to find the webhook by"
	}
	rec := r.recoveries[s.Namespace]
	if rec == nil {
		return ""
	}
	var items []string
	switch code := rec.code; {
	case code == codeHookDenied || rec.barred:
		items = append(items, not+"the connection may not read the repository's webhooks and repeat their deliveries (Webhooks read and write, or admin:repo_hook)")
	case code == codeHookNotFound:
		items = append(items, not+"no active webhook of the repository has the URL "+r.public+"/"+e.name)
	case code != "":
		items = append(items, "failed deliveries not looked for ("+code+")")
	}
	if rec.sent > 0 {
		items = append(items, fmt.Sprintf("%d failed deliveries sent again, the last at %s", rec.sent, rec.last.UTC().Format(time.RFC3339)))
	}
	if n := len(rec.lost); n > 0 {
		items = append(items, fmt.Sprintf("%d failed deliveries still to send again", n))
	}
	return strings.Join(items, "; ")
}
