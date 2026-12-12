#!/usr/bin/env bash
# Recompute buildGoModule's vendorHash in nix/package.nix after go.mod or go.sum changed.
#
# The hash is the content hash of the vendored module tree, so it cannot be derived from
# go.sum: the only way to learn it is to let Nix fetch the modules. This swaps in a fake
# hash (so a stale store path for the old hash can never satisfy the build), builds only
# the go-modules derivation and reads the real hash from the mismatch error.
#
# Usage: scripts/update-vendor-hash.sh
# In GitHub Actions it also writes `hash` and `changed` to $GITHUB_OUTPUT.
set -euo pipefail

cd "$(dirname "$0")/.."

file=nix/package.nix
fake='sha256-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA='
sri='sha256-[A-Za-z0-9+/]{43}='

set_hash() {
  sed -i -E "s|^([[:space:]]*vendorHash = \")[^\"]*(\";)\$|\1$1\2|" "$file"
}

old=$(sed -n -E 's|^[[:space:]]*vendorHash = "([^"]*)";$|\1|p' "$file")
if ! [[ $old =~ ^${sri}$ ]]; then
  echo "error: no single SRI vendorHash found in $file" >&2
  exit 1
fi

# Whatever happens below, never leave the fake hash behind.
trap 'set_hash "$old"' EXIT

set_hash "$fake"
if log=$(nix build --no-link .#default.goModules 2>&1); then
  echo "error: the go-modules build succeeded with a fake hash" >&2
  exit 1
fi

new=$(grep -o -E "got:[[:space:]]+${sri}" <<<"$log" | grep -o -E "${sri}" | head -n 1 || true)
if [[ -z $new ]]; then
  echo "error: no 'got:' hash in the nix output:" >&2
  echo "$log" >&2
  exit 1
fi

trap - EXIT
set_hash "$new"

if [[ $new == "$old" ]]; then
  changed=false
  echo "vendorHash is up to date: $old"
else
  changed=true
  echo "vendorHash: $old -> $new"
fi

if [[ -n ${GITHUB_OUTPUT:-} ]]; then
  {
    echo "hash=$new"
    echo "changed=$changed"
  } >>"$GITHUB_OUTPUT"
fi
