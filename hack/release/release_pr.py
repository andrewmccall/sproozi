#!/usr/bin/env python3
"""Report on the open release pull request whether its release would pass the breaking-change guard.

release-please opens the release pull request with GITHUB_TOKEN, which starts
no pull_request workflows, so this runs from the Release PR workflow after
release-please has updated the pull request. It checks the merges on main
since the latest release, as publish.py will once the release is tagged, and
posts the verdict as a commit status on the release pull request's head. With
no release pull request open it does nothing. See ADR 0095.
"""

import argparse
import json
import os
import subprocess

import breaking
import records

CONTEXT = "Breaking-change record"
LABEL = "autorelease: pending"


def gh(*args):
    return subprocess.run(["gh", *args], check=True, capture_output=True, text=True).stdout


def release_pull_request(repository):
    """The open release pull request, or None."""
    pulls = json.loads(gh("api", f"repos/{repository}/pulls?state=open&per_page=100"))
    for pull in pulls:
        if any(label.get("name") == LABEL for label in pull.get("labels", [])):
            return pull
    return None


def verdict(head="HEAD"):
    """(state, status description, full explanation) for the release merging the release pull request tags."""
    previous = breaking.latest_release(head)
    if previous is None:
        return "success", "First release: nothing to compare against", ""
    missing = breaking.unrecorded_merges(previous, head)
    footers = breaking.legacy_footers(previous, head)
    carried = ("" if not footers else
               f"Publishing adds the {len(footers)} breaking change(s) merged before the pull request record "
               "to the notes: " + "; ".join(subject for subject, _ in footers) + ".")
    if not missing:
        description = f"Every API or install change since {previous} has a record"
        if footers:
            description += f"; {len(footers)} older footer(s) go into the notes"
        return "success", description, carried
    listed = "; ".join(change + " changed " + records.describe(paths) for change, paths in missing)
    return "failure", f"{len(missing)} API or install change(s) have no record; open Details", (
        f"No breaking-change record for: {listed}. After merging, add '{records.NONE_LINE}' "
        "or a 'BREAKING CHANGE:' line with operator steps to the draft release notes before "
        "approving Releases. " + carried).strip()


def post(repository, sha, state, description, url):
    gh("api", "--method", "POST", f"repos/{repository}/statuses/{sha}", "-f", f"state={state}",
       "-f", f"context={CONTEXT}", "-f", f"description={description[:140]}", "-f", f"target_url={url}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repository", default=os.environ.get("GITHUB_REPOSITORY", ""))
    parser.add_argument("--run-url", default="")
    args = parser.parse_args()
    if not args.repository:
        parser.error("--repository or GITHUB_REPOSITORY is required")
    pull = release_pull_request(args.repository)
    if pull is None:
        print("No release pull request is open")
        return
    sha = pull["head"]["sha"]
    try:
        state, description, explanation = verdict()
    except (ValueError, subprocess.CalledProcessError) as error:
        post(args.repository, sha, "error", f"Could not check: {error}", args.run_url)
        raise
    print(f"Release pull request #{pull['number']} at {sha}: {state}: {description}")
    if explanation:
        print(explanation)
    post(args.repository, sha, state, description, args.run_url)
    summary = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary:
        with open(summary, "a", encoding="utf-8") as handle:
            handle.write(f"### {CONTEXT}: {state}\n\nRelease pull request #{pull['number']}: "
                         f"{explanation or description}\n")


if __name__ == "__main__":
    main()
