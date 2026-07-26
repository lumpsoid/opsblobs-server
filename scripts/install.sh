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
UNIT_PATH="/etc/systemd/system/${SERVICE}.service"
ENV_DIR="/etc/vault-sync"
ENV_FILE="${ENV_DIR}/vault-sync.env"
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
# process environment, so run it with whatever the unit's EnvironmentFile
# sets rather than assuming the defaults — otherwise a customized SYNC_ADDR
# in $ENV_FILE would make a bare invocation check the wrong port.
run_healthcheck() {
  if [ -r "$ENV_FILE" ]; then
    (
      set -a
      # shellcheck disable=SC1090
      . "$ENV_FILE"
      set +a
      "$TARGET" healthcheck
    )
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

# deploy-remote.sh ships docs/vault-sync.service next to install.sh; a local
# `sudo ./scripts/install.sh` run falls back to the checked-out docs/ copy.
# Either way, install/refresh the unit here so first-time deploys to a fresh
# host don't need the manual `cp docs/vault-sync.service ...` step.
unit_file=""
for candidate in "$script_dir/vault-sync.service" "$script_dir/../docs/vault-sync.service"; do
  if [ -f "$candidate" ]; then
    unit_file="$candidate"
    break
  fi
done

install_unit() {
  if [ -z "$unit_file" ]; then
    if [ ! -f "$UNIT_PATH" ]; then
      echo "error: no vault-sync.service found (looked next to install.sh and in docs/) and $UNIT_PATH does not exist" >&2
      exit 1
    fi
    return
  fi

  if [ ! -f "$UNIT_PATH" ]; then
    echo "installing systemd unit -> $UNIT_PATH" >&2
    cp "$unit_file" "$UNIT_PATH"
    systemctl daemon-reload
    return
  fi

  if cmp -s "$unit_file" "$UNIT_PATH"; then
    return
  fi

  echo "warning: $UNIT_PATH differs from the shipped unit file ($unit_file)" >&2
  read -r -p "Overwrite $UNIT_PATH with the shipped version? [y/N] " reply
  case "$reply" in
    [yY]*)
      cp "$unit_file" "$UNIT_PATH"
      systemctl daemon-reload
      echo "unit file updated" >&2
      ;;
    *)
      echo "keeping existing unit file" >&2
      ;;
  esac
}

install_env_file() {
  if [ -f "$ENV_FILE" ]; then
    return
  fi
  echo "creating default environment file -> $ENV_FILE" >&2
  mkdir -p "$ENV_DIR"
  cat >"$ENV_FILE" <<'EOF'
# Runtime environment for vault-sync. systemd EnvironmentFile format:
# VARIABLE=value per line, '#' comments. See README's env var table for the
# full list. install.sh creates this file once and never overwrites it
# again — edit freely, then `systemctl restart vault-sync` to apply.
SYNC_DATA_DIR=/var/lib/vault-sync
SYNC_COOKIE_SECURE=true
EOF
  chmod 644 "$ENV_FILE"
}

install_env_file
install_unit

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
