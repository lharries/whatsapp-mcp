#!/usr/bin/env python3
"""Hook PreToolUse para restringir chamadas MCP do servidor whatsapp."""

import json
import os
import sys


def load_allowed_chats(config_path: str) -> set[str]:
    """Carrega a allowlist de chats a partir de autoresponder.json."""
    try:
        with open(config_path, "r", encoding="utf-8") as f:
            data = json.load(f)
        return {str(item).strip() for item in data.get("allowed_chats", []) if str(item).strip()}
    except Exception:
        return set()


def is_recipient_allowed(recipient: str, allowed_chats: set[str]) -> bool:
    """Verifica se o destinatário pertence à allowlist configurada."""
    recipient = recipient.strip()
    if not recipient or not allowed_chats:
        return False
    if recipient in allowed_chats:
        return True
    # Permite correspondência caso o agente passe apenas o número sem sufixo @s.whatsapp.net
    if "@" not in recipient:
        return f"{recipient}@s.whatsapp.net" in allowed_chats
    return False


def deny(reason: str) -> None:
    """Emite decisão de bloqueio no formato esperado pelo Antigravity."""
    print(json.dumps({"decision": "deny", "reason": reason}))
    sys.exit(0)


def allow() -> None:
    """Emite decisão de permissão no formato esperado pelo Antigravity."""
    print(json.dumps({"decision": "allow"}))
    sys.exit(0)


def main() -> None:
    try:
        payload = json.load(sys.stdin)
    except Exception:
        allow()

    tool_call = payload.get("toolCall") or {}
    if tool_call.get("name") != "call_mcp_tool":
        allow()

    args = tool_call.get("args") or {}
    if args.get("ServerName") != "whatsapp":
        allow()

    mcp_tool = args.get("ToolName") or ""
    mcp_args = args.get("Arguments") or {}

    if mcp_tool in {"send_file", "send_audio_message"}:
        deny(f"Ferramenta '{mcp_tool}' bloqueada pela política de segurança do auto-responder.")

    if mcp_tool == "send_message":
        config_path = os.path.abspath(
            os.path.join(os.path.dirname(__file__), "..", "whatsapp-bridge", "autoresponder.json")
        )
        allowed_chats = load_allowed_chats(config_path)
        recipient = str(mcp_args.get("recipient") or "")
        if not is_recipient_allowed(recipient, allowed_chats):
            deny(f"Destinatário '{recipient}' não está na allowlist de autoresponder.json.")

    allow()


if __name__ == "__main__":
    main()
