package tracker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// DeliveryContentType marks a Delivery body produced by VerifyDelivery for
// tracker type typ.
func DeliveryContentType(typ string) string {
	return "application/vnd.open-conduit." + typ + "-delivery+json"
}

// IngressOptions tune scan pacing (zero values select defaults).
type IngressOptions struct {
	// BatchUnits bounds detail reads (comments, reopen history) per page.
	BatchUnits int
	// PageBudget bounds wall time spent on one page before yielding a cursor.
	PageBudget time.Duration
	// MaxScanAge restarts a generation that has not completed in time.
	MaxScanAge time.Duration
	// MaxRepeats restarts a generation whose same page keeps being
	// re-requested after a successful answer (the runtime rejected it).
	MaxRepeats int
	// Store is where the tracker's Work is read, so an issue is followed
	// while its Work is live even where the entry's listing leaves it out,
	// and one moved to another team or project keeps the key its Work owns.
	// Without it only listed issues are read, each identified by its
	// current key alone.
	Store storage.Store
}

type history struct {
	updated time.Time
	read    lifecycle
}

// Ingress is one tracker entry's (push, reconcile) pair.
type Ingress struct {
	s   Settings
	svc Service
	now func() time.Time
	o   IngressOptions

	mu       sync.Mutex
	answered map[string]int
	memoID   string
	history  map[string]history
	// read are the issues the current scan has read, each by its current
	// key and by the one its Work owns, with the cursor of the page that
	// first did. A page asked for again reads its own issues again.
	read map[string]string
	// followed has the issues that left the entry while a live Work owned
	// them: by current key, the key the Work owns. It says where to look;
	// whether that Work is still live is always read from the store.
	followed map[string]string
}

var _ extension.Ingress = (*Ingress)(nil)

// NewIngress binds an entry to its Service.
func NewIngress(s Settings, svc Service, now func() time.Time, o IngressOptions) *Ingress {
	if now == nil {
		now = time.Now
	}
	if o.BatchUnits <= 0 {
		o.BatchUnits = 25
	}
	if o.PageBudget <= 0 {
		o.PageBudget = 10 * time.Second
	}
	if o.MaxScanAge <= 0 {
		o.MaxScanAge = 6 * time.Hour
	}
	if o.MaxRepeats <= 0 {
		o.MaxRepeats = 3
	}
	return &Ingress{s: s, svc: svc, now: now, o: o, answered: map[string]int{}, history: map[string]history{},
		read: map[string]string{}, followed: map[string]string{}}
}

// Settings returns the bound entry settings.
func (g *Ingress) Settings() Settings { return g.s }

// Service returns the bound Service.
func (g *Ingress) Service() Service { return g.svc }

// Spec declares every family; only raw deliveries are non-re-derivable.
func (g *Ingress) Spec() extension.IngressSpec {
	return extension.IngressSpec{Families: Families(g.s.Type)}
}

func (g *Ingress) checkSource(src extension.Source) error {
	if src.Namespace != g.s.Namespace || string(src.ScopeID) != g.s.Scope {
		return extension.ErrInvalid
	}
	return nil
}

// VerifyDelivery authenticates a raw webhook request through the Service
// and wraps what it reports into the Delivery that Push accepts. This is the
// transport-authentication boundary; Push itself trusts its caller.
func VerifyDelivery(typ string, svc Service, secret string, h map[string][]string, body []byte, received time.Time) (extension.Delivery, error) {
	if secret == "" {
		return extension.Delivery{}, ErrSignature
	}
	hook, err := svc.ParseHook(h, body, secret, received)
	if err != nil {
		return extension.Delivery{}, err
	}
	if hook.ID == "" {
		hook.ID = digest(string(body))[:32]
	}
	if len(hook.ID) > 128 || strings.ContainsAny(hook.ID, " \t\r\n/") {
		return extension.Delivery{}, extension.ErrInvalid
	}
	wrapped, err := json.Marshal(hook)
	if err != nil {
		return extension.Delivery{}, extension.ErrInvalid
	}
	return extension.Delivery{ID: hook.ID, ReceivedAt: received.UTC(), ContentType: DeliveryContentType(typ), Body: wrapped}, nil
}

// prime fills a normalizer with cached history still valid for the
// issue's update time (a reopening or a move always changes it).
func (g *Ingress) prime(n *normalizer, i Issue) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if h, ok := g.history[i.Key]; ok && !i.UpdatedAt.IsZero() && h.updated.Equal(i.UpdatedAt) {
		n.read[i.Key] = h.read
	}
}

func (g *Ingress) remember(n *normalizer, i Issue) {
	h, ok := n.read[i.Key]
	if !ok || i.UpdatedAt.IsZero() {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.history) > 20000 {
		g.history = map[string]history{}
	}
	g.history[i.Key] = history{updated: i.UpdatedAt, read: h}
}

// normalizer is one for a delivery or a page. Whom the entry admits follows the
// config as it is now, as it does for the routes, and not as it was when the
// entry was registered.
func (g *Ingress) normalizer(ctx context.Context, received time.Time) (*normalizer, error) {
	n := newNormalizer(g.s, g.svc, received, nil)
	if g.o.Store == nil {
		return n, nil
	}
	n.owned, n.projections = g.owned, g.projections
	var scope domain.Scope
	err := storage.View(ctx, g.o.Store, g.now(), func(tx storage.Tx) error {
		var err error
		scope, err = tx.Scope(domain.ID(g.s.Scope))
		return err
	})
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	if now, ok := settingsFor(g.s.Type, scope, g.s.Namespace); ok {
		n.s.Authors = now.Authors
	}
	return n, nil
}

// owned is the external ID among ids a Work has: one whose news a live Work
// hears (holderInTx) before one of finished Work, else the earliest in ids;
// "" for none.
func (g *Ingress) owned(ctx context.Context, ids []string) (string, error) {
	found := ""
	err := storage.View(ctx, g.o.Store, g.now(), func(tx storage.Tx) error {
		found = ""
		for _, id := range ids {
			w, err := holderInTx(tx, domain.CorrelationKey{Source: g.s.Namespace, ExternalID: id})
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if !w.State.Terminal() {
				found = id
				return nil
			}
			if found == "" {
				found = id
			}
		}
		return nil
	})
	return found, err
}

// liveKeys are the issue keys the scope's live Work owns, sorted.
func (g *Ingress) liveKeys(ctx context.Context) ([]string, error) {
	var works []domain.Work
	err := storage.View(ctx, g.o.Store, g.now(), func(tx storage.Tx) error {
		var err error
		works, err = tx.QueryWorks(storage.WorkQuery{ScopeID: domain.ID(g.s.Scope), States: storage.LiveWorkStates})
		return err
	})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, w := range works {
		for _, k := range w.CorrelationKeys {
			if key, _, ok := ParseIssueKey(k.ExternalID); ok && k.Source == g.s.Namespace && !seen[key] {
				seen[key] = true
				out = append(out, key)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// mine reports whether an issue is the entry's: in its teams or projects,
// or one that left them and that a live Work still owns.
func (g *Ingress) mine(ctx context.Context, key string) (bool, error) {
	if !ValidKey(key) {
		return false, nil
	}
	if g.svc.Owns(key) {
		return true, nil
	}
	g.mu.Lock()
	owned, ok := g.followed[key]
	g.mu.Unlock()
	if !ok {
		return false, nil
	}
	live, err := g.liveKeys(ctx)
	if err != nil {
		return false, err
	}
	if slices.Contains(live, owned) {
		return true, nil
	}
	g.mu.Lock()
	delete(g.followed, key)
	g.mu.Unlock()
	return false, nil
}

// observes reports whether a delivered observation about an issue is the
// entry's to make: any about one in its teams or projects, and only one for a
// live Work about one outside them.
func (g *Ingress) observes(ctx context.Context, key string, o extension.Observation) (bool, error) {
	if g.svc.Owns(key) {
		return true, nil
	}
	return g.forLiveWork(ctx, o)
}

// forLiveWork reports whether an observation is for a live Work. It is all
// that is observed of an issue the entry doesn't select: a later generation
// (the issue reopened there) is another entry's to claim, or nobody's.
func (g *Ingress) forLiveWork(ctx context.Context, o extension.Observation) (bool, error) {
	if g.o.Store == nil {
		return false, nil
	}
	live := false
	err := storage.View(ctx, g.o.Store, g.now(), func(tx storage.Tx) error {
		w, err := holderInTx(tx, *o.Event.CorrelationKey)
		if errors.Is(err, storage.ErrNotFound) {
			live = false
			return nil
		}
		live = err == nil && !w.State.Terminal()
		return err
	})
	return live, err
}

// missedClose reports whether an unfinished Work has the issue generation that
// o closes and nobody has told it so. It is still true once o itself has, so a
// scan goes on listing o until the Work finishes and it never reads as gone.
// A close it was told of before since doesn't count: the projector reopened the
// issue then, so the close that ended the generation is a later one. Nor does
// one its own state made, which it wasn't told of (IssuePayload.expected): that
// one left the generation going, and the reopening ended it.
//
// Work made after the issue was reopened didn't miss a close. A claim by hand
// is of the current generation (Actions), but those of earlier versions named
// whichever the operator did.
func (g *Ingress) missedClose(ctx context.Context, o extension.Observation, since, reopened time.Time) (bool, error) {
	missed := false
	err := storage.View(ctx, g.o.Store, g.now(), func(tx storage.Tx) error {
		missed = false
		w, err := holderInTx(tx, *o.Event.CorrelationKey)
		if errors.Is(err, storage.ErrNotFound) {
			return nil
		}
		if err != nil || w.State.Terminal() || w.CreatedAt.After(reopened) {
			return err
		}
		// Indexed by Work in the store and over the protocol. A read by key is
		// not: from an extension's own process it is one of the whole log.
		events, err := tx.WorkEvents(w.ID, 0, 0)
		if err != nil {
			return err
		}
		missed = !slices.ContainsFunc(events, func(a domain.AcceptedEvent) bool {
			k := a.Event.CorrelationKey
			if a.Event.Type != o.Event.Type || k == nil || *k != *o.Event.CorrelationKey || a.Event.DeliveryID == o.Event.DeliveryID || a.Event.OccurredAt.Before(since) {
				return false
			}
			var p IssuePayload
			return json.Unmarshal(a.Event.Data.Data, &p) != nil || !p.expected(w.ID)
		})
		return nil
	})
	return missed, err
}

// Push normalizes one verified delivery: it reads the issues and comments
// the delivery reports back from the service (read-only), so push yields the
// same observations reconcile would, plus the one-shot raw delivery Event. A
// close that nobody saw before the issue was reopened is left to reconcile
// (closes): a scan under way may have read the issue while it was closed, and
// would tell its Work a second time.
func (g *Ingress) Push(ctx context.Context, src extension.Source, d extension.Delivery) (extension.PushResult, error) {
	out, err := g.push(ctx, src, d)
	return out, Authored(g.s.Type, err)
}

func (g *Ingress) push(ctx context.Context, src extension.Source, d extension.Delivery) (extension.PushResult, error) {
	var out extension.PushResult
	if err := g.checkSource(src); err != nil {
		return out, err
	}
	if d.ContentType != DeliveryContentType(g.s.Type) {
		return out, extension.ErrInvalid
	}
	var hook Hook
	if err := json.Unmarshal(d.Body, &hook); err != nil || hook.ID == "" || hook.ID != d.ID {
		return out, extension.ErrInvalid
	}
	received := d.ReceivedAt.UTC()
	if received.IsZero() {
		received = g.now().UTC()
	}
	n, err := g.normalizer(ctx, received)
	if err != nil {
		return out, err
	}
	seen := map[string]bool{}
	var issues, comments []string
	for _, key := range hook.Issues {
		key = strings.ToUpper(key)
		if seen[key] {
			continue
		}
		if ok, err := g.mine(ctx, key); err != nil {
			return extension.PushResult{}, err
		} else if !ok {
			continue
		}
		seen[key] = true
		issues = append(issues, key)
		i, err := g.svc.Issue(ctx, key)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return extension.PushResult{}, err
		}
		g.prime(n, i)
		o, err := n.issueObservation(ctx, i)
		if err != nil {
			return extension.PushResult{}, err
		}
		g.remember(n, i)
		if i.Open && !i.Waiting {
			// What the entry selects decides what is claimed, so it isn't asked
			// about an issue that is: a scan follows that one whatever the answer.
			if live, err := g.forLiveWork(ctx, o); err != nil {
				return extension.PushResult{}, err
			} else if !live {
				if i.LeftOut, err = g.svc.LeftOut(ctx, i); err != nil {
					return extension.PushResult{}, err
				}
				if i.LeftOut != "" {
					if o, err = n.issueObservation(ctx, i); err != nil {
						return extension.PushResult{}, err
					}
				}
			}
		}
		if ok, err := g.observes(ctx, i.Key, o); err != nil {
			return extension.PushResult{}, err
		} else if ok {
			out.Observations = append(out.Observations, o)
		}
	}
	for _, ref := range hook.Comments {
		if ref.ID == "" || seen["comment/"+ref.ID] {
			continue
		}
		seen["comment/"+ref.ID] = true
		if ref.Issue != "" {
			if ok, err := g.mine(ctx, strings.ToUpper(ref.Issue)); err != nil {
				return extension.PushResult{}, err
			} else if !ok {
				continue
			}
		}
		key, c, err := g.svc.ReadComment(ctx, ref)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return extension.PushResult{}, err
		}
		key = strings.ToUpper(key)
		if ok, err := g.mine(ctx, key); err != nil {
			return extension.PushResult{}, err
		} else if !ok {
			continue
		}
		comments = append(comments, c.ID)
		o, err := n.commentObservation(ctx, key, c)
		if err != nil {
			return extension.PushResult{}, err
		}
		if ok, err := g.observes(ctx, key, o); err != nil {
			return extension.PushResult{}, err
		} else if ok {
			out.Observations = append(out.Observations, o)
		}
	}
	t := TypesOf(g.s.Type)
	data, _ := json.Marshal(DeliveryPayload{Event: hook.Event, Delivery: hook.ID, Issues: issues, Comments: comments})
	delivery := "delivery/" + hook.ID
	out.Events = []domain.Event{{ID: domain.ID(g.s.Type + "-" + digest(g.s.Namespace, delivery)[:40]), Type: t.Delivery, Source: g.s.Namespace,
		DeliveryID: delivery, OccurredAt: received, ReceivedAt: received, Data: domain.Payload{Schema: t.SchemaDelivery, Data: data}}}
	return out, nil
}

// ---- reconcile ------------------------------------------------------------

type cursor struct {
	page   string // the Service's page cursor
	offset int
	// follow is the scan's last part, after the listing: the issues live
	// Work owns that the listing left out, in key order after the key after.
	follow bool
	after  string
}

func (c cursor) String() string {
	if c.follow {
		return "f" + c.after
	}
	return "p" + base64.RawURLEncoding.EncodeToString([]byte(c.page)) + ":" + strconv.Itoa(c.offset)
}

func parseCursor(s string) (cursor, bool) {
	if after, ok := strings.CutPrefix(s, "f"); ok {
		return cursor{follow: true, after: after}, after == "" || ValidKey(after)
	}
	rest, ok := strings.CutPrefix(s, "p")
	if !ok {
		return cursor{}, false
	}
	enc, off, ok := strings.Cut(rest, ":")
	if !ok {
		return cursor{}, false
	}
	page, err := base64.RawURLEncoding.DecodeString(enc)
	offset, err2 := strconv.Atoi(off)
	if err != nil || err2 != nil || offset < 0 || offset > 100000 {
		return cursor{}, false
	}
	return cursor{page: string(page), offset: offset}, true
}

func scanStart(id string) (time.Time, bool) {
	v, ok := strings.CutPrefix(id, "gen-")
	if !ok {
		return time.Time{}, false
	}
	nanos, err := strconv.ParseInt(v, 10, 64)
	if err != nil || nanos <= 0 {
		return time.Time{}, false
	}
	return time.Unix(0, nanos).UTC(), true
}

// Reconcile returns one bounded page of a generation. A generation lists the
// entry's issues in stable creation order (open ones and those closed or
// updated within the horizon) and reads each listed issue's comments, then
// the issues live Work owns that the listing left out, with theirs. With
// either it gives the closes the issue's Work missed (closes). Older
// closed issues nobody works on age out as generic absence, which carries no
// meaning.
// Complete certifies that the listing was read to its end in this
// generation; failed reads return errors, so no absence is inferred. While
// the service limits the connection, the page is put off until it lifts
// (FailedScan).
func (g *Ingress) Reconcile(ctx context.Context, scan extension.Scan) (extension.Snapshot, error) {
	if err := g.checkSource(scan.Source); err != nil {
		return extension.Snapshot{}, err
	}
	now := g.now().UTC()
	scanID := scan.ScanID
	start, ok := scanStart(scanID)
	if scanID == "" {
		start, scanID = now, "gen-"+strconv.FormatInt(now.UnixNano(), 10)
	} else if !ok {
		return extension.Snapshot{ScanID: scanID}, nil // foreign generation: restart
	}
	c := cursor{}
	if scan.Cursor != "" {
		if c, ok = parseCursor(scan.Cursor); !ok {
			return extension.Snapshot{ScanID: scanID}, nil
		}
	}
	g.mu.Lock()
	if scan.ScanID == "" {
		for scanID == g.memoID {
			start = start.Add(time.Nanosecond)
			scanID = "gen-" + strconv.FormatInt(start.UnixNano(), 10)
		}
		g.memoID = ""
	}
	answerKey := scanID + "|" + c.String()
	repeats := g.answered[answerKey]
	if g.memoID != scanID {
		g.memoID, g.answered, g.read = scanID, map[string]int{}, map[string]string{}
		repeats = 0
	}
	g.mu.Unlock()
	if scan.ScanID != "" && (now.Sub(start) > g.o.MaxScanAge || repeats >= g.o.MaxRepeats) {
		// An exhausted partial page discards staging; the next scan starts afresh.
		return extension.Snapshot{ScanID: scanID}, nil
	}
	n, err := g.normalizer(ctx, now)
	if err != nil {
		return extension.Snapshot{}, err
	}
	p := &pageRead{g: g, n: n, cursor: c.String(), read: map[string]bool{}, deadline: time.Now().Add(g.o.PageBudget),
		snap: extension.Snapshot{ScanID: scanID, Checkpoint: scanID}}
	if c.follow {
		err = p.follow(ctx, c.after)
	} else {
		err = p.list(ctx, start, c)
	}
	if err != nil {
		return FailedScan(g.s.Type, scan, scanID, err)
	}
	g.mu.Lock()
	if g.memoID == scanID {
		g.answered[answerKey]++
	}
	g.mu.Unlock()
	return p.snap, nil
}

// pageRead builds one page of a scan.
type pageRead struct {
	g        *Ingress
	n        *normalizer
	cursor   string
	read     map[string]bool // the issues this page has read, as Ingress.read
	snap     extension.Snapshot
	units    int
	deadline time.Time
}

func (p *pageRead) full() bool {
	return p.units >= p.g.o.BatchUnits || (p.units > 0 && time.Now().After(p.deadline))
}

// observe adds an issue and its comments to the page, those of them that
// takes accepts.
func (p *pageRead) observe(ctx context.Context, issue Issue, takes func(context.Context, extension.Observation) (bool, error)) error {
	p.g.prime(p.n, issue)
	if _, cached := p.n.read[issue.Key]; !cached {
		p.units++
	}
	o, err := p.n.issueObservation(ctx, issue)
	if err != nil {
		return err
	}
	p.g.remember(p.n, issue)
	p.reads(o.ID, "issue/"+issue.Key)
	if ok, err := takes(ctx, o); err != nil {
		return err
	} else if ok {
		p.snap.Observations = append(p.snap.Observations, o)
	}
	if err := p.closes(ctx, issue); err != nil {
		return err
	}
	comments, err := p.g.svc.Comments(ctx, issue.Key)
	p.units++
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	sort.SliceStable(comments, func(a, b int) bool { return comments[a].CreatedAt.Before(comments[b].CreatedAt) })
	for _, cm := range comments {
		o, err := p.n.commentObservation(ctx, issue.Key, cm)
		if errors.Is(err, errUnidentified) {
			continue // a comment without identity or timestamps is never observed
		}
		if err != nil {
			return err
		}
		if ok, err := takes(ctx, o); err != nil {
			return err
		} else if ok {
			p.snap.Observations = append(p.snap.Observations, o)
		}
	}
	return nil
}

// closes adds the close of each earlier generation of an issue whose Work
// missed it: the issue was closed and reopened since the last scan, and no
// delivery told of the close in between.
func (p *pageRead) closes(ctx context.Context, issue Issue) error {
	if p.g.o.Store == nil {
		return nil
	}
	h, err := p.n.history(ctx, issue.Key)
	if err != nil {
		return err
	}
	for _, e := range endedGenerations(h.reopens) {
		o, err := p.n.endedObservation(ctx, issue, h, e)
		if err != nil {
			return err
		}
		if missed, err := p.g.missedClose(ctx, o, h.lastOwn(e.reopened), e.reopened); err != nil {
			return err
		} else if missed {
			p.snap.Observations = append(p.snap.Observations, o)
		}
	}
	return nil
}

// reads records an issue the page has read, under each of its ids.
func (p *pageRead) reads(ids ...string) {
	p.g.mu.Lock()
	defer p.g.mu.Unlock()
	for _, id := range ids {
		p.read[id] = true
		if _, ok := p.g.read[id]; !ok {
			p.g.read[id] = p.cursor
		}
	}
}

// wasRead reports whether the current scan has read the issue with a key. An
// earlier try of this same page doesn't count: a rate limit or a failure cut it
// short, or the host refused it, so what it observed is in no page yet.
func (p *pageRead) wasRead(key string) bool {
	id := "issue/" + key
	if p.read[id] {
		return true
	}
	p.g.mu.Lock()
	defer p.g.mu.Unlock()
	page, ok := p.g.read[id]
	return ok && page != p.cursor
}

// list reads a page of the entry's issues.
func (p *pageRead) list(ctx context.Context, start time.Time, c cursor) error {
	page, err := p.g.svc.ListIssues(ctx, start.Add(-p.g.s.ClosedHorizon), c.page)
	if err != nil {
		return err
	}
	all := func(context.Context, extension.Observation) (bool, error) { return true, nil }
	i := c.offset
	for ; i < len(page.Issues); i++ {
		if p.full() {
			break
		}
		issue := page.Issues[i]
		if !ValidKey(issue.Key) || !p.g.svc.Owns(issue.Key) {
			continue
		}
		if err := p.observe(ctx, issue, all); err != nil {
			return err
		}
	}
	switch {
	case i < len(page.Issues):
		p.snap.NextCursor = cursor{page: c.page, offset: i}.String()
	case page.Next != "":
		if page.Next == c.page {
			return errors.New("tracker listing repeated its cursor")
		}
		p.snap.NextCursor = cursor{page: page.Next}.String()
	default:
		return p.follow(ctx, "")
	}
	return nil
}

// follow reads the issues live Work owns that the listing left out, whatever
// the reason: the entry's own filter no longer selects one, it was moved out
// of the entry's teams or projects, or it closed before the horizon. What the
// entry selects decides what is claimed; an issue that was is read until its
// Work finishes.
func (p *pageRead) follow(ctx context.Context, after string) error {
	if p.g.o.Store == nil {
		p.snap.Complete = true
		return nil
	}
	keys, err := p.g.liveKeys(ctx)
	if err != nil {
		return err
	}
	last := after
	for _, key := range keys {
		if key <= after || p.wasRead(key) {
			continue
		}
		if p.full() {
			p.snap.NextCursor = cursor{follow: true, after: last}.String()
			return nil
		}
		last = key
		p.units++
		issue, err := p.g.svc.Issue(ctx, key)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if !ValidKey(issue.Key) || p.wasRead(issue.Key) {
			continue
		}
		if !p.g.svc.Owns(issue.Key) {
			p.g.mu.Lock()
			p.g.followed[issue.Key] = key
			p.g.mu.Unlock()
		}
		if err := p.observe(ctx, issue, p.g.forLiveWork); err != nil {
			return err
		}
	}
	p.snap.Complete = true
	return nil
}
