# Image URL to use all building/pushing image targets
IMG ?= controller:latest
CODEX_IMAGE ?=
# YEAR defines the year value used for substituting the YEAR placeholder in the boilerplate header.
YEAR ?= $(shell date +%Y)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker
DEPLOY_KUSTOMIZATION ?= config/install
# SPROOZI_BUILD_CACHE=gha builds with buildx and the GitHub Actions cache
# backend. Only the E2E workflow sets it; local builds use plain docker build.
SPROOZI_BUILD_CACHE ?=
ifeq ($(SPROOZI_BUILD_CACHE),gha)
DOCKER_BUILD_MANAGER = buildx build --load --cache-from type=gha,scope=manager --cache-to type=gha,mode=max,scope=manager
else
DOCKER_BUILD_MANAGER = build
endif

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-26s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./api/...;./cmd/...;./internal/..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./api/...;./cmd/...;./internal/..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

# Every package except the Kind-only e2e suite. Envtest packages need the
# downloaded API server binaries, so both test targets export their path.
UNIT_PACKAGES = $$(go list ./... | grep -v /e2e)
# RACE_SHARD splits UNIT_PACKAGES into two halves of similar race-test time
# for parallel CI jobs: 1 is test/ and internal/session, 2 is everything else.
# Empty runs every package. Together the shards cover UNIT_PACKAGES exactly.
RACE_SHARD ?=
RACE_SHARD_1 = /test/|/internal/session
ifeq ($(RACE_SHARD),)
RACE_PACKAGES = $(UNIT_PACKAGES)
else ifeq ($(RACE_SHARD),1)
RACE_PACKAGES = $$(go list ./... | grep -v /e2e | grep -E '$(RACE_SHARD_1)')
else ifeq ($(RACE_SHARD),2)
RACE_PACKAGES = $$(go list ./... | grep -v /e2e | grep -vE '$(RACE_SHARD_1)')
else
$(error RACE_SHARD must be empty, 1 or 2)
endif
ENVTEST_ASSETS = KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)"

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Regenerate, vet and run every non-e2e Go test, including envtest.
	$(ENVTEST_ASSETS) go test $(UNIT_PACKAGES) -coverprofile cover.out

.PHONY: test-e2e
test-e2e: ## Create an owned Kind cluster with enforcing CNI and run the e2e suite. CI (E2E).
	@KIND_NODE_IMAGE='$(KIND_NODE_IMAGE)' bash hack/verify/kind.sh

.PHONY: test-e2e-existing
test-e2e-existing: ## Run the e2e suite against an existing caller-owned Kind cluster (KIND_CLUSTER).
	@KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -timeout=45m -ginkgo.v

.PHONY: lint
lint: golangci-lint ## Run golangci-lint, after the repository's own analyzers' tests. CI (Lint).
	cd hack/lint && go test ./...
	GOTOOLCHAIN=$(LINT_TOOLCHAIN) "$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	GOTOOLCHAIN=$(LINT_TOOLCHAIN) "$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint configuration. CI (Lint).
	GOTOOLCHAIN=$(LINT_TOOLCHAIN) "$(GOLANGCI_LINT)" config verify

##@ Verification (see test/acceptance/running.md)

# The committed header year is kept, so a new calendar year is not a diff.
.PHONY: verify-generated
verify-generated: ## Regenerate code and manifests and run go fmt; fail if that changes the working tree. CI.
	@before="$$(mktemp)"; after="$$(mktemp)"; trap 'rm -f "$$before" "$$after"' EXIT; \
	git diff > "$$before"; git ls-files --others --exclude-standard >> "$$before"; \
	year="$$(sed -n 's/^Copyright \([0-9]*\)\.$$/\1/p' api/v1alpha1/zz_generated.deepcopy.go)"; \
	$(MAKE) --no-print-directory manifests generate fmt YEAR="$$year" || exit 1; \
	git diff > "$$after"; git ls-files --others --exclude-standard >> "$$after"; \
	if ! cmp -s "$$before" "$$after"; then \
		diff "$$before" "$$after" | head -200; \
		echo 'Generated code, manifests or formatting were stale; make manifests generate fmt has now updated them: review and keep the result' >&2; \
		exit 1; \
	fi

.PHONY: verify-deps
verify-deps: ## Fail if go.mod is untidy or reachable code has a known vulnerability (pinned govulncheck). CI.
	GOTOOLCHAIN=$(LINT_TOOLCHAIN) go mod tidy -diff
	GOTOOLCHAIN=$(LINT_TOOLCHAIN) go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

.PHONY: verify-fast
verify-fast: vet verify-race ## Vet and race-test every non-e2e package with coverage, without regenerating sources. CI.

.PHONY: verify-race
verify-race: setup-envtest ## Race-test the non-e2e packages (RACE_SHARD=1 or 2 for half) with coverage. CI.
	$(ENVTEST_ASSETS) go test -race -coverprofile cover.out $(RACE_PACKAGES)

.PHONY: verify-mcp
verify-mcp: ## Race-test the MCP and gateway packages, check examples/*/servers.json examples and the live MCP verifier offline. CI.
	go test -race ./internal/endpoints/kubernetes ./internal/endpoints/mcp ./internal/mcppolicy ./internal/harness ./internal/policy/kubernetes ./cmd/gateway -count=1
	go test -race ./test/manifests -run 'TestMCPExamples' -count=1
	python3 hack/verify/mcp-live-test.py
	python3 hack/mcp_tools_test.py

.PHONY: verify-harness-clients
verify-harness-clients: ## Load generated MCP config in installed Codex, Claude Code, OpenCode and Copilot; no model request.
	python3 hack/verify/harness-clients.py

.PHONY: verify-native-session
verify-native-session: ## Resume installed stock Codex across checkpoint capture/restore with a local provider.
	python3 hack/verify/native-session.py --state rollout

.PHONY: verify-harness-process
verify-harness-process: ## Run installed Claude Code, OpenCode and Copilot through the TLS gateway with local providers, including diagnose.
	go run ./hack/verify/harness-process --output .local/verification/harness-process.json

.PHONY: verify-mcp-kind
verify-mcp-kind: ## Prove configured MCP with stock Codex in an owned Kind cluster; real model session.
	KIND_NODE_IMAGE='$(KIND_NODE_IMAGE)' bash hack/verify/mcp-kind.sh

.PHONY: verify-local-onboarding
verify-local-onboarding: ## Prove sproozi init, both harnesses, profile instructions and renewal on this Docker engine with local providers; SIGN_IN=1 uses each harness's own sign-in.
	python3 hack/verify/local-onboarding.py $(if $(SIGN_IN),--sign-in)

.PHONY: verify-session-chats
verify-session-chats: ## Prove on this Docker engine that each stock client's session keeps every chat and all work that can be kept, through stops, resumes and killed containers.
	python3 hack/verify/session-chats.py

.PHONY: verify-session-deadline
verify-session-deadline: ## Prove on this Docker engine that a deadline, or quitting the agent, saves each stock client's files and conversation, idle, mid-turn and with the service away.
	python3 hack/verify/session-deadline.py

.PHONY: verify-kubernetes-release
verify-kubernetes-release: ## Install the release Kubernetes assets in an owned Kind cluster; prove first check, renewal, rotation and RBAC.
	KIND_NODE_IMAGE='$(KIND_NODE_IMAGE)' python3 hack/verify/kubernetes-release.py

.PHONY: verify-claude-remote-kind
verify-claude-remote-kind: ## Prove Claude Code sessions and tasks on the Claude Code executor example in an owned Kind cluster with a deterministic provider.
	KIND_NODE_IMAGE='$(KIND_NODE_IMAGE)' bash hack/verify/claude-remote-kind/run.sh

# Lanes run side by side; the targets of one lane, joined by +, run one after
# another. The Docker session proofs share an image tag and gateway ports, so
# they share a lane. The Kind proofs share one too: each owns a uniquely named
# cluster, but test-e2e takes about 14 GB of disk and verify-kubernetes-release
# about 9 GB (test/acceptance/running.md).
PROOF_LANES ?= verify-local-onboarding+verify-session-deadline test-e2e+verify-kubernetes-release
.PHONY: verify-proofs
verify-proofs: ## Run the Docker and Kind proofs in PROOF_LANES side by side, a log each in .local/verification/proofs; fail if any fails.
	bash hack/verify/proofs.sh $(PROOF_LANES)

.PHONY: verify-workflow-fixtures
verify-workflow-fixtures: ## Run offline Python and shell regressions for fixtures, quickstart, Kind and demo scripts. CI.
	python3 -m unittest discover -s hack/verify/session-mobility -p '*_test.py'
	python3 -m unittest discover -s hack/verify/orchestration-kind -p '*_test.py'
	python3 -m unittest discover -s hack/verify/claude-remote-kind -p '*_test.py'
	python3 hack/verify/quickstart_test.py
	python3 hack/verify/docs_test.py
	python3 hack/release/publish_test.py
	python3 hack/release/breaking_test.py
	python3 hack/release/pull_request_test.py
	python3 hack/release/release_pr_test.py
	python3 hack/release/release_as_test.py
	python3 hack/release/checks_test.py
	python3 hack/release/workflow_test.py
	bash hack/release/install-goreleaser-test.sh
	bash hack/verify/kind-test.sh
	bash hack/demo/setup-test.sh
	python3 hack/demo/render_test.py
	bash hack/demo/run-test.sh
	bash hack/demo/install-kubectl-test.sh

.PHONY: verify-formal
verify-formal: $(LOCALBIN) ## Model-check the managed-session stop and the pull handoff with the checksum-pinned TLC: the current code passes, every replayed bug and broken variant fails. CI.
	bash hack/verify/install-tla2tools.sh "$(LOCALBIN)/tla2tools.jar"
	bash hack/verify/formal/run.sh "$(LOCALBIN)/tla2tools.jar"

# Go fuzzes one target at a time. The seeds of both run in every go test.
FUZZTIME ?= 2m
FUZZ_PARALLEL ?= 2
.PHONY: fuzz-budget
fuzz-budget: ## Fuzz the budget ledger against its reference model, in memory and on the Kubernetes store, for FUZZTIME (2m) each.
	go test ./internal/budget -run '^$$' -fuzz '^FuzzLedger$$' -fuzztime $(FUZZTIME) -fuzzminimizetime 20x -parallel $(FUZZ_PARALLEL)
	go test ./internal/budget -run '^$$' -fuzz '^FuzzKubernetesLedger$$' -fuzztime $(FUZZTIME) -fuzzminimizetime 20x -parallel $(FUZZ_PARALLEL)

.PHONY: verify-protocol
verify-protocol: protocol-tools ## Run the pinned gh/git protocol fixtures; zero matched or skipped tests fail. CI.
	export PATH="$(abspath $(LOCALBIN)/protocol):$$PATH"; SPROOZI_PROTOCOL_FIXTURE=1 hack/verify/go-test-required.sh ./internal/endpoints/github '^(TestPinnedGitReceivePackProtocolFixture|TestPinnedGHPRCreateStartsWithGraphQL|TestPinnedGHAPICreatesPRUsingBoundedREST|TestInspectReceivePack.*|TestParsePushCommands.*|TestGraphQL.*|TestPackage.*)$$'

.PHONY: protocol-tools
protocol-tools: $(LOCALBIN) ## Install the checksum-pinned gh client used by the protocol fixtures.
	bash hack/verify/install-gh.sh "$(LOCALBIN)/protocol"

.PHONY: verify-dns-stall
verify-dns-stall: ## Measure what lost and slow DNS answers cost the gateway's model dial through Go's resolver, against a loopback DNS fixture.
	go test -tags dnsstall -ldflags=-checklinkname=0 -run '^TestDNS' -count=1 -v ./cmd/gateway/

.PHONY: verify-live
verify-live: ## Run opt-in live acceptance on a provisioned cluster; creates a real PR in SPROOZI_DEMO_REPO.
	bash hack/verify/live.sh

.PHONY: verify-release
verify-release: ## Run the CI gates, Kind e2e, release install and local onboarding proofs, live acceptance and the release image build; no push.
	bash hack/verify/release.sh

.PHONY: verify-docs
verify-docs: ## Check local Markdown links and private-plan references. CI.
	python3 hack/verify/docs.py

.PHONY: verify-public-tree
verify-public-tree: ## Check that private local material is absent from the tracked tree.
	bash hack/verify/public-tree.sh

##@ Demo

.PHONY: demo-check
demo-check: ## Check credentials first, then run demo-setup and check the full demo configuration.
	@case "$(IMG)" in *:latest|latest) echo "Set IMG to a non-latest local tag, for example controller:sproozi-demo" >&2; exit 1;; esac
	@CONTAINER_TOOL='$(CONTAINER_TOOL)' KIND='$(KIND)' KUBECTL='$(KUBECTL)' bash hack/demo/check.sh --credentials
	@$(MAKE) --no-print-directory demo-setup
	@CONTAINER_TOOL='$(CONTAINER_TOOL)' KIND='$(KIND)' KUBECTL='$(KUBECTL)' bash hack/demo/check.sh

.PHONY: demo-setup
demo-setup: ## Configure Kind networking and a local pinned stock Codex image without prompts.
	@CONTAINER_TOOL='$(CONTAINER_TOOL)' bash hack/demo/setup.sh

DEMO_KUBECTL_VERSION ?= v1.34.1
.PHONY: demo-kubectl
demo-kubectl: | $(LOCALBIN) ## Download the kubectl client the Kind demo supports into bin/.
	bash hack/demo/install-kubectl.sh "$(DEMO_KUBECTL_VERSION)" "$(LOCALBIN)/kubectl"

.PHONY: demo-chatgpt-login
demo-chatgpt-login: ## Authorize ChatGPT plan usage locally; no credentials enter the sandbox. CHATGPT_REAUTHORIZE=1 forces a fresh sign-in.
	@bash hack/demo/chatgpt-login.sh $(if $(filter 1,$(CHATGPT_REAUTHORIZE)),--reauthorize)

# Not $(MAKE) in the recipe: that would make `make -n demo` run the script.
# SPROOZI_DEMO_CHECKED=1: demo-check has just run hack/demo/check.sh.
DEMO_MAKE := $(MAKE)
.PHONY: demo
demo: demo-check ## Build/load, deploy, and start the manual AgentRun demo on Kind (KIND_CLUSTER, default sproozi-demo).
	@SPROOZI_DEMO_CHECKED=1 IMG='$(IMG)' MAKE='$(DEMO_MAKE)' CONTAINER_TOOL='$(CONTAINER_TOOL)' KIND='$(KIND)' KUBECTL='$(KUBECTL)' \
	  KIND_NODE_IMAGE='$(KIND_NODE_IMAGE)' bash hack/demo/run.sh '$(or $(KIND_CLUSTER),sproozi-demo)'

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# `make demo` builds and deploys through these targets. An empty IMG (for
# example IMG= on the command line) would tag nothing and make deploy write an
# image reference with no name, so fail instead.
require-img = [ -n '$(strip $(IMG))' ] || { echo 'IMG is empty; set IMG to an image reference, for example IMG=controller:sproozi-demo' >&2; exit 1; }
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	@$(require-img)
	@case '$(SPROOZI_BUILD_CACHE)' in ''|gha) ;; *) echo 'SPROOZI_BUILD_CACHE must be empty or gha' >&2; exit 1 ;; esac
	$(CONTAINER_TOOL) $(DOCKER_BUILD_MANAGER) -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/install > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the cluster selected by KUBECONFIG or the current kubectl context.
	"$(KUSTOMIZE)" build config/crd | "$(KUBECTL)" apply --server-side --field-manager=sproozi-installer -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the cluster selected by KUBECONFIG or the current kubectl context. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/crd | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the cluster selected by KUBECONFIG or the current kubectl context.
	@$(require-img)
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build "$(DEPLOY_KUSTOMIZATION)" | "$(KUBECTL)" apply --server-side --field-manager=sproozi-installer -f -
	"$(KUBECTL)" apply -k config/agent-rbac

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the cluster selected by KUBECONFIG or the current kubectl context. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/install | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -
	"$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -k config/agent-rbac

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
# Keep the e2e tool and node image immutable across reruns.
KIND_VERSION ?= v0.29.0
KIND_NODE_IMAGE ?= kindest/node:v1.33.1@sha256:050072256b9a903bd914c0b2866828150cb229cea0efe5892e2b644d5dd3b34f
# Official Kind v0.29.0 release checksums (Linux architectures used by CI).
KIND_LINUX_AMD64_SHA256 ?= c72eda46430f065fb45c5f70e7c957cc9209402ef309294821978677c8fb3284
KIND_LINUX_ARM64_SHA256 ?= 03d45095dbd9cc1689f179a3e5e5da24b77c2d1b257d7645abf1b4174bebcf2a
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.23.0

# ENVTEST_VERSION is maintained independently because setup-envtest is a
# standalone module with its own release cadence.
ENVTEST_VERSION ?= v0.25.3

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.12.2
# Every Go command a recipe runs uses go.mod's toolchain line, the version CI
# pins, whatever Go is installed: GOTOOLCHAIN=auto would pick a newer local Go,
# whose different defaults failed tests CI passes. The go command downloads the
# pinned toolchain once if it is missing. Override with make GOTOOLCHAIN=...
GO_TOOLCHAIN := $(shell sed -n 's/^toolchain //p' go.mod)
export GOTOOLCHAIN := $(GO_TOOLCHAIN)
# golangci-lint v2.12.2 reads compiler export data only from Go 1.26.
LINT_TOOLCHAIN ?= $(GO_TOOLCHAIN)
# golangci-lint's default cache is shared by every checkout of this module, and
# it replays a cached issue with the path of the checkout that found it, so
# lint-fix in one worktree rewrote files in another. Keep one cache per checkout.
GOLANGCI_LINT_CACHE ?= $(CURDIR)/.local/golangci-lint-cache
export GOLANGCI_LINT_CACHE
GOVULNCHECK_VERSION ?= v1.8.0
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): | $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): | $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): | $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
# The binary is rebuilt when its plugins change, and a failed plugin build
# fails: a stale or plugin-less binary would lint without the plugins' rules.
LINT_PLUGIN_SOURCES := .custom-gcl.yml $(shell find hack/lint -type f \( -name '*.go' -o -name go.mod -o -name go.sum \))
$(GOLANGCI_LINT): $(LINT_PLUGIN_SOURCES) | $(LOCALBIN)
	@[ -f "$(GOLANGCI_LINT)-$(GOLANGCI_LINT_VERSION)" ] || \
		GOLANGCI_LINT_VERSION='$(GOLANGCI_LINT_VERSION)' bash hack/verify/install-golangci-lint.sh "$(GOLANGCI_LINT)-$(GOLANGCI_LINT_VERSION)"
	@ln -sf "$$(realpath "$(GOLANGCI_LINT)-$(GOLANGCI_LINT_VERSION)")" "$(GOLANGCI_LINT)"
	@echo "Building custom golangci-lint with plugins..."
	GOTOOLCHAIN=$(LINT_TOOLCHAIN) "$(GOLANGCI_LINT)" custom --destination $(LOCALBIN) --name golangci-lint-custom
	mv -f $(LOCALBIN)/golangci-lint-custom $(GOLANGCI_LINT)

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
