#!/usr/bin/env python3
"""Check a pull request's title and breaking-change record before it merges.

The title must be conventional, because it becomes the merge commit's subject
and release-please reads it for the version and the release notes. When the
pull request changes api/, config/ or examples/, or its title has a '!', its
description must carry a breaking-change record, because the description
becomes the merge commit's body. See docs/contributing/releases.md.

Reads the pull_request event from GITHUB_EVENT_PATH (or --event) and the
changed paths from git, so the checkout needs the base and head commits.
"""

import argparse
import json
import os
import subprocess
import sys

import records


def problems(title, body, changed):
    found = []
    title_problem = records.title_problem(title)
    if title_problem:
        found.append(title_problem)
    footer, none = records.has_footer(body), records.records_none(body)
    if footer and none:
        found.append(f"the description has both a 'BREAKING CHANGE:' footer and '{records.NONE_LINE}'. "
                     "Keep the footer if anything breaks, otherwise keep only the none line.")
    if records.is_breaking_title(title) and not footer:
        found.append("the title marks a breaking change with '!' but the description has no line starting "
                     f"'{records.FOOTER_LINE}'. Add one, so the release notes say what operators must do.")
    touched = records.compatibility_paths(changed)
    if touched and not footer and not none:
        found.append("this pull request changes " + records.describe(touched) + " but its description records "
                     "no breaking change. Add, on a line of its own, either\n"
                     f"  {records.FOOTER_LINE}\n"
                     "naming what operators must change, or\n"
                     f"  {records.NONE_LINE}\n"
                     "if an operator upgrading needs to do nothing.")
    for entry in records.stray_entries(title, body):
        found.append(f"the description paragraph {entry!r} starts like a conventional commit, so it would "
                     "become a changelog entry of its own. Reword its start, or indent it.")
    return found


def changed_paths(base, head):
    output = subprocess.check_output(["git", "diff", "--name-only", f"{base}...{head}"], text=True)
    return [line for line in output.splitlines() if line]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--event", default=os.environ.get("GITHUB_EVENT_PATH", ""))
    args = parser.parse_args()
    if not args.event:
        parser.error("--event or GITHUB_EVENT_PATH is required")
    with open(args.event, encoding="utf-8") as handle:
        pull_request = json.load(handle)["pull_request"]
    changed = changed_paths(pull_request["base"]["sha"], pull_request["head"]["sha"])
    found = problems(pull_request["title"], pull_request.get("body") or "", changed)
    for message in found:
        print("pull request refused: " + message, file=sys.stderr)
    if found:
        raise SystemExit(1)
    print("title and breaking-change record are in order")


if __name__ == "__main__":
    main()
