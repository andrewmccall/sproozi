# 0089: Releases need green checks on main and an approval

Status: accepted
Date: 2026-12-05

## Problem and constraints

A release decides what users install: the CLI archives, the images
`sproozi init` and the Kubernetes assets pull, and through the tap the
Homebrew formula. Until this change anyone who could push a `v*` tag
published all of them. Nothing checked that the tagged commit had passed
Tests, Lint or E2E; the release guide asked the maintainer to check by hand.

The **Releases** workflow publishes from three jobs: `images` pushes each
platform's images by digest, `image-index` writes the multi-platform tags,
and `publish` creates the GitHub release about an hour later. The tap follows
the published release. GitHub holds a job for approval only through an
environment's protection rules, which live in repository settings, not in the
repository. A job that names a missing environment makes GitHub create it with
no protection rules.

The owner decided "green checks plus approval" on 2026-12-05.

## Decision

A release publishes only from a tagged commit on `main` whose own Tests, Lint
and E2E runs from the push to `main` passed, and only after the owner approves
it through the protected `release` environment.

- **One definition of a publishing run.** The `targets` job's `publish`
  output is true for a `v*` tag push or a manual run naming a tag. The gate
  jobs and every publishing job read it.
- **`release-checks`**, with read-only permissions, runs
  [`checks.py`](../../hack/release/checks.py). It refuses unless the tagged
  commit is reachable from `main`, the newest push run of each of Tests, Lint
  and E2E for that exact SHA completed successfully, and the `release`
  environment has required reviewers. A missing, pending, cancelled or failed
  run refuses, and so does any read error.
- **`release-approval`** names `environment: release` and holds no
  permission. Its approval is the one prompt per release, at the head of the
  graph, before anything is built for publication.
- **Everything after waits.** `images`, `image-index` and `publish` need
  `release-approval` and run only when it succeeded. The build and test chain
  (`package`, `smoke`, `homebrew`) waits for it too, so a refused check or a
  rejected approval runs none of them. Pull requests and snapshot runs build
  images in `images-check`, which has no registry permission.
- [`workflow_test.py`](../../hack/release/workflow_test.py), in
  `make verify-workflow-fixtures`, fails naming the job if any of this stops
  holding.

## Alternatives and tradeoffs

- **Approve at the end, after the build.** The approver would see the smoke
  and Homebrew results. But images are pushed an hour before `publish`, so
  holding them means building without pushing and pushing after approval,
  which restructures the bake recipe, the digest records and the
  attestations. `publish` still needs those results, so approving first loses
  no check.
- **`environment:` on each publishing job.** Literal, but it prompts three
  times over about an hour (the image matrix, the index, the release).
- **Checks only.** Stops a red commit, but anyone who can push a tag still
  publishes without a person deciding.
- **Approval only.** Relies on the approver to check CI by hand, which is the
  step this replaces.
- **Count pull request runs.** A pull request run tests the merge with its
  base, not the tagged tree, so it does not show the tagged commit passed.

## What it does not give

- The gate runs from the `release.yml` in the tagged commit. A tag on a commit
  whose own `release.yml` drops the gate is not held by it. A tag ruleset that
  limits who may create `v*` tags mitigates this; it is a repository setting,
  recommended in [the release guide](../contributing/releases.md#set-up-the-release-gate),
  and not enforced from the repository.
- `main`'s workflows cancel a running workflow when a newer commit lands. A
  commit whose run was cancelled is refused until that workflow is re-run for
  it.
- The gate checks Tests, Lint and E2E. The native platform and snapshot jobs
  run inside the release itself.
- The gate has not yet run on GitHub.

## Revisit conditions

Revisit if a second maintainer joins (turn on self-review prevention), if
required status checks or rulesets make the workflow's own check redundant,
if a release must come from a branch other than `main`, or if the approver
needs the smoke results before approving.

## Links

- [`release.yml`](../../.github/workflows/release.yml),
  [`checks.py`](../../hack/release/checks.py),
  [`workflow_test.py`](../../hack/release/workflow_test.py).
- [Publish a release](../contributing/releases.md#set-up-the-release-gate):
  the repository settings the gate needs.
- [ADR 0021](0021-pinned-ci-inputs-and-latest-client-canary.md): the pinned
  inputs those runs check.
