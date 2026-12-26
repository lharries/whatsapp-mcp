# PRD: Padel Match Finder

## Problem
Finding available padel matches requires manually scrolling through 30+ WhatsApp padel group chats, scanning hundreds of messages, mentally filtering by date/time/level, and checking which matches still have open spots. This is tedious and time-sensitive — matches fill up quickly.

## Solution
A single MCP tool call that scans all padel group chats, parses match postings, and returns structured match data filtered by the user's date/time window. Claude then presents matches sorted by relevance (level fit, time, spots available).

## User Story
> "Find me padel matches available this Saturday afternoon"
> "What matches can I join tomorrow evening?"
> "Show me all open padel matches this week between 6pm-10pm"

## Data Sources

### Padel Groups — Complete Inventory (31 groups)

**Tier 1: High-volume match posting groups (scan always)**

These groups have frequent structured match postings with join URLs. They are the primary data source.

| # | Group | JID | Platform(s) | Match Posts |
|---|-------|-----|-------------|-------------|
| 1 | WPA Matches 2.5-3.49 (C+) | `120363022206532129@g.us` | Playtomic | 368 |
| 2 | Level 2.5-4.0 Mid Intermediate | `120363312353058639@g.us` | Prime / Playtomic | 346 |
| 3 | Prime Padel Primeros | `120363294930996829@g.us` | Prime Padel | 328 |
| 4 | Level 2.5 - 3.5 Mid Intermediate | `120363341002907231@g.us` | Playtomic | 205 |
| 5 | Low Silver (2.5 - 2.9) | `120363260873685746@g.us` | Playtomic | 157 |
| 6 | padel co. Community Chat (I) | `120363296152466424@g.us` | Playtomic | 151 |
| 7 | Level 4.0-5.5 High Intermediate | `120363308999196150@g.us` | Prime / Playtomic | 107 |
| 8 | Level 3.5 - 4.5 High Intermediate | `120363360742207258@g.us` | Playtomic | 52 |
| 9 | Low Gold 3.5-3.9 | `120363261464360852@g.us` | Playtomic | 37 |

**Tier 2: Active groups with match postings (scan always)**

| # | Group | JID | Platform(s) |
|---|-------|-----|-------------|
| 10 | The Cage Padel Tribe | `120363280458753212@g.us` | Playtomic / Pop |
| 11 | Level 3.5-3.9 High Intermediate | `120363400861059391@g.us` | Pop Padel |
| 12 | Level 2.5-3.4 Mid Intermediate | `120363418810186587@g.us` | Playtomic / Pop |
| 13 | High Silver (3 - 3.5) | `120363421788593161@g.us` | Playtomic |
| 14 | Padel - Four Seasons | `120363338456357409@g.us` | Playtomic / Pop |

**Tier 3: League/tournament groups (structured schedules, not joinable open matches)**

| # | Group | JID | Format |
|---|-------|-----|--------|
| 15 | Open 2 - Cork | `120363240942698351@g.us` | SNPL league schedule |
| 16 | Open 3 - Aktyva | `120363245131655369@g.us` | SNPL league schedule |
| 17 | Open 4 - ClubMed | `120363334788061405@g.us` | SNPL league schedule |
| 18 | Singapore National Padel League | `120363225794981280@g.us` | Announcements |
| 19 | BRONZE / Levels 1.5-2.5 | `120363280204235617@g.us` | Occasional Playtomic |

**Tier 4: General / announcement groups (no joinable match postings)**

| # | Group | JID |
|---|-------|-----|
| 20 | Prime Padel | `120363275539389150@g.us` |
| 21 | the padel co. | `120363298763945418@g.us` |
| 22 | Pop Padel Singapore | `120363420277062235@g.us` |
| 23 | Pop Tips & Talk! | `120363402479856652@g.us` |
| 24 | padel co. - Juniors | `120363361151092508@g.us` |
| 25 | the padel co. (2nd) | `120363299313362630@g.us` |
| 26 | The Cage Padel Tribe (old) | `120363263879262609@g.us` |
| 27 | Ricochet Padel Community | `120363401842262398@g.us` |
| 28 | Singpadel Padel Club Community | `120363179123935249@g.us` |
| 29 | Padel at Regency | `120363419316768168@g.us` |
| 30 | Padel Dempsey | `120363334965231710@g.us` |
| 31 | Birthday Padel | `120363422787547817@g.us` |

**Scan scope**: Tier 1 + Tier 2 (14 groups) for match finding. Tier 3-4 excluded (league schedules, announcements, inactive).

### Match Posting Formats

**Format 1: Prime Padel (primepadel.bookandgo.app)**
```
*PADEL OPEN MATCH 1.50 - 2.50**

📅 Wed. 04 March 09:30 AM (1hr)
📍 Grand Copthorne Waterfront
- Missing: 2 Players
-  Court 2

- Janina (2.15)
- Marc (2.27)

Click to Join 👇🏼
https://app.primepadel.bookandgo.app/match_info/705862
```

Key fields: level range in title, date+time, duration, venue, "Missing: N Players", confirmed players with ratings, join URL.

Identifying pattern: Contains `PADEL OPEN MATCH` and `primepadel.bookandgo.app` URL.

**Format 2: Playtomic (Cage / Padel Co / Tribe / WPA)**
```
*MATCH IN THE CAGE PADEL TRIBE*

 📅 Friday 06, 5:30 pm (60min)
 📍 Singapore
 📊 Level 2.69 - 3.69
 ✅ Arash Razzaghi (2.94)
 ✅ Jordi Noguera (3.51)
 ⚪ ??
 ⚪ ??
https://app.playtomic.io/t/JwBD5iUn
```

Variants:
- `*MATCH IN THE PADEL CO. - BUGIS*` (venue in title)
- `*MATCH IN THE RACKET CO. - TANJONG PAGAR*` (venue in title)
- `*MATCH IN PRIME DEMPSEY*` (venue in title)
- `*WHO WANTS TO PLAY? MATCH IN WPA DUBAI*` (WPA variant)
- `*MATCH READY IN ...*` (full match variant — all spots taken)

Key fields: venue in title, date+time, duration, location, level range (📊), confirmed (✅) with ratings, open spots (⚪ ??), join URL.

Identifying pattern: Contains `MATCH IN` and `playtomic.io` URL.

**Format 3: Pop Padel (book.pop-padel.com)**
```
Join my Game!🎾

🗓️ Tuesday 03/03
🕓 03:00 PM - 04:30 PM
📍 Pop Padel Redhill, Singapore
ℹ️ RES4A7FA64512

🟢 hanyeol Jang (3.05*)
🟢 Daniel Shen (3.22*)
🟢 Arun S (3.48*)
⚪ ( Open Spot )

🔓 Open
🎯 Level 2.8-4.2

Click Link to join ✅
https://book.pop-padel.com/...
```

Variants:
- "Join my Game!" (new match)
- "This Game just opened up! Looking for players." (reopened)
- "Wednesday morning's game looking for players." (descriptive)

Key fields: date (🗓️), time range (🕓), venue (📍), reservation ID (ℹ️), confirmed players (🟢) with ratings, open spots (⚪ Open Spot), level range (🎯), join URL.

Identifying pattern: Contains `pop-padel` URL OR `( Open Spot )` with `🟢`.

### Key Observations
- Same match is often cross-posted to 2-4 groups simultaneously (deduplicate by join URL)
- Match postings get updated as players join — same URL reposted with different player count. Use the latest posting.
- Three distinct platforms with different URL patterns:
  - `app.primepadel.bookandgo.app/match_info/{id}`
  - `app.playtomic.io/t/{code}` or `app.playtomic.io/matches/{uuid}`
  - `book.pop-padel.com/...`
- Matches with 0 open spots (all ✅/🟢, no ⚪) or "Missing: 0 Players" are full
- Weather updates and announcements use the same groups but have no join URLs — filter by URL presence
- Ratings are sometimes truncated: "Benjamin (2.4" without closing paren
- Pop Padel ratings have trailing asterisk: "3.05*"
- Postings are only valid for future dates — past matches should be excluded

## MCP Tool Design

### New tool: `find_padel_matches`

This is a **data retrieval tool** — it scans messages, parses match postings, and returns structured data. Claude handles presentation and filtering by user preferences.

**Parameters:**
| Param | Type | Default | Description |
|-------|------|---------|-------------|
| `date_from` | `str` (ISO-8601) | required | Start of search window (date only, e.g. "2026-03-07") |
| `date_to` | `str` (ISO-8601) | required | End of search window (date only) |
| `time_from` | `str` (HH:MM) | `"00:00"` | Earliest match start time |
| `time_to` | `str` (HH:MM) | `"23:59"` | Latest match start time |
| `level_min` | `float` | `0.0` | Minimum level filter |
| `level_max` | `float` | `10.0` | Maximum level filter |
| `only_available` | `bool` | `True` | Only return matches with open spots |

**Returns:** List of match objects:
```json
[
  {
    "date": "2026-03-07",
    "time": "10:00",
    "duration_minutes": 90,
    "venue": "Prime Dempsey",
    "level_min": 2.83,
    "level_max": 3.83,
    "total_spots": 4,
    "open_spots": 1,
    "confirmed_players": [
      {"name": "Ivan Z", "rating": 3.0},
      {"name": "Tin Vlasic", "rating": 3.2},
      {"name": "Marco H", "rating": 3.3}
    ],
    "join_url": "https://app.playtomic.io/t/Y9WHEjgc",
    "source_group": "Level 2.5-4.0 Mid Intermediate",
    "posted_at": "2026-03-03T10:20:59+08:00",
    "platform": "playtomic"
  }
]
```

### Implementation

**Step 1: Identify padel group JIDs**
Hardcode the 14 Tier 1+2 group JIDs. These are the groups that have joinable match postings.

**Step 2: Query recent messages**
Query messages from these groups posted in the last 7 days that contain a join URL (`playtomic.io`, `primepadel.bookandgo.app`, or `pop-padel`). This filters out non-match messages at the SQL level.

**Step 3: Parse match postings**
Use regex patterns to extract structured data from all three formats:

- **Prime Padel**: `PADEL OPEN MATCH (\d+\.?\d*)\s*-\s*(\d+\.?\d*)`, date from `📅`, `Missing: (\d+) Players`, player list, `primepadel.bookandgo.app/match_info/(\d+)`
- **Playtomic**: `MATCH IN (.+)\*`, date from `📅`, `📊 Level (\d+\.?\d*)\s*-\s*(\d+\.?\d*)`, count ⚪ for open spots, count ✅ for confirmed, `playtomic.io/t/(\w+)` or `playtomic.io/matches/(uuid)`
- **Pop Padel**: date from `🗓️`, time from `🕓`, venue from `📍`, `🎯 Level (\d+\.?\d*)\s*-\s*(\d+\.?\d*)`, count ⚪ for open spots, count 🟢 for confirmed, `pop-padel` URL

**Step 4: Deduplicate**
Group by join URL, keep the most recent posting per URL (latest player/spot data).

**Step 5: Filter**
Apply date/time/level/availability filters from parameters. Exclude matches whose date+time is in the past.

**Step 6: Return structured data**
Return the parsed, deduped, filtered list sorted by match datetime for Claude to present.

### Where to implement

- **`whatsapp-mcp-server/whatsapp.py`**: New `find_padel_matches()` function with SQL query + regex parsing logic
- **`whatsapp-mcp-server/main.py`**: New `@mcp.tool()` exposing the function

This follows the existing architecture — the MCP server handles data retrieval and structured extraction, Claude handles presentation and user interaction.

## Edge Cases

1. **Date parsing ambiguity**: "Friday 06" without year — resolve relative to `date_from`/`date_to` window
2. **Truncated ratings**: "Benjamin (2.4" without closing paren — parse float before any non-digit/non-dot character
3. **Pop Padel asterisk ratings**: "3.05*" — strip trailing asterisk before parsing
4. **Cross-posted matches**: Same match in 3+ groups — deduplicate by URL, keep most recent
5. **Updated postings**: Match posted with 3 open spots, then reposted with 1 — use latest by `posted_at`
6. **Full matches**: Still return them if `only_available=False` (useful for "show me what's happening Saturday")
7. **Weather cancellations**: Weather updates from Prime Padel / Padel Co are NOT match postings — excluded by requiring join URL
8. **Past matches**: Exclude matches whose date+time < now, even if posted recently
9. **MATCH READY**: Playtomic uses "MATCH READY" instead of "MATCH IN" when full — still parse but mark 0 open spots
10. **Pop Padel time ranges**: "03:00 PM - 04:30 PM" gives both start time and duration (derive duration from range)
11. **WPA variant**: "WHO WANTS TO PLAY? MATCH IN WPA DUBAI" — same Playtomic format but with extra prefix text
12. **Missing level info**: Some Playtomic postings omit 📊 Level line — return null for level_min/level_max

## Group Discovery

### Problem
New padel groups get created and the user joins new ones over time. The hardcoded group list will go stale.

### New tool: `discover_padel_groups`

Scans ALL group chats for match posting patterns to find new padel groups not yet in the known list.

**How it works:**
1. Query all `@g.us` chats
2. Search recent messages (last 30 days) for match posting signatures:
   - URLs: `playtomic.io`, `primepadel.bookandgo.app`, `pop-padel`
   - Format markers: `PADEL OPEN MATCH`, `MATCH IN`, `Missing: N Players`, `( Open Spot )`, `🟢`/`⚪`/`✅` player slots
3. Count match postings per group
4. Return groups with match postings, flagging which are already in the known list and which are new

**Parameters:**
| Param | Type | Default | Description |
|-------|------|---------|-------------|
| `lookback_days` | `int` | `30` | How many days back to search |

**Returns:**
```json
{
  "known_groups": [
    {"jid": "120363294930996829@g.us", "name": "Prime Padel Primeros", "match_posts": 42, "last_post": "2026-03-03"}
  ],
  "new_groups": [
    {"jid": "120363999999999@g.us", "name": "New Padel Group", "match_posts": 5, "last_post": "2026-03-02"}
  ]
}
```

**When to run:**
- Automatically once per week (Claude remembers to check periodically)
- On user request: "check for new padel groups"
- When a match search returns suspiciously few results

**When new groups are found:**
- Claude presents them to the user for confirmation
- User approves which ones to add to the scan list
- The known group list is stored in a config table in the DB (not hardcoded) so it persists across restarts

### Config storage

Add a `padel_config` table to the messages DB:
```sql
CREATE TABLE IF NOT EXISTS padel_config (
    key TEXT PRIMARY KEY,
    value TEXT
);
```

Store the active group JID list as JSON under key `padel_match_groups`. The `find_padel_matches` tool reads from this config rather than a hardcoded list. `discover_padel_groups` updates it when the user confirms new groups.

## Success Criteria
- Single tool call returns all available matches for a given time window
- Correctly parses all three formats: Prime Padel, Playtomic, Pop Padel
- Deduplicates cross-posted matches (same URL across groups)
- Returns latest spot availability per match
- Filters by date/time window and level range
- Excludes past matches and non-match messages
- Discovers new padel groups automatically via weekly scan
- Group list is stored in DB config, not hardcoded
