#!/usr/bin/env python3
"""Says what a run of the checks has left to check.

ci.yml's changes job runs this, and every other job goes by what it prints:
code, docs and workflows, each true when its jobs have to run, and the names
of the markers the check job uploads once they have passed.

The checks come in two parts. Docs are site/, docs/**/*.md and the Markdown
at the repository root. Code is everything else: the playbooks' Markdown is
embedded in the binaries, so it is code too. The code jobs read only code.
docs-check holds the docs' examples to the code, so it reads both.

A part is left out of a run in two cases.

A pull request that changes none of a part's files doesn't check it. A push
to main and a release check every part.

A part that has passed on these files is not checked again. Each part has a
key, a hash of the files it reads by their content, so two commits with the
same files have the same key whatever their history. When a run's checks
pass, its check job uploads an artifact named for each key it checked (a
marker), and a later run that finds the marker leaves the part out. That is
main after a merge, about half the time: a pull request's run checks the
merge of its branch into main, and when nothing else merged in the meantime
that is the tree main then has. It is also a release, which checks the
commit main already did.

Markers are artifacts, not caches, because GitHub lets main read no cache a
pull request saved. One is believed only from a run on a branch of this
repository: a fork's pull request runs the fork's copy of the workflow,
which can upload an artifact of any name. In any doubt (GitHub doesn't
answer, the artifact has expired) the part runs.

A push to main that changes go.sum checks the code whatever has passed. Its
jobs save the module and build caches every later run restores
(.github/actions/go), and no other run saves them for that go.sum.

The workflows job (actionlint) runs when a pull request changes a workflow,
and on a push or a release unless the code has passed: a workflow is code,
so a tree whose code has passed had its workflows linted when they changed.
"""
import hashlib
import json
import os
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request


def part_of(path):
    """The part a file is in: "docs" or "code"."""
    if path.startswith("site/"):
        return "docs"
    if path.startswith("docs/") and path.endswith(".md"):
        return "docs"
    if "/" not in path and path.endswith(".md"):
        return "docs"
    return "code"


def is_workflow(path):
    return path.startswith(".github/workflows/")


def code_key(entries):
    """The code's key: a hash of the code files' modes, content and paths.

    entries are git ls-tree's lines for a whole tree, "<mode> <type> <object>\\t<path>".
    """
    h = hashlib.sha256()
    for entry in entries:
        if entry and part_of(entry.split("\t", 1)[1]) == "code":
            h.update(entry.encode() + b"\0")
    return h.hexdigest()[:40]


def marker(part, key):
    return "checked-%s-%s" % (part, key)


def passing_run(listing, name, repository_id):
    """The run that left the marker, from GitHub's listing of the artifacts with its name.

    None unless an artifact that has not expired was uploaded by a run on a
    branch of this repository.
    """
    if not repository_id or not isinstance(listing, dict):
        return None
    for artifact in listing.get("artifacts") or []:
        run = artifact.get("workflow_run") or {}
        if (
            artifact.get("name") == name
            and artifact.get("expired") is False
            and str(run.get("repository_id")) == str(repository_id)
            and str(run.get("head_repository_id")) == str(repository_id)
            and run.get("id")
        ):
            return run["id"]
    return None


def plan(pull_request, changed, code_passed, docs_passed):
    """What has to run.

    changed are the files a pull request changes (unused otherwise), and
    code_passed and docs_passed say whether each part's marker was found;
    each is a function, called only when the answer matters.
    """
    touched = {"code": True, "docs": True, "workflows": True}
    if pull_request:
        touched = {
            "code": any(part_of(f) == "code" for f in changed),
            "docs": any(part_of(f) == "docs" for f in changed),
            "workflows": any(is_workflow(f) for f in changed),
        }
    code = touched["code"] and not code_passed()
    docs = not code and touched["docs"] and not docs_passed()
    return {"code": code, "docs": docs, "workflows": code and touched["workflows"]}


def git(*args):
    return subprocess.run(("git",) + args, check=True, stdout=subprocess.PIPE).stdout.decode()


def note(text):
    print(text, file=sys.stderr)


def find(name):
    """The run that left the marker called name, asking GitHub. None in any doubt."""
    repository = os.environ.get("GITHUB_REPOSITORY", "")
    api = os.environ.get("GITHUB_API_URL", "https://api.github.com")
    url = "%s/repos/%s/actions/artifacts?per_page=100&name=%s" % (api, repository, urllib.parse.quote(name))
    request = urllib.request.Request(url, headers={"Accept": "application/vnd.github+json"})
    token = os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN")
    if token:
        request.add_header("Authorization", "Bearer " + token)
    try:
        with urllib.request.urlopen(request, timeout=20) as response:
            listing = json.load(response)
    except (OSError, ValueError, urllib.error.URLError) as err:
        note("couldn't ask GitHub for %s, so it counts as not passed: %s" % (name, err))
        return None
    return passing_run(listing, name, os.environ.get("GITHUB_REPOSITORY_ID"))


def go_sum_changed():
    """Whether this commit changes a go.sum. True when that can't be told."""
    done = subprocess.run(
        ("git", "diff", "--quiet", "HEAD^", "HEAD", "--", "go.sum", "tools/go.sum"),
        stderr=subprocess.DEVNULL,
    )
    return done.returncode != 0


def main():
    event = os.environ.get("GITHUB_EVENT_NAME", "")
    pull_request = event == "pull_request"
    changed = []
    if pull_request:
        changed = [f for f in git("diff", "--name-only", "-z", os.environ["BASE"] + "..." + os.environ["HEAD"]).split("\0") if f]
    markers = {
        "code": marker("code", code_key(git("ls-tree", "-r", "-z", "HEAD").split("\0"))),
        "docs": marker("docs", git("rev-parse", "HEAD^{tree}").strip()),
    }
    runs = "%s/%s/actions/runs/" % (os.environ.get("GITHUB_SERVER_URL", "https://github.com"), os.environ.get("GITHUB_REPOSITORY", ""))

    def passed(part):
        if part == "code" and event == "push" and go_sum_changed():
            note("code: this push changes go.sum, so it is checked whatever has passed, and saves the caches")
            return False
        run = find(markers[part])
        if run:
            note("%s: passed on these files already, in %s%s" % (part, runs, run))
        return bool(run)

    todo = plan(pull_request, changed, lambda: passed("code"), lambda: passed("docs"))
    out = {name: "true" if run else "false" for name, run in todo.items()}
    # What check uploads when the jobs pass: static runs docs-check too, so a
    # run that checks the code has checked the docs.
    out["code-marker"] = markers["code"] if todo["code"] else ""
    out["docs-marker"] = markers["docs"] if todo["code"] or todo["docs"] else ""
    for name, value in out.items():
        print("%s=%s" % (name, value))
        note("%s=%s" % (name, value))


if __name__ == "__main__":
    main()
