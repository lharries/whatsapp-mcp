# Locked-chat exclusion

Chats with `chats.locked = 1` are refused by `POST /api/backfill-vcard` and excluded from broad `whatsapp.py` queries (`list_chats`, `list_messages` without `chat_jid`, `search_contacts`, `get_contact_chats`, `get_chats_with_context`).

## Sub-features

- `locked-bridge-backfill`: `POST /api/backfill-vcard` refuses locked chats (`refused_locked`, `chat is locked`).
- `locked-mcp-broad`: Broad `whatsapp.py` queries exclude `chats.locked = 1` while returning unlocked controls.
- `locked-mcp-explicit-chat`: `list_messages(chat_jid=<locked_jid>)` currently allows explicit single-chat lookup.

## How to get to it (user POV)

- Bridge records `chats.locked = 1` for locked WhatsApp chats; broad queries and backfill must not surface them.

## Driving it with the verification harness

Preconditions: Isolated offline bridge seeded with unlocked control chats (`locked = 0`) and a locked chat (`locked = 1`) sharing a search token plus distinct sentinels.

- **Bridge backfill**: `POST /api/backfill-vcard` on the locked chat -> HTTP `200`, `status == "refused_locked"`, `stored == false`, `error == "chat is locked"`.
- **Broad `whatsapp.py` queries**: Capture stdout (failing on any swallowed `"Database error:"`) and call `list_chats()`, `list_messages(query=...)`, `search_contacts()`, `get_contact_chats()`, and `get_chats_with_context()` -> unlocked controls present, locked JID/sentinel absent.
- **Explicit `chat_jid`**: `list_messages(chat_jid=<locked_jid>, include_context=False)` -> returns sentinel (current `whatsapp.py` behavior).

## Gotchas

- `get_chat()`, `get_direct_chat_by_contact()`, `get_last_interaction()`, and `get_message_context()` do not currently filter `chats.locked = 0`; do not assert exclusion on them until a later privacy phase.
- Always assert unlocked controls are returned alongside locked absence so an empty DB or swallowed SQL error cannot false-pass.
