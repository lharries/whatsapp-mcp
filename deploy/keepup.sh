#!/bin/bash
# Mechanical keep-alive template. Intended for a LaunchAgent running every 5 min.
# No hardcoded secrets or tokens.
DIR="${WHATSAPP_BRIDGE_DIR:-$HOME/Library/Application Support/binny-whatsapp}"
LOG="$DIR/keepup.log"
HEALTH="$DIR/health.json"
PREV="$DIR/health.last"
TS="${TAILSCALE_BIN:-/usr/local/bin/tailscale}"

mkdir -p "$DIR" "$DIR/store-sg" "$DIR/store-india"

# Binaries live in $DIR/bin
now() { date '+%Y-%m-%d %H:%M:%S'; }
status() { curl -fsS -m 2 "http://127.0.0.1:$1/api/status" 2>/dev/null; }
logged_in() { echo "$1" | grep -q '"ok":true' && echo "$1" | grep -q '"logged_in":true'; }

# True if a whatsapp-client already has WHATSAPP_PORT=N (covers QR-wait before Listen)
has_port_proc() {
  local port="$1" p
  while IFS= read -r p; do
    [ -n "$p" ] || continue
    if ps eww -p "$p" 2>/dev/null | tr ' ' '\n' | grep -qx "WHATSAPP_PORT=$port"; then
      return 0
    fi
  done < <(pgrep -f 'whatsapp-client' 2>/dev/null)
  return 1
}

ensure_serve() {
  local port="$1" serv
  serv="$("$TS" serve status 2>/dev/null)"
  if echo "$serv" | grep -q "127.0.0.1:$port"; then
    echo 1
    return
  fi
  "$TS" serve --bg --tcp "$port" "tcp://127.0.0.1:$port" >/dev/null 2>&1 || echo "$(now) tailscale serve $port failed" >> "$LOG"
  serv="$("$TS" serve status 2>/dev/null)"
  if echo "$serv" | grep -q "127.0.0.1:$port"; then
    echo 1
  else
    echo 0
  fi
}

ensure_bridge() {
  local label="$1" port="$2" script="$3" logfile="$4" ok="$5"
  if [ "$ok" -eq 0 ]; then
    if has_port_proc "$port" || lsof -nP -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1; then
      echo "$(now) $label not logged_in yet (process/listen present; may need QR)" >> "$LOG"
    else
      echo "$(now) $label down, starting" >> "$LOG"
      /usr/bin/nohup /bin/bash "$DIR/$script" >> "$DIR/$logfile" 2>&1 < /dev/null &
    fi
  fi
}

SG_JSON=$(status 8080)
IN_JSON=$(status 8081)
sg_ok=0; in_ok=0
logged_in "$SG_JSON" && sg_ok=1
logged_in "$IN_JSON" && in_ok=1

serve0=0; serve1=0
if [ -x "$TS" ]; then
  # If Tailscale daemon is stopped, try to bring app up (best-effort)
  if "$TS" status 2>&1 | grep -qi 'stopped'; then
    open -a Tailscale >/dev/null 2>&1 || true
    sleep 2
    "$TS" up >/dev/null 2>&1 || true
  fi
  serve0=$(ensure_serve 8080)
  serve1=$(ensure_serve 8081)
fi

ensure_bridge SG 8080 start-sg.sh sg-bridge.log "$sg_ok"
ensure_bridge India 8081 start-india.sh india-bridge.log "$in_ok"

STATE="sg=$sg_ok india=$in_ok serve0=$serve0 serve1=$serve1"
printf '{"ts":"%s","sg_ok":%s,"india_ok":%s,"serve_8080":%s,"serve_8081":%s}\n' "$(now)" "$sg_ok" "$in_ok" "$serve0" "$serve1" > "$HEALTH"
if [ ! -f "$PREV" ] || [ "$(cat "$PREV")" != "$STATE" ]; then
  echo "$(now) $STATE" >> "$LOG"
  printf '%s' "$STATE" > "$PREV"
fi

# External heartbeat: ping only when both pipes are logged in. URL file is secret; never log it.
HB="${WHATSAPP_HEARTBEAT_FILE:-$HOME/.config/whatsapp-heartbeat/ping-url}"
if [ -f "$HB" ] && curl -s -m 5 http://127.0.0.1:8080/api/status | grep -q '"logged_in":true' && curl -s -m 5 http://127.0.0.1:8081/api/status | grep -q '"logged_in":true'; then
  if curl -fsS -m 10 --retry 3 -o /dev/null "$(cat "$HB")" >/dev/null 2>&1; then
    echo ok > /tmp/wa-heartbeat.last
  else
    echo fail > /tmp/wa-heartbeat.last
  fi
fi
