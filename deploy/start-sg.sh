#!/bin/bash
# Binary + store live under Application Support (survive reboot).
DIR="${WHATSAPP_BRIDGE_DIR:-$HOME/Library/Application Support/binny-whatsapp}"
mkdir -p "$DIR/store-sg"
cd "$DIR" || exit 1

# Bridge auth token (0600 file). Exports BRIDGE_TOKEN + BRIDGE_TOKEN_MODE; never echo.
BRIDGE_ENV="${WHATSAPP_BRIDGE_ENV:-$HOME/.config/whatsapp-bridge/bridge.env}"
if [ -r "$BRIDGE_ENV" ]; then
  set -a
  # shellcheck source=/dev/null
  . "$BRIDGE_ENV"
  set +a
fi

export WHATSAPP_STORE_DIR="$DIR/store-sg"
export WHATSAPP_PORT=8080
echo $$ > "$DIR/store-sg/bridge.pid"
exec "$DIR/bin/whatsapp-client-sg"
