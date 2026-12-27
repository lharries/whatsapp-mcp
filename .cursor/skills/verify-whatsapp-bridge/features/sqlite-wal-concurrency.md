# SQLite WAL concurrency and busy retry

The bridge initializes `messages.db` in WAL mode with a 15 s busy timeout and foreign keys enabled so readers do not block on open write transactions, and retries transient `SQLITE_BUSY` errors.

## Sub-features

- `wal-pragmas`: Empty `WHATSAPP_STORE_DIR` initializes `messages.db` in `wal` mode (`synchronous=NORMAL`, `busy_timeout=15000`, `foreign_keys=ON`, single pooled connection `SetMaxOpenConns(1)`) with `chats` (including `locked`) and `messages`, without creating `whatsapp.db`; Go tests verify `openWhatsAppSessionStore` configures `whatsapp.db` with `wal`, `busy_timeout=15000`, and `foreign_keys=on`.
- `wal-concurrent-rw`: Python MCP reads (`whatsapp.py` and `padel.py` via `_connect_readonly`) open `messages.db` read-only (`mode=ro`, `query_only=ON`, `busy_timeout=15000`) and succeed alongside bridge HTTP reads (`/api/backfill-vcard`, `/api/download`) while a SQLite write transaction is deterministically held open.
- `busy-retry`: All `MessageStore` write methods (`StoreChat`, `StoreChatAndMessage`, `StoreMessage`, `UpdateChatName`, `SetChatLocked`, `StoreMediaInfo`, `MigrateLidJID`) retry transient `SQLITE_BUSY`/`SQLITE_LOCKED` write-lock contention and commit once released.

## How to get to it (user POV)

- Bridge writes incoming/sync rows to `messages.db` while `whatsapp.py` queries chats/messages and bridge endpoints serve `/api/backfill-vcard` and `/api/download`.

## Driving it with the verification harness

Preconditions: Isolated offline bridge on `127.0.0.1:<port>` with freshly initialized `$WHATSAPP_STORE_DIR/messages.db`.

- **WAL pragmas**: Separate SQLite connection queries `PRAGMA journal_mode` and `PRAGMA table_info(chats)` -> `wal`, `locked` column present, `whatsapp.db` absent.
- **Held-write-transaction overlap**: Open `BEGIN IMMEDIATE` + `INSERT` (`wal-held-1`, uncommitted); while held open, run `whatsapp.list_chats()`, `whatsapp.list_messages()` (confirms uncommitted row not visible), `padel.find_padel_matches()`, `padel.discover_padel_groups()` (confirms unlocked controls returned without errors), `POST /api/backfill-vcard`, and `POST /api/download` -> all succeed; `COMMIT`, then confirm `wal-held-1` via a fresh SQLite connection and `whatsapp.list_messages()`.
- **Go WAL & busy retry**: `go test -count=1 -race` over `TestNewMessageStoreEnablesWALAndBusyTimeout`, `TestConcurrentReadTransactionDoesNotBlockWrites`, `TestRetrySQLiteBusy` (all 3 subtests), `TestStoreMessageRetriesRealSQLiteBusy`, `TestSQLiteBusyRetryOnRemainingWrites` (4 subtests: `UpdateChatName`, `SetChatLocked`, `StoreMediaInfo`, `MigrateLidJID`), and `TestOpenWhatsAppSessionStoreEnablesWALAndBusyTimeout`.

## Gotchas

- `busy_timeout` and `foreign_keys` are connection-scoped; `journal_mode=WAL` persists on the DB file.
- Use deterministic lock holding/channel handoff rather than fixed sleeps or uncoordinated threads.
