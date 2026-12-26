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
  for p in $(pgrep -f 'whatsapp-client' 2>/dev/null); do
    if ps eww -p "$p" 2>/dev/null | tr ' ' '\n' | grep -qx "WHATSAPP_PORT=$port"; then
      return 0
    fi
  done
  return 1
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
  SERV=$("$TS" serve status 2>/dev/null)
  echo "$SERV" | grep -q '127.0.0.1:8080' && serve0=1
  echo "$SERV" | grep -q '127.0.0.1:8081' && serve1=1
  if [ $serve0 -eq 0 ]; then
    "$TS" serve --bg --tcp 8080 tcp://127.0.0.1:8080 >/dev/null 2>&1 || echo "$(now) tailscale serve 8080 failed" >> "$LOG"
    SERV=$("$TS" serve status 2>/dev/null)
    echo "$SERV" | grep -q '127.0.0.1:8080' && serve0=1
  fi
  if [ $serve1 -eq 0 ]; then
    "$TS" serve --bg --tcp 8081 tcp://127.0.0.1:8081 >/dev/null 2>&1 || echo "$(now) tailscale serve 8081 failed" >> "$LOG"
    SERV=$("$TS" serve status 2>/dev/null)
    echo "$SERV" | grep -q '127.0.0.1:8081' && serve1=1
  fi
fi

if [ $sg_ok -eq 0 ]; then
  if has_port_proc 8080 || lsof -nP -iTCP:8080 -sTCP:LISTEN >/dev/null 2>&1; then
    echo "$(now) SG not logged_in yet (process/listen present; may need QR)" >> "$LOG"
  else
    echo "$(now) SG down, starting" >> "$LOG"
    /usr/bin/nohup /bin/bash "$DIR/start-sg.sh" >> "$DIR/sg-bridge.log" 2>&1 < /dev/null &
  fi
fi
if [ $in_ok -eq 0 ]; then
  if has_port_proc 8081 || lsof -nP -iTCP:8081 -sTCP:LISTEN >/dev/null 2>&1; then
    echo "$(now) India not logged_in yet (process/listen present; may need QR)" >> "$LOG"
  else
    echo "$(now) India down, starting" >> "$LOG"
    /usr/bin/nohup /bin/bash "$DIR/start-india.sh" >> "$DIR/india-bridge.log" 2>&1 < /dev/null &
  fi
fi

STATE="sg=$sg_ok india=$in_ok serve0=$serve0 serve1=$serve1"
printf '{"ts":"%s","sg_ok":%s,"india_ok":%s,"serve_8080":%s,"serve_8081":%s}\n' "$(now)" "$sg_ok" "$in_ok" "$serve0" "$serve1" > "$HEALTH"
if [ ! -f "$PREV" ] || [ "$(cat "$PREV")" != "$STATE" ]; then
  echo "$(now) $STATE" >> "$LOG"
  printf '%s' "$STATE" > "$PREV"
fi

# External heartbeat: ping only when both pipes are logged in. URL file is secret; never log it.
HB="${WHATSAPP_HEARTBEAT_FILE:-$HOME/.config/whatsapp-heartbeat/ping-url}"
if [ -f "$HB" ] && curl -s -m 5 http://127.0.0.1:8080/api/status | grep -q '"logged_in":true' && curl -s -m 5 http://127.0.0.1:8081/api/status | grep -q '"logged_in":true'; then
  curl -fsS -m 10 --retry 3 -o /dev/null "$(cat "$HB")" >/dev/null 2>&1 && echo ok > /tmp/wa-heartbeat.last || echo fail > /tmp/wa-heartbeat.last
fi
