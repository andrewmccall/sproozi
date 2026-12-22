#!/usr/bin/env bash
# Run Docker and Kind proofs side by side.
#
#   hack/verify/proofs.sh LANE...
#
# Each LANE is one or more make targets joined by '+'. Lanes run at the same
# time; the targets inside a lane run one after another, and a lane stops at
# its first failure. Each target writes its own log to
# .local/verification/proofs/<target>.log. The summary lists every target
# with its result and seconds, and the script fails if any target failed or
# was skipped.
#
# Put proofs that share ports or image tags in one lane: the Docker session
# proofs (verify-local-onboarding, verify-session-deadline) both bake
# docker.io/sproozi-local-verify/native:verify and choose their gateway ports
# from 18443 up. Each Kind proof creates its own uniquely named cluster and
# kubeconfig, so Kind proofs can have a lane each where the disk allows.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

(( $# )) || { echo 'usage: hack/verify/proofs.sh LANE... (LANE: make targets joined by +)' >&2; exit 2; }
out=.local/verification/proofs
mkdir -p "$out"
rm -f "$out"/*.result

# make test-e2e needs the pinned Calico manifest; verify-kubernetes-release
# fetches its own.
if [[ " ${*//+/ } " == *" test-e2e "* && -z "${SPROOZI_CNI_MANIFEST:-}" ]]; then
  bash hack/verify/fetch-calico.sh "$out/calico-v3.30.4.yaml"
  export SPROOZI_CNI_MANIFEST="$PWD/$out/calico-v3.30.4.yaml"
fi
export SPROOZI_CNI_SELECTOR="${SPROOZI_CNI_SELECTOR:-k8s-app=calico-node}"

lane() {
  local target start status=0
  IFS=+ read -r -a targets <<<"$1"
  for target in "${targets[@]}"; do
    if (( status )); then
      echo "skipped 0" >"$out/$target.result"
      continue
    fi
    echo "Started $target, log $out/$target.log"
    start=$SECONDS
    make --no-print-directory "$target" >"$out/$target.log" 2>&1 || status=$?
    echo "$( (( status )) && echo failed || echo passed ) $((SECONDS - start))" >"$out/$target.result"
    echo "Finished $target: $( (( status )) && echo "failed with status $status" || echo passed) in $((SECONDS - start)) s"
  done
}

# Each lane gets its own process group, so an interrupt reaches every make
# and the scripts under it. SIGINT, not SIGTERM: the Python proofs delete their
# clusters in finally blocks, which SIGINT runs and SIGTERM skips.
set -m
pids=()
for spec in "$@"; do
  lane "$spec" &
  pids+=("$!")
done
set +m
stop() {
  local pid
  for pid in "${pids[@]}"; do kill -INT -- "-$pid" 2>/dev/null || true; done
  wait || true
  exit 130
}
trap stop INT TERM
started=$SECONDS
for pid in "${pids[@]}"; do wait "$pid" || true; done
trap - INT TERM

failed=0
echo
printf '%-28s %-8s %8s  %s\n' target result seconds log
for spec in "$@"; do
  IFS=+ read -r -a targets <<<"$spec"
  for target in "${targets[@]}"; do
    read -r result seconds 2>/dev/null <"$out/$target.result" || { result=missing; seconds=0; }
    [[ "$result" == passed ]] || failed=1
    printf '%-28s %-8s %8s  %s\n' "$target" "$result" "$seconds" "$out/$target.log"
  done
done
echo "All lanes finished in $((SECONDS - started)) s"
if (( failed )); then
  echo 'At least one proof failed or was skipped; see its log above' >&2
  exit 1
fi
