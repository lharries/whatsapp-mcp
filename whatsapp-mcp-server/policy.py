"""Declarative locked-chat policy registry for every registered MCP tool.

Every function decorated with ``@mcp.tool()`` in ``whatsapp-mcp-server`` must
have an entry in ``MCP_TOOL_LOCKED_CHAT_POLICY``. The guard test in
``tests/test_guards.py`` parses all server modules via AST and fails if any
tool is missing a declaration, introduces an undocumented exception, or fails
its runtime locked-chat probe.
"""

from __future__ import annotations

VALID_LOCKED_CHAT_POLICIES = frozenset({
    "block",
    "block_with_explicit_chat_exception",
    "exception_outbound",
})

MCP_TOOL_LOCKED_CHAT_POLICY: dict[str, dict[str, str]] = {
    "search_contacts": {
        "policy": "block",
        "surface": "local_db",
        "reason": "Excludes locked chats and @lid aliases from contact search.",
    },
    "list_messages": {
        "policy": "block_with_explicit_chat_exception",
        "surface": "local_db",
        "reason": (
            "Excludes locked chats and @lid aliases on broad queries; "
            "explicit single-chat list_messages(chat_jid=...) is an intentional exception."
        ),
    },
    "list_chats": {
        "policy": "block",
        "surface": "local_db",
        "reason": "Excludes locked chats and @lid aliases from chat listing.",
    },
    "get_chat": {
        "policy": "block",
        "surface": "local_db",
        "reason": "Returns None for locked chats and @lid aliases.",
    },
    "get_direct_chat_by_contact": {
        "policy": "block",
        "surface": "local_db",
        "reason": "Returns None when the matching direct chat or its @lid alias is locked.",
    },
    "get_contact_chats": {
        "policy": "block",
        "surface": "local_db",
        "reason": "Excludes locked chats and @lid aliases from contact chat listings.",
    },
    "get_last_interaction": {
        "policy": "block",
        "surface": "local_db",
        "reason": "Excludes messages in locked chats and @lid aliases.",
    },
    "get_message_context": {
        "policy": "block",
        "surface": "local_db",
        "reason": "Raises ValueError for messages in locked chats and @lid aliases.",
    },
    "get_chats_with_context": {
        "policy": "block",
        "surface": "local_db",
        "reason": "Excludes locked chats and @lid aliases from context summaries.",
    },
    "send_message": {
        "policy": "exception_outbound",
        "surface": "bridge_http",
        "reason": "Outbound sends via /api/send explicitly allow locked chats.",
    },
    "send_file": {
        "policy": "exception_outbound",
        "surface": "bridge_http",
        "reason": "Outbound file sends via /api/send explicitly allow locked chats.",
    },
    "send_audio_message": {
        "policy": "exception_outbound",
        "surface": "bridge_http",
        "reason": "Outbound audio sends via /api/send explicitly allow locked chats.",
    },
    "download_media": {
        "policy": "block",
        "surface": "bridge_http",
        "reason": "Delegates to bridge /api/download, which refuses locked chats with HTTP 403.",
    },
    "find_padel_matches": {
        "policy": "block",
        "surface": "local_db",
        "reason": "Excludes locked group chats and @lid aliases from padel match scans.",
    },
    "discover_padel_groups": {
        "policy": "block",
        "surface": "local_db",
        "reason": "Excludes locked group chats and @lid aliases from padel group discovery.",
    },
}
