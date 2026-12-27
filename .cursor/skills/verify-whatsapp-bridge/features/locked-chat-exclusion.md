# Locked-chat exclusion

Chats with `chats.locked = 1` (including locked `@lid` aliases of a chat) are refused by bridge read/backfill endpoints (`/api/backfill-vcard`, `/api/download`, `/api/refetch-caption`) and excluded from all agent-facing Python MCP reads (`whatsapp.py` and `padel.py`). Outbound `/api/send` and explicit single-chat `list_messages(chat_jid=<jid>)` (commit `879620b`) remain allowed.

## Sub-features

- `locked-bridge-guards`: `POST /api/backfill-vcard`, `POST /api/download`, and `POST /api/refetch-caption` refuse locked chats and locked `@lid`/PN aliases while allowing unlocked controls and outbound `POST /api/send`.
- `locked-mcp-all-reads`: `list_chats`, `list_messages` (without `chat_jid`), `search_contacts`, `get_contact_chats`, `get_chats_with_context`, `get_chat`, `get_direct_chat_by_contact`, `get_last_interaction`, `get_message_context`, `get_sender_name`, `padel.find_padel_matches`, and `padel.discover_padel_groups` all exclude locked chats and locked `@lid` aliases while returning unlocked controls; duplicate message IDs across unlocked and locked chats stay isolated.
- `locked-mcp-explicit-chat`: `list_messages(chat_jid=<locked_jid>)` (with `include_context` false or true) keeps its documented explicit single-chat lookup behavior.

## How to get to it (user POV)

- Bridge records `chats.locked = 1` for locked WhatsApp chats; no agent-facing read or bridge media/caption/backfill endpoint may surface them, even through a mapped `@lid` alias.

## Driving it with the verification harness

Preconditions: Isolated offline bridge seeded with unlocked control chats (`locked = 0`), locked direct and padel group chats (`locked = 1`), and an isolated synthetic `alias-store` with `messages.db` + `whatsapp.db` (`whatsmeow_lid_map`) linking an unlocked PN row to a locked `@lid` alias.

- **Bridge endpoints**:
  - `POST /api/backfill-vcard` on locked chat -> HTTP `200`, `status == "refused_locked"`, `stored == false`, `error == "chat is locked"`.
  - `POST /api/download` on locked chat (with a cached file on disk) -> HTTP `403`, `{"success": false, "message": "chat is locked"}`; unlocked control returns HTTP `200`.
  - `POST /api/refetch-caption` on locked chat -> HTTP `200`, `source == "refused_locked"`, `error == "chat is locked"`; unlocked control reaches offline guard (`client not connected`).
- **Python MCP reads**: Capture stdout (failing on any swallowed `"Database error:"`) and verify unlocked controls are returned while locked chats are excluded on `list_chats`, `list_messages(query=...)`, `search_contacts`, `get_contact_chats`, `get_chats_with_context`, `get_chat`, `get_direct_chat_by_contact`, `get_last_interaction`, `get_message_context`, `padel.find_padel_matches`, and `padel.discover_padel_groups` (plus `get_sender_name` redaction and duplicate message-ID isolation). Against the synthetic `alias-store`, verify locked `@lid` alias exclusion across `list_chats`, `list_messages(query=...)`, `search_contacts`, `get_contact_chats`, `get_chats_with_context`, `get_chat`, `get_direct_chat_by_contact`, `get_last_interaction`, and `get_message_context`.
- **Explicit `chat_jid`**: `list_messages(chat_jid=<locked_jid>, include_context=False/True)` -> returns sentinel.
- **Go unit tests**: `TestBackfillVCardRefusesLockedChat`, `TestDownloadHandlerRefusesLockedChatAndAliases`, `TestRefetchCaptionRefusesLockedChatAndAliases`, `TestRefetchCaptionCorrelatesByCanonicalChatAndMessageID`, `TestLockedGuardFailsClosedOnAliasLookupError`, `TestSendHandlerAllowsLockedChat`, and `TestMigrateLidJIDAtomicAndLockPreserving`.

## Gotchas

- Always assert unlocked controls are returned alongside locked absence so an empty DB or swallowed SQL error cannot false-pass.
- `get_last_interaction` uses `(m.sender = ? OR c.jid = ?) AND ...` so a locked contact who also posted in an unlocked group only surfaces the unlocked group message, never their locked DM.
