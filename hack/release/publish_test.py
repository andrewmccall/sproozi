"""Tests for publish.py: it publishes only release-please's draft, keeps its notes and checks the record first."""

import importlib.util
import json
from pathlib import Path
import sys
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
spec = importlib.util.spec_from_file_location("publish", HERE / "publish.py")
publish = importlib.util.module_from_spec(spec)
spec.loader.exec_module(publish)

NOTES = ("## [0.3.0](https://github.com/andrewmccall/sproozi/compare/v0.2.6...v0.3.0) (2026-12-07)\n\n"
         "### ⚠ BREAKING CHANGES\n\n* **api:** rename spec.foo to spec.bar.\n")


LEGACY = "## Breaking changes merged before this changelog\n\nIntro.\n\n- Rename\n\n  rename spec.foo"


class Notes(unittest.TestCase):
    def test_release_please_notes_are_kept_and_install_appended(self):
        body = publish.with_sections("v0.3.0", NOTES)
        self.assertTrue(body.startswith(NOTES.rstrip()))
        self.assertIn("## Install", body)
        self.assertIn("/blob/v0.3.0/docs/guides/install.md", body)
        self.assertNotIn("merged before this changelog", body)

    def test_older_breaking_changes_go_before_install(self):
        body = publish.with_sections("v0.3.0", NOTES, LEGACY)
        self.assertTrue(body.startswith(NOTES.rstrip()))
        self.assertLess(body.index("### ⚠ BREAKING CHANGES"), body.index(LEGACY))
        self.assertLess(body.index(LEGACY), body.index("## Install"))

    def test_each_section_is_added_once(self):
        once = publish.with_sections("v0.3.0", NOTES, LEGACY)
        self.assertEqual(publish.with_sections("v0.3.0", once, LEGACY), once)

    def test_a_resumed_draft_with_install_gets_the_older_section_before_it(self):
        installed = publish.with_sections("v0.3.0", NOTES)
        body = publish.with_sections("v0.3.0", installed, LEGACY)
        self.assertEqual(body, publish.with_sections("v0.3.0", NOTES, LEGACY))


class Result:
    def __init__(self, returncode=0, stdout=""):
        self.returncode, self.stdout, self.stderr = returncode, stdout, ""


class Publish(unittest.TestCase):
    def setUp(self):
        self.originals = (publish.gh, publish.breaking.require_records, publish.subprocess.check_output,
                          publish.breaking.legacy_section)
        publish.breaking.legacy_section = lambda tag: LEGACY
        self.calls, self.checked = [], []
        publish.subprocess.check_output = lambda *a, **k: "abc\n"

    def tearDown(self):
        (publish.gh, publish.breaking.require_records, publish.subprocess.check_output,
         publish.breaking.legacy_section) = self.originals

    def attempt(self, view, guard=None):
        def gh(*args, check=True):
            self.calls.append(args)
            if args[:2] == ("release", "view"):
                return view
            raise AssertionError("stop after the first change: " + " ".join(args[:2]))

        def record(tag, notes):
            self.checked.append((tag, notes))
            if guard:
                raise ValueError(guard)
        publish.gh = gh
        publish.breaking.require_records = record
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, "metadata.json").write_text(json.dumps({"version": "0.3.0", "commit": "abc"}))
            Path(directory, "images.json").write_text("{}")
            publish.publish("v0.3.0", directory)

    def test_a_tag_without_a_release_please_draft_is_refused(self):
        with self.assertRaisesRegex(ValueError, "release-please drafts it"):
            self.attempt(Result(1))
        self.assertEqual(self.checked, [])

    def test_a_published_release_is_never_replaced(self):
        with self.assertRaisesRegex(ValueError, "refusing to replace a published release"):
            self.attempt(Result(0, json.dumps({"isDraft": False, "body": NOTES})))

    def test_the_guard_runs_on_the_draft_notes_before_any_change(self):
        with self.assertRaisesRegex(ValueError, "no record"):
            self.attempt(Result(0, json.dumps({"isDraft": True, "body": NOTES})), guard="no record")
        self.assertEqual(self.checked, [("v0.3.0", NOTES)])
        self.assertEqual([call[:2] for call in self.calls], [("release", "view")])

    def test_the_draft_notes_are_edited_only_to_add_the_older_breaks_and_install(self):
        with self.assertRaisesRegex(AssertionError, "release edit"):
            self.attempt(Result(0, json.dumps({"isDraft": True, "body": NOTES})))
        edit = self.calls[-1]
        self.assertEqual(edit[:5], ("release", "edit", "v0.3.0", "--notes", publish.with_sections("v0.3.0", NOTES, LEGACY)))

    def test_assets_must_match_the_tag(self):
        publish.subprocess.check_output = lambda *a, **k: "other\n"
        with self.assertRaisesRegex(ValueError, "assets do not match"):
            self.attempt(Result(0, json.dumps({"isDraft": True, "body": NOTES})))


if __name__ == "__main__":
    unittest.main()
