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
"""

import copy
import os
from pathlib import Path
import unittest

import yaml

WORKFLOW = Path(os.environ.get("RELEASE_WORKFLOW",
                               Path(__file__).resolve().parents[2] / ".github/workflows/release.yml"))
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


if __name__ == "__main__":
    unittest.main()
