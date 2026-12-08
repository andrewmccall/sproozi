#!/usr/bin/env python3
"""Refuse a release whose tagged commit is not on main with green Tests, Lint and E2E runs.

The tagged commit must be reachable from origin/main, which the caller
fetches. The runs are looked up for the tagged commit's exact SHA, on a push
to main, where the workflows test that commit's own tree. A pull request run tests a
merge with its base instead, so it does not count. The latest run of each
workflow must have concluded successfully: a missing, pending, cancelled or
failed run refuses, and so does any error reading them.

With --wait-minutes, a missing or unfinished run is waited for, up to that
long, before it refuses: release-please tags the release pull request's merge
as soon as it lands on main, while that commit's own runs are still going. A
failed or cancelled run, a commit off main or an unprotected environment
refuses at once.

GitHub creates an environment a job names if it does not exist, with no
protection rules, so the release environment is also checked: it must have
required reviewers, or the approval job would pass without an approval.
"""

import argparse
import json
import os
import subprocess
import sys
import time

ENVIRONMENT = "release"
# Workflow file and its name in the Actions tab.
REQUIRED = {"test.yml": "Tests", "lint.yml": "Lint", "test-e2e.yml": "E2E Tests"}


def gh(*args):
    return subprocess.run(["gh", *args], check=True, capture_output=True, text=True).stdout


def commit_of(tag):
    """The commit a release tag names, refusing anything that is not a tag."""
    return subprocess.check_output(["git", "rev-parse", "--verify", "refs/tags/" + tag + "^{commit}"],
                                   text=True).strip()


def on_main(sha, main="refs/remotes/origin/main"):
    """Whether sha is reachable from main; any git error raises."""
    result = subprocess.run(["git", "merge-base", "--is-ancestor", sha, main], capture_output=True, text=True)
    if result.returncode not in (0, 1):
        raise RuntimeError(f"cannot tell whether {sha} is on {main}: {result.stderr.strip()}")
    return result.returncode == 0


def approval_problem(repository):
    """Why the release environment would not hold a release for approval, or None."""
    try:
        environment = json.loads(gh("api", f"repos/{repository}/environments/{ENVIRONMENT}"))
    except subprocess.CalledProcessError as error:
        return (f"cannot read the {ENVIRONMENT} environment ({(error.stderr or '').strip() or error}). Create it "
                "with required reviewers as docs/contributing/releases.md describes.")
    if not any(rule.get("type") == "required_reviewers" for rule in environment.get("protection_rules", [])):
        return (f"the {ENVIRONMENT} environment has no required reviewers, so nothing would wait for approval. "
                f"Add them under Settings, Environments, {ENVIRONMENT}, as docs/contributing/releases.md describes.")
    return None


def latest_run(repository, workflow, sha):
    """The newest push run of workflow for exactly sha, or None."""
    response = json.loads(gh("api", "--method", "GET", f"repos/{repository}/actions/workflows/{workflow}/runs",
                             "-f", f"head_sha={sha}", "-f", "event=push", "-f", "per_page=100"))
    runs = [run for run in response.get("workflow_runs", []) if run.get("head_sha") == sha]
    return max(runs, key=lambda run: run["id"]) if runs else None


def run_problems(repository, sha, tag):
    """(unfinished, final): runs that may still pass, and runs that have failed."""
    unfinished, final = [], []
    for workflow, name in REQUIRED.items():
        run = latest_run(repository, workflow, sha)
        if run is None:
            unfinished.append(f"{name} ({workflow}) has no run for {sha} from a push to main. Release a new "
                              f"tag on a commit that was merged to main, once its {name} run has passed.")
        elif run.get("status") != "completed":
            unfinished.append(f"{name} run {run.get('html_url')} for {sha} is {run.get('status')}. Wait for it "
                              f"to pass, then run Releases with tag {tag}.")
        elif run.get("conclusion") != "success":
            final.append(f"{name} run {run.get('html_url')} for {sha} concluded {run.get('conclusion')}. "
                         f"Re-run it from that page until it passes, then run Releases with tag {tag}.")
    return unfinished, final


def problems(repository, sha, tag):
    unfinished, final = run_problems(repository, sha, tag)
    return unfinished + final


def wait_for_runs(repository, sha, tag, minutes, sleep=time.sleep, clock=time.monotonic, interval=60):
    """Poll until every run passed, one failed, or minutes run out; return what still refuses."""
    deadline = clock() + minutes * 60
    while True:
        unfinished, final = run_problems(repository, sha, tag)
        if final or not unfinished or clock() >= deadline:
            return unfinished + final
        print(f"waiting for {len(unfinished)} run(s) for {sha}", file=sys.stderr)
        sleep(interval)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--tag", required=True)
    parser.add_argument("--repository", default=os.environ.get("GITHUB_REPOSITORY", ""))
    parser.add_argument("--wait-minutes", type=int, default=0,
                        help="wait this long for missing or unfinished runs before refusing")
    args = parser.parse_args()
    if not args.repository:
        parser.error("--repository or GITHUB_REPOSITORY is required")
    sha = commit_of(args.tag)
    found = []
    if not on_main(sha):
        found.append(f"{args.tag} names {sha}, which is not on main (origin/main). Release a new tag on a "
                     "commit that was merged to main.")
    approval = approval_problem(args.repository)
    if approval:
        found.append(approval)
    if found:
        found += problems(args.repository, sha, args.tag)
    else:
        found += wait_for_runs(args.repository, sha, args.tag, args.wait_minutes)
    for message in found:
        print("release refused: " + message, file=sys.stderr)
    if found:
        raise SystemExit(1)
    print(f"{', '.join(REQUIRED.values())} passed for {sha} ({args.tag})")


if __name__ == "__main__":
    main()
