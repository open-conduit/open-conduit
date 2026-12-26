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
// The list has the newest first, and the oldest are the first GitHub forgets.
// So a hook is read all the way back to where the last read began, over as
// many passes as that takes, and what failed is then sent again oldest first.
// How far that has got is stored after each pass: a daemon may be stopped
// between two of them.
//
// GitHub can list the failures alone (status=failure), but that leaves out
// the repeats that got through, and any code outside 400 to 599.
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
	// deliveryPages bounds what one pass reads of a hook, 100 tries a page.
	// GitHub lets a token read about 500 of these a minute.
	deliveryPages = 10
	// deliveriesKept is how long GitHub keeps a try and can repeat it.
	deliveriesKept = 72 * time.Hour
	// At most redeliverBatch are asked for in one pass over every hook, and
	// passes are redeliverPace apart, so that making up for a long outage
	// stays well within what GitHub lets a token read and write in a minute.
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
// through and hasn't been sent again, oldest first. again has the GUIDs sent
// again among newer tries than these, and gains those among these.
func lostTries(tries []hookTry, again map[string]bool) []hookTry {
	done := map[string]bool{}
	for _, t := range tries {
		if t.Again {
			again[t.GUID] = true
		}
		if t.through() || t.final() || t.Event == "ping" {
			done[t.GUID] = true
		}
	}
	var lost []hookTry
	for _, t := range slices.Backward(tries) {
		if !done[t.GUID] && !again[t.GUID] {
			done[t.GUID] = true
			lost = append(lost, t)
		}
	}
	return lost
}

// hookTries reads the tries to deliver to a hook since then, newest first,
// from cursor on ("" for the newest) and at most deliveryPages of them. next
// is the cursor to go on from, "" once there are no more. A page GitHub
// doesn't give ends the read there, and is the first of the next one, whose
// error it is if GitHub still doesn't.
func (c *Client) hookTries(ctx context.Context, repo, hook, cursor string, since time.Time) (tries []hookTry, next string, err error) {
	path := repoPath(repo, "/hooks/%s/deliveries?per_page=100", url.PathEscape(hook))
	for n := range deliveryPages {
		at := path
		if cursor != "" {
			at += "&cursor=" + url.QueryEscape(cursor)
		}
		var page []hookTry
		res, err := c.call(ctx, false, repo, http.MethodGet, at, nil, &page)
		if err != nil && n > 0 {
			return tries, cursor, nil
		}
		if err != nil {
			return nil, "", err
		}
		for _, t := range page {
			if t.At.Before(since) {
				return tries, "", nil
			}
			tries = append(tries, t)
		}
		link := nextLink.FindStringSubmatch(res.Header.Get("Link"))
		if link == nil {
			return tries, "", nil
		}
		// Only the cursor is taken from the link, so the token goes nowhere
		// but the connection's own API.
		u, err := url.Parse(link[1])
		if err != nil || u.Query().Get("cursor") == "" {
			return nil, "", fmt.Errorf("%w: the next page of a hook's deliveries", errUnreadable)
		}
		cursor = u.Query().Get("cursor")
	}
	return tries, cursor, nil
}

// newestTry is the latest try to deliver to a hook, the zero one when GitHub
// has none.
func (c *Client) newestTry(ctx context.Context, repo, hook string) (hookTry, error) {
	var page []hookTry
	_, err := c.call(ctx, false, repo, http.MethodGet, repoPath(repo, "/hooks/%s/deliveries?per_page=1", url.PathEscape(hook)), nil, &page)
	if err != nil || len(page) == 0 {
		return hookTry{}, err
	}
	return page[0], nil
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
	// since is where a read ends, by GitHub's clock: what failed before it is
	// in found or has been dealt with. back is the read under way, nil for
	// none.
	since time.Time
	back  *readBack
	// found are to be sent again once back has ended: what each pass of it
	// found, oldest first, the newest pass first.
	found [][]hookTry
	// The store has rows passes of found, those before stale as they are
	// here. unsaved says it is behind in anything.
	rows, stale int
	unsaved     bool
	// asked are the GUIDs that have been sent again, and when, for as long as
	// GitHub's list might not show it yet.
	asked map[string]time.Time
	// tested says the hook has been sent a ping, since its newest try failed.
	tested bool
	// next is when to go on with the hook, reading or sending again, and timed
	// that the task is to run by then rather than whenever it next does.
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

// readBack is a read of a hook's tries that hasn't got back to
// recovery.since yet.
type readBack struct {
	// Until is what since becomes when it does, and Reached the oldest try it
	// has read.
	Until   time.Time `json:"until"`
	Reached time.Time `json:"reached"`
	Cursor  string    `json:"cursor"`
	// Again are the GUIDs sent again among the tries it has read.
	Again map[string]bool `json:"again,omitempty"`
}

// sending reports whether there are deliveries to send again now.
func (rec *recovery) sending() bool {
	return rec.hook != "" && rec.back == nil && len(rec.found) > 0
}

// left counts the deliveries found and not yet sent again.
func (rec *recovery) left() (n int) {
	for _, pass := range rec.found {
		n += len(pass)
	}
	return n
}

// oldest is the first to be sent again. There is one while rec is sending.
func (rec *recovery) oldest() *hookTry { return &rec.found[len(rec.found)-1][0] }

// drop takes the oldest off, if there is one.
func (rec *recovery) drop() {
	last := len(rec.found) - 1
	if last < 0 {
		return
	}
	if rec.found[last] = rec.found[last][1:]; len(rec.found[last]) == 0 {
		rec.found = rec.found[:last]
	}
	rec.stale, rec.unsaved = min(rec.stale, last), true
}

// rest leaves the hook until it is next looked at as a matter of course.
func (rec *recovery) rest(now time.Time, managed bool) {
	rec.next, rec.timed = now.Add(hookCheckEvery), true
	if !managed {
		rec.next, rec.timed = now.Add(ownHookEvery), false
	}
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
		if ctx.Err() != nil || x.now().Before(rec.next) || x.spared(ctx, e, rec) {
			continue
		}
		if !rec.sending() {
			x.findLost(ctx, e, rec, public+"/"+e.name)
		}
	}
	x.sendAgain(ctx)
}

// spared leaves a hook for later while little of the allowance is left:
// GitHub keeps its deliveries for longer than any limit lasts.
func (x *Extension) spared(ctx context.Context, e *entry, rec *recovery) bool {
	at := e.client.spareFrom(ctx, e.ingress.Settings().Repo)
	if at.IsZero() {
		return false
	}
	x.own.mu.Lock()
	rec.next = at
	x.own.mu.Unlock()
	return true
}

// findLost makes one pass of reading the tries made to an entry's hook since
// the last read began, and notes those to be made again.
func (x *Extension) findLost(ctx context.Context, e *entry, rec *recovery, target string) {
	r, s := x.own, e.ingress.Settings()
	cx, cancel := context.WithTimeout(ctx, hookCallTimeout)
	defer cancel()
	err := x.openRecovery(cx, e, rec, target)
	if err == nil && rec.hook != "" && !rec.sending() {
		err = x.readOn(cx, e, rec)
	}
	if err != nil {
		x.recoveryFailed(e, rec, err)
		return
	}
	now := x.now()
	r.mu.Lock()
	rec.code = ""
	switch {
	case rec.hook == "":
		rec.code = codeHookNotFound
		rec.rest(now, s.ManageWebhook)
	case rec.back != nil:
		rec.next, rec.timed = now.Add(redeliverPace), true
	case rec.sending():
		rec.next, rec.timed = now, true
	default:
		rec.rest(now, s.ManageWebhook)
	}
	for guid, at := range rec.asked {
		if now.Sub(at) > time.Hour {
			delete(rec.asked, guid)
		}
	}
	r.mu.Unlock()
	x.saveRecovery(ctx, e, rec)
}

// recoveryFailed notes that GitHub or the store failed to answer for an
// entry's hook, and when to ask again.
func (x *Extension) recoveryFailed(e *entry, rec *recovery, err error) {
	managed := e.ingress.Settings().ManageWebhook
	x.log().Warn("github deliveries that failed not looked for", "name", e.name, "code", CallCode(err))
	now := x.now()
	x.own.mu.Lock()
	defer x.own.mu.Unlock()
	rec.code = CallCode(err)
	rec.rest(now, managed)
	switch {
	case IsStatus(err, http.StatusNotFound) && rec.hook != "" && !managed:
		// Gone, perhaps for another: the next read finds which.
		rec.hook, rec.next, rec.timed = "", now.Add(hookPingWait), true
	case rec.code == codeHookDenied:
		rec.next, rec.timed = now.Add(ownHookEvery), false
	case rec.back != nil || rec.sending():
		rec.next, rec.timed = now.Add(hookCheckEvery), true
	}
}

// openRecovery finds an entry's hook by its URL when it isn't known, and takes
// up what the store has of it. rec.hook stays "" when there is no such hook.
func (x *Extension) openRecovery(ctx context.Context, e *entry, rec *recovery, target string) error {
	s, hook := e.ingress.Settings(), rec.hook
	if hook == "" {
		var err error
		if hook, err = e.client.hookAt(ctx, s.Repo, target); err != nil || hook == "" {
			return err
		}
	}
	if !rec.since.IsZero() && rec.hook == hook {
		return nil
	}
	return x.loadRecovery(ctx, rec, s.Namespace, hook)
}

// readOn reads on from where the last pass got to, or from the newest try, and
// notes what never got through. since moves only once everything after it has
// been read.
func (x *Extension) readOn(ctx context.Context, e *entry, rec *recovery) error {
	cursor := ""
	if rec.back != nil {
		cursor = rec.back.Cursor
	}
	tries, next, err := e.client.hookTries(ctx, e.ingress.Settings().Repo, rec.hook, cursor, rec.since)
	refused := cursor != "" && (IsStatus(err, http.StatusBadRequest) || IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusUnprocessableEntity))
	if refused {
		// Were GitHub to refuse every place, nothing older than one pass would
		// ever be read, and only this would say so.
		x.log().Warn("github refused the place reached in reading deliveries back: older ones aren't read yet, and the next read begins again from the newest", "name", e.name, "reached", rec.back.Reached, "error", err.Error())
	}
	r := x.own
	r.mu.Lock()
	defer r.mu.Unlock()
	if refused {
		// GitHub no longer has the delivery the cursor names. What was found
		// is sent again, and as since hasn't moved, the next read goes over it
		// all from the newest: it finds the rest, and that these were sent.
		rec.back, rec.unsaved = nil, true
		return nil
	}
	if err != nil {
		return err
	}
	if rec.back == nil {
		if len(tries) == 0 {
			return nil
		}
		rec.back = &readBack{Until: tries[0].At.Add(-redeliverOverlap), Again: map[string]bool{}}
	}
	lost := slices.DeleteFunc(lostTries(tries, rec.back.Again), func(t hookTry) bool {
		_, on := rec.asked[t.GUID]
		return on
	})
	if len(lost) > 0 {
		rec.found, rec.unsaved = append(rec.found, lost), true
	}
	if next != "" {
		rec.back.Cursor, rec.unsaved = next, true
		if len(tries) > 0 {
			rec.back.Reached = tries[len(tries)-1].At
		}
		return nil
	}
	if rec.back.Until.After(rec.since) {
		rec.since, rec.unsaved = rec.back.Until, true
	}
	if cursor != "" {
		rec.unsaved = true
	}
	rec.back = nil
	return nil
}

// sendAgain asks GitHub for the deliveries found to have failed,
// redeliverBatch at a time.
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
		s := e.ingress.Settings()
		r.mu.Lock()
		rec := r.recoveries[s.Namespace]
		r.mu.Unlock()
		if rec == nil || !rec.sending() || left == 0 || ctx.Err() != nil || x.now().Before(rec.next) {
			continue
		}
		x.dropExpired(e, rec)
		if rec.sending() && x.reaches(ctx, e, rec) {
			left -= x.sendOldest(ctx, e, rec, left)
		}
		if now := x.now(); !rec.sending() && !now.Before(rec.next) {
			r.mu.Lock()
			rec.rest(now, s.ManageWebhook)
			r.mu.Unlock()
		}
		x.saveRecovery(ctx, e, rec)
	}
	if left < redeliverBatch {
		r.mu.Lock()
		r.resend = x.now().Add(redeliverPace)
		r.mu.Unlock()
	}
}

// dropExpired lets go of what GitHub can't send again any more.
func (x *Extension) dropExpired(e *entry, rec *recovery) {
	var gone []hookTry
	x.own.mu.Lock()
	for rec.sending() && x.now().Sub(rec.oldest().At) >= deliveriesKept {
		gone = append(gone, *rec.oldest())
		rec.drop()
	}
	x.own.mu.Unlock()
	if n := len(gone); n > 0 {
		x.log().Warn("github deliveries that failed are lost: GitHub can't send one again after three days", "name", e.name, "count", n, "first", gone[0].At, "last", gone[n-1].At)
	}
}

// reaches reports whether the hook's URL reaches the daemon, by its newest
// try. An event is sent again only once, so while that one failed a ping tells
// first.
func (x *Extension) reaches(ctx context.Context, e *entry, rec *recovery) bool {
	s := e.ingress.Settings()
	ctx, cancel := context.WithTimeout(ctx, hookCallTimeout)
	defer cancel()
	newest, err := e.client.newestTry(ctx, s.Repo, rec.hook)
	ok := err == nil && newest.answered()
	ping := err == nil && !ok && !rec.tested
	if ping {
		err = e.client.PingWebhook(ctx, s.Repo, rec.hook)
	}
	if err != nil {
		x.recoveryFailed(e, rec, err)
	}
	now := x.now()
	x.own.mu.Lock()
	defer x.own.mu.Unlock()
	rec.tested = ping && err == nil
	switch {
	case err != nil:
	case ping:
		rec.next, rec.timed = now.Add(hookPingWait), true
	case !ok:
		rec.rest(now, s.ManageWebhook)
	default:
		rec.code = ""
	}
	return ok
}

// sendOldest asks for up to most of rec's deliveries, and returns how many it
// asked for.
func (x *Extension) sendOldest(ctx context.Context, e *entry, rec *recovery, most int) (asked int) {
	r := x.own
	var sent []string
	for asked < most && rec.sending() && ctx.Err() == nil {
		t := *rec.oldest()
		asked++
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
		r.mu.Lock()
		rec.drop()
		r.mu.Unlock()
	}
	if len(sent) > 0 {
		r.mu.Lock()
		for _, guid := range sent {
			rec.asked[guid] = x.now()
		}
		rec.sent, rec.last = rec.sent+len(sent), x.now()
		r.mu.Unlock()
		x.log().Info("github sends again deliveries that didn't get through", "name", e.name, "count", len(sent), "left", rec.left(), "deliveries", strings.Join(sent, ","))
	}
	return asked
}

// settled takes GitHub's answer to a request to repeat the oldest of what rec
// found, and reports whether it is done with. One GitHub couldn't answer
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
		t := rec.oldest()
		t.asked++
		return t.asked >= redeliverTries
	}
	if CallCode(err) == codeHookDenied {
		if rec.refused++; rec.refused >= redeliverTries {
			rec.refused, rec.barred = 0, true
			rec.found, rec.stale, rec.unsaved = nil, 0, true
			rec.next, rec.timed = x.now().Add(ownHookEvery), false
		}
	}
	return true
}

// recoveryNamespace is the durable KV namespace of each entry's recoveryMark.
const recoveryNamespace = "github.redeliveries"

// recoveryMark is how far one hook's deliveries have been made up for. What it
// found and hasn't sent again is beside it, a row for each pass that read it
// (foundKey), so that a batch sent rewrites one pass and not a whole outage.
type recoveryMark struct {
	Hook  string    `json:"hook"`
	Since time.Time `json:"since"`
	Back  *readBack `json:"back,omitempty"`
	Found int       `json:"found,omitempty"`
}

// foundKey is the key of the nth pass of recovery.found under a mark's.
func foundKey(mark string, n int) string { return mark + "/" + strconv.Itoa(n) }

// loadRecovery has rec go on with an entry's hook from where the store says it
// had got to, so that nothing sent while the daemon was stopped is passed over,
// or from redeliverBack ago for a hook never read.
func (x *Extension) loadRecovery(ctx context.Context, rec *recovery, namespace, hook string) error {
	var m recoveryMark
	var found [][]hookTry
	if store := x.svc().Store; store != nil {
		err := storage.View(ctx, store, x.now(), func(tx storage.Tx) error {
			m, found = recoveryMark{}, nil
			key := url.PathEscape(namespace)
			data, err := tx.Get(recoveryNamespace, key)
			if errors.Is(err, storage.ErrNotFound) {
				return nil
			}
			if err == nil {
				err = json.Unmarshal(data, &m)
			}
			if err != nil || m.Hook != hook {
				return err
			}
			found = make([][]hookTry, m.Found)
			for n := range found {
				if data, err = tx.Get(recoveryNamespace, foundKey(key, n)); err == nil {
					err = json.Unmarshal(data, &found[n])
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	rows := m.Found // another hook's are cleared at the next save
	if m.Hook != hook {
		m = recoveryMark{Since: x.now().Add(-redeliverBack).UTC()}
	}
	if m.Back != nil && m.Back.Again == nil {
		m.Back.Again = map[string]bool{}
	}
	x.own.mu.Lock()
	defer x.own.mu.Unlock()
	rec.hook, rec.since, rec.back, rec.asked = hook, m.Since, m.Back, map[string]time.Time{}
	rec.found, rec.rows, rec.stale, rec.unsaved = found, rows, len(found), false
	return nil
}

// saveRecovery stores how far rec has got. The pass it follows may have asked
// GitHub for deliveries, so a daemon being stopped stores it too. What the
// store can't take now goes in with the next pass.
func (x *Extension) saveRecovery(ctx context.Context, e *entry, rec *recovery) {
	store := x.svc().Store
	if store == nil || !rec.unsaved || rec.hook == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hookCallTimeout)
	defer cancel()
	err := store.Transact(ctx, storage.Guard{Now: x.now()}, func(tx storage.Tx) error {
		key := url.PathEscape(e.ingress.Settings().Namespace)
		put := func(key string, v any) error {
			data, err := json.Marshal(v)
			if err != nil {
				return err
			}
			return tx.Put(recoveryNamespace, key, data)
		}
		for n := rec.stale; n < len(rec.found); n++ {
			if err := put(foundKey(key, n), rec.found[n]); err != nil {
				return err
			}
		}
		for n := len(rec.found); n < rec.rows; n++ {
			if err := tx.Delete(recoveryNamespace, foundKey(key, n)); err != nil {
				return err
			}
		}
		return put(key, recoveryMark{Hook: rec.hook, Since: rec.since, Back: rec.back, Found: len(rec.found)})
	})
	if err == nil {
		rec.rows, rec.stale, rec.unsaved = len(rec.found), len(rec.found), false
	}
}

// recoveryDue is when the webhooks task is next needed for lost deliveries, if
// anything names a time.
func (x *Extension) recoveryDue() (due time.Time, any bool) {
	entries := x.list()
	r := x.own
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range entries {
		rec := r.recoveries[e.ingress.Settings().Namespace]
		if rec == nil || !rec.timed {
			continue
		}
		at := rec.next
		if rec.sending() && r.resend.After(at) {
			at = r.resend
		}
		if !any || at.Before(due) {
			due, any = at, true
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
	if rec.back != nil {
		items = append(items, "still looking for failed deliveries from before "+rec.back.Reached.UTC().Format(time.RFC3339))
	}
	if n := rec.left(); n > 0 {
		items = append(items, fmt.Sprintf("%d failed deliveries still to send again", n))
	}
	return strings.Join(items, "; ")
}
