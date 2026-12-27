#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

OUT="${1:-$SCRIPT_DIR/whatsapp-client}"
case "$OUT" in
  /*) OUT_ABS="$OUT" ;;
  *)  OUT_ABS="$(pwd)/$OUT" ;;
esac

mkdir -p "$(dirname "$OUT_ABS")"

COMMIT="$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || echo "dev")"
if [ "$COMMIT" != "dev" ] && [ -n "$(git -C "$REPO_ROOT" status --porcelain 2>/dev/null)" ]; then
  COMMIT="${COMMIT}-dirty"
fi

WHATSMEOW_VER="$(awk '$1 == "go.mau.fi/whatsmeow" { print $2; exit }' "$SCRIPT_DIR/go.mod")"
if [ -z "$WHATSMEOW_VER" ]; then
  WHATSMEOW_VER="unknown"
fi

(
  cd "$SCRIPT_DIR"
  CGO_ENABLED=1 GOARCH=arm64 go build -ldflags "-X main.buildCommit=${COMMIT}" -o "$OUT_ABS" .
)

FILE_INFO="$(file "$OUT_ABS")"
if ! printf '%s\n' "$FILE_INFO" | grep -qi 'arm64'; then
  echo "ERROR: expected arm64 binary, got: $FILE_INFO" >&2
  exit 1
fi

if command -v shasum >/dev/null 2>&1; then
  SHA256="$(shasum -a 256 "$OUT_ABS" | awk '{print $1}')"
elif command -v sha256sum >/dev/null 2>&1; then
  SHA256="$(sha256sum "$OUT_ABS" | awk '{print $1}')"
else
  echo "ERROR: neither shasum nor sha256sum is available" >&2
  exit 1
fi

echo "Built:     $OUT_ABS"
echo "Arch:      $FILE_INFO"
echo "Commit:    $COMMIT"
echo "SHA-256:   $SHA256"
echo "whatsmeow: $WHATSMEOW_VER"
