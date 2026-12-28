#!/usr/bin/env python3
"""The tests of scripts/main_report.py (make main-report-test). GitHub is stood in for: nothing is called."""
import contextlib
import io
import os
import pathlib
import re
import subprocess
import tempfile
import unittest
from unittest import mock

import main_report

REPO = "o/r"
WORKFLOWS = pathlib.Path(__file__).resolve().parent.parent / ".github" / "workflows"
FLAKY = "2026-12-25T14:43:33.9Z --- FAIL: TestFlaky (0.43s)\n2026-12-25T14:44:21.1Z ##[error]Process completed with exit code 2.\n"


class FakeGitHub:
    """A repository's runs, their attempts, and its issues, behind the calls the report makes."""

    repository = REPO

    def __init__(self):
        self.runs, self.issues, self.comments, self.logs = {}, [], {}, {}
        self.reruns = []
        self.refuse_reruns = False

    def run(self, id, conclusion, jobs=(), file="ci.yml", event="push", branch="main", head=REPO, message="fix: one (#5)\n\nbody"):
        """A run, or another attempt at one. jobs are (name, conclusion, step, log).

        None as a conclusion is still running, and as a log is one that can't be read.
        """
        attempts = self.runs.setdefault(id, [])
        number = len(attempts) + 1
        if attempts and attempts[-1]["conclusion"] is None:
            attempts.pop()
            number -= 1
        listed = []
        for i, (name, ended, step, log) in enumerate(jobs):
            job = id * 100 + number * 10 + i
            self.logs[job] = log
            steps = [{"name": "Set up job", "conclusion": "success"}, {"name": step, "conclusion": ended}, {"name": "Post", "conclusion": "skipped"}]
            listed.append({"id": job, "name": name, "conclusion": ended, "html_url": "https://job/%d" % job, "steps": steps})
        attempts.append({
            "id": id, "run_number": id, "run_attempt": number, "event": event, "head_branch": branch,
            "name": {"ci.yml": "contracts", "docs.yml": "docs"}[file], "path": ".github/workflows/" + file,
            "head_repository": {"full_name": head} if head else None, "head_sha": "%040d" % id,
            "head_commit": {"message": message}, "html_url": "https://github.com/o/r/actions/runs/%d" % id,
            "status": "completed" if conclusion else "in_progress", "conclusion": conclusion, "jobs": listed,
        })

    def fails(self, id, *tests, **how):
        """A run whose unit job fails, and check with it. Without a test, its log names none."""
        log = "".join("2026-12-25T14:43:33.9Z --- FAIL: %s (0.4s)\n" % t for t in tests)
        self.run(id, "failure", [("lint", "success", "Run make lint", FLAKY), ("unit", "failure", "Run make test-unit", log), ("check", "failure", "Run jq", "")], **how)

    def fails_unread(self, id):
        """A run whose unit job fails, with a log that can't be read."""
        self.run(id, "failure", [("unit", "failure", "Run make test-unit", None), ("check", "failure", "Run jq", "")])

    def issue(self, body, user=main_report.BOT, **more):
        self.issues.append({"number": 10 + len(self.issues), "state": "open", "user": {"login": user}, "title": "t", "body": body, **more})
        return self.issues[-1]["number"]

    def get(self, path):
        for pattern, answer in (
            (r"actions/runs/(\d+)/attempts/(\d+)/jobs\?per_page=100", lambda i, n: {"jobs": self.runs[int(i)][int(n) - 1]["jobs"]}),
            (r"actions/runs/(\d+)/attempts/(\d+)", lambda i, n: self.runs[int(i)][int(n) - 1]),
            (r"actions/runs/(\d+)", lambda i: self.runs[int(i)][-1]),
            (r"actions/workflows/([\w.]+)/runs\?branch=main&status=completed&per_page=50", self.listing),
            (r"issues\?state=open&creator=github-actions%5Bbot%5D&per_page=100", lambda: [i for i in self.issues if i["state"] == "open"]),
            (r"issues/(\d+)/comments\?per_page=100&page=(\d+)", lambda i, p: self.comments.get(int(i), [])[(int(p) - 1) * 100:int(p) * 100]),
        ):
            found = re.fullmatch(pattern, path)
            if found:
                return answer(*found.groups())
        raise AssertionError("asked for " + path)

    def listing(self, file):
        last = [attempts[-1] for attempts in self.runs.values()]
        return {"workflow_runs": [r for r in last if r["path"].endswith("/" + file) and r["head_branch"] == "main" and r["status"] == "completed"]}

    def log(self, job):
        return self.logs[job]

    def post(self, path, **fields):
        if path == "issues":
            number = self.issue(fields["body"], title=fields["title"])
            return {"html_url": "https://github.com/o/r/issues/%d" % number}
        comment = re.fullmatch(r"issues/(\d+)/comments", path)
        if comment:
            self.comments.setdefault(int(comment.group(1)), []).append({"user": {"login": main_report.BOT}, "body": fields["body"]})
            return {}
        rerun = re.fullmatch(r"actions/runs/(\d+)/rerun-failed-jobs", path)
        if rerun:
            if self.refuse_reruns:
                raise subprocess.CalledProcessError(1, "gh", stderr=b"HTTP 403")
            self.reruns.append(int(rerun.group(1)))
            self.run(int(rerun.group(1)), None)
            return {}
        raise AssertionError("posted to " + path)


class Report(unittest.TestCase):
    def setUp(self):
        self.github = FakeGitHub()

    def report(self, id, attempt=1):
        """Runs the report. Returns what it wrote: the new issue's body, the new comment, or nothing."""
        issues, comments = len(self.github.issues), sum(map(len, self.github.comments.values()))
        with contextlib.redirect_stderr(io.StringIO()):
            main_report.report(self.github, id, attempt)
        opened = self.github.issues[issues:]
        said = [c for thread in self.github.comments.values() for c in thread][comments:]
        self.assertLessEqual(len(opened) + len(said), 1, "one report writes one thing")
        self.last = "issue" if opened else "comment" if said else ""
        return (opened or said or [{"body": ""}])[-1]["body"]

    def test_a_failure_opens_one_issue_with_the_job_step_test_commit_and_run(self):
        self.github.fails(5, "TestFlaky")
        body = self.report(5)
        self.assertEqual(self.last, "issue")
        for part in (
            "**`contracts` failed on `main`**", "[`unit`](https://job/511), step `Run make test-unit`", "  - `TestFlaky`",
            "[`000000000`](https://github.com/o/r/commit/%040d)" % 5, '"fix: one (#5)"', "[run 5](https://github.com/o/r/actions/runs/5)",
        ):
            self.assertIn(part, body)
        # Not the jobs that passed, nor the one that fails because another did.
        self.assertNotIn("`lint`", body)
        self.assertNotIn("`check`", body)
        self.assertNotIn("passes again", body)
        self.assertEqual(self.github.issues[0]["title"], "main failed its checks: TestFlaky (contracts)")

    def test_a_second_failure_comments_and_opens_nothing(self):
        self.github.fails(5, "TestOne")
        self.report(5)
        self.github.fails(6, "TestTwo")
        self.assertIn("`TestTwo`", self.report(6))
        self.assertEqual(self.last, "comment")
        # Of another workflow too.
        self.github.run(7, "failure", [("build", "failure", "Run npm run build", "")], file="docs.yml")
        self.assertIn("**`docs` failed on `main`**", self.report(7))
        self.assertEqual(self.last, "comment")
        self.assertEqual(len(self.github.issues), 1)

    def test_a_failure_after_the_issue_closed_opens_another(self):
        self.github.fails(5, "TestOne")
        self.report(5)
        self.github.issues[0]["state"] = "closed"
        self.github.fails(6, "TestOne")
        self.report(6)
        self.assertEqual(self.last, "issue")

    def test_a_pull_requests_run_says_nothing(self):
        self.github.fails(5, "TestOne", event="pull_request", branch="agent/issue-1")
        # A fork's branch can be called main.
        self.github.fails(6, "TestOne", event="pull_request", head="fork/r")
        self.github.fails(7, "TestOne", event="pull_request")
        self.github.fails(8, "TestOne", event="push", branch="other")
        self.github.fails(9, "TestOne", event="push", head=None)
        for run in (5, 6, 7, 8, 9):
            self.assertEqual(self.report(run), "", run)
        self.assertEqual(self.github.reruns, [])

    def test_a_run_for_the_merge_queue_says_nothing(self):
        self.github.fails(5, "TestOne", event="merge_group", branch="gh-readonly-queue/main/pr-5-%040d" % 4)
        self.github.fails(6, "TestOne", event="merge_group")
        for run in (5, 6):
            self.assertEqual(self.report(run), "", run)
        self.assertEqual((self.github.issues, self.github.reruns), ([], []))

    def test_a_cancelled_run_says_nothing(self):
        jobs = [("build", "cancelled", "Run npm ci", ""), ("test", "failure", "Run npm test", FLAKY)]
        self.github.run(5, "cancelled", jobs, file="docs.yml")
        self.github.run(6, "success", file="docs.yml")
        self.assertEqual(self.report(5), "")
        # Nor does it hide that main fails, or passes.
        self.github.fails(7, "TestOne", file="docs.yml")
        self.report(7)
        self.github.run(8, "cancelled", jobs, file="docs.yml")
        self.assertEqual(self.report(8), "")
        self.github.run(9, "success", file="docs.yml")
        self.github.run(10, "cancelled", jobs, file="docs.yml")
        self.assertIn("passes again", self.report(9))

    def test_passing_again_is_said_once_and_leaves_the_issue_open(self):
        self.github.fails(5, "TestOne")
        self.report(5)
        self.github.run(6, "success")
        body = self.report(6)
        self.assertIn("**`main` passes again:** `contracts` at [`000000000`]", body)
        self.assertIn("[run 6]", body)
        self.github.run(7, "success")
        self.assertEqual(self.report(7), "")
        self.assertEqual(self.github.issues[0]["state"], "open")
        # And again once it has failed again.
        self.github.fails(8, "TestTwo")
        self.report(8)
        self.github.run(9, "success")
        self.assertIn("passes again", self.report(9))

    def test_a_pass_with_nothing_open_says_nothing(self):
        self.github.run(5, "success")
        self.assertEqual(self.report(5), "")

    def test_main_passes_only_when_every_workflow_that_failed_does(self):
        self.github.fails(5, "TestOne")
        self.report(5)
        self.github.fails(6, file="docs.yml")
        self.report(6)
        self.github.run(7, "success")
        self.assertEqual(self.report(7), "")
        self.github.run(8, "success", file="docs.yml")
        body = self.report(8)
        self.assertIn("`contracts` at", body)
        self.assertIn("`docs` at", body)

    def test_an_older_commit_passing_late_is_not_main_passing(self):
        self.github.fails(6, "TestOne")
        self.report(6)
        self.github.run(5, "success")
        self.assertEqual(self.report(5), "")
        # Nor is the docs passing, while the failed run is being run again.
        self.github.run(7, "success", file="docs.yml")
        self.assertEqual(self.report(7), "")

    def test_an_older_commit_failing_late_is_said_with_main_passing(self):
        self.github.run(6, "success")
        self.github.fails(5, "TestOne")
        body = self.report(5)
        self.assertEqual(self.last, "issue")
        self.assertIn("passes again", body)
        self.github.run(7, "success")
        self.assertEqual(self.report(7), "")

    def test_a_first_failure_is_run_again_once(self):
        self.github.fails(5, "TestOne")
        self.assertIn("are being run again", self.report(5))
        self.assertEqual(self.github.reruns, [5])
        # The same failure on the next commit isn't, and another is.
        self.github.fails(6, "TestOne")
        self.assertIn("already names everything that failed here", self.report(6))
        self.github.fails(7, "TestOne", "TestTwo")
        self.report(7)
        self.assertEqual(self.github.reruns, [5, 7])

    def test_a_pass_on_the_re_run_is_a_flaky_test(self):
        self.github.fails(5, "TestFlaky")
        self.report(5)
        self.github.run(5, "success")
        body = self.report(5, 2)
        self.assertEqual(self.last, "comment")
        self.assertIn("**Flaky, not broken: `contracts` passed when it was re-run on the same commit**", body)
        self.assertIn("  - `TestFlaky`", body)
        self.assertIn("fix the test, and don't look for a fault in that commit's change", body)
        self.assertIn("[run 5, attempt 2](https://github.com/o/r/actions/runs/5/attempts/2)", body)
        self.assertIn("**`main` passes again:**", body)
        self.assertEqual(self.report(5, 2), "")

    def test_a_pass_on_the_re_run_of_a_failure_with_no_test_does_not_blame_one(self):
        self.github.fails(5)
        self.report(5)
        self.github.run(5, "success")
        body = self.report(5, 2)
        self.assertIn("Flaky, not broken", body)
        self.assertIn("names no test", body)
        self.assertNotIn("fix the test", body)

    def test_a_log_that_cannot_be_read_is_not_one_that_names_no_test(self):
        self.github.fails_unread(5)
        body = self.report(5)
        self.assertEqual(self.last, "issue")
        self.assertIn("couldn't read the job's log", body)
        self.assertIn("[`unit`](https://job/510), step `Run make test-unit`", body)
        self.github.run(5, "success")
        body = self.report(5, 2)
        self.assertIn("Flaky, not broken", body)
        self.assertIn("couldn't read the log of `unit`", body)
        for wrong in ("names no test", "the runner or the network", "fix the test"):
            self.assertNotIn(wrong, body)
        # And one that was read isn't called unread.
        self.github.fails(6)
        self.assertNotIn("couldn't read", self.report(6))

    def test_a_failure_whose_log_cannot_be_read_is_not_already_named(self):
        self.github.fails_unread(5)
        self.report(5)
        self.github.fails_unread(6)
        self.assertIn("are being run again", self.report(6))
        self.assertEqual(self.github.reruns, [5, 6])

    def test_what_passed_on_the_re_run_is_not_said_with_a_log_unread(self):
        self.github.fails(5, "TestOne")
        self.report(5)
        self.github.fails_unread(5)
        self.assertNotIn("passed this time", self.report(5, 2))
        self.github.fails_unread(6)
        self.report(6)
        self.github.fails(6, "TestTwo")
        self.assertNotIn("passed this time", self.report(6, 2))

    def test_a_failure_on_the_re_run_is_not_flaky(self):
        self.github.fails(5, "TestBroken", "TestFlaky")
        self.report(5)
        self.github.fails(5, "TestBroken")
        body = self.report(5, 2)
        self.assertIn("failed again when it was re-run on the same commit", body)
        self.assertIn("Failed before and passed this time: `TestFlaky`.", body)
        self.assertNotIn("Flaky, not broken", body)
        self.assertEqual(self.github.reruns, [5])

    def test_the_next_report_says_how_a_re_run_ended_if_its_own_never_started(self):
        self.github.fails(5, "TestFlaky")
        self.report(5)
        self.github.run(5, "success")
        self.github.run(6, "success", file="docs.yml")
        body = self.report(6)
        self.assertIn("Flaky, not broken", body)
        self.assertIn("passes again", body)
        self.assertEqual(self.report(5, 2), "")

    def test_a_report_run_twice_says_nothing_twice(self):
        self.github.fails(5, "TestOne")
        self.report(5)
        self.assertEqual(self.report(5), "")
        self.assertEqual(self.github.reruns, [5])

    def test_the_docs_are_never_run_again(self):
        self.github.fails(5, "TestOne", file="docs.yml")
        self.assertIn("weren't run again", self.report(5))
        self.assertEqual(self.github.reruns, [])

    def test_many_jobs_failing_are_not_run_again(self):
        jobs = [("job %d" % i, "failure", "Run it", "") for i in range(4)] + [("check", "failure", "Run jq", "")]
        self.github.run(5, "failure", jobs)
        self.assertIn("doesn't fail 4 jobs at once", self.report(5))
        self.assertEqual(self.github.reruns, [])
        self.github.issues.clear()
        self.github.run(6, "failure", jobs[1:])
        self.report(6)
        self.assertEqual(self.github.reruns, [6])

    def test_a_re_run_that_cannot_start_does_not_lose_the_report(self):
        self.github.refuse_reruns = True
        self.github.fails(5, "TestOne")
        self.assertIn("couldn't be run again", self.report(5))
        self.assertEqual(self.last, "issue")

    def test_a_run_somebody_is_running_again_already_is_left_to_them(self):
        self.github.fails(5, "TestOne")
        self.github.run(5, None)
        self.assertIn("are being run again", self.report(5))
        self.assertEqual(self.github.reruns, [])

    def test_only_this_scripts_own_words_count(self):
        # Another issue of the same author's, a pull request, and somebody
        # else's issue and comment that carry its marks.
        self.github.issue("Something else")
        self.github.issue("<!-- main-report passing -->", pull_request={})
        self.github.issue("<!-- main-report failed ci.yml 1 1 1 -->", user="someone")
        self.github.fails(5, "TestOne")
        self.report(5)
        self.assertEqual(self.last, "issue")
        number = self.github.issues[-1]["number"]
        self.github.comments[number] = [{"user": {"login": "someone"}, "body": "<!-- main-report passing --> <!-- main-report flaky 5 -->"}]
        self.github.run(5, "success")
        body = self.report(5, 2)
        self.assertIn("Flaky, not broken", body)
        self.assertIn("passes again", body)

    def test_a_long_thread_is_read_to_its_end(self):
        self.github.fails(5, "TestOne")
        self.report(5)
        self.github.comments[self.github.issues[0]["number"]] = [{"user": {"login": "someone"}, "body": "hm"} for _ in range(100)]
        self.github.run(6, "success")
        self.report(6)
        self.github.run(7, "success")
        self.assertEqual(self.report(7), "")

    def test_a_commits_message_notifies_nobody_and_is_no_mark(self):
        self.github.fails(5, "TestOne", message="fix: `x` for @someone <!-- main-report flaky 5 -->")
        body = self.report(5)
        self.assertNotIn("@someone", body)
        self.github.run(5, "success")
        self.assertIn("Flaky, not broken", self.report(5, 2))

    def test_a_workflow_that_never_started_is_a_failure(self):
        self.github.run(5, "startup_failure")
        self.assertIn("No job started", self.report(5))
        self.assertEqual(self.github.issues[0]["title"], "main failed its checks: no job started (contracts)")


class Log(unittest.TestCase):
    def named(self, *lines):
        return main_report.read_log("".join("2026-12-25T14:43:33.8992867Z %s\n" % line for line in lines))

    def test_the_tests_each_tool_names(self):
        for lines, tests in [
            (["--- FAIL: TestDev (3.77s)", "FAIL", "FAIL\tgithub.com/o/r/integration\t23.548s"], ["TestDev"]),
            # The pool's line and go test's own name one test.
            (["--- FAIL TestDev (0.4s)", "--- FAIL: TestDev (0.43s)"], ["TestDev"]),
            (["--- FAIL TestDev: the process ended before the test did (exit status 2, after 3.0s)"], ["TestDev"]),
            (["--- FAIL: 3 tests in the same process never ran: TestA TestB TestC"], []),
            (["--- FAIL: TestAll (0.00s)", "    --- FAIL: TestAll/one (2.07s)", "--- FAIL: TestAllOthers (0.00s)"], ["TestAll/one", "TestAllOthers"]),
            (["panic: test timed out after 20m0s", "\trunning tests:", "\t\tTestStuck (19m58s)"], ["TestStuck"]),
            (["\x1b[31m✖ answers a request \x1b[90m(12.3ms)\x1b[39m\x1b[39m"], ["answers a request"]),
            (["not ok 1 - src/weather.test.ts"], ["src/weather.test.ts"]),
            (["FAIL: test_a (__main__.Plan.test_a)"], ["test_a (__main__.Plan.test_a)"]),
            (["--- PASS: TestDev (3.77s)", "=== RUN   TestDev", "ok 1 - src/weather.test.ts"], []),
        ]:
            self.assertEqual(self.named(*lines)[0], tests, lines)

    def test_errors_but_not_the_exit_code(self):
        tests, errors = self.named("##[error]save_test.go:66:2: this value of own is never used (SA4006)", "##[error]Process completed with exit code 2.")
        self.assertEqual((tests, errors), ([], ["save_test.go:66:2: this value of own is never used (SA4006)"]))


class Gh(unittest.TestCase):
    """The calls themselves, against a gh that fails as often as it is told to."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.dir = pathlib.Path(tmp.name)
        gh = self.dir / "gh"
        gh.write_text(
            '#!/bin/sh\ncd "$(dirname "$0")"\necho "$*" >>calls\ncat >>sent\n'
            'if [ "$(wc -l <calls)" -le "$(cat failures)" ]; then echo "HTTP 502" >&2; exit 1; fi\necho \'{"a": 1}\'\n'
        )
        gh.chmod(0o755)
        path = mock.patch.dict(os.environ, {"PATH": "%s:%s" % (self.dir, os.environ["PATH"])})
        path.start()
        self.addCleanup(path.stop)
        sleep = mock.patch("time.sleep")
        self.slept = sleep.start()
        self.addCleanup(sleep.stop)

    def failing(self, times):
        (self.dir / "failures").write_text(str(times))
        (self.dir / "calls").write_text("")
        return main_report.GitHub(REPO)

    def calls(self):
        return (self.dir / "calls").read_text().splitlines()

    def test_a_read_is_tried_again(self):
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(self.failing(2).get("issues/1"), {"a": 1})
            self.assertEqual(self.calls(), ["api repos/o/r/issues/1"] * 3)
            with self.assertRaises(subprocess.CalledProcessError):
                self.failing(3).get("issues/1")
            self.assertIsNone(self.failing(3).log(7))

    def test_a_log_with_colour_codes_is_read_by_a_new_gh_and_an_old_one(self):
        log = "2026-12-25T14:43:33.9Z \x1b[31m--- FAIL: TestDev (3.77s)\x1b[0m\n"
        (self.dir / "log").write_text(log)
        new = 'case "$*" in *--allow-escape-sequences*) cat log;; *) echo "pass --allow-escape-sequences" >&2; exit 1;; esac'
        old = 'case "$*" in *--allow-escape-sequences*) echo "unknown flag: --allow-escape-sequences" >&2; exit 1;; *) cat log;; esac'
        flagged, plain = "api repos/o/r/actions/jobs/7/logs --allow-escape-sequences", "api repos/o/r/actions/jobs/7/logs"
        for gh, calls in ((new, [flagged]), (old, [flagged, plain])):
            (self.dir / "calls").write_text("")
            (self.dir / "gh").write_text('#!/bin/sh\ncd "$(dirname "$0")"\necho "$*" >>calls\n%s\n' % gh)
            read = main_report.GitHub(REPO).log(7)
            self.assertEqual(read, log)
            self.assertEqual(main_report.read_log(read)[0], ["TestDev"])
            self.assertEqual(self.calls(), calls)

    def test_a_write_is_not(self):
        with self.assertRaises(subprocess.CalledProcessError):
            self.failing(1).post("issues", title="t")
        self.assertEqual(self.calls(), ["api repos/o/r/issues -X POST --input -"])
        self.assertEqual((self.dir / "sent").read_text(), '{"title": "t"}')

    def test_a_dry_run_writes_nothing(self):
        self.failing(0)
        with contextlib.redirect_stdout(io.StringIO()) as out:
            main_report.GitHub(REPO, dry_run=True).post("issues", title="t")
        self.assertEqual(self.calls(), [])
        self.assertIn("title: t", out.getvalue())


class Workflow(unittest.TestCase):
    """What main-report.yml says of the other workflows. Nothing else would notice it was wrong: it would only stay silent."""

    def read(self, file):
        return (WORKFLOWS / file).read_text()

    def test_it_follows_every_workflow_a_push_to_main_starts(self):
        started = set()
        for path in WORKFLOWS.glob("*.yml"):
            text = path.read_text()
            if re.search(r"^  push:\n    branches: \[main\]", text, re.M):
                started.add(re.search(r"^name: (.+)$", text, re.M).group(1))
        followed = re.search(r"^    workflows: \[(.+)\]$", self.read("main-report.yml"), re.M).group(1)
        self.assertEqual(set(followed.split(", ")), started)
        self.assertIn("contracts", started)
        # Of main itself, not of the branches the merge queue makes.
        self.assertRegex(self.read("main-report.yml"), r"(?m)^    branches: \[main\]$")

    def test_what_it_runs_again_cancels_nothing(self):
        # A push to main has a group of its own, its commit's.
        self.assertEqual(main_report.RERUN, ("ci.yml",))
        self.assertIn("github.event_name == 'push' && github.sha ||", self.read("ci.yml"))
        self.assertRegex(self.read("ci.yml"), r"(?m)^  %s:$" % main_report.GATE)

    def test_no_other_workflow_waits_in_its_group(self):
        for path in WORKFLOWS.glob("*.yml"):
            if path.name != "main-report.yml":
                self.assertNotIn("main-report", path.read_text(), path.name)


if __name__ == "__main__":
    unittest.main()
