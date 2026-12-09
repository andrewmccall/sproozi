#!/usr/bin/env bash
# Download the pinned GoReleaser release archive, verify it against the SHA-256
# held here and put the binary in DESTINATION_DIR. The checksums are copied from
# the release's checksums.txt; raise the version and all of them together.
#
#   bash hack/release/install-goreleaser.sh DESTINATION_DIR
set -euo pipefail
version=v2.18.3
destination="${1:?usage: install-goreleaser.sh DESTINATION_DIR}"
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) asset=goreleaser_Linux_x86_64.tar.gz; expected=b8dee4728bca1aba0d71a832a17cd0a3799f75372878e7ffa36aef2343bce0bc ;;
  Linux-aarch64|Linux-arm64) asset=goreleaser_Linux_arm64.tar.gz; expected=fa7011a7f8de3b504326b8552cf21c708ed3089519b01d372da32ef4e8d298d7 ;;
  Darwin-*) asset=goreleaser_Darwin_all.tar.gz; expected=156f425536d40ce282b79c637ca00eb943792de6ad1e2482a4b21cc4b5421f4f ;;
  *) echo "No pinned GoReleaser $version checksum for $(uname -s)/$(uname -m)" >&2; exit 1 ;;
esac

mkdir -p "$destination"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
curl --fail --silent --show-error --location --retry 3 --retry-all-errors \
  "https://github.com/goreleaser/goreleaser/releases/download/$version/$asset" --output "$tmp/$asset"
printf '%s  %s\n' "$expected" "$tmp/$asset" | shasum -a 256 -c - >/dev/null || {
  echo "GoReleaser $version archive $asset does not match its pinned SHA-256; refusing to run it" >&2
  exit 1
}
tar -xzf "$tmp/$asset" -C "$tmp" goreleaser
install -m 0755 "$tmp/goreleaser" "$destination/goreleaser"
"$destination/goreleaser" --version
