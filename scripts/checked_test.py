#!/usr/bin/env python3
"""The tests of scripts/checked.py (make checked-test)."""
import contextlib
import io
import os
import subprocess
import tempfile
import unittest
from unittest import mock

import checked


def never():
    raise AssertionError("asked for a marker whose answer changes nothing")


class Parts(unittest.TestCase):
    def test_docs_are_the_site_the_docs_markdown_and_the_root_markdown(self):
        for path, part in [
            ("site/src/content/docs/architecture/principles.md", "docs"),
            ("site/astro.config.mjs", "docs"),
            ("docs/decisions.md", "docs"),
            ("docs/decisions/0001.md", "docs"),
            ("README.md", "docs"),
            ("CONTRIBUTING.md", "docs"),
            ("docs/decisions/diagram.png", "code"),
            ("playbooks/review.md", "code"),
            ("extensions/github/README.md", "code"),
            ("sitemap/index.go", "code"),
            ("Makefile", "code"),
            ("go.sum", "code"),
            (".github/workflows/ci.yml", "code"),
            (".github/actions/go/action.yml", "code"),
        ]:
            self.assertEqual(checked.part_of(path), part, path)

    def test_only_workflow_files_are_workflows(self):
        self.assertTrue(checked.is_workflow(".github/workflows/ci.yml"))
        self.assertFalse(checked.is_workflow(".github/actions/go/action.yml"))


class Keys(unittest.TestCase):
    tree = [
        "100644 blob aaaa\tMakefile",
        "100644 blob bbbb\tREADME.md",
        "100644 blob cccc\tcmd/main.go",
        "100644 blob dddd\tsite/index.md",
        "",
    ]

    def changed(self, index, entry):
        tree = list(self.tree)
        tree[index] = entry
        return checked.code_key(tree)

    def test_the_code_key_ignores_docs(self):
        key = checked.code_key(self.tree)
        self.assertEqual(key, self.changed(1, "100644 blob ffff\tREADME.md"))
        self.assertEqual(key, self.changed(3, "100644 blob ffff\tsite/index.md"))
        self.assertEqual(key, checked.code_key(self.tree + ["100644 blob eeee\tdocs/new.md"]))

    def test_the_code_key_follows_content_mode_and_path(self):
        key = checked.code_key(self.tree)
        self.assertNotEqual(key, self.changed(2, "100644 blob ffff\tcmd/main.go"))
        self.assertNotEqual(key, self.changed(2, "100755 blob cccc\tcmd/main.go"))
        self.assertNotEqual(key, self.changed(2, "100644 blob cccc\tcmd/other.go"))
        self.assertNotEqual(key, checked.code_key(self.tree + ["100644 blob eeee\tcmd/new.go"]))


class Markers(unittest.TestCase):
    name = "checked-code-abc"

    def listing(self, **changes):
        artifact = {
            "name": self.name,
            "expired": False,
            "workflow_run": {"id": 7, "repository_id": 42, "head_repository_id": 42},
        }
        run = dict(artifact["workflow_run"], **changes.pop("run", {}))
        artifact.update(changes, workflow_run=run)
        return {"artifacts": [artifact]}

    def test_a_marker_from_this_repository_is_believed(self):
        self.assertEqual(checked.passing_run(self.listing(), self.name, "42"), 7)

    def test_a_marker_in_doubt_is_not(self):
        for what, listing in [
            ("a fork's run", self.listing(run={"head_repository_id": 43})),
            ("another repository's run", self.listing(run={"repository_id": 43, "head_repository_id": 43})),
            ("no head repository", self.listing(run={"head_repository_id": None})),
            ("an expired artifact", self.listing(expired=True)),
            ("no word on whether it expired", self.listing(expired=None)),
            ("another name", self.listing(name="checked-code-abcd")),
            ("no run", {"artifacts": [{"name": self.name, "expired": False}]}),
            ("no artifacts", {"artifacts": []}),
            ("an error from GitHub", {"message": "Not Found"}),
            ("nothing", None),
        ]:
            self.assertIsNone(checked.passing_run(listing, self.name, "42"), what)
        self.assertIsNone(checked.passing_run(self.listing(), self.name, ""), "no repository to hold it to")
        self.assertIsNone(checked.passing_run(self.listing(run={"repository_id": None, "head_repository_id": None}), self.name, None))


class Plan(unittest.TestCase):
    def test_a_push_checks_everything_that_has_not_passed(self):
        no, yes = (lambda: False), (lambda: True)
        self.assertEqual(checked.plan(False, [], no, never), {"code": True, "docs": False, "workflows": True})
        self.assertEqual(checked.plan(False, [], yes, no), {"code": False, "docs": True, "workflows": False})
        self.assertEqual(checked.plan(False, [], yes, yes), {"code": False, "docs": False, "workflows": False})

    def test_a_pull_request_checks_the_parts_it_changes(self):
        no, yes = (lambda: False), (lambda: True)
        todo = lambda changed, code, docs: checked.plan(True, changed, code, docs)
        self.assertEqual(todo(["README.md"], never, no), {"code": False, "docs": True, "workflows": False})
        self.assertEqual(todo(["README.md"], never, yes), {"code": False, "docs": False, "workflows": False})
        self.assertEqual(todo(["cmd/main.go"], no, never), {"code": True, "docs": False, "workflows": False})
        self.assertEqual(todo(["cmd/main.go", "README.md"], no, never), {"code": True, "docs": False, "workflows": False})
        self.assertEqual(todo([".github/workflows/ci.yml"], no, never), {"code": True, "docs": False, "workflows": True})
        self.assertEqual(todo(["cmd/main.go"], yes, never), {"code": False, "docs": False, "workflows": False})
        self.assertEqual(todo(["cmd/main.go", "README.md"], yes, no), {"code": False, "docs": True, "workflows": False})
        self.assertEqual(todo([".github/workflows/ci.yml"], yes, never), {"code": False, "docs": False, "workflows": False})
        self.assertEqual(todo([], never, never), {"code": False, "docs": False, "workflows": False})


class Run(unittest.TestCase):
    """main in a throwaway repository, with GitHub's answer stood in for."""

    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.env = {
            "GIT_CONFIG_GLOBAL": os.devnull,
            "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_AUTHOR_NAME": "test",
            "GIT_AUTHOR_EMAIL": "test@example.com",
            "GIT_COMMITTER_NAME": "test",
            "GIT_COMMITTER_EMAIL": "test@example.com",
            "GITHUB_REPOSITORY": "acme/widgets",
            "GITHUB_REPOSITORY_ID": "42",
        }
        patch = mock.patch.dict(os.environ, self.env)
        patch.start()
        self.addCleanup(patch.stop)
        for name in ("GITHUB_EVENT_NAME", "BASE", "HEAD", "GH_TOKEN", "GITHUB_TOKEN"):
            os.environ.pop(name, None)
        before = os.getcwd()
        os.chdir(self.dir.name)
        self.addCleanup(os.chdir, before)
        self.git("init", "--quiet", "--initial-branch=main")
        self.commit({"cmd/main.go": "package main\n", "go.sum": "a\n", "README.md": "one\n"})

    def git(self, *args):
        return subprocess.run(("git",) + args, check=True, stdout=subprocess.PIPE).stdout.decode().strip()

    def commit(self, files):
        for path, content in files.items():
            os.makedirs(os.path.dirname(path) or ".", exist_ok=True)
            with open(path, "w") as f:
                f.write(content)
        self.git("add", "--all")
        self.git("commit", "--quiet", "-m", "change")
        return self.git("rev-parse", "HEAD")

    def run_main(self, event, passed=(), **env):
        """main's output as a dict, with the markers in passed found."""
        with mock.patch.dict(os.environ, dict(env, GITHUB_EVENT_NAME=event)):
            with mock.patch.object(checked, "find", lambda name: 7 if name in passed else None):
                out = io.StringIO()
                with contextlib.redirect_stdout(out), contextlib.redirect_stderr(io.StringIO()):
                    checked.main()
        return dict(line.split("=", 1) for line in out.getvalue().splitlines())

    def test_a_push_names_the_markers_of_what_it_checks(self):
        out = self.run_main("push")
        self.assertEqual((out["code"], out["docs"], out["workflows"]), ("true", "false", "true"))
        self.assertTrue(out["code-marker"].startswith("checked-code-"))
        self.assertEqual(out["docs-marker"], "checked-docs-" + self.git("rev-parse", "HEAD^{tree}"))

    def test_a_tree_that_passed_is_not_checked_again(self):
        first = self.run_main("push")
        self.commit({"README.md": "two\n"})
        out = self.run_main("push", passed=[first["code-marker"]])
        self.assertEqual((out["code"], out["docs"], out["workflows"]), ("false", "true", "false"))
        self.assertEqual(out["code-marker"], "")
        self.assertNotEqual(out["docs-marker"], first["docs-marker"])
        out = self.run_main("push", passed=[first["code-marker"], out["docs-marker"]])
        self.assertEqual((out["code"], out["docs"], out["docs-marker"]), ("false", "false", ""))

    def test_a_code_change_has_another_key(self):
        first = self.run_main("push")
        self.commit({"cmd/main.go": "package main // changed\n"})
        out = self.run_main("push", passed=[first["code-marker"]])
        self.assertEqual(out["code"], "true")
        self.assertNotEqual(out["code-marker"], first["code-marker"])

    def test_a_push_that_changes_go_sum_checks_the_code_whatever_passed(self):
        self.commit({"go.sum": "b\n"})
        marker = self.run_main("push")["code-marker"]
        self.assertEqual(self.run_main("push", passed=[marker])["code"], "true")
        # A release checks the same commit, and saves no cache.
        self.assertEqual(self.run_main("workflow_dispatch", passed=[marker])["code"], "false")
        self.commit({"README.md": "three\n"})
        self.assertEqual(self.run_main("push", passed=[marker])["code"], "false")

    def test_a_pull_request_goes_by_what_it_changes(self):
        base = self.git("rev-parse", "HEAD")
        head = self.commit({"README.md": "two\n"})
        out = self.run_main("pull_request", BASE=base, HEAD=head)
        self.assertEqual((out["code"], out["docs"], out["workflows"]), ("false", "true", "false"))
        self.assertEqual(out["code-marker"], "")
        head = self.commit({".github/workflows/ci.yml": "name: contracts\n"})
        out = self.run_main("pull_request", BASE=base, HEAD=head)
        self.assertEqual((out["code"], out["docs"], out["workflows"]), ("true", "false", "true"))
        out = self.run_main("pull_request", passed=[out["code-marker"], out["docs-marker"]], BASE=base, HEAD=head)
        self.assertEqual((out["code"], out["docs"], out["workflows"]), ("false", "false", "false"))


if __name__ == "__main__":
    unittest.main()
