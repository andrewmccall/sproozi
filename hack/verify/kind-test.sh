#!/usr/bin/env bash
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

# Exercise the real provisioning script, and through it hack/kind-up.sh, with
# delayed Pod creation. No cluster, provider API or image build is needed to
# catch the readiness ordering bug.
test_dir="$(mktemp -d)"
trap 'rm -rf "$test_dir"' EXIT
export KIND_TEST_CREATED="$test_dir/pods-created"
export KIND_TEST_READY="$test_dir/pods-ready"
export KIND_TEST_SUITE_RAN="$test_dir/suite-ran"
touch "$test_dir/cni.yaml"

# Kind writes the kubeconfig named by its final --kubeconfig argument.
export KIND_TEST_LOG="$test_dir/kind.log"
kind() {
  echo "kind $*" >>"$KIND_TEST_LOG"
  case "$1 $2" in
    'get clusters') [[ -z "${KIND_TEST_LIST_FAILS:-}" ]] || { echo 'ERROR: failed to list clusters' >&2; return 1; } ;;
    'create cluster')
      [[ -z "${KIND_TEST_CREATE_FAILS:-}" ]] || { echo 'ERROR: node(s) already exist for a cluster with the name' >&2; return 1; }
      touch "${@: -1}" ;;
  esac
}
docker() { :; }
go() { :; }
python3() { :; }
# Image builds run while the cluster starts; the suite must wait for the CNI.
make() {
  case "$1" in
    docker-build)
      [[ -z "${KIND_TEST_FAIL_BUILD:-}" ]] || { echo 'manager build exploded'; return 3; }
      ;;
    test-e2e-existing) test -f "$KIND_TEST_READY" && touch "$KIND_TEST_SUITE_RAN" ;;
    *) test -f "$KIND_TEST_READY" ;;
  esac
}
kubectl() {
  case "$1" in
    config|apply) return 0 ;;
    wait)
      case " $* " in
        *' --for=create '*) touch "$KIND_TEST_CREATED" ;;
        *' --for=condition=Ready '*)
          if [[ ! -f "$KIND_TEST_CREATED" ]]; then
            echo 'error: no matching resources found' >&2
            return 1
          fi
          touch "$KIND_TEST_READY"
          ;;
        *) return 1 ;;
      esac
      ;;
    *) return 1 ;;
  esac
}
export -f kind docker go python3 make kubectl

SPROOZI_VERIFY_ID=readiness-regression SPROOZI_CNI_MANIFEST="$test_dir/cni.yaml" \
SPROOZI_CNI_SELECTOR=test-provider SPROOZI_KUBECONFIG="$test_dir/kubeconfig" \
KIND_NODE_IMAGE=test/node bash hack/verify/kind.sh
test -f "$KIND_TEST_CREATED"
test -f "$KIND_TEST_READY"
echo 'Kind readiness regression passed'

# A failed background image build stops the run and prints that job's log
# instead of starting the suite.
rm -f "$KIND_TEST_CREATED" "$KIND_TEST_READY" "$KIND_TEST_SUITE_RAN"
if KIND_TEST_FAIL_BUILD=1 SPROOZI_VERIFY_ID=build-failure SPROOZI_CNI_MANIFEST="$test_dir/cni.yaml" \
  SPROOZI_CNI_SELECTOR=test-provider SPROOZI_KUBECONFIG="$test_dir/kubeconfig" \
  KIND_NODE_IMAGE=test/node bash hack/verify/kind.sh >"$test_dir/failure.log" 2>&1; then
  echo 'kind.sh passed despite a failed image build' >&2
  exit 1
fi
grep -q 'Background job manager-image failed with exit status 3' "$test_dir/failure.log"
grep -q 'manager build exploded' "$test_dir/failure.log"
test ! -e "$KIND_TEST_SUITE_RAN"
echo 'Kind background job failure regression passed'

# --no-cni creates a private kubeconfig and never waits for CNI Pods.
rm -f "$KIND_TEST_CREATED" "$KIND_TEST_READY"
KIND_NODE_IMAGE=test/node bash hack/kind-up.sh no-cni-fixture "$test_dir/no-cni.kubeconfig" --no-cni
test "$(LC_ALL=C ls -l "$test_dir/no-cni.kubeconfig" | cut -c1-10)" = '-rw-------'
test ! -e "$KIND_TEST_CREATED"
echo 'Kind bootstrap without CNI passed'

# A Kind that cannot list clusters cannot prove the name is free: refuse
# before creating anything.
: >"$KIND_TEST_LOG"
if KIND_TEST_LIST_FAILS=1 KIND_NODE_IMAGE=test/node bash hack/kind-up.sh list-failure "$test_dir/list.kubeconfig" --no-cni \
    >"$test_dir/list.log" 2>&1; then
  echo 'kind-up.sh created a cluster although kind get clusters failed' >&2
  exit 1
fi
if grep -q '^kind create' "$KIND_TEST_LOG"; then echo 'kind-up.sh created a cluster after a failed listing' >&2; exit 1; fi
grep -q 'Could not list Kind clusters' "$test_dir/list.log"
echo 'Kind cluster listing failure regression passed'

# A create that fails, for example because another run with the same
# SPROOZI_VERIFY_ID took the name first, must not delete that cluster.
: >"$KIND_TEST_LOG"
if KIND_TEST_CREATE_FAILS=1 SPROOZI_VERIFY_ID=create-failure SPROOZI_CNI_MANIFEST="$test_dir/cni.yaml" \
  SPROOZI_CNI_SELECTOR=test-provider SPROOZI_KUBECONFIG="$test_dir/kubeconfig" \
  KIND_NODE_IMAGE=test/node bash hack/verify/kind.sh >"$test_dir/create.log" 2>&1; then
  echo 'kind.sh passed despite a failed cluster create' >&2
  exit 1
fi
grep -q '^kind create cluster --name sproozi-verify-create-failure' "$KIND_TEST_LOG"
if grep -q '^kind delete' "$KIND_TEST_LOG"; then
  echo 'kind.sh deleted a cluster it did not create' >&2; cat "$test_dir/create.log" >&2; exit 1
fi
echo 'Kind failed create cleanup regression passed'
