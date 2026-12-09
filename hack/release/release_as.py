#!/usr/bin/env python3
"""Refuse a release-please-config.json whose release-as names a version already tagged.

release-as forces the next release's version. It is for one release only (the
first under release-please, ADR 0095); left in place after that release, it
would make release-please propose the same version again. The Release PR
workflow runs this before release-please, with the repository's tags fetched.
"""

import json
from pathlib import Path
import subprocess
import sys

CONFIG = Path(__file__).resolve().parents[2] / "release-please-config.json"


def stale_release_as(config, tags):
    """The problem with config's release-as values given the existing tags, as messages."""
    found = []
    for path, package in sorted(config.get("packages", {}).items()):
        version = package.get("release-as") or (config.get("release-as") if path == "." else None)
        if version and "v" + version in tags:
            found.append(f"release-please-config.json sets release-as {version} for {path!r}, but v{version} is "
                         "already tagged, so release-please would propose it again. Remove release-as from "
                         "release-please-config.json in a pull request.")
    return found


def main():
    config = json.loads(CONFIG.read_text())
    tags = set(subprocess.check_output(["git", "tag", "--list", "v*"], text=True).split())
    found = stale_release_as(config, tags)
    for message in found:
        print("release refused: " + message, file=sys.stderr)
    if found:
        raise SystemExit(1)
    print(f"release-as is unset or names an untagged version ({len(tags)} v* tags read)")


if __name__ == "__main__":
    main()
