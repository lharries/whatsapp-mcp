---
name: verify-whatsapp-bridge
description: "Verify the WhatsApp bridge HTTP server, SQLite WAL storage, token auth boundary, and Python whatsapp.py read/HTTP paths end to end on isolated synthetic data and an ephemeral loopback port without touching live accounts or databases. Use whenever changing whatsapp-bridge or whatsapp-mcp-server."
---

# Verify WhatsApp Bridge

Drive the real `whatsapp-bridge` HTTP server and SQLite WAL storage plus `whatsapp-mcp-server/whatsapp.py` directly on isolated, synthetic, ephemeral state (the MCP protocol server `main.py` is not launched). Never touch live bridges (`:8080`, `:8081`), live `messages.db`, `whatsapp.db`, `bridge.env`, or `/Users/temp/Library/Application Support/binny-whatsapp/`.

Read [`features/README.md`](./features/README.md) for the maintained feature map before driving individual behaviors.

## Launch

Run the single executable verification entry point (no required subcommands):

```bash
.cursor/skills/verify-whatsapp-bridge/scripts/verify
```

In a fresh git worktree (where gitignored `whatsapp-mcp-server/.venv/` is absent and system `python3` may lack `requests`), create a local venv (`python3 -m venv whatsapp-mcp-server/.venv && whatsapp-mcp-server/.venv/bin/pip install requests`) or pass `WHATSAPP_VERIFY_PYTHON=<python-with-requests>` explicitly. Never probe other repo checkouts for a venv.

It builds `whatsapp-bridge` with `-ldflags "-X main.buildCommit=<short-sha>"` into a fresh scratch dir and launches it with `WHATSAPP_OFFLINE=1`, `WHATSAPP_PORT=0`, `WHATSAPP_STORE_DIR="$SCRATCH/store"`, `HOME="$SCRATCH/home"`, and `BRIDGE_TOKEN_MODE="enforce"`.

Ready means both:
1. `$SCRATCH/bridge.log` emits `REST API server listening on http://127.0.0.1:<port>` (ephemeral loopback port, never fixed sleep).
2. `GET /api/status` returns HTTP `200` JSON with `"commit"` matching the built revision, `"ok": false`, `"connected": false`, `"logged_in": false`, `"identity_configured": true`, `"identity_status": "unlinked"`, `"identity_match": null`, `"account": "verify-synth"`, and no `"jid"` or phone digits.

## Doctor

Before seeding or any POST, `verify_e2e.py` aborts the whole suite unless:
1. Bound URL is loopback (`127.0.0.1:<ephemeral-port>`, never `:8080` or `:8081`) and `GET /api/status` matches the expected offline identity above.
2. `HOME`, `WHATSAPP_STORE_DIR`, `WHATSAPP_MESSAGES_DB_PATH`, `WHATSAPP_SESSION_DB_PATH`, `WHATSAPP_BRIDGE_ENV`, and `WHATSAPP_MEDIA_STAGING_DIR` all resolve inside `$SCRATCH` and never reference `binny-whatsapp`.

Then `test_03_sqlite_wal_pragmas_and_concurrency` additionally verifies `$WHATSAPP_STORE_DIR/messages.db` is in `wal` mode and `$WHATSAPP_STORE_DIR/whatsapp.db` does **not** exist.

## Drive

```bash
.cursor/skills/verify-whatsapp-bridge/scripts/verify
# Custom evidence base (a fresh per-run subdirectory is always created inside it):
WHATSAPP_VERIFY_EVIDENCE_DIR=/tmp/whatsapp-verify-evidence .cursor/skills/verify-whatsapp-bridge/scripts/verify
```

The command checks dependencies (`go`, Python 3 + `requests`), launches the isolated offline bridge, runs [`scripts/verify_e2e.py`](./scripts/verify_e2e.py) against all mapped features, runs `go test -count=1 -race -json` over the required Go tests (single source of truth in `verify_e2e.py`), and fails closed on any failed, skipped, missing, or errored check.

## Evidence

Artifacts are written to a fresh per-run subdirectory under `.verify-evidence/<run-id>/` (gitignored) or `$WHATSAPP_VERIFY_EVIDENCE_DIR/<run-id>/` and survive cleanup:

- `revision.txt`: git HEAD SHA, build commit, and run ID.
- `bridge.log`: stdout/stderr of the isolated `whatsapp-bridge` process.
- `shutdown.log`: stdout/stderr of the dedicated graceful-shutdown `whatsapp-bridge` process.
- `status.json`: captured `GET /api/status` JSON body.
- `db-pragmas.txt`: `journal_mode`, table schema, and `messages.db` path.
- `e2e-unittest.txt`: native Python `unittest` text report.
- `go-wal-test.json` and `go-wal-test.txt`: native Go `go test -json` report and extracted text output.

## Cleanup

An `EXIT` trap sends `SIGTERM` only to the started `$BRIDGE_PID` (never `pkill`/`killall`), escalates to `SIGKILL` after 7 s (for the verifier's idle synthetic offline bridge, failing the run if needed or if the bridge exited early/non-zero), copies `bridge.log` into the evidence dir (failing on copy error), removes `$SCRATCH`, and verifies all required evidence files are non-empty.

## Helpers

- [`.cursor/skills/verify-whatsapp-bridge/scripts/verify`](./scripts/verify): executable single-command entry point.
- [`.cursor/skills/verify-whatsapp-bridge/scripts/verify_e2e.py`](./scripts/verify_e2e.py): Python `unittest` suite and Go JSON validator.
