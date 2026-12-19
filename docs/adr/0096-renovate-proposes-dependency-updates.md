# 0096: Renovate proposes dependency updates

Status: accepted
Date: 2026-12-09

## Problem and constraints

[ADR 0021](0021-pinned-ci-inputs-and-latest-client-canary.md) pins every input
that pull request CI runs: Go modules by `go.sum`, actions by full SHA, base
images by digest and the agent clients by lockfile. A person moves each pin by
pull request. The weekly canary opens an issue when the latest releases differ
from the pins. ADR 0021 rejected letting a bot open those pull requests, because
it would need a token that can push branches and its pull requests would run in
CI.

The pins fell behind, and the canary's issue was never closed. Renovate's
onboarding pull request (#40) had been open since 2026-11-01. A draft that
adopted Renovate with a larger configuration (ADR 0059, on an unmerged branch)
was never proposed.

Since [ADR 0095](0095-releases-come-from-release-please-and-conventional-pull-request-titles.md),
a pull request's title becomes its merge commit's subject, and release-please
reads it. A title that is not conventional fails the **Pull request title**
check. So does a pull request that changes `api/`, `config/` or `examples/`
without a breaking-change record.

## Decision

The Renovate GitHub App proposes dependency updates as pull requests. People
review and merge them; nothing merges itself. The configuration is
[`renovate.json`](../../renovate.json):

- **Titles.** `semanticCommits` is enabled, so every title is
  `type(deps): update …`. The type says whether the update ships:
  - `fix(deps)` for the root `go.mod` modules, the `hack/clients` npm pins
    (the native image installs them) and the base of
    `hack/demo/codex.Dockerfile` (the native image's base), which gets its
    own pull request, apart from the same base in test images.
    release-please makes a patch release for each.
  - `ci(deps)` for workflow actions.
  - `chore(deps)` for everything else, including `hack/lint/go.mod`.
- **Pins stay pins.** `helpers:pinGitHubActionDigests` keeps each action
  pinned by full SHA with its version as a comment. `docker:pinDigests` keeps
  each image pinned by digest.
- **Tidy modules.** `postUpdateOptions: ["gomodTidy"]` runs `go mod tidy`
  after each Go module update. Without it, `go.sum` keeps the old version's
  lines and `make verify-deps` fails (2026-12-09, #119).
- **Not Renovate's.** The Go toolchain pin (`go.mod`'s `toolchain` and `go`
  lines, `setup-go`'s `go-version` and the `golang` images) is written in
  about twenty places and moves by hand, all at once. Renovate never touches
  `api/`, `config/` or `examples/` (`ignorePaths`), so its pull requests
  never need a breaking-change record. A record has to come from someone who
  checked; it is never stamped automatically.
- **A waiting period.** An npm release must be three days old before Renovate
  proposes it, so a release that upstream withdraws within hours never
  reaches a pull request.

**Amended 2026-12-19: low-risk updates merge themselves.** Renovate merges a
minor or patch update of a root Go module or an agent client once the release
is seven days old and every check on the pull request has passed. The wait,
which was three days and covered npm only, lets a compromised release be found
and withdrawn first. CODEOWNERS no longer names those files. Nothing reaches
users without a person: the owner still approves each release.
`platformAutomerge` is off because `main` has no required checks, so GitHub's
own auto-merge would not wait for CI.

**Security fixes do not wait.** When GitHub's Dependabot alerts report a
vulnerable dependency, Renovate opens a pull request marked `[security]` for the
lowest fixed version at once, assigns the owner so that GitHub notifies them,
and merges it under the same rule without the seven days. Renovate reads those
alerts, so they must be on in the repository settings.

A code owner still reviews everything else: major updates, workflow actions,
images, and an update whose checks fail, which stays open. The cost is that a
bad release that passes both the wait and CI, or a bad security fix that
passes CI, reaches `main` unread. The canary keeps running; it still reports
when the latest clients fail.

## Alternatives and tradeoffs

- **Keep moving pins by hand.** No app holds push rights, but the pins did not
  keep up.
- **Dependabot.** It needs no third-party app and could serve. Renovate's
  onboarding pull request was already open, and its recommended preset
  already gives each update a type by what it changes.
- **The larger draft (ADR 0059).** It added schedules, groups, labels, a
  custom manager for the Hermes digest and its own commit style. That style is
  plain sentences, which ADR 0095's title check now refuses. This record
  starts from Renovate's recommended preset instead and adds only what the
  pins and the title check need.

Costs: a third-party app can push branches to this repository. Its pull
requests run CI on code no one has reviewed yet, such as a new client release
in `make test-e2e`. The canary already runs unreviewed latest releases. No
pull request workflow reads a secret, and each holds only the read-only token
ADR 0021 set. Release notes Renovate copies into a description can start a
paragraph with `fix:` or `feat:`, which fails the title check. The reviewer
then rewords that paragraph.

## Revisit conditions

Revisit if the app's permissions change, if a pull request workflow gains a
secret, if Renovate's pull requests go unreviewed long enough for pins to age,
or if the Go toolchain pin comes to live in one place.

## Links

- [`renovate.json`](../../renovate.json)
- [Releases](../contributing/releases.md)
- [Pinned agent clients](../../hack/clients/README.md)
- [ADR 0021](0021-pinned-ci-inputs-and-latest-client-canary.md) and
  [ADR 0095](0095-releases-come-from-release-please-and-conventional-pull-request-titles.md)
