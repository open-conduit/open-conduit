#!/usr/bin/env python3
"""Keeps an issue open about main from when it fails its checks.

    scripts/main_report.py RUN_ID ATTEMPT [--dry-run]

main-report.yml runs this whenever a run of the checks finishes on main, with
that run and which attempt at it finished. Nobody watches main, so a failure
there has to reach someone by itself:

  a run fails, no issue open    opens one: the workflow, the jobs and steps,
                                the tests their logs name, the commit
  a run fails, an issue open    comments on it
  a failed run is re-run        comments with what came of it: a pass on the
                                same commit is a flaky test, and a second
                                failure is not
  main passes again             comments, once

It never closes the issue. A pass doesn't say the cause is gone (most
failures on main have been tests that fail now and then), so that is for
whoever fixes it. A cancelled run is no failure: a newer one replaced it, or
a person stopped it. Nor is a pull request's run, whatever its branch is
called, or a run for the merge queue: what fails there doesn't reach main.

The first failure of its kind also has its failed jobs run again, once and at
the same time as the issue opens rather than before: a real failure is
reported without waiting for them, and an agent can't re-run a job itself.
See rerun for when it doesn't.

What has been said is kept in the issue, in comments HTML hides (MARK), so a
report run twice says nothing twice. Only this script's own posts are read
for them: anyone can comment on a public repository's issue.

A re-run started with a workflow's own token does start this workflow again
when it finishes. GitHub's docs don't say so, but both of the first two did
(issues 1730 and 1843). In case that report fails or never starts, every
report also looks at how the runs the issue names have ended since.

It needs gh, GITHUB_REPOSITORY and a GH_TOKEN that can write issues and
actions. --dry-run reads the same and prints what it would write.
"""
import json
import os
import re
import subprocess
import sys
import time

# Who a workflow's own token writes as.
BOT = "github-actions[bot]"
FAILED = ("failure", "timed_out", "startup_failure")

# The workflows whose failed jobs may be run again. Not docs.yml: its runs on
# main share a group that cancels the one in progress, so a re-run of an old
# commit would stop a newer one's deploy and publish the older site.
RERUN = ("ci.yml",)
# More jobs than this failing together is no flaky test, and running them all
# again would take the runners that the pull request with the fix needs.
RERUN_AT_MOST = 3

# The job of ci.yml that fails because another did.
GATE = "check"

# What gh says of a flag it is too old to have.
UNKNOWN_FLAG = b"unknown flag"

MARK = "<!-- main-report %s -->"
MARKS = re.compile(r"<!-- main-report (.*?) -->")


class GitHub:
    """The repository's API, through gh."""

    def __init__(self, repository, dry_run=False):
        self.repository = repository
        self.dry_run = dry_run

    def call(self, path, *flags, body=b""):
        done = subprocess.run(
            ("gh", "api", "repos/%s/%s" % (self.repository, path)) + flags,
            input=body, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=True,
        )
        return done.stdout.decode(errors="replace")

    def read(self, path, *flags):
        for wait in (2, 10, None):
            try:
                return self.call(path, *flags)
            except subprocess.CalledProcessError as err:
                if wait is None or UNKNOWN_FLAG in err.stderr:
                    raise
                print("%s: %s" % (path, err.stderr.decode(errors="replace").strip()), file=sys.stderr)
                time.sleep(wait)

    def get(self, path):
        return json.loads(self.read(path))

    def log(self, job):
        """A job's log, or None if it can't be read: a report without a test's name beats none."""
        # Tools colour what they log, and gh prints no colour codes without
        # this flag. A gh from before it knew the flag prints them anyway.
        for flags in (("--allow-escape-sequences",), ()):
            try:
                return self.read("actions/jobs/%s/logs" % job, *flags)
            except subprocess.CalledProcessError as err:
                if UNKNOWN_FLAG not in err.stderr:
                    break
        return None

    def post(self, path, **fields):
        if self.dry_run:
            print("POST %s" % path)
            for name, value in fields.items():
                print("%s: %s" % (name, value))
            return {}
        # Not tried again: one that seemed to fail may have been posted.
        return json.loads(self.call(path, "-X", "POST", "--input", "-", body=json.dumps(fields).encode()) or "{}")


def clean(text):
    """Text from a log or a commit, made safe to quote: it notifies nobody and can't pass for a mark."""
    return text.replace("`", "").replace("@", "@\u200b").replace("<!--", "<! --").strip()


def file_of(run):
    return run["path"].split("@")[0].rsplit("/", 1)[-1]


def on_main(run, repository):
    """Whether it is a run of main itself. A fork's pull request can come from a branch called main."""
    return (
        run["event"] in ("push", "workflow_dispatch")
        and run["head_branch"] == "main"
        and (run.get("head_repository") or {}).get("full_name") == repository
    )


# How the tests here name one that failed: go test and scripts/test-pool, go
# test's list of what was running when it timed out, node --test's two
# reporters, and Python's unittest.
TEST_NAMES = (
    re.compile(r"^\s*--- FAIL:? ((?:Test|Example|Fuzz)[^\s:]*)"),
    re.compile(r"^\t+((?:Test|Example|Fuzz)\S*) \([\dhms.]+\)$"),
    re.compile(r"^\s*✖ (.+) \([\d.]+ms\)$"),
    re.compile(r"^\s*not ok \d+ - (.+)$"),
    re.compile(r"^(?:FAIL|ERROR): (\w+ \([\w.]+\))$"),
)


def read_log(log):
    """What a job's log says failed: the tests it names, else the errors it marks."""
    tests, errors = [], []
    for line in log.splitlines():
        # Each line starts with the time, and tools colour what follows.
        line = re.sub(r"\x1b\[[0-9;]*m", "", re.sub(r"^\ufeff?\d{4}-\d\d-\d\dT\S+Z ", "", line)).rstrip()
        for pattern in TEST_NAMES:
            found = pattern.match(line)
            if found:
                tests.append(clean(found.group(1)))
        if line.startswith("##[error]") and "Process completed with exit code" not in line:
            errors.append(clean(line[len("##[error]"):])[:300])
    tests = list(dict.fromkeys(tests))
    # A Go test fails when a part of it does: name the part.
    tests = [t for t in tests if not any(other.startswith(t + "/") for other in tests)]
    return tests[:20], list(dict.fromkeys(errors))[:5]


def what_failed(github, run_id, attempt):
    """The jobs that failed in one attempt at a run, each with its step and tests."""
    jobs = github.get("actions/runs/%s/attempts/%s/jobs?per_page=100" % (run_id, attempt))["jobs"]
    jobs = [job for job in jobs if job["conclusion"] not in ("success", "skipped", "neutral", None)]
    jobs = [job for job in jobs if job["name"] != GATE] or jobs
    broken = []
    for job in jobs:
        steps = [s["name"] for s in job.get("steps") or [] if s["conclusion"] not in ("success", "skipped", "neutral", None)]
        log = github.log(job["id"])
        tests, errors = read_log(log or "")
        broken.append({
            "job": clean(job["name"]),
            "url": job["html_url"],
            "conclusion": job["conclusion"],
            "step": clean(steps[0]) if steps else "",
            "tests": tests,
            "errors": errors,
            "read": log is not None,
        })
    return broken


def unread(broken):
    """The jobs whose logs couldn't be read, so what failed in them isn't known."""
    return [job["job"] for job in broken if not job["read"]]


def names(broken):
    """What to call the failure: its tests, and the jobs that name none."""
    return list(dict.fromkeys(name for job in broken for name in job["tests"] or [job["job"]]))


def listed(broken):
    if not broken:
        return "No job started, so the workflow's own file may be at fault."
    lines = []
    for job in broken:
        line = "- Job [`%s`](%s)" % (job["job"], job["url"])
        if job["step"]:
            line += ", step `%s`" % job["step"]
        if job["conclusion"] != "failure":
            line += " (%s)" % job["conclusion"]
        lines.append(line)
        lines += ["  - `%s`" % name for name in job["tests"] or job["errors"]]
        if not job["read"]:
            lines.append("  - This report couldn't read the job's log, so it can't say which test failed, if one did.")
    return "\n".join(lines)


def commit(run):
    return "[`%s`](%s/commit/%s)" % (run["head_sha"][:9], run["html_url"].split("/actions/")[0], run["head_sha"])


def link(run):
    if run["run_attempt"] > 1:
        return "[run %s, attempt %s](%s/attempts/%s)" % (run["id"], run["run_attempt"], run["html_url"], run["run_attempt"])
    return "[run %s](%s)" % (run["id"], run["html_url"])


class Said:
    """What the issue says already, from this script's own posts on it."""

    def __init__(self, posts=()):
        self.text = ""
        self.failed = {}  # run ID: its workflow's file, its number, its last attempt known to have failed
        self.flaky = set()  # IDs of the runs that then passed
        self.passing = False  # whether main passing is the last that was said of it
        for post in posts:
            self.add(post)

    def add(self, post):
        self.text += post + "\n"
        for mark in MARKS.findall(post):
            kind, *rest = mark.split()
            if kind == "failed":
                self.failed[int(rest[1])] = {"file": rest[0], "number": int(rest[2]), "attempt": int(rest[3])}
                self.passing = False
            elif kind == "flaky":
                self.flaky.add(int(rest[0]))
            elif kind == "passing":
                self.passing = True

    def names(self, broken):
        # A job whose log couldn't be read may have failed in some new way.
        return bool(broken) and not unread(broken) and all("`%s`" % name in self.text for name in names(broken))


def rerun(github, run, broken, said):
    """Runs the failed jobs once more, if that can tell a flaky test from a fault. Says what it did."""
    if file_of(run) not in RERUN:
        return "Its failed jobs weren't run again, since a re-run of `%s` can cancel a newer commit's run." % clean(run["name"])
    if not broken:
        return ""
    if len(broken) > RERUN_AT_MOST:
        return "Its failed jobs weren't run again: a flaky test doesn't fail %d jobs at once." % len(broken)
    if said.names(broken):
        return "This issue already names everything that failed here, so the failed jobs weren't run again."
    if github.get("actions/runs/%s" % run["id"])["run_attempt"] == run["run_attempt"]:
        try:
            github.post("actions/runs/%s/rerun-failed-jobs" % run["id"])
        except subprocess.CalledProcessError as err:
            print("no re-run: %s" % err.stderr.decode(errors="replace").strip(), file=sys.stderr)
            return "Its failed jobs couldn't be run again, so whether this is a flaky test isn't known."
    return (
        "Its failed jobs are being run again on the same commit, and a comment here will say what came of it. "
        "If they pass, it is a flaky test: fix the test, and don't look for a fault in that commit's change. "
        "If they fail again, `main` is broken until the cause is fixed."
    )


def failure(github, run, said):
    """What to say of a failed run, and what failed in it."""
    broken = what_failed(github, run["id"], run["run_attempt"])
    before = said.failed.get(run["id"])
    if before:
        text = "**`%s` failed again when it was re-run on the same commit**, %s: %s. So this is not a one-off." % (clean(run["name"]), commit(run), link(run))
        after = ""
        first, now = what_failed(github, run["id"], before["attempt"]), names(broken)
        passed = [name for name in names(first) if name not in now]
        # With a log unread, a test missing from either list may have failed all the same.
        if passed and not unread(first + broken):
            after = "Failed before and passed this time: %s." % ", ".join("`%s`" % name for name in passed)
    else:
        title = clean(run["head_commit"]["message"].split("\n")[0])
        text = "**`%s` failed on `main`** at %s, \"%s\": %s." % (clean(run["name"]), commit(run), title, link(run))
        after = rerun(github, run, broken, said)
    mark = MARK % "failed %s %s %s %s" % (file_of(run), run["id"], run["run_number"], run["run_attempt"])
    return "\n\n".join(part for part in (text, listed(broken), after, mark) if part), broken


def flaky(github, run, said):
    """What to say of a failed run that passed when it was run again."""
    broken = what_failed(github, run["id"], said.failed[run["id"]]["attempt"])
    if any(job["tests"] for job in broken):
        advice = "So fix the test, and don't look for a fault in that commit's change."
    elif unread(broken):
        advice = (
            "This report couldn't read the log of %s, so it can't say whether a test failed. "
            "Read the log at the link above to find out. It isn't that commit's change."
        ) % ", ".join("`%s`" % job for job in unread(broken))
    else:
        advice = "The log names no test, so the cause may be the runner or the network. It isn't that commit's change."
    return "\n\n".join((
        "**Flaky, not broken: `%s` passed when it was re-run on the same commit**, %s: %s." % (clean(run["name"]), commit(run), link(run)),
        "What failed the first time and then passed:",
        listed(broken),
        advice,
        MARK % "flaky %s" % run["id"],
    ))


def newest(github, file, seen):
    """A workflow's newest run on main that passed or failed.

    seen are runs this report has read by themselves, since the list can lag.
    """
    runs = {}
    listing = github.get("actions/workflows/%s/runs?branch=main&status=completed&per_page=50" % file)["workflow_runs"]
    for run in listing + [run for run in seen if file_of(run) == file]:
        if on_main(run, github.repository) and run["conclusion"] in FAILED + ("success",):
            if run["id"] not in runs or run["run_attempt"] >= runs[run["id"]]["run_attempt"]:
                runs[run["id"]] = run
    return max(runs.values(), key=lambda run: run["run_number"], default=None)


def passing(github, said, seen):
    """What to say if main passes again: every workflow the issue says failed has since passed.

    The runs of main go side by side, so "since" is by their number: an older
    commit's run that passes late says nothing about main now.
    """
    if said.passing or not said.failed:
        return ""
    now = []
    for file in sorted({run["file"] for run in said.failed.values()}):
        last = max(run["number"] for run in said.failed.values() if run["file"] == file)
        run = newest(github, file, seen)
        if not run or run["conclusion"] != "success" or run["run_number"] < last:
            return ""
        now.append("`%s` at %s, %s" % (clean(run["name"]), commit(run), link(run)))
    return "\n\n".join((
        "**`main` passes again:** %s." % "; ".join(now),
        "That alone doesn't mean the cause is gone. Close this issue when it is.",
        MARK % "passing",
    ))


ABOUT = """## While this issue is open

- A later failure on `main` is a comment here, not another issue. So is `main` passing again.
- A pull request that fails the same way probably fails because of this, not because of its own change.
- Nothing closes this issue by itself. Close it with the pull request that fixes the cause.

`scripts/main_report.py` writes this."""


def open_issue(github):
    """This script's open issue and what it has said there, or None."""
    issues = github.get("issues?state=open&creator=%s&per_page=100" % BOT.replace("[", "%5B").replace("]", "%5D"))
    mine = [i for i in issues if "pull_request" not in i and i["user"]["login"] == BOT and MARKS.search(i["body"] or "")]
    if not mine:
        return None, Said()
    issue = min(mine, key=lambda i: i["number"])
    posts, page = [issue["body"]], 1
    while True:
        comments = github.get("issues/%s/comments?per_page=100&page=%d" % (issue["number"], page))
        posts += [c["body"] for c in comments if c["user"]["login"] == BOT]
        if len(comments) < 100:
            return issue["number"], Said(posts)
        page += 1


def report(github, run_id, attempt):
    """Says on the issue what this run, and any the issue names, adds to it. Returns what it did."""
    run = github.get("actions/runs/%s/attempts/%s" % (run_id, attempt))
    if not on_main(run, github.repository):
        return "Not a run of main: nothing to report."
    if run["conclusion"] not in FAILED + ("success",):
        return "The run ended %s, which is no failure and no pass: nothing to report." % run["conclusion"]
    issue, said = open_issue(github)
    if not issue and run["conclusion"] == "success":
        return "It passed, and no issue is open: nothing to report."

    runs = [run]
    for known in [i for i in said.failed if i not in said.flaky and i != run["id"]][-10:]:
        latest = github.get("actions/runs/%s" % known)
        if latest["status"] == "completed":
            runs.append(latest)

    sections, title = [], ""
    for each in runs:
        before = said.failed.get(each["id"])
        text = ""
        if each["conclusion"] in FAILED and (not before or before["attempt"] < each["run_attempt"]):
            text, broken = failure(github, each, said)
            called = names(broken) or ["no job started"]
            more = " and %d more" % (len(called) - 1) if len(called) > 1 else ""
            title = title or "main failed its checks: %s%s (%s)" % (called[0][:150], more, clean(each["name"]))
        elif each["conclusion"] == "success" and before and before["attempt"] < each["run_attempt"] and each["id"] not in said.flaky:
            text = flaky(github, each, said)
        if text:
            said.add(text)
            sections.append(text)
    again = passing(github, said, runs)
    if again:
        sections.append(again)

    if not sections:
        return "Nothing new to say on #%s." % issue
    if issue:
        github.post("issues/%s/comments" % issue, body="\n\n".join(sections))
        return "Commented on #%s." % issue
    opened = github.post("issues", title=title, body="\n\n".join(sections + [ABOUT]))
    return "Opened %s." % opened.get("html_url", "an issue")


def main():
    args = [a for a in sys.argv[1:] if a != "--dry-run"]
    if len(args) != 2 or not all(a.isdigit() for a in args):
        sys.exit("usage: scripts/main_report.py RUN_ID ATTEMPT [--dry-run]")
    github = GitHub(os.environ["GITHUB_REPOSITORY"], dry_run="--dry-run" in sys.argv)
    print(report(github, int(args[0]), int(args[1])))


if __name__ == "__main__":
    main()
