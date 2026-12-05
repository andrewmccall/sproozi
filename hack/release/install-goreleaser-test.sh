#!/usr/bin/env bash
# Offline regression for hack/release/install-goreleaser.sh: an archive that
# does not match the SHA-256 pinned in the script is refused and nothing is
# installed. curl is a shell-function fake; nothing leaves the host.
set -euo pipefail
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
test_dir="$(mktemp -d)"
trap 'rm -rf "$test_dir"' EXIT
mkdir "$test_dir/archive"
printf '#!/bin/sh\necho substituted\n' >"$test_dir/archive/goreleaser"
chmod +x "$test_dir/archive/goreleaser"
tar -czf "$test_dir/substituted.tar.gz" -C "$test_dir/archive" goreleaser
export INSTALL_TEST_ARCHIVE="$test_dir/substituted.tar.gz"

curl() {
  local output=''
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --output) output="$2"; shift 2 ;;
      *) shift ;;
    esac
  done
  cp "$INSTALL_TEST_ARCHIVE" "$output"
}
export -f curl

if bash "$repo_root/hack/release/install-goreleaser.sh" "$test_dir/bin" >"$test_dir/out.log" 2>&1; then
  echo 'install-goreleaser.sh installed an archive that does not match its pinned checksum' >&2; exit 1
fi
grep -q 'does not match its pinned SHA-256' "$test_dir/out.log" || { cat "$test_dir/out.log" >&2; exit 1; }
test ! -e "$test_dir/bin/goreleaser" || { echo 'install-goreleaser.sh left a substituted binary in place' >&2; exit 1; }
echo 'Substituted GoReleaser refused'
