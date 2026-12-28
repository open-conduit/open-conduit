package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// OpChecksLog reads a failed GitHub Actions job's log, on a PR's head or in a
// workflow run.
const OpChecksLog = "github.checks.log"

const (
	// maxLogExcerpt bounds the log text a call returns inline.
	maxLogExcerpt = 64 << 10
	// logLinesBefore and logLinesAfter are the lines kept around each line
	// the runner marked as an error: the marker usually only says the step
	// exited, and what failed is above it.
	logLinesBefore = 100
	logLinesAfter  = 5
	// logTailLines is what an excerpt keeps of a log with no error marker.
	logTailLines = 200
	// logMarksRoom is what an excerpt leaves for the lines saying what was
	// left out before and after a step.
	logMarksRoom = 128
)

type checksLogInput struct {
	Check  string `json:"check,omitempty" doc:"the failed check's name as github.checks shows it (the job's name, with run); may be left out when exactly one GitHub Actions job failed"`
	Number int    `json:"number,omitempty" doc:"the PR whose check to read; defaults to the open PR of this Work's issue, and is required for any other unless run is given"`
	Run    string `json:"run,omitempty" doc:"a GitHub Actions workflow run to read instead of a PR's checks, such as a deploy or scheduled run on the default branch: its ID, or its link or a link to one of its jobs; an ID alone means the run's latest attempt, and a link to a job or an attempt (ending /attempts/<n>) reads that one, even while the run is being run again"`
	Repo   string `json:"repo,omitempty" doc:"the repository (owner/name) the PR or run is in; defaults to the one a run's link names, else this Work's own, else this project's only one"`
	SaveTo string `json:"save_to,omitempty" doc:"a path the os client saves the whole log to (its last 10 MiB), instead of returning the failing part"`
}

// runHint tells a caller with no PR to name what it can name instead.
const runHint = "; to read a workflow run that has no PR, such as a deploy on the default branch, pass run (its ID or link) instead"

// attemptHint tells a caller whose run names no attempt or job, and so means
// its latest attempt, how to read an earlier one: a run being run again keeps
// the failure there. It is empty for any other call.
func attemptHint(run string) string {
	if ref, ok := parseRun(run); !ok || ref.Attempt != 0 || ref.Job != 0 {
		return ""
	}
	return "; if the run is being run again, pass the failed job's link, or the run's link ending /attempts/<n>, as run to read an earlier attempt"
}

// checksLog returns the failing part of an Actions job's log, or saves the
// whole log. The job is one on a PR's current head, or one of the workflow
// run the call names, whatever commit that ran on. Either way it is in a
// repository the Work may read, so a call can't name another repository's
// job. The log is CI output: the agent reads it as data.
func (t *Tools) checksLog(ctx context.Context, b *bound, data json.RawMessage) (any, error) {
	var in checksLogInput
	if err := decode(data, &in); err != nil {
		return nil, err
	}
	in.Check, in.Run = strings.TrimSpace(in.Check), strings.TrimSpace(in.Run)
	var (
		src Source
		job ActionsJob
		out map[string]any
		err error
	)
	if in.Run != "" {
		src, job, out, err = t.runJob(ctx, b, in)
	} else {
		src, job, out, err = t.headJob(ctx, b, in)
	}
	if err != nil {
		return nil, err
	}
	repo, c := src.Settings.Repo, src.Client
	if job.Status != "completed" {
		return nil, refuse("job_running", "%q is still %s, and GitHub has no log for it until it finishes%s", job.Name, job.Status, attemptHint(in.Run))
	}
	log, size, err := c.JobLog(ctx, repo, job.ID)
	if IsStatus(err, http.StatusNotFound) || IsStatus(err, http.StatusGone) {
		return nil, noLog(job)
	}
	if err != nil {
		return nil, actionsRefusal(repo, err)
	}
	if in.SaveTo != "" {
		return t.fileResult(ctx, SafeName(job.Name)+".log", "text/plain; charset=utf-8", log, in.SaveTo)
	}
	step := failedStep(job)
	excerpt, cut, inStep := logExcerpt(log, step, maxLogExcerpt)
	for k, v := range map[string]any{"check": job.Name, "conclusion": job.Conclusion, "url": job.HTMLURL, "size": size, "truncated": cut, "log": excerpt} {
		out[k] = v
	}
	if step.Name != "" {
		out["step"] = step.Name
	}
	switch {
	case cut && inStep:
		out["note"] = "this is from the failed step's part of the log; pass save_to to save the whole log and search it"
	case cut:
		out["note"] = "this is the part around the job's errors; pass save_to to save the whole log and search it"
	}
	return out, nil
}

// headJob is the job a call means on a PR's current head, with what the
// result says about the PR.
func (t *Tools) headJob(ctx context.Context, b *bound, in checksLogInput) (Source, ActionsJob, map[string]any, error) {
	fail := func(err error) (Source, ActionsJob, map[string]any, error) { return Source{}, ActionsJob{}, nil, err }
	src, err := t.pullSource(b, in.Repo)
	if err != nil {
		return fail(err)
	}
	p, err := t.checksPull(ctx, b, src, in.Number, runHint)
	if err != nil {
		return fail(err)
	}
	jobs, err := src.Client.HeadJobs(ctx, src.Settings.Repo, p.Head.SHA)
	if err != nil {
		return fail(actionsRefusal(src.Settings.Repo, err))
	}
	job, err := pickJob(jobs, in.Check, fmt.Sprintf("PR #%d's head", p.Number), "")
	if err != nil {
		return fail(err)
	}
	return src, job, map[string]any{"pr": p.Number, "sha": p.Head.SHA}, nil
}

// runJob is the job a call means in the workflow run it names, with what the
// result says about the run.
func (t *Tools) runJob(ctx context.Context, b *bound, in checksLogInput) (Source, ActionsJob, map[string]any, error) {
	fail := func(err error) (Source, ActionsJob, map[string]any, error) { return Source{}, ActionsJob{}, nil, err }
	if in.Number != 0 {
		return fail(refuse("invalid_input", "pass number (a PR) or run (a workflow run), not both"))
	}
	ref, ok := parseRun(in.Run)
	if !ok {
		return fail(refuse("invalid_input", "run must be a workflow run's ID or its link (https://<host>/<owner>/<repo>/actions/runs/<id>)"))
	}
	repo := strings.TrimSpace(in.Repo)
	if ref.Repo != "" {
		if repo != "" && !strings.EqualFold(repo, ref.Repo) {
			return fail(refuse("invalid_input", "the run's link is in %s, not %s", ref.Repo, repo))
		}
		repo = ref.Repo
	}
	src, err := t.pullSource(b, repo)
	if err != nil {
		return fail(err)
	}
	repo, c := src.Settings.Repo, src.Client
	if ref.Host != "" && !strings.EqualFold(ref.Host, c.host) {
		return fail(refuse("foreign_link", "the run's link is on %s, and %s is on %s", ref.Host, repo, c.host))
	}
	found := func(job ActionsJob) (Source, ActionsJob, map[string]any, error) {
		return src, job, map[string]any{"run": ref.ID, "sha": job.HeadSHA}, nil
	}
	if ref.Job != 0 {
		job, err := c.Job(ctx, repo, ref.Job)
		if err != nil {
			return fail(actionsRefusal(repo, err))
		}
		if job.RunID != ref.ID {
			return fail(refuse("not_found", "job %d isn't one of run %d's", ref.Job, ref.ID))
		}
		// A check naming another of the run's jobs is what the caller is after.
		if in.Check == "" || in.Check == job.Name {
			return found(job)
		}
	}
	jobs, err := c.RunJobs(ctx, repo, ref.ID, ref.Attempt)
	if err != nil {
		return fail(actionsRefusal(repo, err))
	}
	job, err := pickJob(jobs, in.Check, fmt.Sprintf("run %d", ref.ID), attemptHint(in.Run))
	if err != nil {
		return fail(err)
	}
	return found(job)
}

// runRef is a workflow run a call names. Host and Repo are empty when it gave
// only an ID; Attempt and Job are 0 unless its link names them.
type runRef struct {
	Host, Repo       string
	ID, Job, Attempt int64
}

var runLink = regexp.MustCompile(`^https?://([^/?#@]+)/([\w.-]+/[\w.-]+)/actions/runs/(\d+)(?:/attempts/(\d+))?(?:/job/(\d+))?/?(?:[?#].*)?$`)

// parseRun reads a workflow run's ID, its link, or a link to one of its
// attempts or jobs.
func parseRun(s string) (runRef, bool) {
	if id, err := strconv.ParseInt(s, 10, 64); err == nil {
		return runRef{ID: id}, id > 0
	}
	m := runLink.FindStringSubmatch(s)
	if m == nil {
		return runRef{}, false
	}
	ref := runRef{Host: m[1], Repo: m[2]}
	for i, to := range []*int64{&ref.ID, &ref.Attempt, &ref.Job} {
		if m[3+i] == "" {
			continue
		}
		n, err := strconv.ParseInt(m[3+i], 10, 64)
		if err != nil || n <= 0 {
			return runRef{}, false
		}
		*to = n
	}
	return ref, true
}

// failedStep is the step that failed a job: the first to fail, since the
// steps after it only ran to report or clean up. A step whose failure the
// workflow tolerates (continue-on-error) concludes success, so it isn't one.
// It is the zero step when GitHub names none.
func failedStep(j ActionsJob) ActionsStep {
	var other ActionsStep
	for _, s := range j.Steps {
		if s.Conclusion == "failure" {
			return s
		}
		if other.Name == "" && badConclusions[s.Conclusion] {
			other = s
		}
	}
	return other
}

// actionsRefusal says what a refused Actions read needs. Minting a token for
// a permission the App wasn't granted is a 422, the read itself a 403.
func actionsRefusal(repo string, err error) error {
	if IsStatus(err, http.StatusForbidden) || IsStatus(err, http.StatusUnprocessableEntity) {
		return refuse("github_forbidden", "this connection can't read GitHub Actions logs on %s: it needs Actions read; ask the owner to grant it to the connection", repo)
	}
	return err
}

// noLog says why a finished job has no log. The connection has just read the
// job itself, so a missing log is the job's doing and not a permission's: one
// that never ran a step wrote none.
func noLog(j ActionsJob) error {
	switch {
	case len(j.Steps) > 0:
		return refuse("no_log", "GitHub has no log for %q, which concluded %s; its page is %s", j.Name, j.Conclusion, j.HTMLURL)
	case j.Conclusion == "skipped":
		return refuse("no_log", "%q was skipped, so GitHub has no log for it", j.Name)
	case j.Conclusion == "cancelled":
		return refuse("no_log", "%q was cancelled before it ran, so GitHub has no log for it", j.Name)
	}
	return refuse("no_log", "%q concluded %s without running a step, so GitHub has no log for it; its page may say why: %s", j.Name, j.Conclusion, j.HTMLURL)
}

// failedJob reports whether github.checks counts a job's conclusion as a
// failure.
func failedJob(j ActionsJob) bool { return badConclusions[j.Conclusion] }

// pickJob is the job a call means among those of where, a PR's head or a run.
// A name can recur on one head (two workflows, or a push and a pull_request
// run): a failed one is what the caller is after, and the newest of those.
// hint ends the refusal when none failed.
func pickJob(jobs []ActionsJob, check, where, hint string) (ActionsJob, error) {
	if check == "" {
		var names []string
		for _, j := range jobs {
			if failedJob(j) && !slices.Contains(names, j.Name) {
				names = append(names, j.Name)
			}
		}
		switch len(names) {
		case 0:
			return ActionsJob{}, refuse("no_failed_job", "no GitHub Actions job has failed on %s; a check from another CI keeps its log at the link github.checks gives%s", where, hint)
		case 1:
			check = names[0]
		default:
			slices.Sort(names)
			return ActionsJob{}, refuse("missing_field", "several jobs failed on %s; name one as check: %s", where, strings.Join(names, ", "))
		}
	}
	var best ActionsJob
	for _, j := range jobs {
		if j.Name != check {
			continue
		}
		if best.ID == 0 || failedJob(j) && !failedJob(best) || failedJob(j) == failedJob(best) && j.ID > best.ID {
			best = j
		}
	}
	if best.ID == 0 {
		return ActionsJob{}, refuse("not_found", "%s has no GitHub Actions job named %q; a check from another CI keeps its log at the link github.checks gives", where, check)
	}
	return best, nil
}

// logStamp is the timestamp GitHub starts each log line with.
var logStamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z `)

// logExcerpt is the part of a job's log worth reading, within limit bytes,
// whether anything was left out, and whether what is left is the failed
// step's own. It is all of a log that fits, else what the failed step wrote:
// a later step that reports the failure or cleans up can log more, and errors
// of its own. A step that is itself too long, or a log whose step can't be
// told, is cut to the lines around each line the runner marked ##[error],
// else to its end. When that is still over the limit its end is kept, where a
// failure's summary is.
func logExcerpt(log []byte, step ActionsStep, limit int) (excerpt string, cut, inStep bool) {
	text := strings.ToValidUTF8(string(bytes.TrimPrefix(log, []byte("\xef\xbb\xbf"))), "\uFFFD")
	lines := strings.Split(strings.TrimRight(text, "\r\n"), "\n")
	stamps := make([]time.Time, len(lines))
	for i, l := range lines {
		l = strings.TrimRight(l, "\r")
		stamp := logStamp.FindString(l)
		lines[i] = l[len(stamp):]
		if at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(stamp)); err == nil {
			stamps[i] = at
		} else if i > 0 {
			stamps[i] = stamps[i-1]
		}
	}
	whole := strings.Join(lines, "\n")
	if len(whole) <= limit {
		return whole, false, false
	}
	from, to := stepLines(lines, stamps, step)
	inStep = from < to
	if !inStep {
		from, to = 0, len(lines)
	}
	size := 0
	for _, l := range lines[from:to] {
		size += len(l) + 1
	}
	keep := make([]bool, len(lines))
	marked := false
	for i := from; i < to; i++ {
		if !strings.Contains(lines[i], "##[error]") {
			continue
		}
		marked = true
		for k := max(from, i-logLinesBefore); k <= min(to-1, i+logLinesAfter); k++ {
			keep[k] = true
		}
	}
	switch {
	case size <= limit-logMarksRoom:
		for k := from; k < to; k++ {
			keep[k] = true
		}
	case !marked:
		for k := max(from, to-logTailLines); k < to; k++ {
			keep[k] = true
		}
	}
	var out strings.Builder
	for i := 0; i < len(lines); {
		if keep[i] {
			out.WriteString(lines[i])
			out.WriteByte('\n')
			i++
			continue
		}
		from := i
		for i < len(lines) && !keep[i] {
			i++
		}
		fmt.Fprintf(&out, "[... %d lines left out ...]\n", i-from)
	}
	excerpt = strings.TrimRight(out.String(), "\n")
	if len(excerpt) > limit {
		const mark = "[... earlier output left out ...]\n"
		rest := excerpt[len(excerpt)-(limit-len(mark)):]
		// Start on a whole line when the kept part holds a line break.
		if i := strings.IndexByte(rest, '\n'); i >= 0 && i < len(rest)-1 {
			rest = rest[i+1:]
		}
		excerpt = mark + strings.ToValidUTF8(rest, "")
	}
	return excerpt, true, inStep
}

// stepLines is the range of a job log's lines a step wrote, empty when that
// can't be told. The log doesn't name its steps, so they are matched by time.
// GitHub gives a step's times in whole seconds: the range can take in a few
// of its neighbours' lines, but never misses the step's own.
func stepLines(lines []string, stamps []time.Time, step ActionsStep) (from, to int) {
	if step.StartedAt == nil {
		return 0, 0
	}
	for from < len(lines) && stamps[from].Before(*step.StartedAt) {
		from++
	}
	if step.CompletedAt == nil {
		return from, len(lines)
	}
	failed := false
	for to = from; to < len(lines); to++ {
		if !stamps[to].Before(step.CompletedAt.Add(time.Second)) {
			break
		}
		// In the step's last second, the next step's opening line after an
		// error ends it. A step that began in that same second is left whole:
		// the error could be the step's before it.
		if stamps[to].Before(*step.CompletedAt) || !step.CompletedAt.After(*step.StartedAt) {
			continue
		}
		if failed && (strings.HasPrefix(lines[to], "##[group]Run ") || strings.HasPrefix(lines[to], "Post job cleanup.")) {
			break
		}
		failed = failed || strings.HasPrefix(lines[to], "##[error]")
	}
	return from, to
}

// readTail reads r to its end and returns its last limit bytes and its whole
// size, holding at most twice limit however long r is.
func readTail(r io.Reader, limit int) ([]byte, int64, error) {
	var kept []byte
	var size int64
	chunk := make([]byte, 64<<10)
	for {
		n, err := r.Read(chunk)
		kept = append(kept, chunk[:n]...)
		size += int64(n)
		if len(kept) >= 2*limit {
			kept = append(kept[:0], kept[len(kept)-limit:]...)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, 0, err
		}
	}
	if len(kept) > limit {
		kept = kept[len(kept)-limit:]
	}
	return kept, size, nil
}
