package github

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// checkStates serves a commit's check runs and workflow runs as given, and
// returns each counted check as "<id> <status>".
func checkStates(t *testing.T, checks, workflows string) string {
	t.Helper()
	c := handlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			fmt.Fprintf(w, `{"total_count":1,"check_runs":[%s]}`, checks)
		case strings.HasSuffix(r.URL.Path, "/status"):
			fmt.Fprint(w, `{"statuses":[]}`)
		case strings.HasSuffix(r.URL.Path, "/actions/runs") && workflows != "":
			fmt.Fprintf(w, `{"total_count":1,"workflow_runs":[%s]}`, workflows)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	runs, _, _, err := c.CheckState(context.Background(), "octo/widgets", "h1")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range runs {
		out = append(out, fmt.Sprintf("%d %s", r.ID, r.Status))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func checkJSON(id, suite int64, app, name, conclusion string) string {
	return fmt.Sprintf(`{"id":%d,"name":%q,"status":"completed","conclusion":%q,"app":{"id":%d,"slug":%q},"check_suite":{"id":%d}}`, id, name, conclusion, len(app), app, suite)
}

// Another App's checks have no workflow, so the App and the name tell them
// apart, and the workflow runs aren't read.
func TestNewestCheckRunsOfOtherApps(t *testing.T) {
	got := checkStates(t, strings.Join([]string{
		checkJSON(12, 2, "circleci", "test", "success"),
		checkJSON(11, 1, "circleci", "test", "failure"),
		checkJSON(10, 3, "buildkite", "test", "failure"),
	}, ","), "")
	if got != "10 completed, 12 completed" {
		t.Fatalf("counted %s", got)
	}
}

func TestNewestCheckRunsOfActions(t *testing.T) {
	run := func(id, suite int64, status, started string) string {
		return fmt.Sprintf(`{"id":%d,"workflow_id":7,"check_suite_id":%d,"event":"pull_request","status":%q,"created_at":"2026-12-25T00:00:0%dZ","run_started_at":%q}`, id, suite, status, suite, started)
	}
	at := func(check, started string) string {
		return strings.TrimSuffix(check, "}") + fmt.Sprintf(`,"started_at":%q}`, started)
	}
	first := run(21, 1, "completed", "2026-12-25T00:00:01Z")
	second := run(22, 2, "completed", "2026-12-25T00:00:02Z")
	for _, tc := range []struct{ name, checks, workflows, want string }{
		{"two jobs of one name in one run", checkJSON(11, 1, actionsApp, "test", "failure") + "," + checkJSON(12, 1, actionsApp, "test", "success"), first, "11 completed, 12 completed"},
		{"the older run re-run after the newer", checkJSON(13, 1, actionsApp, "test", "success") + "," + checkJSON(12, 2, actionsApp, "test", "failure"),
			run(21, 1, "completed", "2026-12-25T00:00:03Z") + "," + second, "13 completed"},
		{"the older run re-running, before its check is made", checkJSON(12, 2, actionsApp, "test", "failure"),
			run(21, 1, "queued", "2026-12-25T00:00:03Z") + "," + second, "12 queued"},
		{"two runs started in the same second", checkJSON(14, 1, actionsApp, "test", "success") + "," + checkJSON(13, 2, actionsApp, "test", "failure"),
			run(21, 1, "completed", "2026-12-25T00:00:02Z") + "," + second, "13 completed"},
		// GitHub copies a job it doesn't re-run into the new attempt, with a new
		// ID and its old start.
		{"a job the older run's re-run kept", at(checkJSON(14, 1, actionsApp, "lint", "success"), "2026-12-25T00:00:01Z") + "," + at(checkJSON(15, 1, actionsApp, "test", "success"), "2026-12-25T00:00:04Z") + "," +
			at(checkJSON(12, 2, actionsApp, "lint", "failure"), "2026-12-25T00:00:02Z") + "," + at(checkJSON(13, 2, actionsApp, "test", "failure"), "2026-12-25T00:00:02Z"),
			run(21, 1, "completed", "2026-12-25T00:00:03Z") + "," + second, "12 completed, 15 completed"},
		{"a run missing from the workflow runs", checkJSON(11, 1, actionsApp, "test", "failure") + "," + checkJSON(12, 2, actionsApp, "test", "success"), second, "11 completed, 12 completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkStates(t, tc.checks, tc.workflows); got != tc.want {
				t.Fatalf("counted %s, want %s", got, tc.want)
			}
		})
	}
}

// A failed read of the workflow runs fails the read of the checks: it is
// never taken for a commit whose older failures all stand.
func TestNewestCheckRunsFailWithTheWorkflowRuns(t *testing.T) {
	c := handlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/check-runs") {
			fmt.Fprintf(w, `{"total_count":1,"check_runs":[%s]}`, checkJSON(11, 1, actionsApp, "test", "failure"))
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	if _, _, _, err := c.CheckState(context.Background(), "octo/widgets", "h1"); !IsStatus(err, http.StatusBadGateway) {
		t.Fatalf("read: %v", err)
	}
}
