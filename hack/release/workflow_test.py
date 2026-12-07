"""The release workflow publishes nothing without the release gate.

Every job that holds a write permission, and every job with a step that
pushes, writes image tags or creates the release, must need release-approval
and run only when it succeeded on a publishing run. A publishing run is
defined once, as the targets job's `publish` output, so the gate and the
publishing jobs cannot drift apart.

Every other job that runs on a publishing run, the build and test chain
included, must also wait for the approval: release-approval is among its
ancestors, and a condition that overrides the default "every need succeeded"
(failure(), cancelled() or always()) must name the approval itself. So a
refused check or a rejected approval runs none of them. The exceptions are
the gate jobs, targets, and native, which only runs the read-only platform
tests. Set RELEASE_WORKFLOW to check a copy.

release-please owns the tags (ADR 0095), so no tag push starts the release
workflow; the Release PR workflow dispatches it on the tag, from a job that
holds only actions: write. The pull request title check runs on
pull_request, never pull_request_target, with no write permission.
"""

import copy
import os
from pathlib import Path
import unittest

import yaml

WORKFLOWS = Path(__file__).resolve().parents[2] / ".github/workflows"
WORKFLOW = Path(os.environ.get("RELEASE_WORKFLOW", WORKFLOWS / "release.yml"))
APPROVED = "needs.release-approval.result == 'success'"
PUBLISHING = "needs.targets.outputs.publish == 'true'"
DEFINITION = "startsWith(github.ref, 'refs/tags/v') || inputs.tag != ''"
# Commands that publish: image pushes and registry sign-in, the image index,
# and the GitHub release.
# Jobs that run on a publishing run before or without the approval.
UNGATED = {"targets", "release-checks", "release-approval", "native"}
NOT_PUBLISHING = "needs.targets.outputs.publish != 'true'"
PUSHES = ("--push", "docker login", "images.py index", "imagetools", "publish.py", "gh release", "git push")


def as_list(value):
    if value is None:
        return []
    return [value] if isinstance(value, str) else list(value)


def writes(permissions):
    if isinstance(permissions, str):
        return permissions == "write-all"
    return any(level == "write" for level in (permissions or {}).values())


def violations(workflow):
    found = []
    if writes(workflow.get("permissions")):
        found.append("the workflow's default permissions must not grant write")
    for name, job in workflow["jobs"].items():
        reasons = []
        if writes(job.get("permissions")):
            reasons.append("holds a write permission")
        for step in job.get("steps", []):
            command = str(step.get("run", ""))
            if any(marker in command for marker in PUSHES):
                reasons.append(f"step {step.get('name', command.splitlines()[0])!r} publishes")
        if not reasons:
            continue
        why = " and ".join(reasons)
        condition = str(job.get("if", ""))
        if "release-approval" not in as_list(job.get("needs")):
            found.append(f"job {name} {why} but does not need release-approval")
        if APPROVED not in condition or PUBLISHING not in condition:
            found.append(f"job {name} {why} but its if does not require {PUBLISHING} and {APPROVED}")
        if "||" in condition or "always()" in condition:
            found.append(f"job {name} {why} but its if can pass without the approval: {condition}")
    found += ungated_jobs(workflow)
    gate = workflow["jobs"].get("release-approval", {})
    environment = gate.get("environment")
    if (environment.get("name") if isinstance(environment, dict) else environment) != "release":
        found.append("job release-approval must use the release environment")
    if "release-checks" not in as_list(gate.get("needs")):
        found.append("job release-approval must need release-checks")
    checks = workflow["jobs"].get("release-checks", {})
    if not any("hack/release/checks.py" in str(step.get("run", "")) for step in checks.get("steps", [])):
        found.append("job release-checks must run hack/release/checks.py")
    for name in ("release-checks", "release-approval"):
        if PUBLISHING not in str(workflow["jobs"].get(name, {}).get("if", "")):
            found.append(f"job {name} must run on every publishing run ({PUBLISHING})")
    return found


def ungated_jobs(workflow):
    jobs = workflow["jobs"]

    def ancestors(name, seen=None):
        seen = set() if seen is None else seen
        for need in as_list(jobs[name].get("needs")):
            if need not in seen:
                seen.add(need)
                ancestors(need, seen)
        return seen

    found = []
    for name, job in jobs.items():
        condition = str(job.get("if", ""))
        if name in UNGATED or (condition == NOT_PUBLISHING):
            continue
        if "release-approval" not in ancestors(name):
            found.append(f"job {name} runs on a publishing run without waiting for release-approval")
        if "always()" in condition:
            found.append(f"job {name} uses always(), so it runs when the release gate refuses")
        elif any(status in condition for status in ("failure()", "cancelled()")) and APPROVED not in condition:
            found.append(f"job {name} overrides its needs' success without requiring {APPROVED}")
    return found


class ReleaseWorkflowGate(unittest.TestCase):
    def setUp(self):
        self.text = WORKFLOW.read_text()
        self.workflow = yaml.safe_load(self.text)

    def test_every_publishing_job_waits_for_approval(self):
        self.assertEqual(violations(self.workflow), [])

    def test_a_publishing_run_is_defined_once(self):
        self.assertEqual(self.text.count(DEFINITION), 1,
                         "define a publishing run only in the targets job's publish output")

    def test_dropping_the_dependency_is_caught(self):
        changed = copy.deepcopy(self.workflow)
        changed["jobs"]["images"]["needs"] = ["targets"]
        self.assertIn("job images holds a write permission", "\n".join(violations(changed)))

    def test_a_bypassing_condition_is_caught(self):
        changed = copy.deepcopy(self.workflow)
        changed["jobs"]["publish"]["if"] = f"{PUBLISHING} && {APPROVED} || always()"
        self.assertIn("job publish holds a write permission", "\n".join(violations(changed)))

    def test_a_push_step_without_write_permission_is_caught(self):
        changed = copy.deepcopy(self.workflow)
        changed["jobs"]["images-check"]["steps"].append({"name": "push", "run": "images.py build --push"})
        self.assertIn("job images-check step 'push' publishes", "\n".join(violations(changed)))

    def test_the_build_chain_waits_for_approval(self):
        changed = copy.deepcopy(self.workflow)
        changed["jobs"]["package"]["if"] = "${{ !failure() && !cancelled() }}"
        self.assertIn("job package overrides its needs' success", "\n".join(violations(changed)))
        changed = copy.deepcopy(self.workflow)
        changed["jobs"]["homebrew"]["if"] = "always()"
        self.assertIn("job homebrew uses always()", "\n".join(violations(changed)))


def triggers(workflow):
    # YAML 1.1 reads the key `on` as True.
    return workflow.get("on", workflow.get(True)) or {}


def release_please_violations(workflow):
    found = []
    if workflow.get("permissions") != {}:
        found.append("the Release PR workflow's default permissions must be {}")
    if set(triggers(workflow)) != {"push"} or triggers(workflow)["push"] != {"branches": ["main"]}:
        found.append("the Release PR workflow must run only on pushes to main")
    jobs = workflow["jobs"]
    for name, job in jobs.items():
        commands = "\n".join(str(step.get("run", "")) for step in job.get("steps", []))
        actions = [str(step.get("uses", "")) for step in job.get("steps", [])]
        permissions = job.get("permissions")
        if any(action.startswith("googleapis/release-please-action@") for action in actions):
            if permissions != {"contents": "write", "issues": "write", "pull-requests": "write"}:
                found.append(f"job {name} runs release-please with permissions {permissions}")
        elif "gh workflow run release.yml" in commands:
            if permissions != {"actions": "write"}:
                found.append(f"job {name} dispatches Releases but holds {permissions}, not only actions: write")
            if '--ref "$RELEASE_TAG"' not in commands or '-f tag="$RELEASE_TAG"' not in commands:
                found.append(f"job {name} must dispatch Releases on the tag (--ref) naming the tag (-f tag)")
            if "release_created == 'true'" not in str(job.get("if", "")):
                found.append(f"job {name} must dispatch only when release-please created a release")
        elif writes(permissions) and set(k for k, v in permissions.items() if v == "write") != {"statuses"}:
            found.append(f"job {name} holds a write permission it does not need: {permissions}")
    return found


def title_check_violations(workflow):
    found = []
    if set(triggers(workflow)) != {"pull_request"}:
        found.append("the title check must run only on pull_request (never pull_request_target)")
    if writes(workflow.get("permissions")):
        found.append("the title check's default permissions must not grant write")
    for name, job in workflow["jobs"].items():
        if writes(job.get("permissions")):
            found.append(f"job {name} of the title check holds a write permission")
        for step in job.get("steps", []):
            if str(step.get("uses", "")).startswith("actions/checkout@") and \
                    (step.get("with") or {}).get("persist-credentials") is not False:
                found.append(f"job {name} must check out with persist-credentials: false")
            if "${{" in str(step.get("run", "")):
                found.append(f"job {name} expands an expression into a script; pass it through env")
    return found


class ReleasePleaseOwnsTheTags(unittest.TestCase):
    def setUp(self):
        self.release = yaml.safe_load(WORKFLOW.read_text())
        self.release_please = yaml.safe_load((WORKFLOWS / "release-please.yml").read_text())
        self.title = yaml.safe_load((WORKFLOWS / "pull-request.yml").read_text())

    def test_no_tag_push_starts_a_release(self):
        self.assertNotIn("push", triggers(self.release))
        self.assertIn("tag", triggers(self.release)["workflow_dispatch"]["inputs"])

    def test_release_please_workflow(self):
        self.assertEqual(release_please_violations(self.release_please), [])

    def test_a_wider_dispatch_job_is_caught(self):
        changed = copy.deepcopy(self.release_please)
        changed["jobs"]["release"]["permissions"]["contents"] = "write"
        self.assertIn("job release dispatches Releases but holds", "\n".join(release_please_violations(changed)))

    def test_a_dispatch_from_main_is_caught(self):
        changed = copy.deepcopy(self.release_please)
        changed["jobs"]["release"]["steps"][0]["run"] = "gh workflow run release.yml -f tag=\"$RELEASE_TAG\""
        self.assertIn("must dispatch Releases on the tag", "\n".join(release_please_violations(changed)))

    def test_title_check(self):
        self.assertEqual(title_check_violations(self.title), [])

    def test_pull_request_target_is_caught(self):
        changed = copy.deepcopy(self.title)
        changed[True] = {"pull_request_target": None}
        changed.pop("on", None)
        self.assertIn("never pull_request_target", "\n".join(title_check_violations(changed)))


if __name__ == "__main__":
    unittest.main()
