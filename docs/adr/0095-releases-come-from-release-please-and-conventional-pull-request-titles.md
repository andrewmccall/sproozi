# 0095: Releases come from release-please and conventional pull request titles

Status: accepted
Date: 2026-12-07

## Problem and constraints

Until this change, the owner cut each release by hand. They chose a
version, wrote an annotated `v*` tag with `git tag -a` and pushed it. The
push started **Releases**, which put the tag through the release gate
(ADR 0089, whose decisions now live here). GoReleaser then built the archives
and `publish.py` wrote the notes. The notes listed every commit in the release
with a `BREAKING CHANGE:` footer. Publishing was refused when the release
changed `api/`, `config/` or `examples/` and no commit had a footer, unless
the tag message said `Breaking-Change: none`. Choosing the version and
checking for breaks were both manual.

The owner chose release-please on 2026-12-07, and chose to keep the
convention in pull request titles. The rest of the history stays as it is:

- Commit subjects are plain English. Of the 902 commits between v0.2.6 and
  this change, only 39 have conventional subjects, all on branches.
- Pull requests merge with merge commits. Stacked pull requests and merge
  trains rely on that.

GitHub limits what a workflow's `GITHUB_TOKEN` can trigger. A tag or release
it creates starts no `push` workflow, and a pull request it opens gets no
`pull_request` runs. A `workflow_dispatch` it sends does start a run. Every
action must be pinned by full SHA (ADR 0021).

## Decision

### The convention lives in pull request titles

- A pull request's title is a conventional commit header:
  `type(scope)!: summary`. The types are those release-please reads: `feat`,
  `fix`, `perf` and `revert` appear in the notes; `docs`, `style`,
  `refactor`, `test`, `build`, `ci` and `chore` are recorded in history only.
  The scope is optional, and a `!` marks a breaking change. Branch commits
  stay plain English.
- The owner sets the repository's merge commit to use the pull request's title
  and description (`merge_commit_title: PR_TITLE`,
  `merge_commit_message: PR_BODY`). The merge commit's subject is then the
  title and its body the description. release-please reads both. A
  `BREAKING CHANGE:` footer reaches the notes only from the merge commit's
  body. The previous setting put the title in the body under a
  `Merge pull request #N` subject, which release-please also reads, but that
  setting drops the description and with it the footer.
- [`pull_request.py`](../../hack/release/pull_request.py) runs on
  `pull_request` in the **Pull request title** workflow, with a read-only
  token, and refuses three things:
  - a title that is not conventional;
  - a `!` title whose description has no `BREAKING CHANGE:` line;
  - a description paragraph that starts like a conventional header, because
    release-please splits the message there and would add a changelog entry
    of its own.

  The script lives in this repository, so CI runs no third-party action for
  this check.

### release-please owns the version, the tag and the notes

- **Release PR** (`release-please.yml`) runs release-please on each push to
  `main`. It keeps one release pull request open, which updates
  `CHANGELOG.md` and `.release-please-manifest.json`. Merging that pull
  request makes release-please create a draft release with its notes and,
  with `force-tag-creation`, the `v*` tag at the merge commit. The action is
  `googleapis/release-please-action` v5.0.0, pinned by SHA. It bundles
  release-please 17.6.0, which supports both `draft` and
  `force-tag-creation`.
- Configuration: `release-type: simple` (no version file),
  `include-component-in-tag: false`, so tags stay `v0.x.y`, and
  `bump-minor-pre-major: true`, so before 1.0 a breaking change bumps the
  minor version. A `feat` also bumps the minor version, and a `fix` bumps the
  patch, which keeps the policy that a patch release never breaks.
- The same workflow then dispatches **Releases** on the tag:
  `gh workflow run release.yml --ref TAG -f tag=TAG`. That dispatch job holds
  only `actions: write`. Running from the tag means the tagged commit's own
  `release.yml` runs, as a tag push did, and the `release` environment's `v*`
  deployment rule admits the run.
- **Releases** no longer runs on a tag push, so release-please is the only
  source of tags. A manual run that names a tag still retries a release.
  `publish.py` refuses a tag that has no draft release, so only a tag
  release-please made can publish.
- GoReleaser builds the archives only. Its `release` and `changelog` are
  disabled, and the workflow runs it with `--skip=publish`. `publish.py`
  keeps release-please's notes and appends, once each, the breaking changes
  merged before this change (see below) and a fixed install section. It
  then uploads the verified assets into release-please's draft, compares the
  hashes of what it uploaded and publishes the draft. So each part has one
  owner: release-please owns the version, the tag, `CHANGELOG.md` and the
  notes; GoReleaser builds the archives; `publish.py` uploads and publishes.

### The release gate, from ADR 0089

These decisions are unchanged except where noted:

- A publishing run is defined once, as the `targets` job's `publish` output:
  a run on a `v*` tag or a manual run naming a tag. The dispatch is both.
- **`release-checks`** runs [`checks.py`](../../hack/release/checks.py) with
  read-only permissions. It refuses unless:
  - the tagged commit is on `main`;
  - the newest push run of each of Tests, Lint and E2E for that exact SHA
    passed;
  - the `release` environment has required reviewers.

  New here: a missing or unfinished run is waited for, for up to 90 minutes,
  because release-please tags the release pull request's merge while that
  commit's own runs are still going. A failed or cancelled run, a commit not
  on `main`, an unprotected environment or a read error still refuses at once.
- **`release-approval`** names `environment: release` and holds no
  permission. It is the one approval per release, at the head of the graph.
- Everything after it waits for it: `images`, `image-index`, `publish`,
  `package`, `smoke` and `homebrew`. Pull request and snapshot runs build
  images in `images-check`, which has no registry permission.
- [`workflow_test.py`](../../hack/release/workflow_test.py) fails, naming the
  job, if any of this stops holding. It also fails if `release.yml` runs on a
  tag push, if the dispatch job holds more than `actions: write` or dispatches
  from anywhere but the tag, or if the title check runs on anything but
  `pull_request` or holds a write permission.

### Every merge that changes the API or the install records whether it breaks

The record is a line in the pull request's description, which becomes the
merge commit's body. Two forms count, each on a line of its own:

- `BREAKING CHANGE: <what operators must do>`, which release-please puts
  under "⚠ BREAKING CHANGES" in the notes;
- `Breaking-Change: none`, which says someone checked and nothing breaks.

The record is checked at three points:

1. **Before merge.** The title check refuses a pull request that changes
   `api/`, `config/` or `examples/` and records neither line. Its message
   names both lines.
2. **On the release pull request.** release-please's pull request gets no CI,
   because `GITHUB_TOKEN` opened it. So after release-please updates it,
   [`release_pr.py`](../../hack/release/release_pr.py) runs the release guard
   over the merges since the last tag. It posts the result as a
   `Breaking-change record` status on the release pull request's head.
3. **At publish.** [`breaking.py`](../../hack/release/breaking.py) runs on
   every publishing attempt, before the draft is touched. Each commit on
   `main`'s first-parent line that changed those paths needs a record in its
   own message.

When the guard refuses at publish, the record is added to the draft notes
instead: either line, written there by the owner during approval. Commits
cannot be changed after they merge, so the draft notes are the one place the
owner can still add it before the release is published. The notes are what
operators read.

This is **stricter than the rule it replaces**, and deliberately so. Before,
one footer anywhere in the release satisfied the guard for every changed
path, and one `Breaking-Change: none` in the tag message covered the whole
release. Now each merge carries its own record. A pull request's author knows
whether their change breaks anything, and the person tagging a release of
dozens of merges does not.

`type!:` without a footer is still not a record: the title check refuses it,
because it gives operators no steps. The annotated-tag rule is gone with the
tag message it protected. release-please creates a lightweight tag, and the
record no longer lives in a tag.

**Merges from before this change.** Commits whose tree has no
`release-please-config.json` predate the convention. They have no record in
their own message, and release-please cannot read their footers, because
their subjects are not conventional. They keep the rule they were merged
under: a `BREAKING CHANGE:` footer anywhere in their history in the release
covers every change they made to the API or the install, and with none the
guard refuses as before. `publish.py` carries the full text of each such
footer into the notes, under "Breaking changes merged before this changelog",
and the release pull request's status names them. Only footers from that
older history count: a footer on a later merge says nothing about the older
changes. This applies to the first release only. Between v0.2.6 and this
change there are two such footers: the per-namespace login claims and the
remote executor's version-2 work records.

Corrected 2026-12-09: as first merged, this rule refused the older merges
until the owner pasted their footers into the draft notes by hand, which kept
the release pull request's status red. The footers now cover them and reach
the notes automatically, as the rule before this change did.

### The first release

- `last-release-sha` is this change's base, `4dd1a2e8`. release-please walks
  every commit, merged branches included, and fetches the file list of each
  branch commit with a separate REST call. From v0.2.6 that is about 900
  calls and over ten minutes per run. The `GITHUB_TOKEN` limit is 1,000 REST
  calls an hour per repository, so two pushes in an hour would fail. After the
  first release, release-please stops at that release's commit before reaching
  `4dd1a2e8`, so the setting is a floor that costs nothing later.
  `commit-search-depth` is raised to 2,000, so a busy release cycle is not cut
  short silently.
- So the first changelog lists only merges after this change. Older
  conventional subjects were branch fragments, and older footers reach the
  notes through the rule above. The owner may summarise earlier changes in
  the draft notes.
- `release-as: 0.3.0` makes the first release a minor one, because it carries
  breaking changes. Otherwise a first `fix` would propose 0.2.7. The setting
  is for one release only. [`release_as.py`](../../hack/release/release_as.py)
  runs before release-please on every push, and fails once `v0.3.0` is
  tagged, telling the owner to remove the setting. A follow-up pull request
  removes it. (2026-12-09: v0.3.0 was tagged and `release-as` removed; the
  check stays for any later forced version.)

## Alternatives and tradeoffs

- **Conventional subjects on every commit.** This makes every commit a
  changelog candidate and rewrites how branches are written. The owner
  rejected it in favour of one line per pull request.
- **Squash merges.** Squashing gives release-please one commit per pull
  request and makes the commit walk cheap. It loses stacked pull requests and
  merge trains, which the owner keeps.
- **Call `release.yml` as a reusable workflow.** The call would run with
  `github.ref` set to `main`, so the `release` environment's `v*` rule would
  refuse the deployment. It would also run `main`'s `release.yml` rather than
  the tag's. Rejected for dispatch on the tag.
- **A personal access token or GitHub App token for release-please.** Its tags
  would start `push` workflows, and its release pull request would get CI.
  Neither is needed: dispatch starts the release, and the release pull request
  changes only `CHANGELOG.md` and the manifest. Its merge is tested on `main`
  before the gate passes, and its guard runs as a status. A token is a secret
  to rotate. It becomes worth it if the title check is made a required status
  check, which the release pull request would never get, or if release-please
  hits the `GITHUB_TOKEN` rate limit.
- **GoReleaser uploads into the release.** GoReleaser v2.18 can attach to an
  existing draft (`use_existing_draft: true`) and keep its notes
  (`mode: keep-existing`). But it runs in `package`, before the smoke and
  Homebrew tests and before the image manifest and Kubernetes assets exist.
  It also would not download the uploaded assets and compare their hashes.
  Rejected; `publish.py` keeps that job.
- **Let release-please publish non-draft releases.** The release would be
  public, with no assets, for the hour the build takes, and Homebrew would see
  it. Draft plus `force-tag-creation` keeps it private until `publish.py`
  publishes it.
- **Keep the record in the tag message, or keep "one footer covers the
  release".** release-please's tags carry no message, and the looser rule let
  one merge's footer hide another's unrecorded change.
- **A third-party semantic-title action.** That is one more pinned input,
  where a few lines of in-repository Python, with tests, do the same job.
- **`bootstrap-sha` instead of `last-release-sha`.** release-please uses
  `bootstrap-sha` only when it cannot find the last release. It finds v0.2.6,
  so `bootstrap-sha` would not shorten the walk.
- **`Release-As: 0.3.0` as a merge commit footer.** It counts only as the
  last paragraph of the merge commit's body, and only once the owner has
  changed the merge setting. If either fails, it is lost without a trace.
  Rejected for the visible setting in the configuration and its stale-value
  check.

## What it does not give

- The first real release-please run, release pull request, dispatch and
  publish have not yet run on GitHub. A read-only `release-please release-pr
  --dry-run` has.
- The release pull request runs no Tests, Lint or E2E before its merge. Those
  run on the merge commit, and `release-checks` waits for them.
- `main` cancels a running workflow when a newer commit lands. If the release
  merge's runs are cancelled, `release-checks` refuses. Re-run the cancelled
  workflow, then run **Releases** on the tag.
- Each release-please run walks every commit since the last release, merged
  branches included. A long cycle costs one REST call per branch commit, which
  brings it nearer the `GITHUB_TOKEN` rate limit.
- A branch commit with a conventional subject is read too. A stacked pull
  request's merge into its parent branch is one, which gives it its own
  changelog line, as intended.
- The gate runs from the `release.yml` in the tagged commit. A manual run on a
  tag whose own `release.yml` drops the gate is not held by it. Only people
  who can run workflows can start one. A tag pushed by hand starts nothing.
- The title check is not a required status check, so a pull request can merge
  with it red. The publish-time guard still holds the record.

## Revisit conditions

- A second maintainer joins: turn on self-review prevention.
- The title check should be required: give release-please an App token, so
  its pull request gets CI.
- release-please hits the rate limit, or merges move to squash.
- A release must come from a branch other than `main`.
- The approver needs the smoke results before approving.
- release-please gains first-parent history or a way to skip the file
  backfill.

## Links

- [Publish a release](../contributing/releases.md): the owner's settings and
  steps.
- [`release-please.yml`](../../.github/workflows/release-please.yml),
  [`release.yml`](../../.github/workflows/release.yml),
  [`pull-request.yml`](../../.github/workflows/pull-request.yml),
  [`release-please-config.json`](../../release-please-config.json),
  [`.goreleaser.yaml`](../../.goreleaser.yaml).
- [`records.py`](../../hack/release/records.py),
  [`breaking.py`](../../hack/release/breaking.py),
  [`publish.py`](../../hack/release/publish.py),
  [`checks.py`](../../hack/release/checks.py) and their tests.
- [ADR 0021](0021-pinned-ci-inputs-and-latest-client-canary.md): pinned
  inputs. [ADR 0044](0044-the-api-stays-alpha-with-a-written-policy.md): what
  a minor release may break.
