#!/usr/bin/env python3
"""Refuse a release whose tagged commit is not on main with green Tests, Lint and E2E runs.

The tagged commit must be reachable from origin/main, which the caller
fetches. The runs are looked up for the tagged commit's exact SHA, on a push
to main, where the workflows test that commit's own tree. A pull request run tests a
merge with its base instead, so it does not count. The latest run of each
workflow must have concluded successfully: a missing, pending, cancelled or
failed run refuses, and so does any error reading them.

GitHub creates an environment a job names if it does not exist, with no
protection rules, so the release environment is also checked: it must have
required reviewers, or the approval job would pass without an approval.
"""

import argparse
import json
import os
import subprocess
import sys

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


def problems(repository, sha, tag):
    found = []
    for workflow, name in REQUIRED.items():
        run = latest_run(repository, workflow, sha)
        if run is None:
            found.append(f"{name} ({workflow}) has no run for {sha} from a push to main. Release a new "
                         f"tag on a commit that was merged to main, once its {name} run has passed.")
        elif run.get("status") != "completed":
            found.append(f"{name} run {run.get('html_url')} for {sha} is {run.get('status')}. Wait for it to "
                         f"pass, then run Releases with tag {tag}.")
        elif run.get("conclusion") != "success":
            found.append(f"{name} run {run.get('html_url')} for {sha} concluded {run.get('conclusion')}. "
                         f"Re-run it from that page until it passes, then run Releases with tag {tag}.")
    return found


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--tag", required=True)
    parser.add_argument("--repository", default=os.environ.get("GITHUB_REPOSITORY", ""))
    args = parser.parse_args()
    if not args.repository:
        parser.error("--repository or GITHUB_REPOSITORY is required")
    sha = commit_of(args.tag)
    found = []
    if not on_main(sha):
        found.append(f"{args.tag} names {sha}, which is not on main (origin/main). Release a new tag on a "
                     "commit that was merged to main.")
    found += problems(args.repository, sha, args.tag)
    approval = approval_problem(args.repository)
    if approval:
        found.append(approval)
    for message in found:
        print("release refused: " + message, file=sys.stderr)
    if found:
        raise SystemExit(1)
    print(f"{', '.join(REQUIRED.values())} passed for {sha} ({args.tag})")


if __name__ == "__main__":
    main()
