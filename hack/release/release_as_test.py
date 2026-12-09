"""Tests for the stale release-as check."""

import json
from pathlib import Path
import sys
import unittest

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import release_as  # noqa: E402


def config(release_as=None, top=None):
    package = {"release-type": "simple"} | ({"release-as": release_as} if release_as else {})
    return {"packages": {".": package}} | ({"release-as": top} if top else {})


class ReleaseAs(unittest.TestCase):
    def test_untagged_version_passes(self):
        self.assertEqual(release_as.stale_release_as(config("0.3.0"), {"v0.2.6"}), [])

    def test_unset_passes(self):
        self.assertEqual(release_as.stale_release_as(config(), {"v0.3.0"}), [])

    def test_tagged_version_says_to_remove_it(self):
        found = release_as.stale_release_as(config("0.3.0"), {"v0.2.6", "v0.3.0"})
        self.assertEqual(len(found), 1)
        self.assertIn("Remove release-as from release-please-config.json", found[0])

    def test_top_level_value_is_checked(self):
        self.assertEqual(len(release_as.stale_release_as(config(top="0.3.0"), {"v0.3.0"})), 1)

    def test_the_repository_config_parses(self):
        self.assertIn(".", json.loads(release_as.CONFIG.read_text())["packages"])


if __name__ == "__main__":
    unittest.main()
