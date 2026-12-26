# Status and token auth boundary

`GET /api/status` is unauthenticated and reports connection state and build commit, while protected `POST` endpoints enforce `BRIDGE_TOKEN`.

## Sub-features

- `status-commit`: Unauthenticated `GET /api/status` returns offline identity and injected `commit`.
- `auth-reject-unauth`: Protected endpoints reject missing, wrong, or wrong-header tokens with HTTP `401`.
- `auth-accept-valid`: Both `X-Bridge-Token` and `X-Inbox-Live-Token` pass auth to handler validation.
- `auth-python-headers`: `whatsapp._bridge_headers()` prefers `BRIDGE_TOKEN` env over `WHATSAPP_BRIDGE_ENV` file without touching `~/.config/whatsapp-bridge/bridge.env`.

## How to get to it (user POV)

- Watchdog/operators poll `GET /api/status` without auth headers; `whatsapp.py` and helpers call `POST /api/send`, `/api/download`, `/api/refetch-caption`, and `/api/backfill-vcard` with a bridge token header.

## Driving it with the verification harness

Preconditions: Isolated offline bridge on `127.0.0.1:<port>` with `BRIDGE_TOKEN_MODE=enforce` and distinct synthetic env vs `WHATSAPP_BRIDGE_ENV` file tokens.

- **Identity guard (before seeding/POST)**: `GET /api/status` -> HTTP `200`, `application/json`, `commit == expected`, `ok === false`, `connected === false`, `logged_in === false`, `jid == ""`; any mismatch aborts the suite immediately.
- **Reject unauthorized**: `POST` to `/api/send`, `/api/download`, `/api/refetch-caption`, `/api/backfill-vcard` with no header, wrong token, or `X-Other` -> HTTP `401` `{"success":false,"message":"unauthorized"}`.
- **Accept valid headers**: `POST /api/send` (`{}`) with `X-Bridge-Token` and `X-Inbox-Live-Token` -> HTTP `400` (past auth to validation).
- **Distinct token precedence**: `whatsapp._bridge_headers()` returns the env token when `BRIDGE_TOKEN` is set, and returns the distinct `WHATSAPP_BRIDGE_ENV` file token once `BRIDGE_TOKEN` is unset.

## Gotchas

- `BRIDGE_TOKEN` is read once at bridge startup in `auth.go`, and `BRIDGE_TOKEN_MODE=warn` allows unauthenticated requests; always run with `enforce`.
- Never point `WHATSAPP_BRIDGE_ENV` or `HOME` at the real user home directory.
