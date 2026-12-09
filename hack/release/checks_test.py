"""Tests for the release CI gate in checks.py."""

import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("checks", Path(__file__).resolve().parent / "checks.py")
checks = importlib.util.module_from_spec(spec)
spec.loader.exec_module(checks)

SHA = "a" * 40


def run(identifier, status="completed", conclusion="success", sha=SHA):
    return {"id": identifier, "head_sha": sha, "status": status, "conclusion": conclusion,
            "html_url": f"https://github.com/owner/repo/actions/runs/{identifier}"}


class ReleaseChecks(unittest.TestCase):
    def setUp(self):
        self.original = checks.gh
        self.calls = []
        self.runs = {workflow: [run(1)] for workflow in checks.REQUIRED}

        def fake(*args):
            self.calls.append(args)
            workflow = args[3].split("/")[-2]
            return json.dumps({"workflow_runs": self.runs[workflow]})
        checks.gh = fake

    def tearDown(self):
        checks.gh = self.original

    def test_all_green(self):
        self.assertEqual(checks.problems("owner/repo", SHA, "v0.2.0"), [])

    def test_queries_exact_sha_on_push(self):
        checks.problems("owner/repo", SHA, "v0.2.0")
        self.assertEqual(len(self.calls), len(checks.REQUIRED))
        for call in self.calls:
            self.assertIn(f"head_sha={SHA}", call)
            self.assertIn("event=push", call)

    def test_missing_run_refuses(self):
        self.runs["test-e2e.yml"] = []
        found = checks.problems("owner/repo", SHA, "v0.2.0")
        self.assertEqual(len(found), 1)
        self.assertIn("E2E Tests (test-e2e.yml) has no run", found[0])
        self.assertIn("Release a new tag on a commit that was merged to main", found[0])

    def test_run_for_another_commit_does_not_count(self):
        self.runs["lint.yml"] = [run(1, sha="b" * 40)]
        self.assertIn("Lint (lint.yml) has no run", checks.problems("owner/repo", SHA, "v0.2.0")[0])

    def test_pending_cancelled_and_failed_refuse(self):
        self.runs["test.yml"] = [run(1, status="in_progress", conclusion=None)]
        self.runs["lint.yml"] = [run(1, conclusion="cancelled")]
        self.runs["test-e2e.yml"] = [run(1, conclusion="failure")]
        found = checks.problems("owner/repo", SHA, "v0.2.0")
        self.assertEqual(len(found), 3)
        self.assertIn("Tests run https://github.com/owner/repo/actions/runs/1", found[0])
        self.assertIn("is in_progress", found[0])
        self.assertIn("concluded cancelled", found[1])
        self.assertIn("concluded failure", found[2])

    def test_latest_run_decides(self):
        self.runs["test.yml"] = [run(2, conclusion="failure"), run(1)]
        self.assertIn("concluded failure", checks.problems("owner/repo", SHA, "v0.2.0")[0])
        self.runs["test.yml"] = [run(1, conclusion="failure"), run(2)]
        self.assertEqual(checks.problems("owner/repo", SHA, "v0.2.0"), [])

    def waiting(self, minutes, timeline):
        """Run wait_for_runs, applying timeline[i] to the runs before poll i, on a fake clock."""
        now, polls = [0.0], []

        def sleep(seconds):
            now[0] += seconds
            if len(polls) < len(timeline):
                timeline[len(polls)](self.runs)
            polls.append(now[0])
        found = checks.wait_for_runs("owner/repo", SHA, "v0.2.0", minutes, sleep=sleep, clock=lambda: now[0])
        return found, polls

    def test_wait_until_unfinished_runs_pass(self):
        # release-please tags the merge while its own runs are still going.
        self.runs["test-e2e.yml"] = []
        self.runs["test.yml"] = [run(1, status="in_progress", conclusion=None)]

        def started(runs):
            runs["test-e2e.yml"] = [run(2, status="queued", conclusion=None)]

        def finished(runs):
            runs["test.yml"], runs["test-e2e.yml"] = [run(1)], [run(2)]
        found, polls = self.waiting(90, [started, finished])
        self.assertEqual(found, [])
        self.assertEqual(len(polls), 2)

    def test_a_failure_while_waiting_refuses_at_once(self):
        self.runs["test.yml"] = [run(1, status="in_progress", conclusion=None)]
        self.runs["lint.yml"] = [run(1, conclusion="failure")]
        found, polls = self.waiting(90, [])
        self.assertEqual(polls, [])
        self.assertTrue(any("concluded failure" in message for message in found))

    def test_wait_ends_at_the_deadline(self):
        self.runs["test-e2e.yml"] = [run(1, status="in_progress", conclusion=None)]
        found, polls = self.waiting(5, [])
        self.assertEqual(len(polls), 5)
        self.assertIn("is in_progress", found[0])

    def test_no_wait_refuses_unfinished_at_once(self):
        self.runs["test-e2e.yml"] = []
        found, polls = self.waiting(0, [])
        self.assertEqual(polls, [])
        self.assertIn("has no run", found[0])

    def test_api_error_refuses(self):
        def broken(*args):
            raise checks.subprocess.CalledProcessError(1, ["gh"])
        checks.gh = broken
        with self.assertRaises(checks.subprocess.CalledProcessError):
            checks.problems("owner/repo", SHA, "v0.2.0")


class ApprovalEnvironment(unittest.TestCase):
    def setUp(self):
        self.original = checks.gh

    def tearDown(self):
        checks.gh = self.original

    def respond(self, body):
        def fake(*args):
            self.assertEqual(args, ("api", "repos/owner/repo/environments/release"))
            return json.dumps(body)
        checks.gh = fake

    def test_required_reviewers_pass(self):
        self.respond({"protection_rules": [{"type": "wait_timer"}, {"type": "required_reviewers"}]})
        self.assertIsNone(checks.approval_problem("owner/repo"))

    def test_environment_without_reviewers_refuses(self):
        self.respond({"protection_rules": [{"type": "branch_policy"}]})
        self.assertIn("has no required reviewers", checks.approval_problem("owner/repo"))

    def test_missing_environment_refuses(self):
        def missing(*args):
            raise checks.subprocess.CalledProcessError(1, ["gh"], stderr="gh: Not Found (HTTP 404)")
        checks.gh = missing
        self.assertIn("cannot read the release environment (gh: Not Found (HTTP 404))",
                      checks.approval_problem("owner/repo"))


class OnMain(unittest.TestCase):
    """on_main against a real repository: main, a side branch and a bad ref."""

    def setUp(self):
        self.previous = os.getcwd()
        self.directory = tempfile.TemporaryDirectory()
        os.chdir(self.directory.name)
        environment = dict(os.environ, GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@example.com",
                           GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@example.com")

        def git(*args):
            return subprocess.run(["git", *args], check=True, capture_output=True, text=True,
                                  env=environment).stdout.strip()
        git("init", "--quiet", "--initial-branch=main")
        git("commit", "--quiet", "--allow-empty", "-m", "first")
        self.merged = git("rev-parse", "HEAD")
        git("switch", "--quiet", "--create", "side")
        git("commit", "--quiet", "--allow-empty", "-m", "unmerged")
        self.unmerged = git("rev-parse", "HEAD")

    def tearDown(self):
        os.chdir(self.previous)
        self.directory.cleanup()

    def test_merged_commit_is_on_main(self):
        self.assertTrue(checks.on_main(self.merged, "refs/heads/main"))

    def test_unmerged_commit_is_refused(self):
        self.assertFalse(checks.on_main(self.unmerged, "refs/heads/main"))

    def test_missing_main_raises(self):
        with self.assertRaises(RuntimeError):
            checks.on_main(self.merged, "refs/remotes/origin/main")


if __name__ == "__main__":
    unittest.main()
