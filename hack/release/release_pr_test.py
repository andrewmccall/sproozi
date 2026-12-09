"""Tests for the breaking-change status release_pr.py posts on the release pull request."""

import json
import os
from pathlib import Path
import sys
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import release_pr  # noqa: E402
from breaking_test import Repository  # noqa: E402

RELEASE_PR = {"number": 7, "head": {"sha": "f" * 40}, "labels": [{"name": "autorelease: pending"}]}
OTHER_PR = {"number": 6, "head": {"sha": "e" * 40}, "labels": [{"name": "documentation"}]}


class ReleasePullRequest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.repo = Repository(self.temporary.name)
        self.repo.tag("v0.2.6")
        self.repo.adopt()
        self.previous = os.getcwd()
        os.chdir(self.temporary.name)
        self.original = release_pr.gh
        self.posted = []
        self.pulls = [OTHER_PR, RELEASE_PR]

        def gh(*args):
            if args[-1].startswith("repos/owner/repo/pulls"):
                return json.dumps(self.pulls)
            self.posted.append(dict(field.split("=", 1) for field in args[5::2]) | {"path": args[3]})
            return "{}"
        release_pr.gh = gh

    def tearDown(self):
        release_pr.gh = self.original
        os.chdir(self.previous)
        self.temporary.cleanup()

    def run_main(self):
        argv = sys.argv
        sys.argv = ["release_pr.py", "--repository", "owner/repo", "--run-url", "https://run"]
        try:
            release_pr.main()
        finally:
            sys.argv = argv

    def test_unrecorded_merge_marks_the_release_pr_red(self):
        self.repo.merge("config/rbac/role.yaml", "fix(config): tighten the role (#102)")
        self.run_main()
        self.assertEqual(len(self.posted), 1)
        status = self.posted[0]
        self.assertEqual(status["path"], "repos/owner/repo/statuses/" + "f" * 40)
        self.assertEqual(status["state"], "failure")
        self.assertEqual(status["context"], "Breaking-change record")
        self.assertLessEqual(len(status["description"]), 140)
        state, _, explanation = release_pr.verdict()
        self.assertIn("fix(config): tighten the role (#102) changed config/rbac/role.yaml", explanation)
        self.assertIn("Breaking-Change: none", explanation)

    def test_recorded_merges_mark_it_green(self):
        self.repo.merge("config/rbac/role.yaml", "fix(config): tighten the role (#102)\n\nBreaking-Change: none")
        self.run_main()
        self.assertEqual(self.posted[0]["state"], "success")

    def test_no_release_pr_posts_nothing(self):
        self.pulls = [OTHER_PR]
        self.run_main()
        self.assertEqual(self.posted, [])

    def test_a_broken_check_posts_error(self):
        os.chdir(self.previous)
        with tempfile.TemporaryDirectory() as empty:
            os.chdir(empty)
            with self.assertRaises(ValueError):
                self.run_main()
        self.assertEqual(self.posted[0]["state"], "error")


if __name__ == "__main__":
    unittest.main()
