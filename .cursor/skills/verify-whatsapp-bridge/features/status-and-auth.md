# Status and token auth boundary

`GET /api/status` is unauthenticated and reports connection state, build commit, and expected-identity match without exposing any phone number, while protected `POST` endpoints fail closed when `BRIDGE_TOKEN` is missing and enforce token headers when configured.

## Sub-features

- `status-redacted-and-identity`: Unauthenticated `GET /api/status` omits `jid` and phone digits, reporting `ok`, `connected`, `logged_in`, `commit`, `identity_configured`, `identity_status`, `identity_match`, and optional `account`.
- `auth-fail-closed`: Missing or empty `BRIDGE_TOKEN` rejects protected endpoints with HTTP `401` unless `BRIDGE_ALLOW_UNAUTHENTICATED=1` (or `true`) is explicitly set.
- `auth-reject-unauth`: Protected endpoints reject missing, wrong, or wrong-header tokens with HTTP `401`.
- `auth-accept-valid`: Both `X-Bridge-Token` and `X-Inbox-Live-Token` pass auth to handler validation.
- `auth-python-headers`: `whatsapp._bridge_headers()` prefers `BRIDGE_TOKEN` env over `WHATSAPP_BRIDGE_ENV` file without touching `~/.config/whatsapp-bridge/bridge.env`.

## How to get to it (user POV)

- Watchdog/operators poll `GET /api/status` without auth headers; `whatsapp.py` and helpers call `POST /api/send`, `/api/download`, `/api/refetch-caption`, and `/api/backfill-vcard` with a bridge token header.

## Driving it with the verification harness

Preconditions: Isolated offline bridge on `127.0.0.1:<port>` with `BRIDGE_TOKEN_MODE=enforce`, `WHATSAPP_ACCOUNT`, `WHATSAPP_EXPECTED_JID`, and distinct synthetic env vs `WHATSAPP_BRIDGE_ENV` file tokens.

- **Identity guard (before seeding/POST)**: `GET /api/status` -> HTTP `200`, `application/json`, `commit == expected`, `ok === false`, `connected === false`, `logged_in === false`, `identity_configured === true`, `identity_status == "unlinked"`, `identity_match === null`, `"jid"` absent, and no phone digits in the body.
- **Fail closed when token unset**: Second isolated offline bridge launched with empty `BRIDGE_TOKEN` and no opt-out -> `GET /api/status` returns HTTP `200` (`identity_status == "unconfigured"`), while `POST /api/send` returns HTTP `401` `{"success":false,"message":"unauthorized"}`.
- **Reject unauthorized**: `POST` to `/api/send`, `/api/download`, `/api/refetch-caption`, `/api/backfill-vcard` with no header, wrong token, or `X-Other` -> HTTP `401` `{"success":false,"message":"unauthorized"}`.
- **Accept valid headers**: `POST /api/send` (`{}`) with `X-Bridge-Token` and `X-Inbox-Live-Token` -> HTTP `400` (past auth to validation).
- **Distinct token precedence**: `whatsapp._bridge_headers()` returns the env token when `BRIDGE_TOKEN` is set, and returns the distinct `WHATSAPP_BRIDGE_ENV` file token once `BRIDGE_TOKEN` is unset.
- **Go unit tests**: `TestRequireBridgeToken`, `TestStatusHandlerIncludesCommit`, `TestStatusHandlerRedactsPhoneAndChecksExpectedIdentity`.

## Gotchas

- `BRIDGE_TOKEN`, `BRIDGE_TOKEN_MODE`, and `BRIDGE_ALLOW_UNAUTHENTICATED` are read once at bridge startup in `auth.go`.
- `BRIDGE_TOKEN_MODE=warn` only softens missing/wrong headers when `BRIDGE_TOKEN` is configured; an empty `BRIDGE_TOKEN` still fails closed unless `BRIDGE_ALLOW_UNAUTHENTICATED=1`.
- Never point `WHATSAPP_BRIDGE_ENV` or `HOME` at the real user home directory.
