# Graceful shutdown and signal handling

Receiving `SIGINT` or `SIGTERM` shuts down the bridge in a coordinated order using a 5 s **per-phase** timeout (`defaultShutdownTimeout`), stopping new HTTP accepts, draining in-flight requests, cancelling background tasks and pairing QR loops, disconnecting the WhatsApp client, and closing `messages.db` and `whatsapp.db` only once both HTTP handlers and background tasks have exited cleanly.

## Sub-features

- `shutdown-signal-order`: `signal.NotifyContext` on `SIGINT`/`SIGTERM` triggers `shutdownBridge`, which cancels background tasks, drains HTTP listeners up to `defaultShutdownTimeout` (5 s per phase; cancelling handler base contexts, force-closing lingering sockets, and waiting up to another 5 s per phase on timeout), waits for background tasks, disconnects WhatsApp, and closes SQLite stores conditionally only when both `httpDrained && bgDone` are true.
- `shutdown-connection-lifetime`: `connectionLifetime` cancels `ConnectContext` immediately if signalled during startup/pairing, while surviving HTTP drain after `DetachFromStartup()` so in-flight sends can finish cleanly.
- `shutdown-handler-cancellation`: Accepted `/api/send` requests use the bridge-owned `shutdownCtx` rather than caller `r.Context()` (so caller disconnects do not abort recording), while forced shutdown after the drain timeout cancels slow `/api/send`, `/api/download`, and `/api/refetch-caption` handlers promptly.
- `shutdown-pairing-and-history`: `consumePairingQRContext` removes `last-qr.txt` immediately on cancel, and `requestHistorySync` / `handleHistorySyncContext` exit promptly between conversations on shutdown.

## How to get to it (user POV)

- Launchd/keepup or operators send `SIGTERM` or `SIGINT` to stop or restart `whatsapp-bridge`; the process exits `0`, stops listening on its port, and leaves `messages.db` uncorrupted and unlocked.

## Driving it with the verification harness

Preconditions: Isolated offline bridge binary launched on an ephemeral loopback port (`127.0.0.1:0`) with a dedicated synthetic `$SCRATCH/shutdown-store`.

- **Real-process `SIGTERM` shutdown**: Launch isolated offline bridge, wait for `GET /api/status` HTTP `200`, send `SIGTERM` -> process exits `0` within 7 s, subsequent `GET /api/status` fails with connection refused, and a fresh SQLite connection to `$SCRATCH/shutdown-store/messages.db` passes `PRAGMA integrity_check == "ok"` and `BEGIN IMMEDIATE` + `ROLLBACK` without lock contention.
- **Go race tests**: `TestShutdownBridgeOrderAndCleanup`, `TestRequestHistorySyncCancelsPromptlyOnShutdown`, `TestRefetchCaptionExitsPromptlyOnContextCancel`, `TestShutdownBridgeCancelsSlowHandlerOnDrainTimeout`, `TestConsumePairingQRContextExitsOnCancel`, `TestHandleHistorySyncContextCancelsBetweenConversations`, `TestConnectionLifetimePreservesStartupCancelAndSurvivesHTTPDrain`, `TestSendHandlerSurvivesCallerDisconnect`, `TestSendHandlerCancelsOnForcedShutdown`, and `TestDownloadHandlerCancelsOnForcedShutdown`.

## Gotchas

- `defaultShutdownTimeout` in `whatsapp-bridge/shutdown.go` is `5s` **per phase** (`server.Shutdown`, `waitHandlers`, `bg.CancelAndWait`, and post-disconnect unwind), not a single 5 s total process budget; `messages.db` and `whatsapp.db` are closed only when both `httpDrained && bgDone` succeed, and an in-flight `recordSentMessage` SQLite write can wait up to `sqliteBusyTimeoutMS` (15 s).
- The 7 s `SIGKILL` escalation in `scripts/verify` and `test_07_graceful_shutdown` applies **only** to the verifier's idle synthetic offline instance and is not a production shutdown deadline for external supervisors.
