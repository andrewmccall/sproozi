"""Tests for the release-time breaking-change guard, on real git histories."""

import contextlib
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import breaking  # noqa: E402

ENV = {**os.environ, "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t",
       "GIT_COMMITTER_EMAIL": "t@t", "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1"}


class Repository:
    """A scratch repository whose main line is built from merged branches, as GitHub merges them."""

    def __init__(self, directory):
        self.directory = directory
        self.git("init", "-q", "-b", "main")
        self.commit("README.md", "base")

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.directory, text=True, env=ENV).strip()

    def write(self, path):
        target = Path(self.directory, path)
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(target.read_text() + "x\n" if target.exists() else "x\n")
        self.git("add", path)

    def commit(self, path, message):
        self.write(path)
        self.git("commit", "-q", "-m", message)

    def merge(self, path, message, branch_message="Change a thing"):
        """Merge a branch that changes path, with message as the merge commit's message."""
        self.git("checkout", "-q", "-b", "topic")
        self.commit(path, branch_message)
        self.git("checkout", "-q", "main")
        self.git("merge", "-q", "--no-ff", "-m", message, "topic")
        self.git("branch", "-q", "-D", "topic")

    def tag(self, name):
        self.git("tag", name)

    def adopt(self):
        """The change that starts the pull request record: it adds release-please-config.json."""
        self.merge("release-please-config.json", "ci: move releases to release-please (#100)")


class Guard(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.repo = Repository(self.temporary.name)
        self.repo.tag("v0.1.0")
        self.previous = os.getcwd()
        os.chdir(self.temporary.name)

    def tearDown(self):
        os.chdir(self.previous)
        self.temporary.cleanup()

    def refusal(self, tag="v0.2.0", notes=""):
        with self.assertRaises(ValueError) as caught:
            breaking.require_records(tag, notes)
        return str(caught.exception)

    def test_each_merge_needs_its_own_record(self):
        self.repo.adopt()
        self.repo.merge("api/v1alpha1/types.go", "feat(api)!: rename a field (#101)\n\n"
                        "BREAKING CHANGE: rename spec.foo to spec.bar.")
        self.repo.merge("config/rbac/role.yaml", "fix(config): tighten the role (#102)\n\nTightens it.")
        self.repo.merge("examples/x.yaml", "docs(examples): fix (#103)\n\nBreaking-Change: none")
        self.repo.tag("v0.2.0")
        message = self.refusal()
        self.assertIn("fix(config): tighten the role (#102) changed config/rbac/role.yaml", message)
        self.assertNotIn("#101", message)
        self.assertNotIn("#103", message)
        self.assertIn("Breaking-Change: none", message)
        self.assertIn("BREAKING CHANGE:", message)
        self.assertIn("run Releases with tag v0.2.0 again", message)

    def test_one_footer_no_longer_covers_another_merge(self):
        # Stricter than the rule before release-please: the footer on #101
        # does not stand in for #102.
        self.repo.adopt()
        self.repo.merge("api/v1alpha1/types.go", "feat(api)!: x (#101)\n\nBREAKING CHANGE: do y.")
        self.repo.merge("api/v1alpha1/other.go", "feat(api): z (#102)")
        self.repo.tag("v0.2.0")
        self.assertIn("#102", self.refusal())

    def test_every_merge_recorded_passes(self):
        self.repo.adopt()
        self.repo.merge("config/rbac/role.yaml", "fix(config): x (#102)\n\nBreaking-Change: none")
        self.repo.merge("docs/README.md", "docs: y (#103)")
        self.repo.tag("v0.2.0")
        breaking.require_records("v0.2.0", "")

    def test_a_direct_commit_on_main_needs_a_record(self):
        self.repo.adopt()
        self.repo.commit("config/x.yaml", "Change the install directly")
        self.repo.tag("v0.2.0")
        self.assertIn("Change the install directly changed config/x.yaml", self.refusal())

    def test_a_record_on_a_branch_commit_does_not_count(self):
        # The merge commit is what release-please reads for the notes.
        self.repo.adopt()
        self.repo.merge("api/x.go", "feat(api): x (#101)", branch_message="Rename\n\nBREAKING CHANGE: do y.")
        self.repo.tag("v0.2.0")
        self.assertIn("feat(api): x (#101)", self.refusal())

    def test_draft_notes_record_accepts_the_release(self):
        self.repo.adopt()
        self.repo.merge("config/x.yaml", "fix(config): x (#102)")
        self.repo.tag("v0.2.0")
        breaking.require_records("v0.2.0", "## 0.2.0\n\n### Bug Fixes\n\n* x\n\nBreaking-Change: none\n")
        breaking.require_records("v0.2.0", "## 0.2.0\n\nBREAKING CHANGE: delete the old Role first.\n")

    def test_release_please_heading_alone_is_not_a_notes_record(self):
        self.repo.adopt()
        self.repo.merge("api/a.go", "feat(api)!: a (#101)\n\nBREAKING CHANGE: do a.")
        self.repo.merge("api/b.go", "feat(api): b (#102)")
        self.repo.tag("v0.2.0")
        self.assertIn("#102", self.refusal(notes="### ⚠ BREAKING CHANGES\n\n* **api:** do a.\n"))

    def test_merges_before_the_convention_keep_the_old_rule(self):
        self.repo.merge("config/x.yaml", "Merge pull request #90 from a/b\n\nTighten the role")
        self.repo.adopt()
        self.repo.tag("v0.2.0")
        self.assertIn("changes merged before the pull request record changed config/x.yaml", self.refusal())

    def test_merges_before_the_convention_need_a_notes_record_naming_their_footers(self):
        # release-please cannot read a footer under a plain-English subject,
        # so the owner carries it into the notes; the refusal lists it.
        self.repo.merge("config/x.yaml", "Merge pull request #90 from a/b\n\nTighten the role")
        self.repo.merge("api/y.go", "Merge pull request #91 from a/c\n\nRename",
                        branch_message="Rename a field\n\nBREAKING CHANGE: rename spec.foo\nto spec.bar.")
        self.repo.adopt()
        self.repo.merge("config/z.yaml", "fix(config): z (#102)\n\nBreaking-Change: none")
        self.repo.tag("v0.2.0")
        message = self.refusal()
        self.assertIn("Rename a field: rename spec.foo to spec.bar.", message)
        self.assertIn("api/y.go, config/x.yaml", message)
        self.assertNotIn("#102", message)
        breaking.require_records("v0.2.0", "### ⚠ BREAKING CHANGES\n\nBREAKING CHANGE: rename spec.foo to spec.bar.\n")

    def test_docs_only_release_needs_no_record(self):
        self.repo.adopt()
        self.repo.merge("docs/README.md", "docs: x (#102)")
        self.repo.tag("v0.2.0")
        breaking.require_records("v0.2.0", "")

    def test_first_release_needs_no_record(self):
        self.repo.git("tag", "-d", "v0.1.0")
        self.repo.adopt()
        self.repo.merge("config/x.yaml", "fix(config): x (#102)")
        self.repo.tag("v0.1.0")
        breaking.require_records("v0.1.0", "")

    def test_shallow_checkout_fails_closed(self):
        self.repo.adopt()
        self.repo.merge("config/x.yaml", "fix(config): x (#102)")
        self.repo.tag("v0.2.0")
        with tempfile.TemporaryDirectory() as clone:
            subprocess.check_call(["git", "clone", "-q", "--depth", "1", "--no-single-branch",
                                   "file://" + self.temporary.name, clone], env=ENV)
            with contextlib.chdir(clone):
                subprocess.check_call(["git", "fetch", "-q", "--depth", "1", "origin", "tag", "v0.2.0"], env=ENV)
                with self.assertRaisesRegex(ValueError, "shallow"):
                    breaking.require_records("v0.2.0", "")

    def test_unknown_tag_fails_closed(self):
        with self.assertRaisesRegex(ValueError, "cannot find the release before v9.9.9"):
            breaking.require_records("v9.9.9", "")

    def test_latest_release_on_an_untagged_head(self):
        self.repo.adopt()
        self.assertEqual(breaking.latest_release("HEAD"), "v0.1.0")


if __name__ == "__main__":
    unittest.main()
