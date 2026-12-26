# WhatsApp Bridge verification map

Maintained index of user-facing behaviors for `whatsapp-bridge` and `whatsapp-mcp-server/whatsapp.py` verified offline on synthetic data.

## Shared preconditions

- Isolated offline `whatsapp-bridge` binary built with `-ldflags "-X main.buildCommit=<commit>"`, running on `127.0.0.1:0` with `WHATSAPP_OFFLINE=1`, `BRIDGE_TOKEN_MODE=enforce`, synthetic `HOME`/`WHATSAPP_STORE_DIR`, and never touching live bridges (`:8080`, `:8081`), `whatsapp.db`, live `messages.db`, or `~/.config/whatsapp-bridge/bridge.env`.
- `WHATSAPP_MESSAGES_DB_PATH`, `WHATSAPP_API_BASE_URL`, and `WHATSAPP_BRIDGE_ENV` point to the isolated scratch/loopback instance before importing `whatsapp-mcp-server/whatsapp.py`.
- Boundary: the verifier imports and calls `whatsapp-mcp-server/whatsapp.py` read and HTTP functions directly; it does **not** launch the MCP protocol server (`whatsapp-mcp-server/main.py`).

## Features

- [Status and token auth boundary](./status-and-auth.md): `GET /api/status` identity/commit and `BRIDGE_TOKEN` enforcement across protected endpoints and Python header resolution.
- [SQLite WAL concurrency and busy retry](./sqlite-wal-concurrency.md): WAL mode initialization, deterministic held-write-transaction overlap with MCP and bridge HTTP reads, and Go `SQLITE_BUSY` retry.
- [Storage and MCP read paths](./storage-and-mcp-reads.md): synthetic chat, message, contact, cached media, and vCard reads through bridge endpoints and `whatsapp.py` (including pinned known defect on tied `last_message_time`).
- [Locked-chat exclusion](./locked-chat-exclusion.md): excluding `chats.locked = 1` from `/api/backfill-vcard` and broad `whatsapp.py` queries while documenting explicit single-chat lookup.
