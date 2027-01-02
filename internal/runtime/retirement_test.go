package runtime

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/domain"
	"github.com/open-conduit/open-conduit/extension"
	"github.com/open-conduit/open-conduit/storage"
)

// retirementTx answers the reads the guard makes.
type retirementTx struct {
	storage.Tx
	works      []domain.Work
	executions map[domain.ID][]domain.Execution
	waits      map[domain.ID][]domain.Wait
	kv         map[string]map[string][]byte
}

func (t retirementTx) LiveWorks() ([]domain.Work, error) { return t.works, nil }
func (t retirementTx) ListExecutions(id domain.ID) ([]domain.Execution, error) {
	return t.executions[id], nil
}
func (t retirementTx) QueryExecutions(q storage.ExecutionQuery) ([]domain.Execution, error) {
	return storage.ScanExecutions(t, q)
}
func (t retirementTx) LiveExecutions() (out []domain.Execution, _ error) {
	for _, xs := range t.executions {
		for _, x := range xs {
			if !x.State.Terminal() {
				out = append(out, x)
			}
		}
	}
	return out, nil
}
func (t retirementTx) ActiveWaits() (out []domain.Wait, _ error) {
	for _, waits := range t.waits {
		for _, w := range waits {
			if w.State == domain.WaitActive {
				out = append(out, w)
			}
		}
	}
	return out, nil
}
func (t retirementTx) Get(ns, key string) ([]byte, error) {
	if b, ok := t.kv[ns][key]; ok {
		return b, nil
	}
	return nil, storage.ErrNotFound
}
func (t retirementTx) List(ns, prefix string) ([]storage.Entry, error) {
	var out []storage.Entry
	for k, v := range t.kv[ns] {
		if strings.HasPrefix(k, prefix) {
			out = append(out, storage.Entry{Key: k, Value: v})
		}
	}
	return out, nil
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func retirable(id domain.ID, sequence uint64) domain.AcceptedEvent {
	return domain.AcceptedEvent{Event: domain.Event{ID: id, Type: "test.old", Source: "test", DeliveryID: string(id)}, Sequence: sequence, Routed: true, Disposition: "unmatched"}
}

func TestRetirementGuardKeepsWhatTheLiveSystemDecidesWith(t *testing.T) {
	tx := retirementTx{
		works:      []domain.Work{{ID: "live", State: domain.WorkWaiting}},
		executions: map[domain.ID][]domain.Execution{"live": {{ID: "attempt", WorkID: "live", Attempt: 1, TriggerID: "trigger"}}},
		waits:      map[domain.ID][]domain.Wait{"live": {{ID: "wait", WorkID: "live", State: domain.WaitActive, AfterSequence: 50}, {ID: "over", WorkID: "live", State: domain.WaitWoken, AfterSequence: 1}}},
		kv: map[string]map[string][]byte{
			attemptNamespace:      {identity("attempt"): mustJSON(t, AttemptState{InputEventIDs: []domain.ID{"input"}, WakeEventID: "wake"})},
			waitNamespace:         {identity("wait"): mustJSON(t, waitMetadata{Scanned: 60})},
			subscriptionNamespace: {"sub": mustJSON(t, subscription{Checkpoint: 70, Active: true}), "ended": mustJSON(t, subscription{Checkpoint: 2})},
			onceNamespace:         {"first": []byte("once")},
		},
	}
	g, err := NewRetirementGuardInTx(tx, endedAttempts{})
	if err != nil {
		t.Fatal(err)
	}
	with := func(id domain.ID, sequence uint64, change func(*domain.AcceptedEvent)) domain.AcceptedEvent {
		a := retirable(id, sequence)
		if change != nil {
			change(&a)
		}
		return a
	}
	for _, c := range []struct {
		name  string
		event domain.AcceptedEvent
		want  string
	}{
		{"finished history at the scan", with("old", 60, nil), ""},
		{"finished Work's Event", with("done", 10, func(a *domain.AcceptedEvent) { a.Event.WorkID, a.RoutedWorkID = "finished", "finished" }), ""},
		{"a child's end, which no replay compares", with("ended", 10, func(a *domain.AcceptedEvent) {
			a.Event.Source, a.Event.DeliveryID = domain.LineageSource, "child-ended/x"
		}), ""},
		{"already retired", with("gone", 10, func(a *domain.AcceptedEvent) { a.Retired = true }), RetireBlockedRetired},
		{"unrouted", with("new", 10, func(a *domain.AcceptedEvent) { a.Routed = false }), RetireBlockedUnrouted},
		{"dead-lettered", with("failed", 10, func(a *domain.AcceptedEvent) { a.Disposition = DispositionFailed }), RetireBlockedReroutable},
		{"skipped", with("skipped", 10, func(a *domain.AcceptedEvent) { a.Disposition = DispositionSkipped }), RetireBlockedReroutable},
		{"operator control", with("manual", 10, func(a *domain.AcceptedEvent) { a.Event.Source = ManualSource }), RetireBlockedControl},
		{"action", with("action", 10, func(a *domain.AcceptedEvent) { a.Event.Source = extension.ActionSource }), RetireBlockedControl},
		{"Work creation", with("created", 10, func(a *domain.AcceptedEvent) {
			a.Event.Source, a.Event.DeliveryID = domain.LineageSource, "created/x"
		}), RetireBlockedCreation},
		{"once-only emission", with("once", 10, nil), RetireBlockedOnce},
		{"names unfinished Work", with("named", 10, func(a *domain.AcceptedEvent) { a.Event.WorkID = "live" }), RetireBlockedLiveWork},
		{"routed to unfinished Work", with("routed", 10, func(a *domain.AcceptedEvent) { a.RoutedWorkID = "live" }), RetireBlockedLiveWork},
		{"an attempt's trigger", with("trigger", 10, nil), RetireBlockedAttempt},
		{"an attempt's input", with("input", 10, nil), RetireBlockedAttempt},
		{"an attempt's wake", with("wake", 10, nil), RetireBlockedAttempt},
		{"past the oldest scan", with("unscanned", 61, nil), RetireBlockedWaitScan},
	} {
		if got := g.Blocked(c.event); got != c.want {
			t.Errorf("%s: blocked %q, want %q", c.name, got, c.want)
		}
	}
}

// attemptReads counts the attempts whose state is read, and the attempts
// themselves.
type attemptReads struct {
	retirementTx
	attempts, records *int
}

func (t attemptReads) QueryExecutions(q storage.ExecutionQuery) ([]domain.Execution, error) {
	xs, err := t.retirementTx.QueryExecutions(q)
	*t.records += len(xs)
	return xs, err
}

func (t attemptReads) Get(ns, key string) ([]byte, error) {
	if ns == attemptNamespace {
		*t.attempts++
	}
	return t.retirementTx.Get(ns, key)
}

// TestRetirementGuardIsBroughtUpToDate: what came to be needed after the
// guard was read is kept once it is brought up to date, under the writer,
// without reading again the attempts that had ended: a daemon with 465 of
// them read them all for every 20 Events it retired (#1361).
func TestRetirementGuardIsBroughtUpToDate(t *testing.T) {
	ended := func(work domain.ID, n int) (xs []domain.Execution) {
		for i := range n {
			id := string(work) + "/" + strconv.Itoa(i)
			xs = append(xs, domain.Execution{ID: domain.ID(id), WorkID: work, Attempt: uint32(i + 1), State: domain.ExecutionHandoff, TriggerID: domain.ID("trigger-" + id)})
		}
		return xs
	}
	state := func(input string) []byte {
		return mustJSON(t, AttemptState{InputEventIDs: []domain.ID{domain.ID(input)}})
	}
	tx := retirementTx{
		works: []domain.Work{{ID: "idle", State: domain.WorkWaiting, Revision: 9}, {ID: "busy", State: domain.WorkRunning, Revision: 4}},
		executions: map[domain.ID][]domain.Execution{
			"idle": ended("idle", 200),
			"busy": append(ended("busy", 100), domain.Execution{ID: "running", WorkID: "busy", Attempt: 101, State: domain.ExecutionRunning}),
		},
		waits: map[domain.ID][]domain.Wait{},
		kv:    map[string]map[string][]byte{attemptNamespace: {identity("idle/7"): state("old-input"), identity("running"): state("first-input")}},
	}
	reads, records := 0, 0
	g, err := NewRetirementGuardInTx(attemptReads{tx, &reads, &records}, endedAttempts{})
	if err != nil {
		t.Fatal(err)
	}
	if reads < 301 {
		t.Fatalf("read %d attempts, want all 301", reads)
	}
	blocked := func(id domain.ID, sequence uint64, want string) {
		t.Helper()
		if got := g.Blocked(retirable(id, sequence)); got != want {
			t.Errorf("%s at %d: blocked %q, want %q", id, sequence, got, want)
		}
	}
	for _, id := range []domain.ID{"second-input", "late-trigger", "late-input"} {
		blocked(id, 10, "")
	}
	blocked("anything", 80, "")

	// The running attempt is resumed with other input; "idle" runs another,
	// which ends; and a Wait is made.
	tx.kv[attemptNamespace][identity("running")] = state("second-input")
	tx.works[0].Revision++
	tx.executions["idle"] = append(tx.executions["idle"], domain.Execution{ID: "late", WorkID: "idle", Attempt: 201, State: domain.ExecutionHandoff, TriggerID: "late-trigger"})
	tx.kv[attemptNamespace][identity("late")] = state("late-input")
	tx.waits["idle"] = []domain.Wait{{ID: "wait", WorkID: "idle", State: domain.WaitActive, AfterSequence: 50}}
	reads, records = 0, 0
	if err = g.renewInTx(attemptReads{tx, &reads, &records}); err != nil {
		t.Fatal(err)
	}
	if records != 2 {
		t.Errorf("read the records of %d attempts, want the one running and the new one's: the rest had ended", records)
	}
	if reads != 2 {
		t.Errorf("read %d attempts, want the one running and the new one", reads)
	}
	for _, id := range []domain.ID{"first-input", "second-input", "late-trigger", "late-input", "old-input", "trigger-idle/7"} {
		blocked(id, 10, RetireBlockedAttempt)
	}
	blocked("anything", 80, RetireBlockedWaitScan)
	blocked("anything", 50, "")
}

// TestRetirementGuardReadsEndedAttemptsOnce: one pass's guard takes what the
// last read of finished attempts, so a job that has had thousands of runs costs
// a pass the runs since the last (#1721); what they were given stays needed
// until their Work finishes. An attempt that ended waiting is given its wake
// later, so that is found too, and one that was going is found once it has
// ended, though its Work's revision didn't move.
func TestRetirementGuardReadsEndedAttemptsOnce(t *testing.T) {
	state := func(s AttemptState) []byte { return mustJSON(t, s) }
	runs := func(n int) (xs []domain.Execution) {
		for i := range n {
			id := "job/" + strconv.Itoa(i+1)
			xs = append(xs, domain.Execution{ID: domain.ID(id), WorkID: "job", Attempt: uint32(i + 1), State: domain.ExecutionCompleted, TriggerID: domain.ID("trigger-" + id)})
		}
		return xs
	}
	asks := domain.Execution{ID: "asks/1", WorkID: "asks", Attempt: 1, State: domain.ExecutionWaiting, TriggerID: "asked"}
	tx := retirementTx{
		works:      []domain.Work{{ID: "job", State: domain.WorkReady, Revision: 7}, {ID: "asks", State: domain.WorkWaiting, Revision: 3}},
		executions: map[domain.ID][]domain.Execution{"job": runs(1000), "asks": {asks}},
		kv:         map[string]map[string][]byte{attemptNamespace: {identity("job/3"): state(AttemptState{InputEventIDs: []domain.ID{"old-input"}})}},
	}
	ended := endedAttempts{}
	pass := func(wantRecords int, blocked map[domain.ID]string) {
		t.Helper()
		states, records := 0, 0
		g, err := NewRetirementGuardInTx(attemptReads{tx, &states, &records}, ended)
		if err != nil {
			t.Fatal(err)
		}
		if records != wantRecords || states != wantRecords {
			t.Errorf("a pass read %d attempts and the state of %d, want %d", records, states, wantRecords)
		}
		for id, want := range blocked {
			if got := g.Blocked(retirable(id, 10)); got != want {
				t.Errorf("%s: blocked %q, want %q", id, got, want)
			}
		}
	}
	needed := map[domain.ID]string{"old-input": RetireBlockedAttempt, "trigger-job/1000": RetireBlockedAttempt, "asked": RetireBlockedAttempt, "answer": "", "trigger-job/1001": ""}
	pass(1001, needed)
	pass(0, needed)

	// The job runs again, and what the other waited for comes.
	tx.works[0].Revision++
	tx.executions["job"] = runs(1001)
	tx.works[1].Revision++
	tx.works[1].State = domain.WorkReady
	tx.kv[attemptNamespace][identity("asks/1")] = state(AttemptState{WakeEventID: "answer"})
	needed["answer"], needed["trigger-job/1001"] = RetireBlockedAttempt, RetireBlockedAttempt
	pass(2, needed)
	pass(0, needed)

	// Its next attempt settles the one that waited.
	tx.works[1].Revision++
	tx.executions["asks"] = append(tx.executions["asks"], domain.Execution{ID: "asks/2", WorkID: "asks", Attempt: 2, State: domain.ExecutionHandoff})
	pass(2, needed)
	tx.works[1].Revision++
	pass(0, needed)

	// Another is parked and woken, so its Work is ready, and is cancelled
	// before it resumes, which leaves the Work as it was.
	tx.works[1].Revision++
	woken := domain.Execution{ID: "asks/3", WorkID: "asks", Attempt: 3, State: domain.ExecutionParked}
	tx.executions["asks"] = append(tx.executions["asks"], woken)
	tx.kv[attemptNamespace][identity("asks/3")] = state(AttemptState{WakeEventID: "second-answer"})
	needed["second-answer"] = RetireBlockedAttempt
	pass(1, needed)
	pass(1, needed)
	tx.executions["asks"][2].State = domain.ExecutionCancelled
	pass(1, needed)
	pass(0, needed)

	// Finished Work needs nothing, and nothing of it is kept.
	tx.works = tx.works[1:]
	needed["old-input"], needed["trigger-job/1000"], needed["trigger-job/1001"] = "", "", ""
	pass(0, needed)
	if len(ended) != 1 || ended["job"] != nil {
		t.Errorf("the attempts of %d Work are remembered, want only the live one's", len(ended))
	}
}

// With no active Wait or dependency, nothing bounds the scan: an ended
// subscription's old checkpoint must not hold history back.
func TestRetirementGuardWithNothingWaiting(t *testing.T) {
	g, err := NewRetirementGuardInTx(retirementTx{kv: map[string]map[string][]byte{subscriptionNamespace: {"ended": mustJSON(t, subscription{Checkpoint: 2})}}}, endedAttempts{})
	if err != nil {
		t.Fatal(err)
	}
	if got := g.Blocked(retirable("old", 1000)); got != "" {
		t.Fatalf("blocked %q", got)
	}
}

func TestArchiveKeepsAnEventWithoutARecordedScope(t *testing.T) {
	tx := retirementTx{}
	guard, err := NewRetirementGuardInTx(tx, endedAttempts{})
	if err != nil {
		t.Fatal(err)
	}
	a := domain.AcceptedEvent{Event: domain.Event{ID: "old"}, Sequence: 1, Routed: true, Disposition: "unmatched"}
	why, err := archiveBlockedInTx(tx, guard, ArchivePolicy{}, a)
	if err != nil || why != ArchiveKeptScopeUnrecorded {
		t.Fatalf("got %q, %v, want the scope kept for", why, err)
	}
}
