// Package tui is the operator terminal view over the unified run history.
// It uses only the public management client: every executor's attempts
// render through the same row, detail and log code, with no executor,
// work-kind or domain branches. With Controls it also offers run/retry,
// hold/release, cancel and attach, shows extension context (Work
// annotations and Waits) as data, and lists and invokes the actions
// extensions offer on scopes and Work (claim, answer, …) by name.
//
// The list shows one row per Work by default, named by the Work's label
// (its first annotation, else its first correlation key), with how many
// turns it has had; g switches to one row per turn.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/internal/cli/runview"
)

// Source is the subset of the management client the view needs.
type Source interface {
	Runs(context.Context, url.Values) (client.Page[client.Run], error)
	Run(context.Context, string) (client.Run, error)
	ArtifactContent(ctx context.Context, id, byteRange string, w io.Writer) error
	RunLive(ctx context.Context, id string, tail int64) (client.LiveRun, error)
}

// Filters cycles through state filters with the f key.
var Filters = []string{"", "running", "parked", "failed", "completed", "waiting", "handoff", "cancelled"}

// LogTail bounds how much of a log artifact the view fetches.
const LogTail = 64 << 10

type mode int

const (
	listMode mode = iota
	detailMode
	logMode
)

// The log view shows the run's log, its transcript, or the output at an
// index (t steps through them).
const (
	pickLog        = -1
	pickTranscript = -2
)

var (
	boldS = lipgloss.NewStyle().Bold(true)
	dimS  = lipgloss.NewStyle().Faint(true)
	selS  = lipgloss.NewStyle().Reverse(true)
	errS  = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
)

// Model is the bubbletea model. It is exported so tests can drive Update and
// View without a terminal.
type Model struct {
	src      Source
	interval time.Duration
	runs     []client.Run
	labels   map[string]string
	perTurn  bool
	cursor   int
	filter   int
	mode     mode
	// detail is the run whose detail is open, also while its log is shown
	// over it. opening is the run enter asked for, until its detail is read.
	detail   *client.Run
	opening  *client.Run
	attempts []client.Run
	// refreshing means a tick's read of the open detail is still to come.
	refreshing bool
	log        []string
	logTitle   string
	offset     int
	// scroll is how far a detail is scrolled from where it opens.
	scroll int
	width  int
	height int
	// err is why the last fetch failed; the next that works clears it.
	err string
	// refused is why a control didn't happen. The refreshes that follow say
	// nothing about that, so it stays until the next key.
	refused string
	now     func() time.Time
	// Operator controls (nil when the source offers none).
	ctl     Controls
	work    *client.Work
	waits   []client.Wait
	confirm *pending
	ask     *asking
	menu    *actionMenu
	actions []client.Action
	panels  []client.Panel
	// stuck are the shown Work's Events routing is stuck on or gave up on.
	stuck  []client.Event
	notice string
	// artifact is what the log view asked for (pickLog, pickTranscript or
	// an index); shown is the index it shows. live means it follows a
	// running run, refetched on every tick.
	artifact int
	shown    int
	live     bool
	logID    string
}

// pending is an action awaiting y/n confirmation.
type pending struct {
	prompt string
	cmd    tea.Cmd
}

func New(src Source, interval time.Duration) Model {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	m := Model{src: src, interval: interval, width: 120, height: 30, now: time.Now, labels: map[string]string{}}
	if ctl, ok := src.(Controls); ok {
		m.ctl = ctl
	}
	return m
}

type runsMsg struct {
	runs []client.Run
	err  error
}
type detailMsg struct {
	// id is the run asked for, which run lacks when reading it failed.
	id       string
	run      client.Run
	attempts []client.Run
	err      error
}

// refreshMsg is a tick's read of everything an open detail shows. It is one
// message so that one part's success doesn't hide the other's error.
type refreshMsg struct {
	detail detailMsg
	work   *workMsg
}
type logMsg struct {
	title string
	text  string
	err   error
	// index is the output shown; live means the run is still running;
	// refresh means a follow tick fetched it.
	index   int
	live    bool
	refresh bool
	run     string
}
type tickMsg struct{}
type labelsMsg map[string]string

func call() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 15*time.Second)
}

// FetchRuns loads the newest page of history for a state filter.
func FetchRuns(src Source, state string) ([]client.Run, error) {
	ctx, cancel := call()
	defer cancel()
	q := url.Values{"limit": {"200"}}
	if state != "" {
		q.Set("state", state)
	}
	page, err := src.Runs(ctx, q)
	if err != nil {
		return nil, err
	}
	runs := page.Items
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].CreatedAt > runs[j].CreatedAt })
	return runs, nil
}

func (m Model) fetch() tea.Cmd {
	src, state := m.src, Filters[m.filter]
	return func() tea.Msg {
		runs, err := FetchRuns(src, state)
		return runsMsg{runs, err}
	}
}
func (m Model) tick() tea.Cmd {
	return tea.Tick(m.interval, func(time.Time) tea.Msg { return tickMsg{} })
}
func (m Model) fetchDetail(id, work string) tea.Cmd {
	src := m.src
	return func() tea.Msg {
		ctx, cancel := call()
		defer cancel()
		run, err := src.Run(ctx, id)
		if err != nil {
			return detailMsg{id: id, err: err}
		}
		page, err := src.Runs(ctx, url.Values{"work_id": {work}, "limit": {"200"}})
		if err != nil {
			return detailMsg{id: id, run: run, err: err}
		}
		attempts := page.Items
		sort.SliceStable(attempts, func(i, j int) bool { return attempts[i].Attempt < attempts[j].Attempt })
		return detailMsg{id: id, run: run, attempts: attempts}
	}
}

// refreshDetail reads the open detail again on a tick, its Work after its run
// so that the Work is never older than the run's end.
func (m Model) refreshDetail() tea.Cmd {
	detail, work := m.fetchDetail(m.detail.ID, m.detail.WorkID), m.fetchWork(m.detail.WorkID)
	return func() tea.Msg {
		out := refreshMsg{detail: detail().(detailMsg)}
		if work != nil {
			w := work().(workMsg)
			out.work = &w
		}
		return out
	}
}

// showDetail puts a read of a run's detail on the screen: it opens the one
// enter asked for and updates the one that is open. Any other answer came too
// late, for a detail since left.
func (m *Model) showDetail(msg detailMsg) {
	open := m.detail != nil && m.detail.ID == msg.id
	if !open && (m.opening == nil || m.opening.ID != msg.id) {
		return
	}
	m.err = errText(msg.err)
	if !open {
		m.opening = nil
	}
	if msg.run.ID == "" {
		return
	}
	m.detail = &msg.run
	if !open {
		m.mode = detailMode
	}
	// A read that failed part way leaves the attempts as they were.
	if !open || msg.err == nil {
		m.attempts = msg.attempts
	}
}

// showWork puts a read of a Work beside the detail of its run, unless that
// detail has since been left.
func (m *Model) showWork(msg workMsg) {
	shown := m.detail
	if m.opening != nil {
		shown = m.opening
	}
	if shown == nil || shown.WorkID != msg.id {
		return
	}
	if msg.err != nil {
		m.err = errText(msg.err)
	}
	if msg.work.ID == "" {
		return
	}
	first := m.work == nil
	m.work = &msg.work
	// A read that failed part way leaves the rest as it was.
	if first || msg.err == nil {
		m.waits, m.actions, m.panels, m.stuck = msg.waits, msg.actions, msg.panels, msg.stuck
	}
}

// keepPlace makes a change to an open detail without moving someone who has
// scrolled up in it. One at the line it opens at, or further down its answer,
// stays with that line, so an answer that arrives comes into view.
func (m *Model) keepPlace(change func()) {
	if m.detail == nil || m.scroll >= 0 {
		change()
		return
	}
	_, at, _, _ := m.detailView()
	change()
	_, _, opens, _ := m.detailView()
	m.scroll = at - opens
	m.scrollDetail(0, 0)
}

func (m Model) fetchLog(r client.Run) tea.Cmd {
	src, want := m.src, m.artifact
	return func() tea.Msg {
		ctx, cancel := call()
		defer cancel()
		if runview.Running(r) {
			msg, ok := fetchLive(ctx, src, r.ID, want)
			if ok {
				return msg
			}
			// It ended (or shows nothing while it runs): read its artifacts.
			if fresh, err := src.Run(ctx, r.ID); err == nil {
				r = fresh
			}
		}
		return fetchArtifact(ctx, src, r, want)
	}
}

// refreshLog refetches a followed run's output on a tick.
func (m Model) refreshLog() tea.Cmd {
	src, id, want := m.src, m.logID, m.shown
	return func() tea.Msg {
		ctx, cancel := call()
		defer cancel()
		if msg, ok := fetchLive(ctx, src, id, want); ok {
			msg.refresh = true
			return msg
		}
		r, err := src.Run(ctx, id)
		if err != nil {
			return logMsg{err: err}
		}
		msg := fetchArtifact(ctx, src, r, want)
		msg.refresh = true
		return msg
	}
}

// fetchLabels names the listed Work not yet named. Labels don't change, so
// each Work is looked up once; without controls the view has no Work to read.
func (m Model) fetchLabels() tea.Cmd {
	if m.ctl == nil {
		return nil
	}
	var ids []string
	for _, r := range m.runs {
		if _, ok := m.labels[r.WorkID]; !ok {
			m.labels[r.WorkID] = ""
			ids = append(ids, r.WorkID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	ctl := m.ctl
	return func() tea.Msg {
		out := labelsMsg{}
		for _, id := range ids {
			ctx, cancel := call()
			w, err := ctl.Work(ctx, id)
			cancel()
			if err == nil {
				out[id] = WorkLabel(w)
			}
		}
		return out
	}
}

// WorkLabel is the human name of Work; see runview.WorkLabel.
func WorkLabel(w client.Work) string { return runview.WorkLabel(w) }

func (m Model) label(workID string) string {
	if l := m.labels[workID]; l != "" {
		return l
	}
	return workID
}

// item is one list row: a turn and its place among its Work's.
type item struct {
	// run is the turn's run, and turn the run as that turn of it.
	run, turn client.Run
	// n is the turn's number in its Work.
	n     int
	turns string
}

// items are the list rows, newest first: the latest turn of each Work with
// how many it has had, or with perTurn every turn as "k/n" of its Work's.
// Only the runs listed are known, so a Work's count is up to the latest of them.
func (m Model) items() []item {
	byWork := map[string][]client.Run{}
	for _, r := range m.runs {
		byWork[r.WorkID] = append(byWork[r.WorkID], r)
	}
	latest, total := map[string]int{}, map[string]int{}
	for id, runs := range byWork {
		sort.SliceStable(runs, func(i, j int) bool { return runs[i].Attempt < runs[j].Attempt })
		for i, n := range runview.LatestTurns(runs) {
			latest[runs[i].ID], total[id] = n, n
		}
	}
	var out []item
	seen := map[string]bool{}
	for _, r := range m.runs {
		turns, n := runview.Turns(r), latest[r.ID]
		if !m.perTurn {
			if !seen[r.WorkID] {
				seen[r.WorkID] = true
				out = append(out, item{r, turns[len(turns)-1], n, strconv.Itoa(total[r.WorkID])})
			}
			continue
		}
		for i, t := range slices.Backward(turns) {
			k := n - (len(turns) - 1 - i)
			out = append(out, item{r, t, k, fmt.Sprintf("%d/%d", k, total[r.WorkID])})
		}
	}
	if m.perTurn {
		// A run that waited has turns from long before another Work's.
		at := map[string]time.Time{}
		for _, it := range out {
			for _, s := range []string{it.turn.StartedAt, it.turn.CreatedAt} {
				if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
					at[it.key()] = t
					break
				}
			}
		}
		sort.SliceStable(out, func(i, j int) bool { return at[out[i].key()].After(at[out[j].key()]) })
	}
	return out
}

// key tells the row of one turn from another's.
func (it item) key() string { return it.run.ID + "#" + strconv.Itoa(it.n) }

// focus moves the cursor to the row of the turn was showed, else to the latest
// of its run, else to the latest of its Work.
func (m *Model) focus(was item) {
	m.cursor = 0
	best := 0
	for i, it := range m.items() {
		fits := 0
		switch {
		case it.key() == was.key():
			fits = 3
		case it.run.ID == was.run.ID:
			fits = 2
		case it.run.WorkID == was.run.WorkID:
			fits = 1
		}
		if fits > best {
			m.cursor, best = i, fits
		}
	}
}

func pick(n, want, log, transcript int, hasTranscript bool) (int, error) {
	switch {
	case want == pickTranscript && !hasTranscript:
		return 0, fmt.Errorf("run has no transcript")
	case want == pickTranscript:
		return transcript, nil
	case want == pickLog:
		return log, nil
	}
	return want % n, nil
}

// fetchLive reads a running run's output; ok is false when it is not
// running or its executor shows nothing until it ends.
func fetchLive(ctx context.Context, src Source, id string, want int) (logMsg, bool) {
	live, err := src.RunLive(ctx, id, LogTail)
	var e *client.Error
	if errors.As(err, &e) && (e.Code == "not_live" || e.Code == "live_unsupported") {
		return logMsg{}, false
	}
	if err != nil {
		return logMsg{err: err}, true
	}
	if len(live.Outputs) == 0 {
		return logMsg{title: id + " (running, following)", live: true, run: id}, true
	}
	log, _ := runview.LiveLog(live.Outputs)
	transcript, has := runview.LiveTranscript(live.Outputs)
	i, err := pick(len(live.Outputs), want, log, transcript, has)
	if err != nil {
		return logMsg{err: err}, true
	}
	o := live.Outputs[i]
	return logMsg{title: id + " " + o.Name + " (running, following)", text: o.Content, index: i, live: true, run: id}, true
}

func fetchArtifact(ctx context.Context, src Source, r client.Run, want int) logMsg {
	if len(r.Artifacts) == 0 {
		return logMsg{err: fmt.Errorf("run has no artifacts")}
	}
	log := 0
	if a, ok := runview.LogArtifact(r); ok {
		for i := range r.Artifacts {
			if r.Artifacts[i].ID == a.ID {
				log = i
			}
		}
	}
	transcript, has := 0, false
	if a, ok := runview.TranscriptArtifact(r); ok {
		for i := range r.Artifacts {
			if r.Artifacts[i].ID == a.ID {
				transcript, has = i, true
			}
		}
	}
	i, err := pick(len(r.Artifacts), want, log, transcript, has)
	if err != nil {
		return logMsg{err: err}
	}
	a := r.Artifacts[i]
	if r.Retention.State == "expired" {
		return logMsg{err: fmt.Errorf("artifact content expired under the retention policy")}
	}
	if a.Size == 0 {
		return logMsg{title: a.ID, index: i, run: r.ID}
	}
	var b strings.Builder
	byteRange := ""
	if a.Size > LogTail {
		byteRange = "bytes=-" + strconv.Itoa(LogTail)
	}
	if err := src.ArtifactContent(ctx, a.ID, byteRange, &b); err != nil {
		return logMsg{err: err}
	}
	return logMsg{title: a.ID, text: b.String(), index: i, run: r.ID}
}

func (m Model) Init() tea.Cmd { return tea.Batch(m.fetch(), m.tick()) }

func (m Model) selected() (item, bool) {
	items := m.items()
	if m.cursor < 0 || m.cursor >= len(items) {
		return item{}, false
	}
	return items[m.cursor], true
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tickMsg:
		if m.mode == listMode {
			return m, tea.Batch(m.fetch(), m.tick())
		}
		if m.mode == logMode && m.live {
			return m, tea.Batch(m.refreshLog(), m.tick())
		}
		// Whatever state its run is in: a parked run resumes, and its Work
		// goes on to other turns. A slow read is waited for, not repeated.
		if m.mode == detailMode && m.detail != nil && !m.refreshing {
			m.refreshing = true
			return m, tea.Batch(m.refreshDetail(), m.tick())
		}
		return m, m.tick()
	case runsMsg:
		if msg.err != nil {
			m.err = errText(msg.err)
			return m, nil
		}
		m.err = ""
		current, _ := m.selected()
		m.runs = msg.runs
		m.focus(current)
		return m, m.fetchLabels()
	case labelsMsg:
		for id, l := range msg {
			m.labels[id] = l
		}
	case detailMsg:
		m.keepPlace(func() { m.showDetail(msg) })
	case refreshMsg:
		m.refreshing = false
		m.keepPlace(func() {
			m.showDetail(msg.detail)
			if msg.work != nil {
				m.showWork(*msg.work)
			}
		})
	case logMsg:
		if msg.refresh && (m.mode != logMode || msg.run != m.logID || msg.index != m.shown) {
			return m, nil // a follow tick for a view since left or changed
		}
		if msg.err != nil {
			m.err = errText(msg.err)
			return m, nil
		}
		m.err = ""
		// A refresh keeps the scroll position unless it was at the end,
		// which follows new output.
		bottom := !msg.refresh || m.offset >= max(len(m.log)-m.page(), 0)
		m.log, m.logTitle, m.mode = strings.Split(strings.TrimRight(msg.text, "\n"), "\n"), msg.title, logMode
		m.shown, m.live, m.logID = msg.index, msg.live, msg.run
		if bottom {
			m.offset = max(len(m.log)-m.page(), 0)
		} else {
			m.offset = min(m.offset, max(len(m.log)-m.page(), 0))
		}
	case workMsg:
		m.keepPlace(func() { m.showWork(msg) })
	case holdMsg:
		return m.hold(msg)
	case menuMsg:
		switch {
		case msg.err != nil:
			m.refused, m.notice = errText(msg.err), ""
		case len(msg.menu.items) == 0:
			m.notice = "no " + msg.menu.title + " are available"
		default:
			menu := msg.menu
			m.menu = &menu
		}
	case actionMsg:
		if msg.err != nil {
			m.refused, m.notice = errText(msg.err), ""
		} else {
			m.refused, m.notice = "", msg.text
		}
		if m.mode == detailMode && m.detail != nil {
			return m, tea.Batch(m.fetchDetail(m.detail.ID, m.detail.WorkID), m.fetchWork(m.detail.WorkID))
		}
		return m, m.fetch()
	case tea.PasteMsg:
		if m.ask != nil {
			a := *m.ask
			a.text += pasted(msg)
			m.ask = &a
		}
	case tea.KeyPressMsg:
		return m.key(keyName(msg))
	}
	return m, nil
}

// prompted handles keys while a confirmation, action menu or text prompt
// is open.
func (m Model) prompted(k string) (tea.Model, tea.Cmd) {
	if m.confirm != nil {
		p := m.confirm
		m.confirm = nil
		if k == "y" || k == "Y" {
			return m, p.cmd
		}
		m.notice = "cancelled"
		return m, nil
	}
	if m.menu != nil {
		menu := m.menu
		if it, ok := pickAction(menu.items, k); ok {
			m.menu = nil
			return m.choose(it), nil
		}
		if k == "esc" || k == "ctrl+c" {
			m.menu = nil
		}
		return m, nil
	}
	a := *m.ask
	switch k {
	case "esc", "ctrl+c":
		m.ask = nil
		return m, nil
	case "enter":
		m.ask = nil
		return m, a.submit(strings.TrimSpace(a.text))
	case "backspace":
		if r := []rune(a.text); len(r) > 0 {
			a.text = string(r[:len(r)-1])
		}
	default:
		if len([]rune(k)) == 1 {
			a.text += k
		}
	}
	m.ask = &a
	return m, nil
}

// workActions are the open Work's actions, for picking by number.
func (m Model) workActions() []targeted {
	if m.detail == nil || m.work == nil || m.work.ID != m.detail.WorkID {
		return nil
	}
	out := make([]targeted, 0, len(m.actions))
	for _, a := range m.actions {
		out = append(out, targeted{client.ActionTarget{WorkID: m.work.ID}, a})
	}
	return out
}

func (m Model) page() int { return max(m.height-4, 1) }

func (m Model) key(k string) (tea.Model, tea.Cmd) {
	m.refused = ""
	if m.confirm != nil || m.ask != nil || m.menu != nil {
		return m.prompted(k)
	}
	// q quits from the list; in a detail or log it goes back like esc.
	if k == "ctrl+c" || (k == "q" && m.mode == listMode) {
		return m, tea.Quit
	}
	if k == "q" {
		k = "esc"
	}
	m.notice = ""
	switch m.mode {
	case listMode:
		if it, ok := m.selected(); ok {
			if next, cmd, handled := m.controlKey(k, it.run); handled {
				return next, cmd
			}
		}
		switch k {
		case "c":
			if m.ctl != nil {
				return m, m.fetchScopeActions()
			}
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
			}
		case "down", "j":
			if m.cursor < len(m.items())-1 {
				m.cursor++
			}
		case "g":
			current, _ := m.selected()
			m.perTurn = !m.perTurn
			m.focus(current)
		case "r":
			return m, m.fetch()
		case "f":
			m.filter = (m.filter + 1) % len(Filters)
			return m, m.fetch()
		case "enter":
			if it, ok := m.selected(); ok {
				r := it.run
				m.work, m.waits, m.actions, m.panels, m.stuck = nil, nil, nil, nil, nil
				m.scroll, m.opening = 0, &r
				return m, tea.Batch(m.fetchDetail(r.ID, r.WorkID), m.fetchWork(r.WorkID))
			}
		case "l", "t":
			if it, ok := m.selected(); ok {
				m.opening = nil
				m.artifact = map[string]int{"l": pickLog, "t": pickTranscript}[k]
				return m, m.fetchLog(it.turn)
			}
		}
	case detailMode:
		if m.detail != nil {
			if next, cmd, handled := m.controlKey(k, *m.detail); handled {
				return next, cmd
			}
		}
		if it, ok := pickAction(m.workActions(), k); ok && m.ctl != nil {
			return m.choose(it), nil
		}
		switch k {
		case "esc", "backspace", "h", "left":
			m.mode, m.err, m.detail = listMode, "", nil
			return m, m.fetch()
		case "l", "t":
			if m.detail != nil {
				m.artifact = map[string]int{"l": pickLog, "t": pickTranscript}[k]
				return m, m.fetchLog(*m.detail)
			}
		case "r":
			if m.detail != nil {
				return m, tea.Batch(m.fetchDetail(m.detail.ID, m.detail.WorkID), m.fetchWork(m.detail.WorkID))
			}
		case "up", "k":
			m.scrollDetail(-1, 0)
		case "down", "j":
			m.scrollDetail(1, 0)
		case "pgup":
			m.scrollDetail(0, -1)
		case "pgdown", " ":
			m.scrollDetail(0, 1)
		}
	case logMode:
		switch k {
		case "esc", "backspace", "h", "left":
			m.err, m.live = "", false
			if m.detail != nil {
				m.mode = detailMode
			} else {
				m.mode = listMode
			}
		case "up", "k":
			m.offset = max(m.offset-1, 0)
		case "down", "j":
			m.offset = min(m.offset+1, max(len(m.log)-m.page(), 0))
		case "pgup":
			m.offset = max(m.offset-m.page(), 0)
		case "pgdown", " ":
			m.offset = min(m.offset+m.page(), max(len(m.log)-m.page(), 0))
		case "t":
			// Next output of the run (log, transcript, stderr).
			if r, ok := m.logRun(); ok {
				m.artifact = m.shown + 1
				return m, m.fetchLog(r)
			}
		}
	}
	return m, nil
}

// logRun is the run whose log is shown, as the turn chosen in the list.
func (m Model) logRun() (client.Run, bool) {
	if m.detail != nil {
		return *m.detail, true
	}
	it, ok := m.selected()
	return it.turn, ok
}

// listHeader prefixes the shared run columns with the Work and its turns.
const listHeader = "WORK                     TURNS   " + runview.Header

// fitTail pads to n runes, or keeps the last n so an issue's number shows.
func fitTail(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return "…" + string(r[len(r)-n+1:])
	}
	return runview.Fit(s, n)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (m Model) View() tea.View { return screen(m.render(), m.height) }

func (m Model) render() string {
	now := m.now()
	var b strings.Builder
	switch m.mode {
	case listMode:
		filter := Filters[m.filter]
		if filter == "" {
			filter = "all"
		}
		items := m.items()
		view := "by work"
		if m.perTurn {
			view = "every turn"
		}
		keys := footer(inList, m.ctl != nil, false, false, m.perTurn)
		works, turns := map[string]bool{}, 0
		for _, r := range m.runs {
			works[r.WorkID] = true
			turns += runview.TurnCount(r)
		}
		b.WriteString(boldS.Render("Open Conduit runs") + dimS.Render(fmt.Sprintf("  filter: %s  %s  %d work · %d turn(s)   %s", filter, view, len(works), turns, keys)) + "\n")
		b.WriteString(dimS.Render(listHeader) + "\n")
		visible := max(m.height-4, 1)
		start := 0
		if m.cursor >= visible {
			start = m.cursor - visible + 1
		}
		for i := start; i < len(items) && i < start+visible; i++ {
			it := items[i]
			row := runview.Fit(fitTail(m.label(it.run.WorkID), 24)+" "+runview.Fit(it.turns, 7)+" "+runview.Row(it.turn, now), max(m.width, 20))
			if i == m.cursor {
				row = selS.Render(row)
			}
			b.WriteString(row + "\n")
		}
		if len(items) == 0 {
			b.WriteString(dimS.Render("no runs") + "\n")
		}
	case detailMode:
		lines, at, _, page := m.detailView()
		end := min(at+page, len(lines))
		b.WriteString(strings.Join(lines[at:end], "\n") + "\n")
		b.WriteString(m.detailFoot(len(lines) > page, len(lines)-end))
	case logMode:
		b.WriteString(boldS.Render("Log "+m.logTitle) + dimS.Render("  ↑/↓ pgup/pgdn scroll · t next output · esc/q back") + "\n")
		end := min(m.offset+m.page(), len(m.log))
		for _, l := range m.log[m.offset:end] {
			b.WriteString(runview.Printable(l) + "\n")
		}
	}
	b.WriteString(m.prompts())
	return b.String()
}

// detailLines are the lines of the shown run's detail, and the one it opens
// at: its answer, which comes last, else its end.
func (m Model) detailLines() (lines []string, opens int) {
	var b strings.Builder
	if m.detail != nil {
		b.WriteString(runview.Detail(*m.detail, m.attempts, m.now()))
	}
	b.WriteString(WorkContext(m.work, m.waits))
	if m.work != nil && m.detail != nil && m.work.ID == m.detail.WorkID {
		b.WriteString(StuckText(m.stuck))
		b.WriteString(PanelText(m.panels, m.workActions()))
	}
	lines = strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	answer := ""
	if m.detail != nil {
		answer = runview.Answer(*m.detail)
	}
	if answer == "" {
		return lines, len(lines)
	}
	opens = len(lines) + 1
	lines = append(lines, "", boldS.Render("Answer"))
	for _, l := range strings.Split(answer, "\n") {
		// A paragraph is one line, however long.
		for _, part := range strings.Split(ansi.Wrap(runview.Printable(l), max(m.width-2, 1), ""), "\n") {
			lines = append(lines, "  "+part)
		}
	}
	return lines, opens
}

// detailView is a detail as the screen has room for it: its lines, the first
// that shows, the one it opens at and how many fit above its keys and prompts.
func (m Model) detailView() (lines []string, at, opens, page int) {
	lines, opens = m.detailLines()
	page = max(m.height-strings.Count(m.detailFoot(false, 0)+m.prompts(), "\n"), 1)
	last := max(len(lines)-page, 0)
	opens = min(opens, last)
	return lines, min(max(opens+m.scroll, 0), last), opens, page
}

// scrollDetail moves a detail by lines and pages, no further than its ends.
func (m *Model) scrollDetail(lines, pages int) {
	_, _, _, page := m.detailView()
	m.scroll += lines + pages*page
	_, at, opens, _ := m.detailView()
	m.scroll = at - opens
}

// detailFoot is what stays under a detail: how to see the rest when it doesn't
// all fit, the Work's actions and the keys.
func (m Model) detailFoot(scrolls bool, below int) string {
	var b strings.Builder
	if scrolls {
		hint := "↑/↓ pgup/pgdn scroll"
		if below > 0 {
			hint += fmt.Sprintf(" · %d more line(s) below", below)
		}
		b.WriteString(dimS.Render(hint))
	}
	b.WriteString("\n")
	items := m.workActions()
	if m.ctl != nil && len(items) > 0 {
		b.WriteString(boldS.Render("Actions") + "  " + actionLine(items, false) + "\n\n")
	}
	b.WriteString(dimS.Render(footer(inDetail, m.ctl != nil, len(items) > 0, len(m.stuck) > 0, false)) + "\n")
	return b.String()
}

// prompts are what asks for or tells something under any view.
func (m Model) prompts() string {
	var b strings.Builder
	switch {
	case m.confirm != nil:
		b.WriteString(boldS.Render(m.confirm.prompt+" y/n") + "\n")
	case m.menu != nil:
		b.WriteString(boldS.Render(m.menu.title+": ") + actionLine(m.menu.items, true) + dimS.Render("  1-9 choose · esc cancel") + "\n")
	case m.ask != nil:
		b.WriteString(boldS.Render(m.ask.label+": "+m.ask.text+"▏") + dimS.Render("  enter submit · esc cancel") + "\n")
	case m.notice != "":
		b.WriteString(dimS.Render(runview.Printable(m.notice)) + "\n")
	}
	if m.err != "" {
		b.WriteString(errS.Render("error: "+runview.Printable(m.err)) + "\n")
	}
	if m.refused != "" {
		b.WriteString(errS.Render("error: "+runview.Printable(m.refused)) + "\n")
	}
	return b.String()
}

// Run starts the interactive view on the terminal.
func Run(src Source, in io.Reader, out io.Writer) error {
	p := tea.NewProgram(New(src, 2*time.Second), tea.WithInput(in), tea.WithOutput(out))
	_, err := p.Run()
	return err
}
