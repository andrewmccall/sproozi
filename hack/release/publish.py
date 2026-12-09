#!/usr/bin/env python3
"""Upload verified assets to release-please's draft, check remote hashes, then publish once.

release-please owns the tag and the notes. This adds the breaking changes
merged before pull requests recorded them, which release-please cannot read,
and the fixed install section. It refuses a release whose API or install
change has no breaking-change record, and publishes the draft only after its
assets match the verified ones.
"""

import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import tempfile

import breaking


def gh(*args, check=True):
    return subprocess.run(["gh", *args], check=check, capture_output=True, text=True)


INSTALL_HEADING = "## Install"


def install_section(tag):
    return (INSTALL_HEADING + "\n\nSproozi CLI for macOS, Linux and Windows.\n\nInstall with `brew install andrewmccall/tap/sproozi` or download an archive below. Verify its SHA-256 with checksums.txt. Homebrew checks for new releases each hour.\n\nThe CLI requires separate home or Kubernetes setup. Agent workers run in Linux containers. See https://github.com/andrewmccall/sproozi/blob/" + tag + "/docs/guides/install.md.\n\nStandalone binaries are unsigned. Native Windows host boundaries are tested in CI; Docker Desktop and interactive-console acceptance are separate checks. Upgrades across a minor version: https://github.com/andrewmccall/sproozi/blob/" + tag +
            "/docs/contributing/releases.md#versioning-and-compatibility.")


def with_sections(tag, notes, legacy=""):
    """release-please's notes, with the footers from before the convention and the install section, each once.

    legacy is breaking.legacy_section(tag): the breaking changes merged before
    pull requests recorded them, which release-please cannot read. It goes
    before the install section. A resumed draft that already has a section
    keeps it.
    """
    lines = notes.rstrip().splitlines()
    if legacy and legacy.splitlines()[0] not in lines:
        if INSTALL_HEADING in lines:
            at = lines.index(INSTALL_HEADING)
            lines = lines[:at] + legacy.splitlines() + [""] + lines[at:]
        else:
            lines = lines + [""] + legacy.splitlines()
    if INSTALL_HEADING not in lines:
        lines = lines + [""] + install_section(tag).splitlines()
    return "\n".join(lines).strip() + "\n"


def publish(tag, directory):
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?", tag):
        raise ValueError("expected a release tag such as v0.1.0")
    root = Path(directory)
    metadata = json.loads((root / "metadata.json").read_text())
    commit = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    if metadata["version"] != tag[1:] or metadata["commit"] != commit:
        raise ValueError("assets do not match this tag and commit")
    if not (root / "images.json").exists():
        raise ValueError("a release must include the published image manifest images.json")
    assets = sorted(p for p in root.iterdir() if p.name.endswith((".tar.gz", ".zip")) or p.name in {"checksums.txt", "metadata.json", "images.json"})
    existing = gh("release", "view", tag, "--json", "isDraft,body", check=False)
    if existing.returncode != 0:
        raise ValueError("no release exists for " + tag + "; release-please drafts it when its release pull"
                         " request merges, so publish only a tag it created")
    release = json.loads(existing.stdout)
    if not release["isDraft"]:
        raise ValueError("refusing to replace a published release; use a new version")
    # Check before touching the draft, on every attempt, so a resumed draft
    # cannot publish without the record.
    notes = release.get("body") or ""
    breaking.require_records(tag, notes)
    gh("release", "edit", tag, "--notes", with_sections(tag, notes, breaking.legacy_section(tag)))
    gh("release", "upload", tag, *map(str, assets), "--clobber")
    with tempfile.TemporaryDirectory(prefix="sproozi-published-") as temporary:
        gh("release", "download", tag, "--dir", temporary)
        downloaded = {p.name: p for p in Path(temporary).iterdir()}
        if set(downloaded) != {p.name for p in assets}:
            raise ValueError("draft asset inventory differs from the verified release")
        for asset in assets:
            if hashlib.sha256(asset.read_bytes()).digest() != hashlib.sha256(downloaded[asset.name].read_bytes()).digest():
                raise ValueError("draft hash mismatch: " + asset.name)
    arguments = ["release", "edit", tag, "--draft=false"]
    if "-" in tag:
        arguments.append("--prerelease")
    gh(*arguments)
    print(gh("release", "view", tag, "--json", "url", "--jq", ".url").stdout.strip())


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--tag", required=True)
    parser.add_argument("--directory", default="dist")
    args = parser.parse_args()
    publish(args.tag, args.directory)
