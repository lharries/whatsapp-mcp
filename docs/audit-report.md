# Audit report

Audit of the whole repository at 1.3.0 (commit d5dffdf), 2026-11-29.

**What this repo does:** One Rust program with two jobs. `whatsapp-mcp bridge`
stays connected to your WhatsApp account and saves every message in a local
SQLite database (`messages.db`). `whatsapp-mcp serve` is an MCP server: it
lets an AI client read that database and, if you allow it, send messages
through the bridge's local HTTP API, which is protected by a token.

**Load assumed:** one person. One bridge process writes, and one to a few
`serve` processes (one per AI client) read the same database file. The
database holds up to a few hundred thousand messages.

The security work is solid. The API only listens on loopback (your own
machine, never the network). The token is compared in constant time (so
timing can't leak it), files can only be sent from the media folder,
symlinks are resolved before that check, and downloaded file names are
cleaned. Message text is also marked as untrusted before the model sees it.
Nothing to fix there. The findings are about the stored data.

## Must fix

1. **Storing a message again leaves junk in the search index**
   (`crates/store/src/write.rs:125`)
   - **What this is:** Each message is saved with `INSERT OR REPLACE`.
     `messages_fts` is the full-text search index. Triggers keep it in step
     with the `messages` table.
   - **Problem:** When REPLACE removes the old row, SQLite does not fire the
     delete trigger unless `recursive_triggers` is on, and it is off. So the
     old index entry stays behind. Tested with the repo's own schema: after
     one message was stored twice, the index's integrity check failed with
     `database disk image is malformed`. This happens often, because history
     sync sends messages the bridge has already stored. The full rebuild on
     every bridge start hides it until the next restart. Each REPLACE also
     gives the row a new `rowid` (SQLite's internal row number), and the
     paging cursor uses that number.
   - **Fix:** Use an upsert: `INSERT … ON CONFLICT(id, chat_jid) DO UPDATE
     SET …`. That fires the existing update trigger and keeps the rowid. Add
     one test: store a message twice, then run the FTS `integrity-check`.
   - **If we skip it:** The index fills with dead entries between restarts.
     FTS5's docs warn that an index that disagrees with its table can give
     wrong matches or "malformed" errors.

2. **A chat's "last active" time can go backwards**
   (`crates/store/src/write.rs:108-111`)
   - **What this is:** `store_chat` saves a chat's name and the time of its
     last message. `list_chats` sorts by that time.
   - **Problem:** The update always overwrites the time. History sync arrives
     in chunks, and later chunks often hold older messages. Say a chat gets a
     live message at 10:05, then a history chunk whose newest message is from
     last week. The chat's time drops to last week, and it sinks in
     `list_chats`.
   - **Fix:** Keep the later of the two times, compared with `julianday`.
     Test with an older time after a newer one.
   - **If we skip it:** Busy chats show up as old, and the model misses them
     when asked "what's new".

3. **`list_messages` can show context from the wrong chat**
   (`crates/mcp/src/read_tools.rs:111`, `crates/store/src/lib.rs:435`)
   - **What this is:** For each matching message, `list_messages` also
     fetches the messages around it ("context").
   - **Problem:** `message_context` looks the message up by ID only. IDs are
     only unique within a chat: the key is `(id, chat_jid)`. With ID `X` in
     both `a@g.us` and `b@g.us`, `list_messages(chat_jid="b@g.us")` can return
     `a@g.us`'s message and its neighbours instead.
   - **Fix:** Give `message_context` an optional `chat_jid`; `list_messages`
     passes the message's chat. The `get_message_context` tool stays as it is.
   - **If we skip it:** Rarely, the model quotes messages from a different
     conversation as if they belonged to this one.

## Nice to have

4. **History sync saves every message in its own transaction**
   (`crates/bridge/src/run.rs:797-805`)
   - **What this is:** A history chunk can hold thousands of messages, and
     each one is written as a separate commit.
   - **Problem:** That's many small commits instead of one per chunk. It's
     slower on the first link of a big account, and `serve` can read a
     half-stored chunk.
   - **Fix:** Wrap each chunk's writes in one transaction.
   - **If we skip it:** The first sync is slower. Nothing breaks.

5. **The whole search index is rebuilt on every bridge start**
   (`crates/store/src/write.rs:299`)
   - **What this is:** `migrate` runs the FTS5 `'rebuild'` command every time.
   - **Problem:** It re-reads every message, so bridge start-up gets slower as
     history grows. Once finding 1 is fixed, the rebuild is only needed when
     the triggers were missing (an old Go-bridge database).
   - **Fix:** Only rebuild when the `messages_ai` trigger did not exist before
     the FTS schema ran.
   - **If we skip it:** Restarts take a few extra seconds on a large store.

6. **`Db::open` is never called** (`crates/store/src/lib.rs:229-231`)
   - **What this is:** A public constructor that wraps `open_shared`.
   - **Problem:** Nothing calls it; everything uses `open_shared` through the
     connection pool.
   - **Fix:** Delete it.
   - **If we skip it:** Four lines nobody uses.

**Verdict:** Healthy and carefully built. Fix 1 first (it's the root cause,
and it makes 5 safe), then 2.

**Lean:** about -4 lines possible, plus the rebuild line after fix 5; no
dependencies to remove.

**Not checked:** the `whatsapp-rust` library itself, `convert.rs` (how each
message type becomes text), config parsing in detail, the logging crate, the
Linux and Windows parts of `service.rs`, the Python parity harness (not run),
and the CI workflows. `cargo test --workspace` passed.
