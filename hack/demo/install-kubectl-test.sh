#!/usr/bin/env bash
# Offline regressions for hack/demo/install-kubectl.sh: the expected checksum
# comes from hack/demo/kubectl.sha256, never from the download's origin, so a
# substituted binary served with its own matching .sha256 is refused, and a
# version with no pinned checksum is refused before anything is downloaded.
# curl is a shell-function fake; nothing leaves the host.
set -euo pipefail
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
test_dir="$(mktemp -d)"
trap 'rm -rf "$test_dir"' EXIT
export INSTALL_TEST_LOG="$test_dir/curl.log"
printf '#!/bin/sh\necho substituted\n' >"$test_dir/payload"
export INSTALL_TEST_PAYLOAD="$test_dir/payload"

# Serves the payload for the binary and the payload's own SHA-256 for
# "$url.sha256", as a compromised origin would.
curl() {
  local output='' url='' argument
  while [[ $# -gt 0 ]]; do
    argument="$1"; shift
    case "$argument" in
      -o) output="$1"; shift ;;
      -*) ;;
      *) url="$argument" ;;
    esac
  done
  echo "curl $url" >>"$INSTALL_TEST_LOG"
  if [[ "$url" == *.sha256 ]]; then
    shasum -a 256 "$INSTALL_TEST_PAYLOAD" | cut -d' ' -f1
  else
    cp "$INSTALL_TEST_PAYLOAD" "$output"
  fi
}
export -f curl

if bash "$repo_root/hack/demo/install-kubectl.sh" v1.34.1 "$test_dir/bin/kubectl" >"$test_dir/out.log" 2>&1; then
  echo 'install-kubectl.sh installed a binary that matches only its origin checksum' >&2; exit 1
fi
test ! -e "$test_dir/bin/kubectl" || { echo 'install-kubectl.sh left a substituted binary in place' >&2; exit 1; }
echo 'Substituted kubectl refused'

: >"$INSTALL_TEST_LOG"
if bash "$repo_root/hack/demo/install-kubectl.sh" v0.0.0 "$test_dir/bin/kubectl" >"$test_dir/out.log" 2>&1; then
  echo 'install-kubectl.sh installed a version with no pinned checksum' >&2; exit 1
fi
grep -q 'No pinned kubectl checksum for v0.0.0/' "$test_dir/out.log" || { cat "$test_dir/out.log" >&2; exit 1; }
test ! -s "$INSTALL_TEST_LOG" || { echo 'install-kubectl.sh downloaded before checking for a pinned checksum' >&2; exit 1; }
echo 'Unpinned kubectl version refused before download'
