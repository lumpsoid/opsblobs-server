#!/usr/bin/env bash
set -euo pipefail

# Builds a version-stamped vsync-server release binary into dist/, using the
# same -ldflags pattern as the Dockerfile/README (P8). Honors GOOS/GOARCH env
# vars for cross-compiling (defaults to the host's native target) — this is a
# single-operator tool, not a multi-platform release pipeline, so there's no
# hardcoded target matrix.
#
# Usage: GOOS=linux GOARCH=arm64 ./scripts/build.sh
#
# Prints the absolute path of the built binary on stdout; all other output
# goes to stderr.

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
dist_dir="$repo_root/dist"

goos="${GOOS:-$(go env GOOS)}"
goarch="${GOARCH:-$(go env GOARCH)}"
version="$(git -C "$repo_root" describe --tags --always --dirty)"

mkdir -p "$dist_dir"
name="vsync-server-${version}-${goos}-${goarch}"
out="$dist_dir/$name"

echo "building $out (GOOS=$goos GOARCH=$goarch)" >&2
(
  cd "$repo_root"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build \
    -trimpath \
    -ldflags="-s -w -X main.version=${version}" \
    -o "$out" \
    ./cmd/server
)

(
  cd "$dist_dir"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$name" >"$name.sha256"
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$name" >"$name.sha256"
  else
    echo "error: neither sha256sum nor shasum found" >&2
    exit 1
  fi
)

echo "$out"
