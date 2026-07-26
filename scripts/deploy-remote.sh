#!/usr/bin/env bash
set -euo pipefail

# Builds a release binary, ships it (plus install.sh) to a remote host over
# ssh/scp, and invokes P14's install.sh there — giving the bare-metal/systemd
# path the same one-command deploy parity the Docker path already gets from
# `podman save <image> | ssh host podman load`. Reuses install.sh's own
# stop/replace/restart/healthcheck/rollback logic rather than duplicating it
# here; install.sh ships fresh on every run so this script has no dependency
# on whether the target host has a git checkout of this repo.
#
# Usage: deploy-remote.sh <user@host> [target-goos/target-goarch]
#   Default target: linux/amd64, the common systemd-host case. Override via
#   the second argument (e.g. "linux/arm64" for a Raspberry Pi) or the
#   GOOS/GOARCH env vars, matching build.sh/P14; explicit env vars win over
#   the second argument.
#
# Requires ssh access to <user@host> with sudo/root on the target (to write
# /usr/local/bin and manage the systemd unit) — no push registry, no new
# go.mod dependency, no long-running agent on the remote side.

if [ $# -lt 1 ]; then
  echo "usage: $0 <user@host> [target-goos/target-goarch]" >&2
  exit 1
fi

user_host="$1"
target_arg="${2:-linux/amd64}"
target_goos="${target_arg%%/*}"
target_goarch="${target_arg##*/}"

goos="${GOOS:-$target_goos}"
goarch="${GOARCH:-$target_goarch}"

script_dir="$(cd "$(dirname "$0")" && pwd)"

echo "building for ${goos}/${goarch}..." >&2
binary="$(GOOS="$goos" GOARCH="$goarch" "$script_dir/build.sh")"
binary_name="$(basename "$binary")"

remote_home="$(ssh "$user_host" 'printf %s "$HOME"')"
remote_stage="$remote_home/.cache/vault-sync-deploy"

echo "staging $binary_name -> $user_host:$remote_stage" >&2
# $remote_stage is a concrete path already resolved above (via $HOME on the
# remote host), so expanding it client-side here is intentional, not a bug.
# shellcheck disable=SC2029
ssh "$user_host" "mkdir -p '$remote_stage'"
# Ship the systemd unit alongside the binary so install.sh can install it on
# a fresh host without a separate manual `cp docs/vault-sync.service ...`
# step — see install.sh for what happens if one is already present there.
scp -p "$binary" "$binary.sha256" "$script_dir/install.sh" "$script_dir/../docs/vault-sync.service" "$user_host:$remote_stage/"

echo "running install.sh on $user_host (sudo)..." >&2
# shellcheck disable=SC2029
if ! ssh -t "$user_host" "chmod +x '$remote_stage/install.sh' && sudo '$remote_stage/install.sh' '$remote_stage/$binary_name'"; then
  echo "error: remote install.sh failed; the remote service should have rolled back to its previous binary" >&2
  exit 1
fi

echo "confirming the new version is live on $user_host..." >&2
ssh "$user_host" '
  port=8080
  env_file="/etc/vault-sync/vault-sync.env"
  if [ -r "$env_file" ]; then
    addr="$(grep "^SYNC_ADDR=" "$env_file" | tail -n1 | cut -d= -f2- || true)"
    if [ -n "$addr" ]; then
      port="${addr##*:}"
    fi
  fi
  curl -fsS "http://127.0.0.1:${port}/version"
'
echo >&2
echo "deploy complete" >&2
