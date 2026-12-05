# Contact name resolution

`whatsapp.py` opens `MESSAGES_DB_PATH` and its sibling `whatsapp.db` with SQLite
URI `mode=ro`. The auxiliary store is optional: missing, unreadable, incompatible,
or ambiguous multi-device stores leave existing chat names available. Missing
stores are never created. No schema migrations, name backfills, or bridge changes
are required.

Each public read builds a fresh contact/mapping snapshot, exposed to its messages
query as `resolved_name(jid, original)` and `resolved_phone(jid)` SQLite functions.
Name filtering and ordering therefore run **before** the existing SQL limits and
page offsets. `search_contacts` retains its existing 50-result cap and chat-backed
contact inventory; this does not add contacts without chats to search results.

Resolution rules:

- Group (`@g.us`) names are unchanged.
- Exact `@lid` identities map through `whatsmeow_lid_map.lid` / `.pn` (bare numeric
  strings) to the phone's `@s.whatsapp.net` contact.
- Priority: mapped phone FullName, direct FullName, mapped FirstName, direct
  FirstName, existing human chat name, mapped/direct BusinessName, then
  mapped/direct PushName. Only fields actually present in the schema are read.
- Numeric/identifier placeholders do not suppress better human names. Chosen names
  are returned verbatim, including emoji and whitespace; first names are never
  fabricated or extracted from full names.
- Contact `jid` always remains the actual chat/action JID. For mapped LIDs,
  `phone_number` contains the mapped PN. Without a mapping it keeps the legacy
  user part of the LID; **that value is not a recovered phone number**.
- Sender display supports the bridge's bare numeric `Message.sender` by checking
  exact phone/LID JIDs, not identifier substring guesses. Direct-chat phone lookup
  also uses exact identities, including mapped LIDs.

## Device isolation

Names are selected with `WHERE our_jid = ?`. With `whatsmeow_device`, exactly one
registered device must be present. Without that older schema table, exactly one
nonempty contact owner is required. Multi-device/unknown-owner stores fail closed
for auxiliary names and mappings rather than guessing which device the bridge's
unordered `GetFirstDevice()` selected. The current LID map is global; scoped
variants with `our_jid` are constrained to the same owner. Resolving genuinely
multi-device deployments would require an explicit bridge/device association,
which this patch intentionally does not invent.

## Tests

From the repository root:

```sh
whatsapp-mcp-server/.venv/bin/python -m unittest discover -s whatsapp-mcp-server/tests -v
```

Tests use synthetic temporary SQLite stores exclusively. Coverage includes saved
phone names outranking LID profiles, fresh numeric-name resolution, available-field
fallbacks, groups, owner isolation, missing/old/corrupt/unreadable stores, filtering
and ordering before pagination/caps, exact sender matching, message paths, and
`include_last_message=False` in both chat reads. Read-only enforcement is checked
by rejected write attempts against **temporary** databases, unchanged database
hashes, and absence of newly created store files.
