#!/usr/bin/env bash
set -euo pipefail

# Installs a vsync-server binary on this host and (re)starts the systemd unit
# (docs/vault-sync.service), rolling back to the previous binary if the new
# one fails its healthcheck. Run as root/sudo on the target host.
#
# Usage: install.sh [path-to-binary]
#   With no argument, builds a native binary via scripts/build.sh first.

SERVICE="vault-sync"
TARGET="/usr/local/bin/vsync-server"
PREVIOUS="${TARGET}.previous"
HEALTHCHECK_TIMEOUT_SECS=30

if [ "$(id -u)" -ne 0 ]; then
  echo "error: install.sh must be run as root (try sudo)" >&2
  exit 1
fi

script_dir="$(cd "$(dirname "$0")" && pwd)"

binary="${1:-}"
if [ -z "$binary" ]; then
  echo "no binary given, building a native one via build.sh..." >&2
  binary="$("$script_dir/build.sh")"
fi

if [ ! -f "$binary" ]; then
  echo "error: binary not found: $binary" >&2
  exit 1
fi

if [ -f "${binary}.sha256" ]; then
  echo "verifying checksum..." >&2
  bin_dir="$(cd "$(dirname "$binary")" && pwd)"
  bin_name="$(basename "$binary")"
  (
    cd "$bin_dir"
    if command -v sha256sum >/dev/null 2>&1; then
      sha256sum -c "$bin_name.sha256"
    else
      shasum -a 256 -c "$bin_name.sha256"
    fi
  )
fi

# The healthcheck subcommand loads its config (SYNC_ADDR, etc.) from the
# process environment, so run it with whatever the systemd unit itself sets
# rather than assuming the defaults — otherwise a customized SYNC_ADDR in the
# unit would make a bare invocation check the wrong port.
run_healthcheck() {
  local env_line
  env_line="$(systemctl show -p Environment --value "$SERVICE" 2>/dev/null || true)"
  if [ -n "$env_line" ]; then
    # shellcheck disable=SC2086
    env $env_line "$TARGET" healthcheck
  else
    "$TARGET" healthcheck
  fi
}

wait_for_healthy() {
  local waited=0
  while [ "$waited" -lt "$HEALTHCHECK_TIMEOUT_SECS" ]; do
    if run_healthcheck >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
    waited=$((waited + 1))
  done
  return 1
}

restart_service() {
  if systemctl is-active --quiet "$SERVICE"; then
    systemctl restart "$SERVICE"
  else
    systemctl enable --now "$SERVICE"
  fi
}

echo "installing $binary -> $TARGET" >&2

# Copy to a temp path next to the target, then atomically mv into place — a
# partially-copied binary can never be started.
tmp="${TARGET}.new.$$"
cp "$binary" "$tmp"
chmod +x "$tmp"

if [ -f "$TARGET" ]; then
  cp "$TARGET" "$PREVIOUS"
fi

mv "$tmp" "$TARGET"

restart_service

echo "waiting up to ${HEALTHCHECK_TIMEOUT_SECS}s for $SERVICE to report healthy..." >&2
if wait_for_healthy; then
  echo "install successful: $SERVICE is healthy on the new binary" >&2
  exit 0
fi

echo "healthcheck failed, rolling back to the previous binary" >&2

if [ ! -f "$PREVIOUS" ]; then
  echo "error: no previous binary to roll back to; $SERVICE may be down" >&2
  exit 1
fi

mv "$PREVIOUS" "$TARGET"
restart_service

echo "rolled back: $SERVICE restarted on the previous binary" >&2
exit 1
