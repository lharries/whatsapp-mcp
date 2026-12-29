# Changelog

## Unreleased

- **`whatsapp-rust` at `36fbb7fd`** ([#199](https://github.com/erwinvaneijk/whatsapp-mcp/issues/199)):
  the bridge builds against the library's new types for media keys and file
  digests. The library also tells your own messages apart by phone number and
  LID separately, and respects restricted groups when sending. Restart the
  bridge after updating. Its first start adds a table to `session.db`; back up
  the store first if you may want to go back to an older version.

## 1.7.1

A new version of the WhatsApp library. Restart the bridge to run it. Its first
start upgrades `session.db`: back up the store first if you may want to go back.

- **`whatsapp-rust` 0.9.0** (pinned at `8574c261`): fixes for sending to groups
  while their members change, for stale connections and for retried messages; see
  the [release notes](https://github.com/oxidezap/whatsapp-rust/releases/tag/v0.9.0).
  Restart the bridge after updating. The first start upgrades `session.db` in the
  store; back up the store first if you may want to go back to an older version.
- **Plugin 1.7.1**: the plugin downloads the 1.7.1 binaries (pinned checksums
  updated with `scripts/bump-plugin.sh`). After `claude plugin update`, start
  a new session and run `whatsapp-mcp service install` to restart the bridge
  on it.

## 1.7.0

Security fixes from two reports and the rest of the audit, in place of a
1.6.2. Restart the bridge to run them. **If your store is still in
`whatsapp-bridge/store` in the folder you start from**, set `store_dir`
first (see below). Contact names that the contact chose themselves now start
with `~`.

- **Signed requests and slow bodies**: the bridge checks a signed request's
  time again once its body has arrived, and drops a nonce from its list only
  when no request can still use it. A request whose body comes after the
  one-minute window is refused, and is never accepted twice.
- **Nested copies of the tag**: a copy of the `<message_content>` tag inside
  another, unclosed copy is neutralised too, in message text and in names.
- **Limits on the bridge's connections** ([#161](https://github.com/erwinvaneijk/whatsapp-mcp/issues/161)):
  the bridge serves at most 64 connections at once, closes one that has not
  sent a request's head within 10 seconds, and answers 408 when a body has not
  arrived within 30 seconds, so a local program cannot hold the API busy
  without the token.
- **No store in the current folder** ([#166](https://github.com/erwinvaneijk/whatsapp-mcp/issues/166)):
  the store folder from before 1.2, `whatsapp-bridge/store` in the folder a
  command starts in, is no longer used, as anyone who can write to that folder
  could put a store there. **If your store is still there**, set `store_dir` in
  the configuration file to its absolute path; a warning names it while the
  default store folder is empty. Without a home folder, `store_dir` or
  `--store` is now required.
- **Messages that are not stored are not logged as stored** ([#182](https://github.com/erwinvaneijk/whatsapp-mcp/issues/182)):
  a message that reuses the ID of a stored message from another sender was
  refused, but still logged as stored and counted in the history sync's
  summary. It now gets a warning, and the summary counts only stored messages.
  A group message stored live and sent again in a history sync is no longer
  taken for another sender's: senders are compared by their user part.
- **Push names start with ~** ([#164](https://github.com/erwinvaneijk/whatsapp-mcp/issues/164)):
  a name that a contact chose themselves (a push or business name), shown
  because the user saved no name for them, now starts with `~`, as WhatsApp
  shows it, so it cannot pass for a saved contact's name. The server's
  instructions say so.
- **Plugin 1.7.0**: the plugin downloads the 1.7.0 binaries (pinned checksums
  updated with `scripts/bump-plugin.sh`). After `claude plugin update`, start
  a new session and run `whatsapp-mcp service install` to restart the bridge
  on it.

## 1.6.1

Not published: its release could not be built. Its changes are in 1.7.0.

Security fixes for alerts, `download_media`, logs and the CI workflows, from
the rest of the audit. No change to the bridge API: restart the bridge to run
the new alerts.

- **More complete security alerts** ([#155](https://github.com/erwinvaneijk/whatsapp-mcp/issues/155),
  [#156](https://github.com/erwinvaneijk/whatsapp-mcp/issues/156)): the bridge
  also alerts on the `<message_content>` tag in a message ID or reply ID, in a
  group subject, and in the history sync, with at most one alert per chunk.
- **Alerts name IDs only** ([#154](https://github.com/erwinvaneijk/whatsapp-mcp/issues/154),
  [#162](https://github.com/erwinvaneijk/whatsapp-mcp/issues/162)): a message
  ID or chat that someone else chose is shown as `(an ID with other
  characters)` when it is not a plain ID, so it cannot add words or lines to the
  alert sent to your own number.
- **`download_media` output and logs** ([#157](https://github.com/erwinvaneijk/whatsapp-mcp/issues/157),
  [#158](https://github.com/erwinvaneijk/whatsapp-mcp/issues/158)): a copy of
  the `<message_content>` tag in the sender's file name is neutralised in
  `file_path`, as in other text from others, and `whatsapp-mcp serve` no longer
  logs the file path or the bridge's error text, which can hold the file name;
  the bridge logs those with `log_content`.
- **Invisible characters** ([#163](https://github.com/erwinvaneijk/whatsapp-mcp/issues/163),
  [#165](https://github.com/erwinvaneijk/whatsapp-mcp/issues/165)): the logs
  turn the Unicode line and paragraph separators into spaces and drop the bidi
  controls, so text from others cannot fake or reorder log lines in a viewer
  that honours them. A copy of the `<message_content>` tag with a joiner, a
  variation selector or a combining mark in it or after its name now counts as
  the tag too.
- **Plugin 1.6.0**: the plugin downloads the 1.6.0 binaries (pinned checksums
  updated with `scripts/bump-plugin.sh`), with the security fixes of 1.6.0.
  After `claude plugin update`, start a new session and run `whatsapp-mcp
  service install` to restart the bridge on it: the new MCP server signs its
  requests, and a bridge on the old binary refuses them.

## 1.6.0

Security fixes from an audit and from a reported advisory. The MCP server now
signs its requests to the bridge, so **restart the bridge** after updating.

- **The MCP server no longer sends the bridge token**: it signs each request to
  the bridge with it instead (`X-Bridge-Signature`: HMAC-SHA256 of the method,
  path, body, a time and a one-time nonce). The bridge accepts a signature once
  and only within a minute of its clock, and still accepts `X-Bridge-Token` from
  other callers such as `curl`. **Restart the bridge** (`whatsapp-mcp service
  install`) after updating: a new `serve` cannot reach a bridge that still runs
  the old binary.
- **Downloads in a folder per message**: `download_media` saves each file in
  `<store>/<chat>/<message>/`, with the message ID in hex, instead of in the chat
  folder. A file is only ever found for the message it belongs to, also on file
  systems that ignore case. Files downloaded before stay where they are; asking
  for them again downloads them into the new folder.
- **Safer download names on Windows**: a sender's file name no longer keeps
  characters that Windows reads as a drive or a stream (`:`), the other
  characters Windows does not allow, trailing dots and spaces, or a device name
  such as `NUL` or `COM1`.
- **Message and reply IDs on one line**: the read tools put IDs, which another
  person's client chooses, through the same cleaning as names.
- **A message ID cannot replace another sender's message**: a message that
  reuses the ID of a stored message from someone else in the same chat no longer
  overwrites it.
- **Files to send are read from the file that was checked**: the bridge and
  the voice note conversion open a file once and check where the open file
  lies, so a link changed after the check cannot point them outside the media
  folder (not yet on Windows, where the path is checked after opening).
  ffmpeg now reads the file from its input, may only open plain files, and
  only accepts audio formats, so a playlist cannot make it read other files.
- **Harder to fake the end of a message** ([#152](https://github.com/erwinvaneijk/whatsapp-mcp/issues/152)).
  Text from others is now wrapped in a tag with a random part per run of
  `whatsapp-mcp serve`, such as `<message_content-3f9a0c1d2e4b5a67>`, named in
  the tool descriptions and server instructions, so a message cannot close it.
  Copies of the tag are now also neutralised in chat, contact, sender and group
  names, which anyone can choose, and lookalike spellings count as the tag
  (fullwidth letters, other angle brackets, invisible characters in between).
  The bridge alerts on the tag in a file name or the sender's name too.
- **Downloads appear whole and are never overwritten**: a download is written
  to a private temporary file of its own and then published under its name in
  one step, so two downloads of the same file at once cannot mix, and the first
  complete one stays. A file a sender named like a download in progress
  (`.wa-part.…`) is saved with `_` for its first dot. Reported and fixed by
  @henryabra.

- **Plugin 1.5.0**: the plugin downloads the 1.5.0 binaries (pinned checksums
  updated with `scripts/bump-plugin.sh`), with `get_activity_report` and the
  security alerts on prompt injection attempts. After `claude plugin update`,
  start a new session and run `whatsapp-mcp service install` to restart the bridge
  on it; the alerts and the `mcp_*` counts need the new bridge.

## 1.5.0

An activity report for dashboards and monitoring, and security alerts on prompt
injection attempts.

### What you need to do

Replace the binary (from the release, or `cargo build --release`) and restart the
bridge (`whatsapp-mcp service install`). The security alerts and the counts of what
the MCP server had the bridge do (`mcp_sends` and the like in `get_activity_report`)
need the new bridge; those counts start at the restart. To get alerts on your phone
too, set `alert_to_self: yes` (see [Alerts on injection attempts](README.md#alerts-on-injection-attempts)).

### All changes

- **Activity report** ([#141](https://github.com/erwinvaneijk/whatsapp-mcp/issues/141)):
  a new read tool, `get_activity_report`, gives messages sent and received after
  a given time (and optionally before one), in total, per hour, day or week, and
  for the most active chats, as structured JSON for dashboards and monitoring.
  It also counts what the MCP server had the bridge do: `mcp_sends`,
  `mcp_reactions`, `mcp_edits` and `mcp_deletes`. For those the bridge now records
  each successful send, reaction, edit and delete in a new `bridge_actions` table
  in `messages.db`; a database from an older bridge reports them as 0. Periods are
  in the bridge's local time.
- **Security alerts on prompt injection attempts** ([#122](https://github.com/erwinvaneijk/whatsapp-mcp/issues/122)).
  The bridge logs a warning starting with `security:` when a live message from
  someone else contains the `<message_content>` tag (an attempt to break out of
  the wrapper that marks message text as data), and when it refuses to send,
  react, edit or delete because the chat is not in `send_allowlist` or full control
  is off. The warning names the message, the sender (by JID, with the phone number
  for a LID), the chat or the action, never the text. The new setting `alert_to_self`
  (`WHATSAPP_ALERT_TO_SELF`), off by default, also sends each alert as a WhatsApp
  message to your own number; it works with full control off, as it only sends to
  you. See [Alerts on injection attempts](README.md#alerts-on-injection-attempts).
- **Plugin 1.4.0**: the plugin downloads the 1.4.0 binaries (pinned checksums
  updated with `scripts/bump-plugin.sh`), with `edit_message`, `delete_message`,
  the message ID from the send tools, and finding messages by either of a contact's
  IDs. After `claude plugin update`, start a new session and run `whatsapp-mcp
  service install` to restart the bridge on it; `edit_message` and `delete_message`
  need the new bridge.
- **`actions/checkout` v7** ([#137](https://github.com/erwinvaneijk/whatsapp-mcp/issues/137))
  in all workflows, in place of v6.

## 1.4.0

Edit and delete sent messages, send tools that return the message ID, and messages
  found by either of a contact's IDs. Also dependency updates for two RustSec advisories.

### What you need to do

Replace the binary (from the release, or `cargo build --release`) and restart the
  bridge (`whatsapp-mcp service install`). `edit_message` and `delete_message`
  need the new bridge.

### All changes

- **Edit and delete sent messages** ([#128](https://github.com/erwinvaneijk/whatsapp-mcp/issues/128),
  from upstream [#405](https://github.com/lharries/whatsapp-mcp/issues/405)). Two
  new send tools, there only with full control on and limited by the send allowlist
  like the others. `edit_message` changes the text of one of your own text messages,
  within the 20 minutes WhatsApp allows; the bridge refuses a later edit, someone
  else's message or a media message before anything is sent, because WhatsApp would
  drop the edit without saying so. `delete_message` deletes a message for everyone:
  your own, or someone else's in a group where you are an admin. The bridge has
  two new endpoints for them, `POST /api/edit` and `POST /api/delete`.
- **A contact's phone number and LID both find a message**: a message sent to a
  phone number can be stored in the contact's LID chat (`…@lid`), and
  `react_to_message` then answered "Message not found in this chat" for the phone
  number's chat ID. Reactions, edits, deletes and `download_media` ([#129](https://github.com/erwinvaneijk/whatsapp-mcp/issues/129))
  now look in both chats. A download lands in the same folder whichever ID is given.
- **The send tools return the sent message's ID**: `send_message`, `send_file`
  and `send_audio_message` answer with `message_id`, so the message can be edited,
  deleted or replied to without looking it up with `list_messages`. `POST /api/send`
  answers with it too.
- **Plugin 1.3.2**: the plugin downloads the 1.3.2 binaries (pinned checksums
  updated with `scripts/bump-plugin.sh`), with the group send fix ([#123](https://github.com/erwinvaneijk/whatsapp-mcp/issues/123))
  and the `serde_json` advisory updates. After `claude plugin update`, start a
  new session and run `whatsapp-mcp service install` to restart the bridge on it;
  sending to a group needs the new bridge.
- **`chrono` replaced by `jiff`** ([#59](https://github.com/erwinvaneijk/whatsapp-mcp/issues/59)):
  `chrono` is unmaintained ([RUSTSEC-2026-0543](https://rustsec.org/advisories/RUSTSEC-2026-0543)).
  `rmcp 3.13` makes it optional, and the bridge, store and logging now use `jiff`
  for times, so `chrono` is gone from the build and `cargo deny` no longer ignores
  the advisory. Stored times, tool output and log lines keep their format.
- **`url` 2.5.9** ([#133](https://github.com/erwinvaneijk/whatsapp-mcp/pull/133))
  for [RUSTSEC-2026-0592](https://rustsec.org/advisories/RUSTSEC-2026-0592).
- **Weekly build against the latest whatsapp-rust** ([#83](https://github.com/erwinvaneijk/whatsapp-mcp/issues/83)):
  a scheduled workflow builds and tests against upstream HEAD instead of the pinned
  commit, and opens an issue when that fails, so a protocol change that needs work
  shows early.

## 1.3.2

Sending to groups works again, and dependency updates for three `serde_json` advisories.

### What you need to do

Replace the binary (from the release, or `cargo build --release`) and restart the
bridge (`whatsapp-mcp service install`). Until then, every send to a group fails
with `400 bad-request`.

### All changes

- **Sending to a group works again** ([#123](https://github.com/erwinvaneijk/whatsapp-mcp/issues/123)).
  Since 2026-12-07 WhatsApp's servers refuse the request whatsapp-rust made to learn
  a group member's identity key (a pre-key fetch for the member's primary device),
  and one refused member failed the whole send with `400 bad-request`.
  `whatsapp-rust 0.8` (pinned at `29ac459e`) asks for the identity key with the
  identity IQ, as WhatsApp Web does ([oxidezap/whatsapp-rust#2234](https://github.com/oxidezap/whatsapp-rust/pull/2234)),
  and no longer leaves out members whose lookup is still refused ([#2251](https://github.com/oxidezap/whatsapp-rust/pull/2251)).
  The bridge follows two API changes in 0.8: message timestamps and media retry
  results. Restart the bridge after updating.
- **Dependency updates for `serde_json` and `serde`**: `serde_json` 1.0.157 fixes
  three advisories: [RUSTSEC-2026-0649](https://rustsec.org/advisories/RUSTSEC-2026-0649)
  (deserializing `RawValue` from a `Map` skipped JSON validation), [RUSTSEC-2026-0650](https://rustsec.org/advisories/RUSTSEC-2026-0650)
  (parsing a `Value` from untrusted input could overflow the stack) and [RUSTSEC-2026-0659](https://rustsec.org/advisories/RUSTSEC-2026-0659)
  (a `bool` map key could produce a non-UTF-8 error message). `serde`, `serde_core`
  and `serde_derive` 1.0.230 replace 1.0.229, which was yanked. The crates' version
  requirements now ask for at least these versions.
- **Plugin 1.3.1**: the plugin downloads the 1.3.1 binaries (pinned checksums updated
  with `scripts/bump-plugin.sh`), with the audit fixes and dependency updates.
  After `claude plugin update`, start a new session and run `whatsapp-mcp service
  install` to restart the bridge on it.

## 1.3.1

Fixes from the repository audit, mostly in how the bridge stores messages, and
dependency updates for three security advisories.

### What you need to do

Replace the binary (from the release, or `cargo build --release`) and restart the
bridge (`whatsapp-mcp service install`). On a large store, the first start takes
a few seconds longer while the search index is rebuilt once.

### All changes

- **Dependency updates** ([#117](https://github.com/erwinvaneijk/whatsapp-mcp/pull/117)): `cookie` 0.18.3
  (private cookie nonces could repeat in processes that fork), `curve25519-dalek`
  5.1.0 ([RUSTSEC-2026-0620](https://rustsec.org/advisories/RUSTSEC-2026-0620),
  wrong results on the AVX-512 backend, which these builds do not use), and
  `pin-project-lite` 0.2.19 (0.2.17 was yanked).
- **Plugin 1.3.0**: the plugin downloads the 1.3.0 binaries (pinned checksums
  updated with `scripts/bump-plugin.sh`), with `get_group_info` and cursor paging.
  After `claude plugin update`, start a new session and run `whatsapp-mcp service
  install` to restart the bridge on it; `get_group_info` needs the new bridge.
- **Search index stays correct when a message is stored again** ([audit](docs/audit-report.md),
  finding 1). The bridge stored messages with `INSERT OR REPLACE`, which deletes
  the old row without firing the full-text index's delete trigger, so every message
  stored again (history sync re-sends many) left a stale entry in `messages_fts`,
  and the message got a new rowid. Messages are now updated in place: the index
  follows, and the rowid that paging cursors use stays the same.
- **No full search index rebuild on every bridge start** (finding 5). The index
  is rebuilt only when its triggers were missing (a Go bridge without FTS5 ran),
  and once for a database from an older bridge, to clear its stale entries;
  `PRAGMA user_version` records that this was done. On a large store, the first
  start after the update takes a few seconds longer.
- **History sync stores each chunk in one transaction** (finding 4): one commit
  per chunk instead of one per message, and `serve` never reads half a chunk.
- **`list_messages` takes context from the match's own chat** (finding 3). A
  message ID is unique only within a chat; the context was looked up by ID alone,
  so with the same ID in two chats it could show the other chat's messages.
- **A chat's last activity no longer moves back in time** (finding 2). A history
  chunk with older messages replaced the chat's `last_message_time`, so an active
  chat sank in `list_chats`. The later of the two times is now kept, compared as
  moments rather than as text with different UTC offsets.
- Removed the unused `Db::open` from the store crate (finding 6).

## 1.3.0

Three new read tools and cursor paging. `get_group_info` gives a group's members
  and admins; it is the first read tool that asks WhatsApp, through the bridge.
  `list_media` and `list_recent_activity` read `messages.db`. The paged read
  tools take a `cursor` that does not shift when new messages arrive.

### What you need to do

Replace the binary (from the release, or `cargo build --release`) and restart the
bridge (`whatsapp-mcp service install`). `get_group_info` needs the new bridge:
an older one answers `404` to `/api/group`. Nothing else changes for existing
setups: `page` still works as before.

The plugin still downloads the 1.2.0 binary right after this release; a plugin
update to 1.3.0 follows once these binaries are published ([Releasing](docs/releasing.md)).

### Known limits

- `get_group_info` only works while the bridge is running and connected; the other
  read tools still work without it.
- The 1.2.0 limits still hold: Windows is beta ([#84](https://github.com/erwinvaneijk/whatsapp-mcp/issues/84)),
  `service` was tested live on macOS only, expired-media retry was not tried live,
  and the plugin evals wait for an API key in CI ([#61](https://github.com/erwinvaneijk/whatsapp-mcp/issues/61)).

### All changes

- **New read tools** ([#85](https://github.com/erwinvaneijk/whatsapp-mcp/issues/85)): `list_media`
  lists messages with media, newest first, optionally in one chat and of one kind
  (`image`, `video`, `audio`, `document`), with the file name and the IDs
  `download_media` needs. `list_recent_activity` lists the chats with messages
  after a given time, most recently active first, with how many messages each got
  and how many came from others. Both mark message text, captions and file names
  as data, and are there in read-only mode too. `get_group_info`, the third tool
  in #85, needs the bridge; see the next change.
- **New read tool `get_group_info`** ([#109](https://github.com/erwinvaneijk/whatsapp-mcp/issues/109)):
  a group's name, description and members, for "who is in the book club?" or "who
  are the admins?". Each member has a role (`member`, `admin`, `superadmin`), `is_me`,
  and a name from the contacts, found by phone number or LID. `messages.db` has
  no members, so the tool asks WhatsApp through the bridge's new
  `POST /api/group`; the bridge must be running, and is allowed to answer with
  `full_control` off, since nothing is sent. The description is wrapped in
  `<message_content>`, and the group and member names are kept on one line.
  Update the bridge too: an older one answers `404` to `/api/group`.
- **Cursor paging** ([#86](https://github.com/erwinvaneijk/whatsapp-mcp/issues/86)):
  `list_messages`, `list_chats`, `get_contact_chats`, `list_media` and
  `list_recent_activity` take a `cursor`. When there is a next page, the result
  has `next_cursor` (in the structured content, and as a last line of text); pass
  it back to get the page right after the last row shown. Unlike `page`, which
  counts rows from the top, it does not shift when new messages arrive between
  calls, so nothing is shown twice or skipped. `page` still works; giving both
  is an error. Rows with the same time or name now have a fixed order (by rowid
  for messages, by JID for chats), so two chats with the same name no longer swap
  places between calls.
- **Plugin 1.2.0**: the plugin downloads the 1.2.0 binaries (pinned checksums
  updated with `scripts/bump-plugin.sh`), and its setup skill knows `bridge_address`
  for when port 8080 is taken. After `claude plugin update`, start a new session
  and run `whatsapp-mcp service install` to restart the bridge on it.

## 1.2.0

Fixes for wrong, repeated or missing results in the read tools, and a faster MCP
  server. The bridge's port can be changed, and without `store_dir` the store
  folder no longer depends on the folder a program starts in. The bridge's local
  API now reads requests strictly.

### What you need to do

Replace the binary (from the release, or `cargo build --release`) and restart the
  bridge (`whatsapp-mcp service install`). Then check:

- **The store folder**, if you have not set `store_dir` (the example configuration
  sets it). Without it, the default store is now `~/.local/share/whatsapp-mcp/store`,
  instead of `whatsapp-bridge/store` in the current folder. A store in the old
  place is still used while the new one is empty, with a warning in the log:
  set `store_dir` to its absolute path, or move it to the new folder.
- **Scripts that call the bridge's API by hand.** Field names must now be exact,
  without unknown or repeated fields; see the first change below. `whatsapp-mcp
  serve` is unaffected.

The plugin still downloads the 1.1.0 binary right after this release; a plugin
update to 1.2.0 follows once these binaries are published ([Releasing](docs/releasing.md)).

### Known limits

- `bridge_address` accepts only addresses on this computer; the API is not meant
  to be reachable from the network.
- The 1.1.0 limits still hold: Windows is beta ([#84](https://github.com/erwinvaneijk/whatsapp-mcp/issues/84)),
  `service` was tested live on macOS only, expired-media retry was not tried live,
  and the plugin evals wait for an API key in CI ([#61](https://github.com/erwinvaneijk/whatsapp-mcp/issues/61)).

### All changes

- **Bridge API reads requests strictly** ([#76](https://github.com/erwinvaneijk/whatsapp-mcp/issues/76)).
  The API (`/api/send`, `/api/react`, `/api/download`) no longer copies the Go
  bridge's JSON handling. A field name in another case, an unknown field, a field
  given twice, `null`, or text after the JSON is now refused with `400 Invalid
  request format:` and the reason. Answers are plain JSON (`<`, `>` and `&` are
  no longer escaped), and an unknown path answers `Not found`. `whatsapp-mcp
  serve` is unaffected; this only matters for scripts that call the API by hand.

- **Plugin 1.1.0**: the plugin downloads the 1.1.0 binaries (pinned checksums
  updated with `scripts/bump-plugin.sh`). After `claude plugin update`, start a
  new session and run `whatsapp-mcp service install` to restart the bridge on it.
- **Sender names from the right chat** ([#66](https://github.com/erwinvaneijk/whatsapp-mcp/issues/66)).
  A message's sender could be shown with the name of another chat whose ID contained
  their number, such as an older group (`<number>-<time>@g.us`) or a longer number.
  Only the sender's own chat is used now.
- **Searches take `%` and `_` literally** ([#67](https://github.com/erwinvaneijk/whatsapp-mcp/issues/67)).
  In `list_chats`, `search_contacts`, and `list_messages` without the full-text
  index, a `_` matched any character and a `%` any text. They now only match themselves.
- **`list_messages` shows each message once** ([#68](https://github.com/erwinvaneijk/whatsapp-mcp/issues/68)).
  With context (the default), matches close together in a chat repeated the messages
  around them: the default call showed 51 lines for 21 messages. Overlapping context
  is now merged, and each stretch of a chat reads oldest to newest; before, the
  messages before a match came newest first.
- **Read tools report database errors** ([#69](https://github.com/erwinvaneijk/whatsapp-mcp/issues/69)).
  When `messages.db` was missing or could not be read, most read tools answered
  with an empty list or `null`, so the model reported "no messages". Every read
  tool now gives an error with the reason; for a missing database it says to
  check that the bridge has run and that `store_dir` is right.
- **Voice notes check the audio, not just the name** ([#70](https://github.com/erwinvaneijk/whatsapp-mcp/issues/70)).
  `send_audio_message` sent any file ending in `.ogg` as it was, also Ogg Vorbis,
  which WhatsApp cannot play as a voice note; and it converted `.OGG` files that
  needed nothing. It now sends a file as it is only when it is Opus in an `.ogg`
  file (any case), and converts anything else with ffmpeg.
- **The bridge's port can be changed** ([#73](https://github.com/erwinvaneijk/whatsapp-mcp/issues/73)).
  New setting `bridge_address` (`WHATSAPP_BRIDGE_ADDRESS`), such as `9090` or
  `127.0.0.1:9090`, for when port 8080 is taken. The bridge listens there, `serve`
  reaches it there without `--bridge-url`, and `service install` checks that port.
  Only addresses on this computer are accepted. Both programs log the address on
  start.
- **The default store folder no longer depends on the current folder** ([#74](https://github.com/erwinvaneijk/whatsapp-mcp/issues/74)).
  Without `store_dir` or `--store`, the store is now `~/.local/share/whatsapp-mcp/store`
  (`$XDG_DATA_HOME/whatsapp-mcp/store` when set; `%LOCALAPPDATA%\whatsapp-mcp\store`
  on Windows), instead of `whatsapp-bridge/store` in whatever folder a program starts
  in. A store in the old place is still used, with a warning, while the new folder
  is empty: set `store_dir` to it to keep using it, or move it to the new folder.
- **Messages name settings as they appear in the configuration file** ([#75](https://github.com/erwinvaneijk/whatsapp-mcp/issues/75)).
  Errors and refusals named only the environment variable ("not in
  WHATSAPP_SEND_ALLOWLIST", "inside WHATSAPP_MEDIA_DIR"), or used several wordings.
  They now all give the setting's name and its environment variable, such as
  `media_dir (WHATSAPP_MEDIA_DIR)`.
- **Faster read tools** ([#71](https://github.com/erwinvaneijk/whatsapp-mcp/issues/71), [#72](https://github.com/erwinvaneijk/whatsapp-mcp/issues/72)).
  `serve` keeps its database connections and the contact names between tool calls,
  instead of opening the database and loading every name for each call, and checks
  the schema only when it has changed. With 5,000 contacts a call went from about
  3.8 ms to 0.1 ms. New names show up within 30 seconds, and a `messages.db` deleted
  and created again is noticed.
- **Documentation and tests** ([#77](https://github.com/erwinvaneijk/whatsapp-mcp/issues/77)
  to [#82](https://github.com/erwinvaneijk/whatsapp-mcp/issues/82),
  [#87](https://github.com/erwinvaneijk/whatsapp-mcp/issues/87)).
  The README's tool list, architecture, media and linking sections are rewritten
  for 1.x, and its history and branch workflow moved to [docs/history.md](docs/history.md)
  and [docs/branches.md](docs/branches.md); the 1.0 plans are in [docs/archive](docs/archive/rust-1.0/plan.md).
  Code comments describe the code instead of the Python and Go originals. New Rust tests cover the read tools and the bridge's
  handling of WhatsApp events, and CI runs on every kind of branch.

## 1.1.0

whatsapp-mcp is now also a Claude Code plugin: `claude plugin install whatsapp-mcp
--marketplace erwinvaneijk/whatsapp-mcp` installs the MCP server, and its
`whatsapp-setup` skill walks through linking and the bridge service. Read-only
unless you turn on Full control in the plugin's settings. Also: `serve` no longer
ends every session with a panic.

### What you need to do

Nothing, if you run `whatsapp-mcp` yourself: replace the binary (from the release,
or `cargo build --release`) and restart the bridge (`whatsapp-mcp service install`).
The configuration, store and tools are unchanged.

To use the plugin, see [Install as a Claude Code plugin](README.md#install-as-a-claude-code-plugin).
Right after this release the plugin still downloads the 1.0.0 binary; a plugin
update to 1.1.0 follows once these binaries are published ([Releasing](docs/releasing.md)).

### Known limits

- **The setup skill** was not yet tried live on a clean macOS or Linux user account;
  the plugin itself was installed and checked under a throwaway home folder.
- **Plugin evals** pass locally; in CI they wait for an API key ([#61](https://github.com/erwinvaneijk/whatsapp-mcp/issues/61)).
- The 1.0.0 limits still hold: Windows is beta, `service` was tested live on macOS
  only, and expired-media retry was not tried live.

### All changes

- **Plugin releases** ([plugin plan](docs/plugin/plan.md), step 6): [Releasing](docs/releasing.md)
  describes a release, binaries first and then the plugin; `scripts/bump-plugin.sh
  X.Y.Z` points the plugin at a published release (version, launcher, pinned checksums),
  and CI checks that the plugin and its launcher name the same version. The plugin
  README says how to update, bridge included.
- **Plugin evals** ([plugin plan](docs/plugin/plan.md), step 5): [`plugin/evals/`](plugin/evals/README.md)
  checks, with mocked WhatsApp tools, that Claude says it can't send without full
  control, doesn't act on instructions in a message, and asks `list_messages` for
  a time window. CI runs them when the `ANTHROPIC_API_KEY` secret is set.
- **Dependency check**: `cargo deny` ignores [RUSTSEC-2026-0543](https://rustsec.org/advisories/RUSTSEC-2026-0543)
  (`chrono` unmaintained, not a vulnerability), since rmcp, schemars and whatsapp-rust
  need it; [#59](https://github.com/erwinvaneijk/whatsapp-mcp/issues/59) tracks
  moving off it.
- **`serve` no longer panics when the session ends**: the MCP server ended every
  session with a panic ("timers are disabled") when Claude Code closed its input,
  since 0.9.
- **Plugin marketplace** ([plugin plan](docs/plugin/plan.md), step 4): this
  repository is the `erwinvaneijk` marketplace. Install with `claude plugin install
  whatsapp-mcp --marketplace erwinvaneijk/whatsapp-mcp`; see [Install as a Claude
  Code plugin](README.md#install-as-a-claude-code-plugin).
- **Plugin setup skill** ([plugin plan](docs/plugin/plan.md), step 3): `whatsapp-setup`
  walks through the configuration file (with a fresh token it never shows), linking
  in the user's terminal, `service install`, and checking that the tools answer;
  also turning on sending and removing it.
- **Claude Code plugin** ([plugin plan](docs/plugin/plan.md), step 2): [`plugin/`](plugin/README.md)
  runs `whatsapp-mcp serve` in Claude Code. Its launcher downloads the release binary,
  checks it against pinned checksums and runs it; read-only unless the plugin's Full
  control setting is on. Installing it from a marketplace comes in step 4.

## 1.0.0

`whatsapp-mcp` is now one program: `whatsapp-mcp bridge` replaces the Go bridge,
next to `whatsapp-mcp serve` from 0.9. There are release binaries for macOS
(arm64, x86_64), Linux (x86_64, arm64) and Windows (x86_64, beta), with
`SHA256SUMS`. Nothing is sent unless you turn on full control.

### What you need to do

Follow [Upgrading to 1.0](docs/upgrading-to-1.0.md). In short:

1. Stop the Go bridge, and back up the store folder.
2. Get the 1.0 program from the release, or build it with `cargo build --release`.
3. Set `store_dir` in the configuration file to your store folder.
4. Link WhatsApp again, once: `whatsapp-mcp link`. Your messages in `messages.db`
   stay.
5. Run the bridge: `whatsapp-mcp service install` (macOS, Linux), or
   `whatsapp-mcp bridge` in a terminal.
6. **To keep sending**, set `full_control: yes`. Without it, the model can read
   and search but not send.

### What stays the same

The MCP tools, their names, parameters and output; the configuration file and its
   settings (`read_only` still works until 2.0, with a warning); `messages.db` and
   its schema; the bridge's local API.

### Known limits

- **Windows is beta:** built and tested in CI, not yet tried with WhatsApp.
   `whatsapp-mcp service` is for macOS and Linux; on Windows the README shows a
   scheduled task.
- **`whatsapp-mcp service`** was tested live on macOS; on Linux only by its tests.
- **Expired media:** asking the sender's phone to upload media again (check 19,
   score sheet W17) is built and tested, but was not tried live.
- **Linking again:** the Go bridge's link (`whatsapp.db`) can't be carried over.

### All changes

- **`store_dir` setting** ([#50](https://github.com/erwinvaneijk/whatsapp-mcp/issues/50)):
   the store folder can be set in the configuration file (or `WHATSAPP_STORE_DIR`),
   absolute or starting with `~/`. `bridge`, `serve`, `link` and `service install`
   use it, so `--store` can be left out, also from the MCP client's configuration;
   `--store` still overrides it. The startup log says where the store folder comes
   from.
- **README:** "About this fork" is now [This server's origin story](docs/history.md),
   and the example screenshot shows the Rust server (names changed).
- **`whatsapp-mcp link` and `whatsapp-mcp service`** ([#45](https://github.com/erwinvaneijk/whatsapp-mcp/issues/45)):
   `link` (or `login`) links WhatsApp in a terminal, stores the history sync and
   stops. `service install` runs the bridge as a user service that starts at login
   (launchd on macOS, systemd on Linux), for a linked store; `service status` and
   `service uninstall` go with it. On Windows the README explains a scheduled task.
   `bridge` without a link and without a terminal now stops and says to run `link`
   first, instead of logging a QR code nobody sees.
- **Read-only by default** ([#44](https://github.com/erwinvaneijk/whatsapp-mcp/issues/44)).
   **Changes behaviour:** nothing is sent unless `full_control` (or `WHATSAPP_FULL_CONTROL`)
   is on. Without it, `serve` leaves out the send tools and the bridge refuses to
   send or react (HTTP 403); reading, searching and downloads keep working. The
   old `read_only` still works until 2.0, with a warning: `read_only: no` turns
   full control on. See [Full control (sending)](README.md#full-control-sending).
- **Code comments after the Go removal:** tests and code no longer point to Go
   files, tests or functions that are gone. Each test says what it checks instead.
- **Windows is beta:** the Windows binary is built and tested in CI, but has not
   been tried with WhatsApp yet. README: the newsletter link left over from upstream
   is gone, and the send allowlist section is now [Control whom the bridge is
   allowed to send to](README.md#control-whom-the-bridge-is-allowed-to-send-to).
- **Security policy for 1.0:** [SECURITY.md](SECURITY.md) covers the latest release
   and `dev-main`, the `whatsapp-mcp` program and its release binaries. New issue
   templates ask for the version and platform, and point security reports to
   private reporting.
- **The Go bridge is removed.** `whatsapp-mcp bridge` replaces it; see [Upgrading
   to 1.0](docs/upgrading-to-1.0.md). Your store folder, `whatsapp-bridge/store`
   by default, stays where it is. To go back to the Go bridge, use `v0.9.0`.
- **README for 1.0:** installation now uses one program, `whatsapp-mcp`,
   downloaded from a release or built with `cargo`, with `bridge` and `serve`;
   Go is no longer mentioned or needed. `main` becomes the branch with the latest
   release.
- **Upgrade guide:** [Upgrading to 1.0](docs/upgrading-to-1.0.md) moves a setup
   from the Go bridge to `whatsapp-mcp bridge`: what stays, what changes, linking
   again, and how to go back.
- **Security: SQLite 3.54.1** in `whatsapp-mcp` and in the Go bridge, for
   [CVE-2026-119375](https://nvd.nist.gov/vuln/detail/CVE-2026-119375): older
   SQLite could return leftover memory when it opened a database together with a
   crafted `-wal` file. The Go bridge also builds with Go 1.27.4 (downloaded by
   `go` when needed), for [GO-2026-6859](https://pkg.go.dev/vuln/GO-2026-6859) in
   `net/http`. Rebuild both programs; nothing else changes.
- **syslog on macOS:** `log_output: syslog` now writes to macOS's unified log
   (subsystem `whatsapp-mcp`; see [Logs](README.md#logs)). Before, macOS accepted
   the lines and dropped them.
- **`whatsapp-mcp bridge`:** the Rust bridge links (QR code or
   `WHATSAPP_PAIR_PHONE`), keeps its session in `store/session.db`, and stores
   incoming messages, history sync, chat and group names, contacts and the LID
   map in `messages.db`. It sends text, replies, mentions, files and voice notes,
   reacts, and downloads media (asking the sender's phone again for expired media),
   with the same local API as the Go bridge. See [phase 5](docs/archive/rust-1.0/phase5.md).
- **Startup log:** `whatsapp-mcp serve` and `whatsapp-mcp bridge` start by logging
   the version, the configuration file, each setting and where its value comes from
   (environment, file or default), and the store folder. `serve` also logs where
   contact names come from and the bridge address; `bridge` logs its session file
   and whether it is linked. The token and the pairing number are only shown as
   set or not set. See [phase 5, step 5](docs/archive/rust-1.0/phase5.md#step-5-startup-log).
- **Logging:** a stored message is logged as `← message stored` (or `→` for sent
   ones), without a second time in brackets; the line already starts with the time.
- **Logging:** every line from `whatsapp-mcp serve` and `whatsapp-mcp bridge` has
   a time, a level and its source. New settings `log_output` (`stderr`, `stdout`,
   `syslog` or a file), `log_format` (`text` or `json`) and `log_level`; see [Logs](README.md#logs).
   **Changes behaviour:** the Rust bridge now logs to stderr instead of stdout by
   default; set `log_output: stdout` to keep the old place. The QR and pairing
   codes always go to the terminal. The Go bridge accepts the new settings in the
   shared file and ignores them.

## 0.9.0

The MCP server is now a Rust program, `whatsapp-mcp serve`, instead of the Python
   server. The Go bridge stays as it is until 1.0. See the [1.0 plan](docs/archive/rust-1.0/plan.md).

### What you need to do

Build the server with `cargo build --release`, and point your MCP client at it:
   see [Upgrading from the Python MCP server](docs/upgrading-to-1.0.md#upgrading-from-the-python-mcp-server).
   Your configuration file, environment variables, `messages.db` and the bridge's
   link with your phone stay as they are. Python and uv are no longer needed;
   building needs Rust (`rustup`) and a C compiler.

### What stays the same

The tools, their names, parameters, descriptions and output, the server instructions,
   the configuration settings and their rules. The [parity harness](parity/README.md)
   checks all of it: 93 recorded cases in seven setups, from time zones and full-text
   search to prompt-injection text.

### What changes

- **Clearer errors** ([details](docs/archive/rust-1.0/interface.md#5-behaviour-that-improves-in-10)):
  - Bad input says what is wrong, such as `'limit' must be 0 or greater, got -1`,
   instead of `Error executing tool list_messages`.
  - A refused or failed send gives the bridge's reason, such as `This chat is not
   in WHATSAPP_SEND_ALLOWLIST, …`, instead of the bridge's raw answer.
  - A failed download includes the reason.
- **Stricter configuration file:** a setting given twice, several YAML documents
   and YAML aliases are errors, with the line number.
- **New options:** `serve --store DIR` names the bridge's store folder, and
   `--bridge-url URL` the bridge's API.
- **Startup warning:** the server warns at startup when there is no `messages.db`
   in the store folder.
