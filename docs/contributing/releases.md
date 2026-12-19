# Publish a release

release-please chooses each version, tags it and writes the release notes and
`CHANGELOG.md`, from the titles of the pull requests merged since the last
release. The **Releases** workflow then gates the release, builds the CLI for
macOS and Linux on x86-64 and ARM64 and Windows on x86-64, and publishes it.
The target list is [`hack/release/targets.json`](../../hack/release/targets.json);
every target runs native host tests and executes its extracted release archive.
[ADR 0095](../adr/0095-releases-come-from-release-please-and-conventional-pull-request-titles.md)
records why.

## Title every pull request

A pull request's title becomes its merge commit's subject, and release-please
reads it. Write it as `type(scope): summary`:

- `type` is one of `feat`, `fix`, `perf`, `revert`, `docs`, `style`,
  `refactor`, `test`, `build`, `ci` or `chore`. Only `feat`, `fix`, `perf` and
  `revert` appear in the notes. Before 1.0, `feat` raises the minor version and
  `fix` the patch version.
- `(scope)` is optional, for example `fix(gateway): refuse an unsigned request`.
- A `!` before the colon marks a breaking change, for example
  `feat(api)!: rename spec.limits`. A breaking change raises the minor version.

Branch commits stay plain sentences; only the title is read. A merge into
another pull request's branch, as in a stacked pull request, keeps its own
title, so it gets its own changelog line.

The **Pull request title** workflow checks each pull request when it is
opened, edited or pushed to, and says how to fix what it refuses.

### Record whether it breaks

The pull request's description becomes its merge commit's body. When a pull
request changes anything under `api/`, `config/` or `examples/`, its
description must carry one of these lines, on a line of its own:

```text
BREAKING CHANGE: <what operators must do>
Breaking-Change: none
```

Use the first when an operator upgrading has to act, and say what they must
change; release-please lists it under "⚠ BREAKING CHANGES" in the notes. A
`!` title also needs it, because the `!` alone gives operators no steps. Use
the second when nothing breaks; it records that someone checked. Don't use both.

Don't start a description paragraph with a conventional prefix such as
`fix: `: release-please would read it as an extra changelog entry. Reword or
indent it.

## Set up the repository

These settings live in the repository settings, not in the repository. Set
them once, before the first release:

1. **Merge commits use the pull request.** In **Settings > General > Pull
   Requests**, under **Allow merge commits**, set the default commit message
   to **Pull request title and description**
   (`merge_commit_title: PR_TITLE`, `merge_commit_message: PR_BODY`). Without
   the description, a `BREAKING CHANGE:` line never reaches the notes.
2. **Actions can open pull requests.** In **Settings > Actions > General**,
   turn on **Allow GitHub Actions to create and approve pull requests**, so
   release-please can open its release pull request.
3. **The `release` environment.** In **Settings > Environments**, create an
   environment named `release`. Under **Deployment protection rules**, select
   **Required reviewers** and add each maintainer who may approve a release.
   Leave **Prevent self-review** off while there is a single maintainer. Under
   **Deployment branches and tags**, choose **Selected branches and tags** and
   add the tag rule `v*`.
4. **Optional: a `v*` tag ruleset.** A ruleset in **Settings > Rules >
   Rulesets** that restricts creating, updating and deleting `v*` tags must
   let release-please through, because it creates the tag as GitHub Actions.
   If GitHub Actions cannot be added as a bypass actor, give release-please a
   GitHub App token instead (see [ADR 0095](../adr/0095-releases-come-from-release-please-and-conventional-pull-request-titles.md#alternatives-and-tradeoffs)).

`release-checks` refuses while the `release` environment has no required
reviewers, because GitHub creates an environment a job names, with no
protection rules, if it does not exist.

The **Pull request title** check is not a required status check. Making it
one would block release-please's own pull request, which gets no CI because
`GITHUB_TOKEN` opens it, unless release-please runs with a GitHub App token.

Renovate opens its pull requests on Monday mornings, with ordinary updates
grouped into one for Go modules and one for CI and development tools. A
security fix gets its own pull request at any time. They get conventional
titles from
[`renovate.json`](../../renovate.json) (ADR 0096): `fix(deps)` for an update
a release ships, `ci(deps)` for a major action update and `chore(deps)` otherwise. Retitle
one whose type is wrong, for example a test-only Go module that got `fix`.
Renovate never touches `api/`, `config/` or `examples/`, so its pull requests
need no breaking-change record. If release notes in its description start a
paragraph with a type, such as `fix:`, the check refuses it; reword that
paragraph. Dependabot is not configured.

## How a release happens

1. **release-please keeps a release pull request open.** On every push to
   `main`, the **Release PR** workflow runs release-please. It opens or
   updates one pull request, titled `chore(main): release X.Y.Z`, that adds
   the new section to `CHANGELOG.md` and sets the version in
   `.release-please-manifest.json`. A pull request whose title type does not
   appear in the notes (`docs`, `ci`, `chore` and so on) does not by itself
   open one.
2. **The release pull request shows the breaking-change record.** It gets no
   CI of its own. The same workflow posts a `Breaking-change record` status on
   it: green when every merge since the last release that changed `api/`,
   `config/` or `examples/` has a record, red otherwise, with the merges listed
   under **Details**. Tests, Lint and E2E run on its merge commit instead.
3. **Merge the release pull request.** release-please creates the `vX.Y.Z` tag
   at the merge commit and a draft GitHub release holding the notes. The
   workflow then starts **Releases** on that tag.
4. **`release-checks` waits, then gates.** It requires the tagged commit to be
   on `main` with passing Tests, Lint and E2E runs from the push to `main`. It
   waits up to 90 minutes for those runs, which start at the same moment as
   the release, and refuses at once if one fails or is cancelled.
5. **Approve the `release` environment** from the workflow run page. While it
   waits, read the draft release's notes, and edit them if they need it:
   release-please wrote them, and **Releases** publishes them as they stand
   when it reaches the end.
6. **Releases builds and publishes.** It builds the native and control images
   on native amd64 and arm64 runners with
   [`hack/release/docker-bake.hcl`](../../hack/release/docker-bake.hcl). It
   pushes them by digest to `ghcr.io/OWNER/sproozi-native` and
   `ghcr.io/OWNER/sproozi`, with provenance and SBOM attestations, merges each
   into one multi-platform index, and records `images.json`. It builds the
   archives with GoReleaser, embedding the native image digest in the CLI, and
   a source bundle with vendored Go modules and the same digest. It renders
   `sproozi_VERSION_kubernetes.tar.gz` with the release digests. It verifies
   checksums, tests each archive on its native runner, and builds and tests the
   Homebrew source formula on macOS and Linux. Finally it checks the
   breaking-change record, appends to the draft's notes any breaking changes
   merged before release-please (see [the first release](#the-first-release))
   and the install section, uploads the assets into the draft, downloads them again, compares their
   hashes and publishes. A public release is never replaced.

Before merging the release pull request, check that Tests, Lint, E2E, Native
platforms and the release snapshot jobs pass on `main`. Review changes to
commands, configuration and platform limits, and update the affected guides
and architecture decisions. Run the applicable runtime acceptance checks in
[the testing guide](../../test/acceptance/README.md), and record the tested
revision and any limits. Packaging tests do not replace a real model,
Kubernetes or Docker Desktop acceptance run.

A Sproozi release publishes worker images built from the client lockfiles in
[`hack/clients`](../../hack/clients/README.md) at the tagged commit. The
release's `images.json` records those client versions. Kubernetes runtimes and
the stock examples can still select other images.

### When the record is missing

The publish step refuses a release in which a merge changed `api/`, `config/`
or `examples/` with no record in its own message. Its log lists those merges.
A merge commit's message cannot change, so add the record to the draft
release's notes instead: describe what operators must do on a line starting
`BREAKING CHANGE:`, or add the line `Breaking-Change: none` if nothing breaks.
Then run **Releases** on the tag again (below). The release pull request's red
`Breaking-change record` status gives the same warning before you merge.

### Retry a release, or publish an existing tag

A pushed tag starts nothing, and release-please creates every tag. To retry a
release that stopped, for example after its `release-checks` refused a
cancelled run or the approval was rejected:

1. Fix the cause: re-run the cancelled workflow for the tagged commit from its
   run page, or edit the draft's notes.
2. Open **Actions > Releases > Run workflow**. Under **Use workflow from**,
   choose the tag, not `main`: the `release` environment admits only `v*`
   tags. Enter the same tag in the `tag` field, then run it.

From the command line: `gh workflow run release.yml --ref vX.Y.Z -f tag=vX.Y.Z`.

The retry repeats every gate, including `release-checks` and the approval, and
resumes the existing draft. Publishing refuses a tag that has no draft release,
because only release-please drafts one. Leave the `tag` field empty to build a
snapshot without publishing.

A failed release can leave pushed images behind. The CLI pins digests, so a
retry with the same tag is safe; the version tag then names the retried images.

### The first release

History before release-please has plain-English subjects that it cannot read,
so the first release is set up by hand in `release-please-config.json`:

- `last-release-sha` starts release-please's history at the commit this move
  was based on. The first changelog lists only pull requests merged since.
  Summarise earlier changes in the draft notes. After the first release,
  release-please stops at that release instead, so the setting has no further
  effect.
- `release-as: 0.3.0` made the first release a minor one, because changes
  since v0.2.6 break compatibility. It was removed once `v0.3.0` was tagged.
  If you set `release-as` again to force a version, remove it after that
  version is tagged: until then the **Release PR** workflow fails and says so.
- Changes merged before the move carry no record in their own messages.
  They keep the earlier rule: a `BREAKING CHANGE:` footer anywhere in their
  history covers them, and the publish step adds each such footer, in full,
  to the notes under "Breaking changes merged before this changelog". Since
  v0.2.6 there are two: the per-namespace login claims and the remote
  executor's version-2 work records. The release pull request's
  `Breaking-change record` status names them. If none of those changes had a
  footer, publishing would refuse until the draft notes carry a record.

### What the gate does not cover

The gate runs from the `release.yml` in the tagged commit, so a manual run on
a tag whose own `release.yml` drops the gate is not held by it. Only people who
can run workflows can start one. The gate checks workflow runs, not the native
platform or release snapshot jobs; the release runs those itself.

### After publication

The public [Homebrew tap](https://github.com/andrewmccall/homebrew-tap) checks
stable releases every hour. To update immediately, run its **Update Sproozi**
workflow. That workflow checks the source checksum, builds and tests the
formula on Apple silicon macOS and Linux (ARM64 and x86-64), bottles each build, tests each
bottle after reinstalling it, publishes the archives in the tap repository,
then commits the formula with the bottle checksums. A failed matrix leaves the
previous formula in place. Repeated polling preserves existing bottle metadata. Each repository uses its own workflow token. No tap
write token is stored in Sproozi.

Check the download links and run a fresh
`brew install andrewmccall/tap/sproozi`. Confirm `sproozi --version` reports the
intended release.

The first push creates the GHCR packages. GitHub may create them as private;
make both packages public once in the package settings, or `sproozi init`
and cluster nodes cannot pull them. Publication requires `images.json`,
and each native smoke test checks that its archive embeds the published native
image.

## Versioning and compatibility

Sproozi is pre-1.0 and versions follow `v0.MINOR.PATCH`.

- **Any minor release may break compatibility.** That covers the
  `sproozi.com/v1alpha1` CRDs, the local `config.json`, session journals,
  checkpoints and the gateway's stored state. There is one API version and no
  conversion webhook, so an upgrade does not convert stored objects.
- **A patch release does not break compatibility.** It fixes bugs and security
  issues only.
- **Release notes name every break.** Each pull request that breaks
  compatibility carries a `BREAKING CHANGE:` line in its description saying
  what operators must do, and release-please lists it under "⚠ BREAKING
  CHANGES" in the notes. Every merge that changes `api/`, `config/` or
  `examples/` records either that line or `Breaking-Change: none`. This is
  checked on the pull request, shown on the release pull request, and checked
  again before publishing, on every attempt (see
  [record whether it breaks](#record-whether-it-breaks) and
  [when the record is missing](#when-the-record-is-missing)). The first
  release, with no earlier `v*` tag in its history, needs no record. The check
  needs full history: in a shallow checkout, or when git cannot tell whether
  an earlier `v*` tag exists, publishing refuses rather than treating the
  release as the first. `CHANGELOG.md` collects every release's notes.
- **Upgrade in place only within a minor version.** Across minor versions, stop
  running sessions and runs first, then follow the notes, which name any object
  a release no longer ships and `kubectl apply` leaves behind. See the
  [Kubernetes upgrade steps](../guides/install-kubernetes.md#upgrade).
- **Only the latest release is supported.** See [SECURITY.md](../../SECURITY.md).

### The alpha API

The CRDs are `sproozi.com/v1alpha1`, and they stay alpha until the criteria
below are met ([ADR 0044](../adr/0044-the-api-stays-alpha-with-a-written-policy.md)).
Sproozi stays at `0.x` while the API is alpha. Pin the release you install.

- **One version, no conversion.** The controller serves and stores only
  `v1alpha1`. There is no conversion webhook, so an upgrade never rewrites
  stored objects.
- **A minor release may change the CRDs incompatibly.** It may add, remove or
  rename a field, change what a field means, or tighten validation. Each such
  change's pull request carries a `BREAKING CHANGE:` line that names the field
  and says what operators must change.
- **A patch release never changes the CRDs.**
- **Changes are additive where they can be.** A new field is optional, with a
  default that keeps existing objects valid. A field is removed or renamed only
  when keeping it would mislead.
- **Upgrading across a minor version.** First delete finished AgentRuns and
  stop running ones, while the old controller can still remove their
  finalizers. Then save your AgentRuntimes, AgentPolicies and AgentTemplates
  with `kubectl get ... -o yaml`. Apply the new CRDs and `install.yaml`, then
  reapply any object the release notes say to change.

The API moves to `v1beta1` when all of these hold:

- No minor release has changed the CRDs incompatibly for two consecutive
  minor releases.
- The controller serves a conversion webhook, and an upgrade test converts
  stored objects from the previous version.
- An ADR records the move and the beta deprecation period.

From then on, a field is not removed or renamed, and its meaning does not
change, within a version. An incompatible change needs a new version, served
beside the old one with conversion, and the old version stays served for the
deprecation period that ADR sets.

## What a release contains

| Asset | Contents |
| --- | --- |
| CLI archives | `sproozi` and its license. `sproozi version` prints the embedded native image. |
| Source bundle | The tagged source with vendored modules and the embedded native image, for Homebrew and `sproozi images build`. |
| `images.json` | Native and control image references, per-platform digests, client versions, helper contract and recipe hash. |
| `sproozi_VERSION_kubernetes.tar.gz` | Extracts to `sproozi-release/`: `crds.yaml`, the digest-pinned `install/`, the optional certificate controller in `self-managed-ca/`, the `quickstart-self-managed-ca/` and `quickstart-external-ca/` overlays, `first-check/`, the CLI's `cli-access/`, a `kind/` cluster configuration and a `README.md` that links the [Kubernetes guide](../guides/install-kubernetes.md) at the release's tag. |
| `metadata.json` | GoReleaser's record of the version, commit and date the assets were built from. |
| `checksums.txt` | SHA-256 of the archives, the source bundle, `images.json` and the Kubernetes assets. |

The archives install nothing by themselves. `sproozi init` pulls the
native image; the [Kubernetes guide](../guides/install-kubernetes.md) applies
the Kubernetes assets.

Standalone binaries are unsigned, and a browser download on macOS is
quarantined. Homebrew pours bottles without quarantine. Add signing and
notarization before distributing macOS binaries by other means.
