# Auto-Responder para WhatsApp (`whatsapp-bridge`)

> 🌐 **Idioma:** Português (BR) | [English](AUTORESPONDER.en.md)

Este módulo integra um auto-responder configurável diretamente na `whatsapp-bridge` (em Go). Ele monitora mensagens recebidas em tempo real e aciona uma CLI de agente de IA (**Antigravity / `agy`**, **Claude Code**, **Codex**, **OpenCode** ou qualquer comando customizado) usando as ferramentas do servidor MCP `whatsapp`.

## Como funciona

1. A `whatsapp-bridge` recebe uma nova mensagem do WhatsApp e grava os metadados no SQLite (`store/messages.db`), incluindo `quoted_stanza_id`, `quoted_participant` e `mentioned_jids`.
2. O controlador em [`whatsapp-bridge/autoresponder.go`](whatsapp-bridge/autoresponder.go) aplica os filtros de segurança:
   - Ignora mensagens próprias (`IsFromMe`) para evitar loops.
   - Ignora mensagens com mais de 2 minutos (evita disparar para histórico ao reconectar).
   - Verifica se o chat está na allowlist explícita (`allowed_chats`), resolvendo automaticamente DMs que chegam como `@lid` para o JID `@s.whatsapp.net`.
   - Avalia os gatilhos:
     - **DM privada** (`@s.whatsapp.net` ou `@lid`): dispara para qualquer mensagem com texto.
     - **Grupo** (`@g.us`): dispara apenas em **citação direta** a uma mensagem sua, **menção direta** ao seu JID/LID ou **menção coletiva** (`collective_mentions`, padrão `@todos`, `@all`, `@everyone`).
3. Aplica **debounce** por chat (`debounce_seconds`) para agrupar mensagens picadas em sequência e **cooldown** por grupo (`group_cooldown_seconds`) para evitar spam.
4. Executa a CLI configurada em modo não interativo passando o prompt renderizado e o contexto configurado.

---

## Configuração passo a passo

### 1. Registrar o servidor MCP `whatsapp`

No **Antigravity (`agy`)**:

```bash
agy mcp add whatsapp -- /caminho/para/uv --directory /caminho/para/whatsapp-mcp/whatsapp-mcp-server run main.py
```

Se utilizar **Claude Code**, **Codex** ou **OpenCode**, registre o mesmo comando MCP (`uv --directory .../whatsapp-mcp-server run main.py`) na configuração MCP do respectivo cliente.

### 2. Sincronizar chats e descobrir IDs de grupos e contatos

Suba a bridge ao menos uma vez para parear o WhatsApp (QR code) e popular `whatsapp-bridge/store/messages.db`:

```bash
cd whatsapp-bridge
go run .
```

> **Importante:** execute com `go run .` (e não `go run main.go`), pois o pacote `main` agora inclui `autoresponder.go`.

Para listar os IDs (`JID`) dos seus chats e grupos sem precisar abrir o SQLite manualmente:

```bash
# Listar todos os chats salvos
go run . -list-chats

# Listar apenas grupos (@g.us)
go run . -list-chats -groups

# Filtrar por nome ou número/JID
go run . -list-chats -groups -filter "Compra"
```

### 3. Criar os arquivos locais de configuração (ignorados pelo Git)

Copie os modelos versionados para os arquivos locais (que já estão protegidos no `.gitignore`):

```bash
# Na raiz do repositório
cp AGENTS.example.md AGENTS.md

# Dentro de whatsapp-bridge/
cp whatsapp-bridge/autoresponder.example.json whatsapp-bridge/autoresponder.json
cp whatsapp-bridge/prompt.example.md whatsapp-bridge/prompt.md
```

Edite `whatsapp-bridge/autoresponder.json` colocando `"enabled": true`, os JIDs desejados em `allowed_chats`, e ajuste `prompt_file` para `"prompt.md"` caso tenha criado um prompt próprio.

---

## Referência de `autoresponder.json`

Você também pode apontar para outro caminho definindo a variável de ambiente `AUTORESPONDER_CONFIG=/caminho/config.json`.

| Campo | Tipo | Padrão | Descrição |
|---|---|---|---|
| `enabled` | `bool` | `false` | Ativa/desativa o auto-responder. |
| `agent` | `string` | `"agy"` | Preset da CLI: `"agy"`, `"claude"`, `"codex"`, `"opencode"` ou `"custom"`. |
| `agent_bin` | `string` | nome do preset | Caminho explícito do binário (ex.: `/home/user/.local/bin/agy`). |
| `agent_args` | `[]string` | `[]` | Argumentos customizados (ativa modo custom; aceita `{{PROMPT}}` e `{{MODEL}}`). |
| `model` | `string` | `""` | Modelo opcional repassado via `--model` ao agente. |
| `timeout_seconds` | `int` | `90` | Tempo máximo de execução por chamada ao agente. |
| `workdir` | `string` | `".."` | Diretório de trabalho do agente (relativo ao `autoresponder.json` ou absoluto). |
| `prompt_file` | `string` | `""` | Caminho de arquivo Markdown/texto com o template do prompt. |
| `prompt_template` | `string` | prompt padrão | Template inline (usado se `prompt_file` estiver vazio). |
| `context_files` | `[]string` | `[]` | Arquivos curtos (ex.: `AGENTS.md`, `CLAUDE.md`, `persona.md`) injetados no prompt. |
| `knowledge_dirs` | `[]string` | `[]` | Diretórios de conhecimento (ex.: subpasta de Obsidian Vault) passados via `--add-dir` (quando suportado) e listados no prompt. |
| `max_context_file_bytes` | `int` | `16384` | Limite máximo de bytes lidos por arquivo em `context_files`. |
| `allowed_chats` | `[]string` | `[]` | Allowlist obrigatória de JIDs permitidos (`@s.whatsapp.net` ou `@g.us`). |
| `collective_mentions` | `[]string` | `["@todos","@all","@everyone"]` | Tokens no texto que acionam resposta em grupos permitidos. |
| `debounce_seconds` | `int` | `5` | Janela para agrupar mensagens seguidas no mesmo chat antes de responder. |
| `group_cooldown_seconds` | `int` | `60` | Intervalo mínimo entre respostas automáticas no mesmo grupo. |
| `typing_seconds` | `float` | `0` | Duração opcional (em segundos, máx. `10`) para enviar status *"digitando..."* (`SendChatPresence`) antes de enviar a resposta automática. |
| `chat_overrides` | `object` | `{}` | Sobrescreve `prompt_file`, `prompt_template`, `context_files` e `knowledge_dirs` por JID. |

### Exemplos de configuração de agente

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

**Comando customizado (`agent_args`):**
```json
{
  "agent": "custom",
  "agent_bin": "/usr/local/bin/meu-agente",
  "agent_args": ["--non-interactive", "--prompt", "{{PROMPT}}"]
}
```

### Exemplo de `chat_overrides` por chat/grupo

```json
{
  "chat_overrides": {
    "120363000000000000@g.us": {
      "prompt_file": "prompt-grupo.md",
      "context_files": ["../regras-grupo.md"],
      "knowledge_dirs": ["/caminho/para/Obsidian/SubpastaDoGrupo"]
    }
  }
}
```

---

## Placeholders do Prompt

No arquivo `prompt_file` ou em `prompt_template`, os seguintes placeholders são substituídos automaticamente:

- `{{CHAT_JID}}`: JID do chat ou grupo de destino.
- `{{SENDER}}`: Identificador do remetente da última mensagem gatilho.
- `{{MESSAGE_ID}}`: ID da última mensagem gatilho.
- `{{REASON}}`: Motivo do disparo (ex.: `DM recebida`, `Citação direta em grupo`, `Menção direta em grupo`, `Menção coletiva em grupo`).
- `{{IS_GROUP}}`: `true` ou `false`.
- `{{KNOWLEDGE_CONTEXT}}`: Bloco montado com o conteúdo de `context_files` e os caminhos de `knowledge_dirs` (se omitido no template, é anexado ao final automaticamente).

---

## Segurança e Privacidade

1. **Hook de proteção (`.agents/hooks.json` + `.agents/whatsapp_guard.py`)**:
   - No **Antigravity (`agy`)**, o hook `PreToolUse` em `.agents/hooks.json` intercepta `call_mcp_tool` para o servidor `whatsapp`, bloqueia `send_file` e `send_audio_message`, e garante que `send_message` só possa enviar para destinatários presentes em `allowed_chats`.
   - **Nota:** esse formato de hook é específico do Antigravity. Se você usar Claude Code, Codex ou OpenCode, configure restrições equivalentes de ferramentas/permissões no próprio agente.
2. **Obsidian Vault / Base de Conhecimento**:
   - **Nunca** aponte a raiz inteira de um vault pessoal em `knowledge_dirs` se ele contiver notas financeiras, diários ou senhas. Exponha apenas uma subpasta dedicada (ex.: `Obsidian/WhatsApp-FAQ`).
3. **Arquivos sensíveis fora do Git**:
   - `AGENTS.md`, `whatsapp-bridge/autoresponder.json`, `whatsapp-bridge/prompt.md` e `*.db` já estão listados no `.gitignore`.
