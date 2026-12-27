# Storage and MCP read paths

Synthetic chats, messages, contacts, cached media, and vCard contact cards in `messages.db` are readable consistently through bridge HTTP endpoints and `whatsapp-mcp-server/whatsapp.py` functions (called directly; the MCP protocol server `main.py` is not launched).

## Sub-features

- `store-chats-messages`: `list_chats`, `get_chat`, `list_messages`, `get_message_context`, `get_last_interaction`, and `get_chats_with_context` read synthetic direct/group chats and messages.
- `store-contacts`: `search_contacts` (excluding `@g.us`), `get_direct_chat_by_contact`, and `get_contact_chats` resolve synthetic contacts.
- `store-vcard`: `POST /api/backfill-vcard` returns stored `vcard` rows (`already_stored`/`existing`) and `list_messages` surfaces the text; Go tests cover ingestion/upgrade.
- `store-cached-media`: `POST /api/download` and `whatsapp.download_media()` (exercising `WHATSAPP_API_BASE_URL` over real HTTP) return cached files inside `$WHATSAPP_STORE_DIR`.

## How to get to it (user POV)

- `whatsapp-mcp-server/main.py` delegates to `whatsapp.py` read/HTTP functions; helpers call `POST /api/backfill-vcard` and `POST /api/download`.

## Driving it with the verification harness

Preconditions: Isolated offline bridge with seeded synthetic direct/group chats, messages, a `vcard` message, and a cached media file in `$WHATSAPP_STORE_DIR`.

- **Chats, messages, contacts**: Call `whatsapp.list_chats()`, `get_chat()`, `list_messages(query=...)`, `get_message_context()`, `get_last_interaction()`, `search_contacts()`, `get_direct_chat_by_contact()`, `get_contact_chats()`, and `get_chats_with_context(only_incoming=True, context_messages=3)` -> exact message IDs, uniqueness, and limit (`<=3`) are asserted for both unique `last_message_time` (`alice_jid`) and tied `last_message_time` (`group_jid`).
- **Tied `last_message_time` join (proven)**: On `group_jid`, two messages share `last_message_time`; `get_chats_with_context` returns `["msg-g1", "msg-g-locksender", "msg-g2"]` with unique message IDs, `<=3` rows, and `msg-g1` preserved.
- **vCard, cached media, `/api/send` recording, and `@lid` migration**: Assert `POST /api/backfill-vcard`, `POST /api/download`, `whatsapp.download_media()`, and Go tests `TestHandleMessageAndHistorySyncStoreContacts`, `TestStoreMessageVCardUpgradeAndProtection`, `TestSendHandlerRecordsMessageAndDeduplicatesEcho`, `TestMigrateLidJIDAtomicAndLockPreserving`, `TestSendHandlerReconcilesLockedLIDAndPropagatesMigrationFailure`, `TestHistorySyncReconcilesUnmappedLIDOutboundSend`, and `TestLiveMessageReconcileFailureAbortsWriteAndMasksLogs`.

## Gotchas

- Set `WHATSAPP_MESSAGES_DB_PATH` and `WHATSAPP_API_BASE_URL` before importing `whatsapp.py`; `list_messages()` returns a formatted string.
- `whatsapp.download_media()` runs `_verify_bridge_account_guard()` when `WHATSAPP_ACCOUNT` or `WHATSAPP_EXPECTED_JID` is set (querying `/api/status`, which fails closed if `WHATSAPP_EXPECTED_JID` is set against an offline unlinked bridge).
- `get_chats_with_context(group_require_my_activity=True)` requires an `is_from_me = 1` group message within `group_activity_days` (default 7 days).
