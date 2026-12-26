#!/usr/bin/env python3
"""Says what a run of the checks has left to check.

ci.yml's changes job runs this, and every other job goes by what it prints:
code, docs, workflows and macos, each true when its jobs have to run, and the
names of the markers the check job uploads once they have passed.

The checks come in two parts. Docs are site/, docs/**/*.md and the Markdown
at the repository root. Code is everything else: the playbooks' Markdown is
embedded in the binaries, so it is code too. The code jobs read only code.
docs-check holds the docs' examples to the code, so it reads both.

A part is left out of a run in two cases.

A pull request that changes none of a part's files doesn't check it. A push
to main, a release and a run for the merge queue check every part.

A part that has passed on these files is not checked again. Each part has a
key, a hash of the files it reads by their content, so two commits with the
same files have the same key whatever their history. When a run's checks
pass, its check job uploads an artifact named for each key it checked (a
marker), and a later run that finds the marker leaves the part out. That is
main after a merge, about half the time: a pull request's run checks the
merge of its branch into main, and when nothing else merged in the meantime
that is the tree main then has. With GitHub's merge queue it is nearly every
merge: the queue's run (merge_group) checks the very commit that lands. It is
also a release, which checks the commit main already did.

Markers are artifacts, not caches, because GitHub lets main read no cache a
pull request saved. One is believed only from a run on a branch of this
repository: a fork's pull request runs the fork's copy of the workflow,
which can upload an artifact of any name. In any doubt (GitHub doesn't
answer, the artifact has expired) the part runs.

A push to main that changes what the caches are kept by (CACHE_FILES) checks
the code whatever has passed. Its jobs save the module and build caches
every later run restores (.github/actions/go), and only a run on main can
save them: left out, every pull request would fetch or build from nothing
whatever the change had given a new key or a new name, until some later push
to main had something to check. A push is every commit it brings, not only
its last: a pull request merged by rebase is one push.

So does a push to main that finds one of those build caches CACHES_BEHIND
commits old or more, or gone. Behind the merge queue main has almost nothing
left to check, and would otherwise never save one again. The queue's own runs
can't save them: a run reads only the caches of its own branch and of main,
and each of the queue's runs has a branch to itself.

The workflows job (actionlint) runs when a pull request changes a workflow,
and on a push or a release unless the code has passed: a workflow is code,
so a tree whose code has passed had its workflows linted when they changed.

One of the code's checks has a key of its own: the build of the daemon's
image for both platforms, as a release builds it (make image). It takes
minutes, most of them one layer built under emulation, and it reads only
how the image is built (IMAGE_FILES): the binaries are copied in, and the
image that is loaded and checked on every run is built from them. So a run
that checks the code builds both platforms only when that build has not
passed for those files, and prints image for it. Its marker is kept a week,
not a month, because the build also reads what no commit changes: the base
image, Debian's packages and npm. The image built on every run reads them
too, for the runner's platform, so what can go unseen for that week is a
break in them for the other platform alone; a release pushes the image
after it has published, so it should not go unseen for longer.

The process sandbox's tests on macOS have a marker of their own too, for the
same files as the code's. A pull request never runs them, nor does the merge
queue, so that neither waits for a macOS runner, and the code's marker can
come from either: it says nothing about macOS. So a push to main or a release
runs them unless they have passed on these files, whether or not the rest of
the code has, and a release can't go out on a commit they failed on or never
ran on.
"""
import hashlib
import json
import os
import re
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


# How the daemon's image is built: its recipe, the scripts that build and
# check it, and what lays out the archives it is built from. A name that
# ends in a slash is a directory. The Makefile is not among them: make image
# only runs scripts/check-image.sh.
IMAGE_FILES = (
    "image/",
    "scripts/check-image.sh",
    "scripts/publish-image.sh",
    "scripts/pull-image.sh",
    "scripts/require-tool.sh",
    "scripts/bundle-packages.sh",
    ".goreleaser.yaml",
)


def builds_image(path):
    """Whether a file is part of how the daemon's image is built."""
    return any(path.startswith(name) if name.endswith("/") else path == name for name in IMAGE_FILES)


def key(entries, wanted):
    """A hash of the modes, content and paths of the files wanted picks.

    entries are git ls-tree's lines for a whole tree, "<mode> <type> <object>\\t<path>".
    """
    h = hashlib.sha256()
    for entry in entries:
        if entry and wanted(entry.split("\t", 1)[1]):
            h.update(entry.encode() + b"\0")
    return h.hexdigest()[:40]


def code_key(entries):
    """The code's key: every file that is code."""
    return key(entries, lambda path: part_of(path) == "code")


def image_key(entries):
    """The key of the image's build for both platforms: the files that say how it is built."""
    return key(entries, builds_image)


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


def plan(pull_request, changed, code_passed, docs_passed, image_passed, macos_passed, merge_group=False):
    """What has to run.

    changed are the files a pull request changes (unused otherwise), and
    code_passed, docs_passed, image_passed and macos_passed say whether each
    marker was found; each is a function, called only when the answer matters.
    merge_group says the run is the merge queue's.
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
    return {
        "code": code,
        "docs": docs,
        "workflows": code and touched["workflows"],
        # Part of the code's checks, so never without them.
        "image": code and not image_passed(),
        # Not part of them: the code can have passed on a pull request or in
        # the merge queue, which leave this out.
        "macos": not pull_request and not merge_group and not macos_passed(),
    }


def git(*args):
    return subprocess.run(("git",) + args, check=True, stdout=subprocess.PIPE).stdout.decode()


def note(text):
    print(text, file=sys.stderr)


def ask(path):
    """GitHub's answer to a question about this repository's Actions, or None without one."""
    repository = os.environ.get("GITHUB_REPOSITORY", "")
    api = os.environ.get("GITHUB_API_URL", "https://api.github.com")
    url = "%s/repos/%s/actions/%s" % (api, repository, path)
    request = urllib.request.Request(url, headers={"Accept": "application/vnd.github+json"})
    token = os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN")
    if token:
        request.add_header("Authorization", "Bearer " + token)
    try:
        with urllib.request.urlopen(request, timeout=20) as response:
            return json.load(response)
    except (OSError, ValueError, urllib.error.URLError) as err:
        note("couldn't ask GitHub for %s: %s" % (path, err))
        return None


def find(name):
    """The run that left the marker called name, asking GitHub. None in any doubt."""
    listing = ask("artifacts?per_page=100&name=" + urllib.parse.quote(name))
    return passing_run(listing, name, os.environ.get("GITHUB_REPOSITORY_ID"))


# What the caches are kept by: the two go.sum files are the module cache's
# key, the Go action names, restores and prunes the build caches, and ci.yml
# says which job saves which.
CACHE_FILES = ("go.sum", "tools/go.sum", ".github/actions/go", ".github/workflows/ci.yml")


def caches_changed():
    """Whether this push changes what the caches are kept by. True when that can't be told.

    The push is taken whole, from the commit the branch was at before it
    (BEFORE, the push event's before) to this one: a pull request merged by
    rebase is one push of many commits, and its last may change none of
    them. Without BEFORE (a test) it is this commit against its parent.
    """
    before = os.environ.get("BEFORE") or "HEAD^"
    done = subprocess.run(
        ("git", "diff", "--quiet", before, "HEAD", "--") + CACHE_FILES,
        stderr=subprocess.DEVNULL,
    )
    return done.returncode != 0


# The build caches ci.yml's jobs save on main, by the name each gives
# .github/actions/go.
CACHES = ("static", "unit", "rerun", "integration", "certify", "sandbox-ubuntu-24.04", "container", "release", "workflows")

# How many commits behind a cache may be before a push to main saves them all
# again. Each such push costs a full run, whose runners pull requests then
# wait for. Over 189 runs up to 26 December 2026, jobs that restored a cache
# 3 to 5 merges behind took as long as those 1 or 2 behind. Much older ones
# weren't seen, but should cost little more: at 5 merges behind there are
# typically 87 of the repository's 121 packages to compile, and at 40, 98.
CACHES_BEHIND = 5

# The keys .github/actions/go saves build caches under: the system, the
# processor, Go's version, the cache's name and the commit.
CACHE_KEY = re.compile(r"go-Linux-[^-]+-[^-]+-(.+)-([0-9a-f]{40})")


def saved_commits(listing):
    """The commit each build cache was last saved at, from GitHub's listing of them, newest first."""
    commits = {}
    for cache in (listing or {}).get("actions_caches") or []:
        found = CACHE_KEY.fullmatch(cache.get("key") or "")
        if found:
            commits.setdefault(found.group(1), found.group(2))
    return commits


def caches_behind():
    """How many commits main's oldest build cache is behind this one, and its name.

    None for the number when that cache is gone or it can't be told.
    """
    saved = saved_commits(ask("caches?ref=refs/heads/main&key=go-Linux-&sort=created_at&direction=desc&per_page=100"))
    counts = {}  # by commit, since most of the caches share one
    for name in CACHES:
        commit = saved.get(name)
        if commit and commit not in counts:
            done = subprocess.run(("git", "rev-list", "--count", commit + "..HEAD"), stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
            counts[commit] = int(done.stdout) if done.returncode == 0 else None
        if counts.get(commit) is None:
            return None, name
    oldest = max(CACHES, key=lambda name: counts[saved[name]])
    return counts[saved[oldest]], oldest


def main():
    event = os.environ.get("GITHUB_EVENT_NAME", "")
    pull_request = event == "pull_request"
    changed = []
    if pull_request:
        changed = [f for f in git("diff", "--name-only", "-z", os.environ["BASE"] + "..." + os.environ["HEAD"]).split("\0") if f]
    tree = git("ls-tree", "-r", "-z", "HEAD").split("\0")
    markers = {
        "code": marker("code", code_key(tree)),
        "macos": marker("macos", code_key(tree)),
        "docs": marker("docs", git("rev-parse", "HEAD^{tree}").strip()),
        "image": marker("image", image_key(tree)),
    }
    # Said on every run, though only a push goes by it: an old cache is the
    # first thing to suspect when the jobs are slow.
    behind, oldest = caches_behind()
    if behind is None:
        age = "main has no %s cache that can be found" % oldest
    else:
        age = "main's oldest cache, %s, is %d commit%s behind" % (oldest, behind, "" if behind == 1 else "s")
    note("caches: " + age)
    runs = "%s/%s/actions/runs/" % (os.environ.get("GITHUB_SERVER_URL", "https://github.com"), os.environ.get("GITHUB_REPOSITORY", ""))

    def passed(part):
        if part == "code" and event == "push" and caches_changed():
            note("code: this push changes what the caches are kept by, so it is checked whatever has passed, and saves them")
            return False
        run = find(markers[part])
        if run and part == "code" and event == "push" and (behind is None or behind >= CACHES_BEHIND):
            note("code: passed on these files already, in %s%s, but %s, so it is checked again and saves them" % (runs, run, age))
            return False
        if run:
            note("%s: passed on these files already, in %s%s" % (part, runs, run))
        return bool(run)

    todo = plan(pull_request, changed, lambda: passed("code"), lambda: passed("docs"), lambda: passed("image"), lambda: passed("macos"), event == "merge_group")
    out = {name: "true" if run else "false" for name, run in todo.items()}
    # What check uploads when the jobs pass: static runs docs-check too, so a
    # run that checks the code has checked the docs.
    out["code-marker"] = markers["code"] if todo["code"] else ""
    out["docs-marker"] = markers["docs"] if todo["code"] or todo["docs"] else ""
    out["image-marker"] = markers["image"] if todo["image"] else ""
    out["macos-marker"] = markers["macos"] if todo["macos"] else ""
    for name, value in out.items():
        print("%s=%s" % (name, value))
        note("%s=%s" % (name, value))


if __name__ == "__main__":
    main()
