#!/usr/bin/env bash
# Copyright IBM Corp. 2026
# SPDX-License-Identifier: MPL-2.0

# Runs the compiled tfctl binary inside a fully isolated env/HOME sandbox
# against the local stateful HTTPS fake TFE server (zero touch to ~/.config/tfctl,
# ~/.terraform.d/credentials.tfrc.json, or any real TFE/HCP Terraform instance).

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
sandbox_dir="$(mktemp -d)"
server_pid=""

cleanup() {
  if [ -n "$server_pid" ]; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  rm -rf "$sandbox_dir"
}
trap cleanup EXIT

cd "$root_dir"

echo "==> Building dist/tfctl..."
make bin

echo "==> Starting local HTTPS fake TFE server..."
mkdir -p "$sandbox_dir/server" "$sandbox_dir/home" "$sandbox_dir/tfctl/profiles"
go run ./e2e/faketfe --out-dir "$sandbox_dir/server" >"$sandbox_dir/server/url.txt" 2>"$sandbox_dir/server/stderr.log" &
server_pid=$!

for _ in $(seq 1 50); do
  if [ -s "$sandbox_dir/server/server.json" ]; then
    break
  fi
  sleep 0.1
done

if [ ! -s "$sandbox_dir/server/server.json" ]; then
  echo "fake TFE server failed to start:" >&2
  cat "$sandbox_dir/server/stderr.log" >&2
  exit 1
fi

base_url="$(cat "$sandbox_dir/server/url.txt")"
host_port="${base_url#https://}"

cat >"$sandbox_dir/tfctl/active_profile.hcl" <<'EOF'
name = "default"
EOF

cat >"$sandbox_dir/tfctl/profiles/default.hcl" <<EOF
name = "default"
default_organization = "sandbox-org"
hostname = "${host_port}"
token = "sandbox-fake-tfe-token"
telemetry = "disabled"
EOF

sandbox_tfctl() {
  env -i \
    PATH="$PATH" \
    HOME="$sandbox_dir/home" \
    TFCTL_CONFIG_DIR="$sandbox_dir/tfctl" \
    TFCTL_TELEMETRY=disabled \
    CHECKPOINT_DISABLE=1 \
    TFCTL_SKIP_MIGRATE=1 \
    SSL_CERT_FILE="$sandbox_dir/server/ca.pem" \
    "$root_dir/dist/tfctl" "$@"
}

echo "==> Running isolated CLI smoke checks against $base_url..."
sandbox_tfctl auth status
sandbox_tfctl get workspaces
sandbox_tfctl run logs run-planned --plan
sandbox_tfctl run plan run-planned
sandbox_tfctl run status run-applied --details
sandbox_tfctl run discard run-discardable --comment "not needed"
sandbox_tfctl run apply run-planned --dry-run
sandbox_tfctl run apply run-planned --comment "verified in sandbox" --wait
echo "==> All isolated sandbox checks passed."
