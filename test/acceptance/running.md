# Run acceptance checks

Run commands from the repository root. Cluster tests must use dedicated Kind
clusters. Install the tools and supply credentials listed for the selected check.
Provider-backed tests consume model usage and can create branches and PRs.

The [test requirements](README.md) describe the behaviours to check. These
instructions describe how to run the existing drivers.

Where a check needs PyYAML, install the hash-pinned version in
[`hack/requirements.txt`](../../hack/requirements.txt), as CI does, into a
virtual environment:
`python3 -m venv .local/venv && .local/venv/bin/pip install --require-hashes --no-deps -r hack/requirements.txt`,
then put `.local/venv/bin` first on your `PATH`.

## Which command proves what

Every verification target, what a pass establishes, and whether CI runs it.
The `Tests` workflow runs three parallel jobs. `race-1` runs
`make verify-generated`, `make vet` and `make verify-race RACE_SHARD=1`;
`race-2` runs `make verify-race RACE_SHARD=2`; and `checks` runs the remaining
`Tests` rows in table order, taking only the Python checks from `verify-mcp`. The race run proves everything a plain run does,
so CI does not run `make test`, and neither does the Go gate in `AGENTS.md`:
`make verify-generated` checks generation and `make verify-fast` runs every
package once. `Lint` and `E2E` are separate workflows.
`make help` prints the same summaries.

On macOS, `/usr/bin/git` is a launcher that finds and starts the real Git on
every call, and the Go tests call Git thousands of times. Put a real Git first
on `PATH`, for example Homebrew's (`brew install git`; `/opt/homebrew/bin`
comes before `/usr/bin`), so that `command -v git` does not print
`/usr/bin/git`. On a 10-core Mac, `make verify-fast` took 256 s that way and
641 s with the launcher, where `internal/runtime/kubernetes/placement` hit its
10-minute limit.

| Target | A pass proves | CI | Needs |
| --- | --- | --- | --- |
| `make test` | After regenerating code and manifests, every non-e2e Go test passes: unit, rendered manifests, envtest API validation, integration and offline acceptance helpers. Not a gate: `make verify-generated` and `make verify-fast` prove the same. | No; CI runs the same packages under race | Go; downloads envtest binaries |
| `make verify-generated` | Regenerating code and manifests and running `go fmt` leaves the working tree unchanged, so generated files match their sources. Works before you commit; on failure the regenerated files are already in place to review. | Tests (`race-1`) | Go, Git |
| `make verify-fast` | `go vet` is clean and every non-e2e package passes under the race detector with coverage, without regenerating sources. | Tests (`race-1` and `race-2`, as `vet` and `verify-race`) | Go; downloads envtest binaries |
| `make verify-race` | The race-and-coverage half of `verify-fast`. `RACE_SHARD=1` runs `test/` and `internal/session`, `RACE_SHARD=2` every other package; the two shards together cover every non-e2e package. | Tests (`race-1`, `race-2`) | Go; downloads envtest binaries |
| `make verify-deps` | `go.mod` and `go.sum` are tidy, and the pinned `govulncheck` finds no known vulnerability reachable from Sproozi code. | Lint (`verify-deps` step) | Go; network for the vulnerability database |
| `make verify-protocol` | Pinned `gh` and `git` clients produce the GitHub protocol the gateway inspects. Zero matched or skipped tests fail. | Tests (`checks`) | Downloads the checksum-pinned `gh` |
| `make verify-mcp` | MCP and gateway packages pass under race, every `examples/*/servers.json` example is consistent, the live MCP verifier's safety and failure reports pass offline, and `hack/mcp-tools.py` handles JSON, SSE and legacy-SSE servers. | Tests: `checks` runs the two Python checks, `hack/verify/mcp-live-test.py` and `hack/mcp_tools_test.py`; the race shards cover the Go tests | Go, Python 3 |
| `make verify-workflow-fixtures` | Session-mobility and Claude cluster-executor protocol fixtures, the Claude executor proof's rendering of the shipped example, quickstart ownership and CRD checks, Kind bootstrap readiness ordering, refusal to create a cluster when Kind cannot list clusters and no deletion after a failed create, Kind image import (including a stalled node, a failed save or node, and two images that share a layer) and build cache selection, demo setup credential preservation and registry wiring, `make demo` input
checks before cluster creation and cleanup after a setup failure, the demo kubectl and release GoReleaser downloads refusing any file that does not match its pinned checksum, the release CI check refusing a tag off main or without green Tests, Lint and E2E runs, and every publishing job in the `Releases` workflow waiting for the release approval. Stubs replace Docker and Kind. | Tests (`checks`) | Python 3, Bash; fetches the pinned Calico manifest into `.local/cni` on first run |
| `make verify-formal` | Two TLA+ models give their recorded results under TLC. The stop of a managed session ([`StopProtocol.tla`](../../hack/verify/formal/stop-protocol/StopProtocol.tla)): current main passes (unknown-stop only after no reply or an error, a stop still waiting for its turn stays `stopping`, an acknowledged stop keeps its turn, every stop ends in one outcome), and each replayed bug (3d1241eb, ea67ac41, 1d924314, 3a0eb0d5) and the open forced-stop finding fails on its own property. The pull of a session by one of several machines ([`PullHandoff.tla`](../../hack/verify/formal/pull-handoff/PullHandoff.tla)): the current code passes, also with one machine upgraded during its pull (one owner, one writer, a replaced pull never claims, a session handed over is held by the machine it went to); the shared operation of releases up to v0.3.1 and three broken variants each fail on their own property, and three more configurations show that the passing runs reach a refusal, a repeated claim and a pull finished after an upgrade. Each covers its model's bounds, not the code: see [verify-stop-protocol](../../.agents/skills/verify-stop-protocol/SKILL.md) and [verify-pull-handoff](../../.agents/skills/verify-pull-handoff/SKILL.md). | Tests (`checks`) | Java 11 or later; downloads the checksum-pinned `tla2tools.jar` |
| `make fuzz-budget` | Fuzzing found no sequence of reservations, settlements, releases, forfeits, seals, lease expiries and budget changes on which the memory ledger or the Kubernetes ledger store differs from a reference model written from the guide. The model is compared after every step, which also checks that used plus reserved never passes the budget, a lost call is never refunded, a sealed receipt never changes and repeats charge nothing. `FUZZTIME` (2m) bounds each store and `FUZZ_PARALLEL` (2) the workers. See [Budget ledger and call queue](#budget-ledger-and-call-queue). | No; the race shards run its seed sequences | Go |
| `make verify-docs` | Local Markdown links resolve and no private-plan paths are referenced. It does not establish that documentation is current. | Tests (`checks`) | Python 3 |
| `make lint` | The repository's own analyzers (`hack/lint`) pass their tests, then golangci-lint, built with `logcheck` and those analyzers, reports no issues; `make lint-config` checks its configuration. | Lint | Go; downloads the checksum-pinned golangci-lint release |
| `make test-e2e` | The full stack works in an owned two-node Kind cluster with enforcing CNI, using the pinned clients and Hermes digest. See [Harnesses and Hermes in Kind](#harnesses-and-hermes-in-kind). | E2E | Docker, Kind, kubectl, Calico from `hack/verify/fetch-calico.sh` |
| `make test-e2e-existing` | The same e2e suite passes against a Kind cluster you created (`KIND_CLUSTER`), then removes the controller, CRDs and test namespaces. `make test-e2e` skips that teardown because it deletes the whole cluster. | No | An existing dedicated Kind cluster |
| `make verify-harness-clients` | Generated native MCP configuration loads in installed Codex, Claude Code, OpenCode and Copilot, and a managed Claude Code session's strict configuration loads its named and `sproozi` servers. No model request: the managed Claude check's only model endpoint is a closed loopback port. | No | All four CLIs |
| `make verify-native-session` | Installed stock Codex resumes through production checkpoint capture and restore against a local provider. | No | Codex CLI |
| `make verify-harness-process` | Installed Claude Code, OpenCode and Copilot (in bring-your-own-key mode and signed in to GitHub) complete model and tool loops through the inspected-TLS gateway with local providers, and call `sproozi` `diagnose` to explain a refused request. A separate authenticated probe verifies Copilot's registry-policy URL; the fixture individual account can skip registry discovery. No live organization policy is claimed. With `go run ./hack/verify/harness-process --harness copilot-github --login-store`, Copilot instead signs in from a `config.json` holding only the members its login store carries, with no token in its environment and no usable `gh`. | Copilot GitHub case, and its `--login-store` run, only, using the lockfile client | Claude Code, OpenCode, Copilot |
| `make verify-mcp-kind` | Configured MCP providers work with stock Codex in an owned Kind cluster, including denials, budgets and revocation. Real model requests. | No | See [Configured MCP in Kind](#configured-mcp-in-kind) |
| `make verify-local-onboarding` | On this computer's Docker engine, `init` provisions Codex and adds Claude Code and Copilot, `doctor` passes, one stock terminal turn per harness completes through `attach`, every stop binds its native UUID, each harness's profile instructions reach its provider, a renewed certificate reaches the running gateway, and a configured kubeconfig receives no calls. Every model request carries the gateway's key; with `SIGN_IN=1` Codex and Claude Code sign in themselves from fixture sign-ins seeded in their default login stores and every request carries those instead (Copilot's own sign-in is covered by `verify-harness-process`). Deterministic local providers. See [Local onboarding](#local-onboarding). | No | Docker with Buildx, Go, Python 3 with PyYAML, OpenSSL |
| `make verify-session-chats` | On this computer's Docker engine, a stock Codex, Claude Code and Copilot session keeps a first chat, another one, its fork and the first one again through two stops and resumes: the first opens, the client's own list shows the others, and each goes on with its own messages. Without a prompt, a merge stopped at a conflict, names that differ only in case and commits on another branch are saved; a plain `stop` names the merge first. With every container killed or removed, the session says what is lost and resumes from its last save. Deterministic local provider. See [Session chats](#session-chats). | No | Docker with Buildx, Go, Python 3, OpenSSL |
| `make verify-session-deadline` | On this computer's Docker engine, stock Codex, Claude Code and Copilot sessions reach real deadlines through the CLI, service, gateway and containers. Others are quit with the client's own command while a tool runs, and keep their files and conversation too. Sessions that nobody prompted keep their files at a deadline, when quit and after `sproozi stop`. At a deadline, idle or in the middle of a turn, the agent stops, no model call follows, the session is `retained`, a cut turn is marked unfinished, and `resume` continues its files and conversation. The same when the first save fails, and with the service down at the deadline and back within 5 minutes; down for longer, the session says its work is lost and still resumes. Deterministic local provider. See [Session deadlines](#session-deadlines). | No | Docker with Buildx, Go, Python 3, OpenSSL |
| `make verify-kubernetes-release` | In an owned Kind cluster with enforcing CNI, the rendered release assets install as documented; the provider-free first check passes with permitted, denied and blocked paths; renewal reaches the running gateway; a CA rotation passes through new immutable trust objects; and the certificate controller lacks other rights. See [Kubernetes release assets](#kubernetes-release-assets). | No | Docker with Buildx, Kind, kubectl, Python 3 |
| `make verify-proofs` | Every proof in `PROOF_LANES` passes. By default two lanes run at once: `verify-local-onboarding` then `verify-session-deadline`, beside `test-e2e` then `verify-kubernetes-release`. See [Docker and Kind proofs side by side](#docker-and-kind-proofs-side-by-side). | No | What each proof needs |
| `make verify-claude-remote-kind` | In an owned Kind cluster with enforcing CNI, the [Claude Code executor example](../../examples/portable-workflows/kubernetes/claude/kustomization.yaml) runs stock Claude Code through the public CLI and `sproozi-cli` context: a session from the approved repository and one from an uploaded `PATH` reach the prompt with no dialog; a turn, `stop` and `resume` keep one conversation in a retained Claude checkpoint; `/exit` before a turn, after one and in a resumed visit is retained without `unknown-stop`; a `--task` completes with Claude's final reply; and a turn calls `diagnose` and loads a profile skill. The first session's sandbox has a refreshable gateway token directory. With `SPROOZI_TOKEN_REFRESH=1`, only a session that takes a turn, through a tunnel admitted with a refreshed token, once every tunnel its sandbox's first gateway token could open has closed. A deterministic in-cluster Anthropic fixture; the runtime's sign-in claim holds a fixture sign-in. The `refresh` scenario passed on 2026-11-17; the other scenarios run in CI. See [Claude Code on the cluster](#claude-code-on-the-cluster). | E2E (`Claude Code on the cluster`, without `refresh`) | Docker with Buildx, Kind, kubectl, Go, Python 3 with PyYAML, OpenSSL |
| `make verify-dns-stall` | Through Go's own resolver with the gateway Pod's `resolv.conf` (`ndots:5`, three search domains) and a loopback DNS fixture, two concurrent calls of the gateway's model client stall by exactly one resolver timeout per lost query: 5 s with Kubernetes' defaults, 1 s with the install's `timeout:1 attempts:3`. The suite also records that exhausted attempts fail with `no such host` after asking the bare name upstream, that a DNS slower than a second fails lookups with the install's options, that `use-vc` asks over TCP, and that the options change no name asked or answered while a lower `ndots` does. `TestDNSLostDatagramDoesNotStallModelDial` is skipped until the gateway bounds a lookup itself. It needs `-ldflags=-checklinkname=0` and fails on a toolchain other than go1.26. | No | Go 1.26 |
| `make verify-live` | One real AgentRun on a provisioned cluster opens a scoped PR in `SPROOZI_DEMO_REPO`. Denial probes run inside its sandbox and fail closed, and a second Pod using the run's identity is refused by the gateway. | No | Provisioned cluster and credentials; creates a PR |
| `make verify-public-tree` | No private local material is tracked. | No | Git |
| `make verify-release` | Release inputs are pinned, then `lint-config`, `verify-deps`, `verify-generated`, `lint`, every `Tests` row, `test-e2e`, `verify-kubernetes-release` and `verify-local-onboarding` (side by side, through `verify-proofs`), `verify-live` and `verify-public-tree` pass and the release image builds. A missing prerequisite fails. No push. | No | Everything above; `RELEASE_BUILD=1`, `SPROOZI_DEMO_REPO` |

`make verify-release` does not run the installed-client targets or
`verify-mcp-kind`; run those when changing client configuration or configured MCP.
The `Latest Clients Canary` workflow is not a target: weekly and on manual
dispatch, it runs the client `--version` checks and `make test-e2e` with the
newest upstream releases and opens or updates a tracking issue when they differ
from the pins or fail. Pull requests never run it. See
[bumping pinned clients](../../hack/clients/README.md#bumping-pinned-clients).
[cases.json](cases.json) is a catalogue of planned scenarios, not a gate.

CI caches Go modules and build output, the golangci-lint plugin binary and
analysis cache, and, in `E2E`, Docker layers for the manager, provider and
clients images. Only caches written by pushes to `main` are shared with pull
requests. `SPROOZI_BUILD_CACHE=gha` selects the Docker layer cache and works
only inside GitHub Actions; leave it unset locally. See the
[CI caching amendment](../../docs/adr/0021-pinned-ci-inputs-and-latest-client-canary.md#amendment-ci-caching)
to ADR 0021.

## Budget ledger and call queue

Two checks in `internal/budget` run random sequences in every `go test`, so the
race shards run them too:

- `TestCallQueueKeepsItsPromises` drives the calls of one run through
  `Meter.ReserveRequest`, one event at a time: a call arrives, the ledger
  decides or fails, its reply arrives, a caller cancels, a call ends. After each
  event it checks that no call runs beside one that runs alone, that no call
  waits with nothing to wait for or asks again before another has left, and, at
  the end, that nothing is left behind. A failure prints the seed and its
  schedule; replay it with
  `go test ./internal/budget -run 'TestCallQueueKeepsItsPromises/seed=N$'`.
  One event settles before the next, so it doesn't explore two events at the
  same instant.
- `FuzzLedger` and `FuzzKubernetesLedger` compare the ledger with a reference
  model. `go test` runs their scripts and some random sequences;
  `make fuzz-budget` searches for longer. A failure prints the sequence in
  words. Under `make fuzz-budget` it also saves the bytes in the package's
  `testdata` folder and prints the `go test -run` command that replays them;
  keep the case as a script in `ledgerScripts` rather than as bytes. Sequences
  run one operation at a time, with amounts below 2^41, and don't cover the
  file ledger store.

## Tests that write host-private files

A test package whose tests write host-private files through
`internal/privatefs` calls `privatefstest.SkipSync()` from its `TestMain`,
before `m.Run()`. `privatefs.Replace` and `privatefs.SyncDir` then skip only
their file and directory syncs; every name, ownership, mode and symbolic-link
check, the exclusive temporary file and the rename still run. On macOS a sync
is `F_FULLFSYNC`, which waits for the drive to write everything every process
has written, so while other builds or tests write, a package making thousands
of replacements can take minutes and reach the 10-minute test timeout. A sync
matters only if power is lost, which no test observes. `internal/work`,
`internal/session`, `internal/session/home`, `internal/certificates`,
`internal/runtime/docker`, `internal/gateway/docker` and `internal/pki` do
this.

`privatefs`'s own tests do not, so they keep exercising real syncs.
`SkipSync` panics outside a test binary. Tests in
`internal/privatefs/privatefstest` fail if any non-test file imports it (the
helper program under that package's `testdata`, which the panic test runs, is the
only exception); if any non-test file other than privatefs's three files that
read the switch and `privatefstest` imports the internal `durability` package,
or names `Skip` in a file that imports it; if any non-test file has a
`go:linkname` directive that names `internal/privatefs`, which would reach the
switch without an import; or if any `main` package in the module depends on
`privatefstest` or on `testing`. They read every Go file except hidden
directories, `vendor` and the git-ignored top-level `bin/`.

## Investigation-to-PR demo guide

The repository includes the
[`verify-sproozi` skill](../../.agents/skills/verify-sproozi/SKILL.md) for checking
this Kind guide. After configuring your demo environment, run:

```sh
python3 hack/verify/quickstart.py doctor --env-file "$PWD/.local/demo.env"
python3 hack/verify/quickstart.py demo --env-file "$PWD/.local/demo.env"
```

The helper runs the same `make demo` path against an isolated copy of the current
checkout, so deployment-time manifest edits stay out of your working tree. It
retains the command log, source and guide hashes, observed CRDs and live report,
then removes its owned cluster and scratch files. This command consumes model
usage and creates a real branch and PR. Interactive App creation and sign-in
remain the setup steps above.

If the demo cannot start the stock Codex image, run `bash hack/demo/image-test.sh`
after `make demo-setup` with `KIND_NODE_IMAGE` set. It runs only that image's tools
in a disposable Kind cluster without CNI, so it isolates image and registry faults.

Add `--keep-cluster` to inspect a passing demo. Set
`SPROOZI_QUICKSTART_EVIDENCE` to the exact directory printed by the helper, then:

```sh
export KUBECONFIG="$SPROOZI_QUICKSTART_EVIDENCE/cluster.kubeconfig"
python3 hack/verify/quickstart.py doctor --evidence "$SPROOZI_QUICKSTART_EVIDENCE"
```

Use the [exploration commands](../../docs/guides/pr-demo.md#8-inspect-the-result-and-explore). Finish with:

```sh
python3 hack/verify/quickstart.py cleanup "$SPROOZI_QUICKSTART_EVIDENCE"
unset KUBECONFIG
```

Only one helper invocation can drive the shared local Docker images and registry
at a time. A retained demo holds its lock until cleanup. A run that finds the
lock held names the owning run and prints the exact `cleanup` command. For ChatGPT mode, use a
newly authorised ChatGPT credential that no other gateway is refreshing. Keep the generated
proof under `.local`; keep the skill and its feature map current with
`/maintain-verification-skill`.

## Harnesses and Hermes in Kind

Install Docker, Python 3, Go 1.26.12, kubectl and Kind. Docker must be running;
the cluster and five stock clients need several GiB of memory and disk. From
the repository root:

```sh
bash hack/verify/fetch-calico.sh .local/verification/calico-v3.30.4.yaml
GOTOOLCHAIN=go1.26.12 \
SPROOZI_CNI_MANIFEST="$PWD/.local/verification/calico-v3.30.4.yaml" \
SPROOZI_CNI_SELECTOR=k8s-app=calico-node \
make test-e2e
```

The command owns a dedicated two-node Kind cluster, builds and loads the release
image, fixture providers and stock clients, and launches the complete
controller, TLS gateway, task service and persistent Hermes assistant. Native
API chat and a native scheduled job delegate real AgentRuns. The suite checks
all five stock worker loops, denials, budgets, cancellation, deadlines, UID-bound
replay, result retention, PVC restart and direct-network isolation. On the same
stack it applies the shipped cluster executor example
(`examples/portable-workflows/kubernetes/`) with test-only substitutions: the
image, trust bundle, the policy's capabilities, fixture tool, budgets and
maximum duration, instructions and a seeded Git snapshot. The executor gets its own certificate for its Service name. A Pod in
`sproozi-coordinators`, the namespace the executor admits, submits one task by
that name with certificate checks on. The case requires a charged model
request and fixture tool call through the gateway, finalized usage that equals
the fixture's exact token counts, a deleted sandbox, a run that ends
`Succeeded` with reason `SessionStopped`, and a retained checkpoint. This runs
under the installed controller, gateway and executor identities, so it catches
a permission, address or certificate name that is right in one component and
wrong in the next. It removes
its cluster on completion. Set `SPROOZI_PRESERVE_ON_FAILURE=1` to retain an owned
failed cluster for investigation.

`hack/verify/kind.sh` builds the images and compiles the suite while the
cluster starts. Once the cluster is up, both nodes pull the digest-pinned Hermes
image themselves while the built images are loaded. `build.py` streams one
`docker save` into both nodes' `ctr images import` at once, one image at a
time: two images that share a layer, imported into the same containerd
together, can block each other for good. An import attempt that moves no byte
for 120 seconds, or whose `ctr` has not exited 300 seconds after the stream
ended, is stopped on the host and inside the nodes and retried from a new
`docker save`, three attempts in all. Each failed attempt prints a line such
as `Kind image import of docker.io/sproozi-kind/clients:acceptance failed,
attempt 1: no byte moved for 120 s, blocked writing to <node>; docker save
produced <n> bytes; <node> accepted <n> bytes, …`, and the load fails with
every attempt's line once the attempts are spent. The first of these jobs to
fail stops the run and prints its log. The suite then
skips its own image step, because `kind.sh` sets `SPROOZI_E2E_IMAGES_LOADED=1`.
`make test-e2e-existing` builds and loads the images inside the suite, using
`build.py` without arguments.

The clients come from the lockfiles in [`hack/clients`](../../hack/clients/README.md),
installed with `npm ci --ignore-scripts`, and Hermes runs by the digest in
`hack/verify/orchestration-kind/build.py`. `fetch-calico.sh` refuses a manifest
whose SHA-256 differs from its pin. Set `SPROOZI_HERMES_IMAGE` to a
`repository@sha256:...` reference to test another Hermes image; the canary uses
it for the latest release. To move a pin, follow
[bumping pinned clients](../../hack/clients/README.md#bumping-pinned-clients).

The acceptance runtime sets Claude Code's supported retry count to zero for
intentional denials. Stock OpenCode retries exhausted-budget responses, so its
budget case uses a short run deadline and requires `TimedOut` with sandbox
cleanup. The public runtime examples retain administrator-owned retry behavior.

Evidence and image provenance remain in
`.local/verification/orchestration-kind/`. Local fixture responses replace paid
inference. This tests native protocols, deployment and policy behavior; it does
not measure model quality, real billing or external bot delivery. No provider
credentials or existing bot configuration are loaded.

## Docker and Kind proofs side by side

`make verify-proofs` runs the lanes in `PROOF_LANES` at the same time. A lane
is one or more make targets joined by `+`, run one after another; a lane stops
at its first failure, and the others go on. Each target writes
`.local/verification/proofs/<target>.log`, and the summary lists every target
with its result and seconds. It fails if any target failed or was skipped.
It fetches the pinned Calico manifest for `test-e2e` unless
`SPROOZI_CNI_MANIFEST` is set. To run only the proofs a change needs, name
them, for example
`make verify-proofs PROOF_LANES="verify-local-onboarding verify-kubernetes-release"`.

The Docker session proofs share a lane because they bake the same image tag
and choose gateway ports from 18443 up. Each Kind proof creates its own
uniquely named cluster and kubeconfig and binds no fixed host port, but they
share a lane too, for disk: on a Mac, `test-e2e` takes about 14 GB of the
host's disk while it runs and `verify-kubernetes-release` about 9 GB. Give
each Kind proof its own lane only with room for both. With the default lanes
on a 10-core Mac with an 8 GB Docker VM, the four proofs took 23 minutes
instead of 41 one after another, with at least 3 GB of the VM's memory and
10 GB of disk free throughout. The Docker lane is the longer one, so a lane
for each Kind proof would not shorten it.

Run it after the Go gates, with no other heavy run on the machine: Go test
packages slow each other down several times over when they share it, and
`verify-session-deadline` waits on real deadlines.

## Kubernetes MCP

```sh
make verify-mcp
```

The tests exercise discovery, allowed calls, forged arguments and tools,
namespace/resource/capability denials, shared REST/MCP budgeting, separate run
budgets, oversized inputs and outputs, redacted upstream errors, and revocation
of both existing clients and in-flight upstream work. The same gate runs offline
verifier checks for partial creation, ambiguous create timeouts, cleanup failures,
redacted reports and Secret references in every Pod container and volume source.
These checks make no model requests.

For a caller-provisioned, dedicated multi-node Kind cluster, render the bounded
fixture and run the live gate. The fixture renderer requires PyYAML from `hack/requirements.txt`. Supply a
digest-pinned stock Codex image with curl and the selected model-auth mode.
The cluster needs the current controller/gateway, `config/agent-rbac`, Calico,
gateway TLS and controller/sandbox trust ConfigMaps, and valid model credentials
in the trusted namespace. See the [manual setup](../../docs/guides/manual-pr-demo.md)
and [model authentication](../../docs/guides/model-provider-auth.md) for those inputs.
The gate expects no competing active runs. It does not provision a cluster or
credentials and does not create a GitHub PR.

```sh
python3 hack/verify/render-mcp-fixture.py \
  --codex-image "$CODEX_IMAGE" --model-auth chatgpt > /tmp/sproozi-mcp-proof.yaml
kubectl --kubeconfig "$MCP_KUBECONFIG" apply -f /tmp/sproozi-mcp-proof.yaml
python3 hack/verify/mcp-live.py \
  --kubeconfig "$MCP_KUBECONFIG" --cluster "$MCP_KIND_CLUSTER" \
  --report .local/verification/mcp-live.json
```

The fixture grants only `kubernetes.read` and `model.inference` and scopes Pod
reads to `sproozi-demo`. Its stock CLI prints JSON tool events and an exit marker,
then holds the Pod for verifier probes. The gate requires successful CLI exit
and a completed tool result containing the real demo Pod. It then verifies
namespace and unknown-tool denials, direct service/node API timeouts, cancellation,
stale-token denial from an independently isolated witness and removal of
run-labelled invocation resources. It deletes its own Run and witness and
writes a redacted report. The fixture resources and cluster remain caller-owned.

## Configured MCP in Kind

`make verify-mcp-kind` creates and removes its own two-node Kind cluster. Supply
Docker, Kind, kubectl, OpenSSL, PyYAML (`hack/requirements.txt`), the Calico v3.30.4 manifest verified by
`hack/verify/fetch-calico.sh`, a digest-pinned stock Codex tools image and a
dedicated single-owner ChatGPT credential file. The check uses real model requests. Do not share that rotating
credential with another running gateway; the script returns its newest replacement
to the supplied file before deleting the cluster.

```sh
docker build -t controller:mcp-proof .
docker build -f hack/verify/mcp-provider/Dockerfile -t mcp-provider:proof .
export MCP_PROOF_IMAGE=controller:mcp-proof
export MCP_PROVIDER_IMAGE=mcp-provider:proof
export CODEX_IMAGE="<stock-codex-image>@sha256:<digest>"
export CHATGPT_SESSION_FILE="<private-single-owner-chatgpt-credential.json>"
bash hack/verify/fetch-calico.sh .local/verification/calico-v3.30.4.yaml
export SPROOZI_CNI_MANIFEST="$PWD/.local/verification/calico-v3.30.4.yaml"
export MCP_PROOF_REPORT=.local/verification/configured-mcp-live.json
make verify-mcp-kind
```

The retained local-registry stock image can use `hack/demo/load-image.sh`;
other images must already be available to Docker. The gate deploys two fixture
providers with different schemas and gateway-only bearer credentials. It checks
actual Codex tool events, scope/schema/tool/server denials, cross-connection
budget consumption, direct network denial, cancellation, correlated audit and
controller cleanup. Exact provider invocation counts establish that denied calls
never execute tools. An independently contained witness tests stale authority
after the original Pod stops. The setup enforces immutable sandbox trust and
uses server-side apply for generated CRDs.

Normal exit removes the owned cluster and private fixture material. If rotating
session recovery fails, the script retains its named cluster and private directory
for recovery instead of losing the newest credential.

## Local onboarding

`make verify-local-onboarding` builds the native image with the release bake
recipe, unless `python3 hack/verify/local-onboarding.py --image ID` names one.
Only with `--next-image ID`, a second native image, does it also prove the image
change: refused while stopped sessions remain, then applied to a new session.
It uses an isolated `HOME`, a short private root under `/tmp` and the
deterministic providers from the
[session movement fixtures](../../hack/verify/session-mobility/README.md) on
ports 18765 and 18775. It removes its network, root and providers when it
finishes. The report records the tested revision, whether the tree was dirty,
each step's result and the timing of the first `init`.

A pass establishes the local flow on the engine you ran it on. It does not
establish real provider authentication, paid-model behaviour or other
platforms; record those separately.

## Session chats

`make verify-session-chats` takes about 15 minutes. `--image ID` skips the image
build; `--harness NAME` and `--case NAME` run a part of it, which ends with
`subset passed`, never `passed`. It uses the same isolated setup and ports as
`make verify-session-deadline`, so run one at a time. A chat begun from a vendor's app
isn't in it: the stock client tests of `cmd/native-session` cover that. Run it
after a change to what a save holds or to how a visit ends.

## Session deadlines

`make verify-session-deadline` takes about 25 minutes: the last case waits for the
checkpoint helper to end, 5 minutes after the deadline. Leave it out with
`python3 hack/verify/session-deadline.py --skip-lost`; `--image ID` skips the
image build and `--harness NAME` runs one harness. A run that left something
out ends with `subset passed`, never `passed`. It uses an isolated `HOME`, a
short private root under `/tmp` and a local provider on ports 18865, 18875 and
18885, and removes its sessions, network and root when it finishes. After a
failure the terminals and the service log stay beside the report. Run it after a
change to what a deadline keeps, to the checkpoint helper or to the exit sweep.

## Kubernetes release assets

`make verify-kubernetes-release` creates a dedicated `sproozi-release-*` Kind
cluster with Calico, imports locally built release images, renders the release
archive with those digests and applies it exactly as the
[Kubernetes guide](../../docs/guides/install-kubernetes.md)
describes. It deletes the cluster when it finishes; pass `--keep` to the script
to inspect it. Read `.local/verification/kubernetes-release/report.json`.

## Harnesses and session movement

`make verify-native-session`, `make verify-harness-clients` and
`make verify-harness-process` cover installed clients on the host; see the
[command map](#which-command-proves-what). For Docker-to-Kubernetes movement, use the
[session movement driver](../../hack/verify/session-mobility/README.md).
It covers both selected clients and provides Codex held-turn and cancellation
scenarios. Run the complete placement failure matrix for each client when changing
movement or completion behaviour.

## Claude Code on the cluster

`make verify-claude-remote-kind` builds this checkout's images, creates a
dedicated `sproozi-mobility-claude-*` Kind cluster with Calico, installs the
controller, gateway and Claude Code executor example with a deterministic
Anthropic fixture inside the cluster, and drives the public CLI through each
scenario. It needs no host address reachable from Kind and no credentials. It
deletes the cluster when it finishes; set `SPROOZI_PRESERVE_ON_FAILURE=1` to
keep a failed one. Read
`.local/verification/claude-remote-kind/<run>/proof/report.json`. See the
[driver's README](../../hack/verify/claude-remote-kind/README.md).

`SPROOZI_TOKEN_REFRESH=1 make verify-claude-remote-kind` runs only the
`refresh` scenario, which proves a session keeps the gateway after the gateway
token its sandbox Pod started with has expired, through a tunnel the API
server's audit log shows was admitted with a refreshed token. The cluster's API
server caps ServiceAccount tokens at 3607 seconds, so that token expires about
an hour after the Pod starts; no Sproozi setting changes. The run takes about
70 minutes longer than the others. It passed on 2026-11-17; the
[driver's README](../../hack/verify/claude-remote-kind/README.md) records the
run and the failure of the same scenario against a controller without the fix.

## Retained work and Projects in Kind

Use the [complete mobility setup](../../hack/verify/session-mobility/README.md)
to create a dedicated two-node Kind cluster with enforcing Calico, build the
approved native/helper images, prepare TLS and install the controller/gateway.
The [stock Hermes walkthrough](../../hack/verify/portable-workflows/README.md#stock-hermes-and-a-persistent-kubernetes-owner)
then installs this owner and persistent assistant and runs the complete native round trip.
It needs Docker, Kind, kubectl, Git, Go 1.26.12, OpenSSL, Python 3 and PyYAML from `hack/requirements.txt`.
It selects no personal credentials or home-network resources. The development
fixture seeds only public Sproozi compiler sources. Follow the
[Project dogfooding walkthrough](../../hack/verify/portable-workflows/README.md#development-and-governed-home-ops-projects)
for actual package checks, exact revision replay and scoped Pod-read/Secrets-denial
checks in both placements.

Its report separates harness and lifecycle proof from model quality. The model
fixtures direct real stock Hermes MCP calls and stock Codex execution; they do
not establish a paid-model Sproozi contribution or a personal home-ops diagnosis.
Keep the report and private logs before deleting the dedicated cluster.
