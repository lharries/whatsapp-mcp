# WhatsApp Auto-Responder (`whatsapp-bridge`)

> 🌐 **Language:** [Português (BR)](AUTORESPONDER.md) | English

This module integrates a configurable auto-responder directly into `whatsapp-bridge` (Go). It monitors incoming messages in real time and invokes an AI agent CLI (**Antigravity / `agy`**, **Claude Code**, **Codex**, **OpenCode**, or any custom command) using the `whatsapp` MCP server tools.

## How it works

1. `whatsapp-bridge` receives an incoming WhatsApp message and stores its metadata in SQLite (`store/messages.db`), including `quoted_stanza_id`, `quoted_participant`, and `mentioned_jids`.
2. The controller in [`whatsapp-bridge/autoresponder.go`](whatsapp-bridge/autoresponder.go) applies safety filters:
   - Ignores own messages (`IsFromMe`) to avoid infinite loops.
   - Ignores messages older than 2 minutes (prevents triggering on history sync/reconnect).
   - Verifies that the chat is on the explicit allowlist (`allowed_chats`), automatically resolving DMs that arrive as `@lid` to their `@s.whatsapp.net` JID.
   - Evaluates triggers:
     - **Direct Message** (`@s.whatsapp.net` or `@lid`): triggers on any text message.
     - **Group** (`@g.us`): triggers only on a **direct reply/quote** to one of your messages, a **direct mention** of your JID/LID, or a **collective mention** (`collective_mentions`, defaulting to `@todos`, `@all`, `@everyone`).
3. Applies per-chat **debounce** (`debounce_seconds`) to group consecutive fragmented messages, and per-group **cooldown** (`group_cooldown_seconds`) to avoid spam.
4. Executes the configured CLI non-interactively with the rendered prompt and context.

---

## Step-by-step setup

### 1. Register the `whatsapp` MCP server

In **Antigravity (`agy`)**:

```bash
agy mcp add whatsapp -- /path/to/uv --directory /path/to/whatsapp-mcp/whatsapp-mcp-server run main.py
```

If you use **Claude Code**, **Codex**, or **OpenCode**, register the same MCP command (`uv --directory .../whatsapp-mcp-server run main.py`) in that client's MCP configuration.

### 2. Sync chats and find group/contact IDs

Run the bridge at least once to pair WhatsApp (QR code) and populate `whatsapp-bridge/store/messages.db`:

```bash
cd whatsapp-bridge
go run .
```

> **Important:** run with `go run .` (not `go run main.go`), because the `main` package now includes `autoresponder.go`.

To list the IDs (`JID`) of your saved chats and groups without opening SQLite manually:

```bash
# List all saved chats
go run . -list-chats

# List only groups (@g.us)
go run . -list-chats -groups

# Filter by name or number/JID
go run . -list-chats -groups -filter "Purchase"
```

### 3. Create local configuration files (ignored by Git)

Copy the versioned example templates to your local files (already listed in `.gitignore`):

```bash
# In the repository root
cp AGENTS.example.md AGENTS.md

# Inside whatsapp-bridge/
cp whatsapp-bridge/autoresponder.example.json whatsapp-bridge/autoresponder.json
cp whatsapp-bridge/prompt.example.md whatsapp-bridge/prompt.md
```

Edit `whatsapp-bridge/autoresponder.json`, set `"enabled": true`, add the desired JIDs to `allowed_chats`, and set `prompt_file` to `"prompt.md"` if you created a custom prompt.

---

## `autoresponder.json` reference

You can also point to a custom config file path using the `AUTORESPONDER_CONFIG=/path/to/config.json` environment variable.

| Field | Type | Default | Description |
|---|---|---|---|
| `enabled` | `bool` | `false` | Enables or disables the auto-responder. |
| `agent` | `string` | `"agy"` | CLI preset: `"agy"`, `"claude"`, `"codex"`, `"opencode"`, or `"custom"`. |
| `agent_bin` | `string` | preset name | Explicit binary path (e.g., `/home/user/.local/bin/agy`). |
| `agent_args` | `[]string` | `[]` | Custom CLI arguments (enables custom mode; supports `{{PROMPT}}` and `{{MODEL}}`). |
| `model` | `string` | `""` | Optional model name passed via `--model` to the agent. |
| `timeout_seconds` | `int` | `90` | Maximum execution timeout per agent invocation. |
| `workdir` | `string` | `".."` | Working directory for the agent (relative to `autoresponder.json` or absolute). |
| `prompt_file` | `string` | `""` | Path to a Markdown/text file containing the prompt template. |
| `prompt_template` | `string` | built-in prompt | Inline template (used when `prompt_file` is empty). |
| `context_files` | `[]string` | `[]` | Short files (e.g., `AGENTS.md`, `CLAUDE.md`, `persona.md`) injected into the prompt. |
| `knowledge_dirs` | `[]string` | `[]` | Knowledge directories (e.g., an Obsidian Vault subfolder) passed via `--add-dir` (when supported) and listed in the prompt. |
| `max_context_file_bytes` | `int` | `16384` | Maximum bytes read per file in `context_files`. |
| `allowed_chats` | `[]string` | `[]` | Mandatory allowlist of permitted JIDs (`@s.whatsapp.net` or `@g.us`). |
| `collective_mentions` | `[]string` | `["@todos","@all","@everyone"]` | Text tokens that trigger a reply in allowed groups. |
| `debounce_seconds` | `int` | `5` | Window to batch consecutive messages in the same chat before replying. |
| `group_cooldown_seconds` | `int` | `60` | Minimum interval between automatic replies in the same group. |
| `typing_seconds` | `float` | `0` | Optional duration (in seconds, max `10`) to send *"typing..."* presence (`SendChatPresence`) before sending the auto-reply. |
| `chat_overrides` | `object` | `{}` | Overrides `prompt_file`, `prompt_template`, `context_files`, and `knowledge_dirs` per JID. |

### Agent configuration examples

**Claude Code:**
```json
{
  "agent": "claude",
  "agent_bin": "claude",
  "model": "sonnet"
}
```

**Codex:**
```json
{
  "agent": "codex",
  "agent_bin": "codex"
}
```

**OpenCode:**
```json
{
  "agent": "opencode",
  "agent_bin": "opencode",
  "model": "openai/gpt-5"
}
```

**Custom command (`agent_args`):**
```json
{
  "agent": "custom",
  "agent_bin": "/usr/local/bin/my-agent",
  "agent_args": ["--non-interactive", "--prompt", "{{PROMPT}}"]
}
```

### Per-chat/group `chat_overrides` example

```json
{
  "chat_overrides": {
    "120363000000000000@g.us": {
      "prompt_file": "prompt-group.md",
      "context_files": ["../group-rules.md"],
      "knowledge_dirs": ["/path/to/Obsidian/GroupSubfolder"]
    }
  }
}
```

---

## Prompt placeholders

Inside `prompt_file` or `prompt_template`, the following placeholders are automatically replaced:

- `{{CHAT_JID}}`: Target chat or group JID.
- `{{SENDER}}`: Sender identifier of the last trigger message.
- `{{MESSAGE_ID}}`: ID of the last trigger message.
- `{{REASON}}`: Trigger reason (e.g., `DM recebida`, `Citação direta em grupo`, `Menção direta em grupo`, `Menção coletiva em grupo`).
- `{{IS_GROUP}}`: `true` or `false`.
- `{{KNOWLEDGE_CONTEXT}}`: Block assembled from `context_files` contents and `knowledge_dirs` paths (automatically appended at the end if omitted).

---

## Security & Privacy

1. **Safety hook (`.agents/hooks.json` + `.agents/whatsapp_guard.py`)**:
   - In **Antigravity (`agy`)**, the `PreToolUse` hook in `.agents/hooks.json` intercepts `call_mcp_tool` for the `whatsapp` server, blocks `send_file` and `send_audio_message`, and ensures `send_message` can only send to recipients listed in `allowed_chats`.
   - **Note:** this hook format is specific to Antigravity. If you use Claude Code, Codex, or OpenCode, configure equivalent tool/permission restrictions in that client.
2. **Obsidian Vault / Knowledge Base**:
   - **Never** expose the root of a personal vault in `knowledge_dirs` if it contains financial notes, journals, or credentials. Point only to a dedicated subfolder (e.g., `Obsidian/WhatsApp-FAQ`).
3. **Sensitive files excluded from Git**:
   - `AGENTS.md`, `whatsapp-bridge/autoresponder.json`, `whatsapp-bridge/prompt.md`, and `*.db` are already listed in `.gitignore`.
