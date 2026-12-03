#!/usr/bin/env bash
set -euo pipefail

# Download the TLA+ tools release jar (the TLC model checker) and verify it
# before use. make verify-formal calls this script, so the expected checksum
# lives only here. An existing file is verified, not trusted. The release
# publishes no checksum; this one was taken from the v1.7.4 release asset.
#
#   hack/verify/install-tla2tools.sh DESTINATION_FILE
version=v1.7.4
expected=936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88
destination="${1:?usage: install-tla2tools.sh DESTINATION_FILE}"

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1"
  else
    shasum -a 256 "$1"
  fi
}

verify() {
  local actual
  actual="$(sha256 "$1")"
  [[ "${actual%% *}" == "$expected" ]] || {
    echo "tla2tools.jar $version checksum mismatch for $1" >&2
    return 1
  }
}

if [[ ! -f "$destination" ]]; then
  mkdir -p "$(dirname "$destination")"
  download="$(mktemp "${destination}.XXXXXX")"
  trap 'rm -f "$download"' EXIT
  curl --fail --location --silent --show-error --retry 3 --retry-all-errors \
    "https://github.com/tlaplus/tlaplus/releases/download/${version}/tla2tools.jar" \
    --output "$download"
  verify "$download"
  mv "$download" "$destination"
  trap - EXIT
fi
verify "$destination"
