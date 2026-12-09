"""Tests for the pull request title and breaking-change record check."""

import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
spec = importlib.util.spec_from_file_location("pull_request", HERE / "pull_request.py")
pull_request = importlib.util.module_from_spec(spec)
spec.loader.exec_module(pull_request)


def problems(title, body="", changed=()):
    return pull_request.problems(title, body, list(changed))


class Titles(unittest.TestCase):
    def test_good_titles(self):
        for title in ("feat: add a harness",
                      "fix(gateway): refuse an unsigned request",
                      "feat(api)!: rename spec.limits",
                      "ci(release): move releases to release-please",
                      "chore(main): release 0.3.0",
                      "revert: feat: add a harness",
                      "docs(adr, guides): record the move"):
            with self.subTest(title=title):
                self.assertEqual(problems(title, "BREAKING CHANGE: x" if "!" in title else ""), [])

    def test_bad_titles(self):
        for title in ("Refuse clustered harness flags, and reap orphans as PID 1",
                      "Feat: capitalised type",
                      "feature: unknown type",
                      "fix:missing space",
                      "fix: ",
                      "fix(): empty scope",
                      "fix(gateway) : space before colon",
                      'Revert "feat: add a harness"',
                      ""):
            with self.subTest(title=title):
                found = problems(title)
                self.assertEqual(len(found), 1, found)
                self.assertIn("Rename the pull request to 'type(scope): summary'", found[0])

    def test_refusal_names_every_type(self):
        message = problems("Add a thing")[0]
        for kind in ("feat", "fix", "perf", "refactor", "chore"):
            self.assertIn(kind, message)


class BreakingRecord(unittest.TestCase):
    def test_compatibility_change_without_record_names_both_lines(self):
        found = problems("fix(config): tighten the gateway role", "Tightens the role.",
                         ["config/rbac/role.yaml", "README.md"])
        self.assertEqual(len(found), 1)
        self.assertIn("config/rbac/role.yaml", found[0])
        self.assertIn("BREAKING CHANGE: <what operators must do>", found[0])
        self.assertIn("Breaking-Change: none", found[0])

    def test_each_compatibility_path_needs_a_record(self):
        for path in ("api/v1alpha1/agentrun_types.go", "config/install/kustomization.yaml",
                     "examples/portable-workflows/kubernetes/owner.yaml"):
            with self.subTest(path=path):
                self.assertEqual(len(problems("fix: x", "", [path])), 1)

    def test_other_paths_need_no_record(self):
        self.assertEqual(problems("fix: x", "", ["internal/gateway/x.go", "docs/README.md", "apis.md"]), [])

    def test_footer_is_a_record(self):
        body = "## Summary\n\nRenames a field.\n\nBREAKING CHANGE: rename spec.foo to spec.bar in every AgentRun.\n"
        self.assertEqual(problems("feat(api)!: rename spec.foo", body, ["api/v1alpha1/x.go"]), [])

    def test_none_is_a_record(self):
        for line in ("Breaking-Change: none", "breaking-change:  None  "):
            with self.subTest(line=line):
                self.assertEqual(problems("fix: x", f"Body.\r\n\r\n{line}\r\n", ["config/x.yaml"]), [])

    def test_a_record_mentioned_mid_line_is_not_a_record(self):
        body = "- [ ] A breaking change has a `BREAKING CHANGE:` footer\n\nSee Breaking-Change: none rules."
        self.assertEqual(len(problems("fix: x", body, ["config/x.yaml"])), 1)

    def test_bang_needs_a_footer(self):
        found = problems("feat!: drop the old flag", "Breaking-Change: none")
        self.assertTrue(any("marks a breaking change with '!'" in message for message in found), found)

    def test_footer_and_none_together_are_refused(self):
        found = problems("fix: x", "BREAKING CHANGE: delete the role.\n\nBreaking-Change: none")
        self.assertEqual(len(found), 1)
        self.assertIn("both", found[0])


class StrayEntries(unittest.TestCase):
    def test_conventional_paragraph_is_refused(self):
        found = problems("docs: explain", "Intro.\n\nfix: this paragraph reads as a commit\n\nMore.")
        self.assertEqual(len(found), 1)
        self.assertIn("fix: this paragraph reads as a commit", found[0])

    def test_indented_or_mid_line_prefix_is_fine(self):
        self.assertEqual(problems("docs: explain", "Intro.\n\n    fix: indented\n\nWe fix: things."), [])


class Main(unittest.TestCase):
    def git(self, *args, cwd):
        return subprocess.check_output(["git", *args], cwd=cwd, text=True,
                                       env={**os.environ, "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t",
                                            "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t"}).strip()

    def run_check(self, title, body, path):
        with tempfile.TemporaryDirectory() as directory:
            self.git("init", "-q", "-b", "main", cwd=directory)
            Path(directory, "README.md").write_text("x\n")
            self.git("add", ".", cwd=directory)
            self.git("commit", "-q", "-m", "base", cwd=directory)
            base = self.git("rev-parse", "HEAD", cwd=directory)
            Path(directory, path).parent.mkdir(parents=True, exist_ok=True)
            Path(directory, path).write_text("y\n")
            self.git("add", ".", cwd=directory)
            self.git("commit", "-q", "-m", "change", cwd=directory)
            head = self.git("rev-parse", "HEAD", cwd=directory)
            event = Path(directory, "event.json")
            event.write_text(json.dumps({"pull_request": {"title": title, "body": body,
                                                          "base": {"sha": base}, "head": {"sha": head}}}))
            return subprocess.run([sys.executable, str(HERE / "pull_request.py"), "--event", str(event)],
                                  cwd=directory, capture_output=True, text=True)

    def test_refuses_through_the_entry_point(self):
        result = self.run_check("Tighten the role", None, "config/rbac/role.yaml")
        self.assertEqual(result.returncode, 1)
        self.assertIn("pull request refused: the title 'Tighten the role'", result.stderr)
        self.assertIn("changes config/rbac/role.yaml", result.stderr)

    def test_passes_through_the_entry_point(self):
        result = self.run_check("fix(config): tighten the role", "Breaking-Change: none", "config/rbac/role.yaml")
        self.assertEqual(result.returncode, 0, result.stderr)


if __name__ == "__main__":
    unittest.main()
