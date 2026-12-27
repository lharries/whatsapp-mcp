import re
import json
import sqlite3
from datetime import datetime, timedelta
import whatsapp

SQLITE_BUSY_TIMEOUT_MS = whatsapp.SQLITE_BUSY_TIMEOUT_MS
MESSAGES_DB_PATH = whatsapp.MESSAGES_DB_PATH


def _active_db_path(db_path=None) -> str:
    if db_path is not None:
        return db_path
    if MESSAGES_DB_PATH != whatsapp.ACCOUNT_CONFIG.messages_db_path:
        return MESSAGES_DB_PATH
    return whatsapp.MESSAGES_DB_PATH


def _connect_readonly(db_path=None) -> sqlite3.Connection:
    return whatsapp._connect_readonly(_active_db_path(db_path))

DEFAULT_PADEL_MATCH_GROUPS = [
    # Tier 1: High-volume match posting groups
    "120363022206532129@g.us",  # WPA Matches 2.5-3.49 (C+)
    "120363312353058639@g.us",  # Level 2.5-4.0 Mid Intermediate
    "120363294930996829@g.us",  # Prime Padel Primeros
    "120363341002907231@g.us",  # Level 2.5 - 3.5 Mid Intermediate
    "120363260873685746@g.us",  # Low Silver (2.5 - 2.9)
    "120363296152466424@g.us",  # padel co. Community Chat (I)
    "120363308999196150@g.us",  # Level 4.0-5.5 High Intermediate
    "120363360742207258@g.us",  # Level 3.5 - 4.5 High Intermediate
    "120363261464360852@g.us",  # Low Gold 3.5-3.9
    # Tier 2: Active groups with match postings
    "120363280458753212@g.us",  # The Cage Padel Tribe
    "120363400861059391@g.us",  # Level 3.5-3.9 High Intermediate
    "120363418810186587@g.us",  # Level 2.5-3.4 Mid Intermediate
    "120363421788593161@g.us",  # High Silver (3 - 3.5)
    "120363338456357409@g.us",  # Padel - Four Seasons
]

MATCH_URL_PATTERNS = [
    "playtomic.io",
    "primepadel.bookandgo.app",
    "pop-padel",
]

MONTHS = {
    "january": 1, "february": 2, "march": 3, "april": 4,
    "may": 5, "june": 6, "july": 7, "august": 8,
    "september": 9, "october": 10, "november": 11, "december": 12,
    "jan": 1, "feb": 2, "mar": 3, "apr": 4,
    "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

WEEKDAYS = {
    "monday": 0, "tuesday": 1, "wednesday": 2, "thursday": 3,
    "friday": 4, "saturday": 5, "sunday": 6,
    "mon": 0, "tue": 1, "wed": 2, "thu": 3,
    "fri": 4, "sat": 5, "sun": 6,
}


def _get_padel_match_groups(cursor):
    cursor.execute(
        "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'padel_config'"
    )
    if not cursor.fetchone():
        return DEFAULT_PADEL_MATCH_GROUPS
    cursor.execute("SELECT value FROM padel_config WHERE key = 'padel_match_groups'")
    row = cursor.fetchone()
    if row:
        return json.loads(row[0])
    return DEFAULT_PADEL_MATCH_GROUPS


def _parse_rating(s):
    """Parse a rating string like '2.4', '2.4)', '3.05*)', '3.05*' into a float."""
    s = s.strip().rstrip(')').rstrip('*')
    try:
        return float(s)
    except ValueError:
        return None


def _parse_duration_minutes(duration_str):
    """Parse duration strings like '60min', '90min', '1hr', '1.30hrs' into minutes."""
    duration_str = duration_str.strip()
    # Match hours format: 1hr, 1.30hrs, 2hrs
    m = re.match(r'(\d+)(?:\.(\d+))?\s*hrs?', duration_str, re.IGNORECASE)
    if m:
        hours = int(m.group(1))
        fraction = m.group(2)
        if fraction:
            return hours * 60 + int(fraction)
        return hours * 60
    # Match minutes format: 60min, 90min
    m = re.match(r'(\d+)\s*(?:\(?min\)?)', duration_str, re.IGNORECASE)
    if m:
        return int(m.group(1))
    return None


def _resolve_year(month, day, ref_date):
    """Resolve the year for a month/day — pick current year, or next year if date has passed."""
    try:
        dt = ref_date.replace(month=month, day=day)
        if dt.date() < ref_date.date() - timedelta(days=30):
            dt = dt.replace(year=ref_date.year + 1)
        return dt.year
    except ValueError:
        return ref_date.year


def _parse_time_str(time_str):
    """Parse time strings like '5:30 pm', '04:30 PM', '9:00 am', '13:30' into (hour, minute)."""
    time_str = time_str.strip()
    # 12-hour format
    m = re.match(r'(\d{1,2}):(\d{2})\s*(am|pm)', time_str, re.IGNORECASE)
    if m:
        hour = int(m.group(1))
        minute = int(m.group(2))
        if m.group(3).lower() == 'pm' and hour != 12:
            hour += 12
        elif m.group(3).lower() == 'am' and hour == 12:
            hour = 0
        return hour, minute
    # 24-hour format
    m = re.match(r'(\d{1,2}):(\d{2})', time_str)
    if m:
        return int(m.group(1)), int(m.group(2))
    return None, None


def _parse_prime_padel(content, ref_date):
    """Parse Prime Padel format match postings."""
    if "PADEL OPEN MATCH" not in content or "primepadel.bookandgo.app" not in content:
        return None

    result = {"platform": "prime_padel"}

    # Level range from title: *PADEL OPEN MATCH 1.50 - 2.50*
    m = re.search(r'PADEL OPEN MATCH\s+(\d+\.?\d*)\s*-\s*(\d+\.?\d*)', content)
    if m:
        result["level_min"] = float(m.group(1))
        result["level_max"] = float(m.group(2))

    # Date: 📅 Sat. 07 March 04:30 PM (1.30hrs)
    m = re.search(r'📅\s*\w+\.?\s+(\d{1,2})\s+(\w+)\s+(\d{1,2}:\d{2}\s*(?:AM|PM|am|pm))\s*\(([^)]+)\)', content)
    if m:
        day = int(m.group(1))
        month_name = m.group(2).lower()
        month = MONTHS.get(month_name)
        if month:
            year = _resolve_year(month, day, ref_date)
            hour, minute = _parse_time_str(m.group(3))
            if hour is not None:
                result["date"] = f"{year:04d}-{month:02d}-{day:02d}"
                result["time"] = f"{hour:02d}:{minute:02d}"
                result["duration_minutes"] = _parse_duration_minutes(m.group(4))

    # Venue: 📍
    m = re.search(r'📍\s*(.+)', content)
    if m:
        result["venue"] = m.group(1).strip()

    # Missing players
    m = re.search(r'Missing:\s*(\d+)\s*Players?', content, re.IGNORECASE)
    open_spots = 0
    if m:
        open_spots = int(m.group(1))

    # Players: lines starting with "- Name (rating)"
    players = []
    for pm in re.finditer(r'^-\s+(\S.+?)\s*\((\d+\.?\d*\*?)\)?\s*$', content, re.MULTILINE):
        name = pm.group(1).strip()
        if name.lower().startswith("missing") or name.lower().startswith("court"):
            continue
        rating = _parse_rating(pm.group(2))
        if rating is not None:
            players.append({"name": name, "rating": rating})

    result["confirmed_players"] = players
    result["total_spots"] = len(players) + open_spots
    result["open_spots"] = open_spots

    # URL
    m = re.search(r'https://app\.primepadel\.bookandgo\.app/match_info/\d+', content)
    if m:
        result["join_url"] = m.group(0)

    return result if "join_url" in result else None


def _parse_playtomic(content, ref_date):
    """Parse Playtomic format match postings."""
    if "playtomic.io" not in content:
        return None
    if "MATCH IN" not in content and "MATCH READY" not in content:
        return None

    result = {"platform": "playtomic"}
    is_ready = "MATCH READY" in content

    # Venue from title: *MATCH IN THE PADEL CO. - BUGIS* or *MATCH READY IN WPA DUBAI*
    m = re.search(r'\*MATCH (?:READY )?IN (.+?)\*', content)
    if m:
        venue = m.group(1).strip()
        # Remove lock emojis
        venue = re.sub(r'\s*🔒+\s*', '', venue).strip()
        result["venue"] = venue

    # Date line — multiple formats
    date_line = re.search(r'📅\s*(.+)', content)
    if date_line:
        date_text = date_line.group(1).strip()

        # Format: "Sunday, 11/01/2026 13:30 90(min)"
        m = re.match(r'\w+,?\s+(\d{1,2})/(\d{1,2})/(\d{4})\s+(\d{1,2}:\d{2})\s+(\d+\(?min\)?)', date_text)
        if m:
            day, month, year = int(m.group(1)), int(m.group(2)), int(m.group(3))
            hour, minute = _parse_time_str(m.group(4))
            if hour is not None:
                result["date"] = f"{year:04d}-{month:02d}-{day:02d}"
                result["time"] = f"{hour:02d}:{minute:02d}"
                result["duration_minutes"] = _parse_duration_minutes(m.group(5))

        # Format: "Tomorrow | 9:00 am, 9:00 am (90min)"
        if "date" not in result:
            m = re.match(r'Tomorrow\s*\|?\s*(\d{1,2}:\d{2}\s*(?:am|pm|AM|PM)).*?\((\d+\s*min)\)', date_text, re.IGNORECASE)
            if m:
                tomorrow = ref_date + timedelta(days=1)
                hour, minute = _parse_time_str(m.group(1))
                if hour is not None:
                    result["date"] = tomorrow.strftime("%Y-%m-%d")
                    result["time"] = f"{hour:02d}:{minute:02d}"
                    result["duration_minutes"] = _parse_duration_minutes(m.group(2))

        # Format: "Today | 9:00 am (90min)"
        if "date" not in result:
            m = re.match(r'Today\s*\|?\s*(\d{1,2}:\d{2}\s*(?:am|pm|AM|PM)).*?\((\d+\s*min)\)', date_text, re.IGNORECASE)
            if m:
                hour, minute = _parse_time_str(m.group(1))
                if hour is not None:
                    result["date"] = ref_date.strftime("%Y-%m-%d")
                    result["time"] = f"{hour:02d}:{minute:02d}"
                    result["duration_minutes"] = _parse_duration_minutes(m.group(2))

        # Format: "Friday 06, 5:30 pm (60min)"
        if "date" not in result:
            m = re.match(r'(\w+)\s+(\d{1,2}),?\s+(\d{1,2}:\d{2}\s*(?:am|pm|AM|PM))\s*\(([^)]+)\)', date_text)
            if m:
                weekday_name = m.group(1).lower()
                day = int(m.group(2))
                hour, minute = _parse_time_str(m.group(3))
                duration = _parse_duration_minutes(m.group(4))

                if hour is not None and weekday_name in WEEKDAYS:
                    target_weekday = WEEKDAYS[weekday_name]
                    # Try current month, next month — pick where weekday matches
                    found = False
                    for month_offset in range(3):
                        try_month = ref_date.month + month_offset
                        try_year = ref_date.year
                        if try_month > 12:
                            try_month -= 12
                            try_year += 1
                        try:
                            candidate = datetime(try_year, try_month, day)
                            if candidate.weekday() == target_weekday:
                                result["date"] = candidate.strftime("%Y-%m-%d")
                                result["time"] = f"{hour:02d}:{minute:02d}"
                                result["duration_minutes"] = duration
                                found = True
                                break
                        except ValueError:
                            continue
                    if not found:
                        # Fallback: use current month
                        try:
                            result["date"] = datetime(ref_date.year, ref_date.month, day).strftime("%Y-%m-%d")
                            result["time"] = f"{hour:02d}:{minute:02d}"
                            result["duration_minutes"] = duration
                        except ValueError:
                            pass

    # Level: 📊 Level: 1.97-3.57 or 📊 Level 0.93 - 1.93
    m = re.search(r'📊\s*Level:?\s*(\d+\.?\d*)\s*-\s*(\d+\.?\d*)', content)
    if m:
        result["level_min"] = float(m.group(1))
        result["level_max"] = float(m.group(2))

    # Confirmed players: ✅ Name (rating)
    players = []
    for pm in re.finditer(r'✅\s*(.+?)\s*\((\d+\.?\d*)', content):
        name = pm.group(1).strip()
        rating = _parse_rating(pm.group(2))
        if rating is not None:
            players.append({"name": name, "rating": rating})

    # Open spots: count ⚪
    open_spots = len(re.findall(r'⚪', content))
    if is_ready:
        open_spots = 0

    result["confirmed_players"] = players
    result["total_spots"] = len(players) + open_spots
    result["open_spots"] = open_spots

    # URL — two patterns
    m = re.search(r'https://app\.playtomic\.io/(?:t/\w+|matches/[a-f0-9-]+)(?:\?[^\s]*)?', content)
    if m:
        result["join_url"] = m.group(0)

    return result if "join_url" in result else None


def _parse_pop_padel(content, ref_date):
    """Parse Pop Padel format match postings."""
    if "pop-padel" not in content:
        return None

    result = {"platform": "pop_padel"}

    # Date: 🗓️ Thursday 03/05
    m = re.search(r'🗓️\s*\w+\s+(\d{2})/(\d{2})', content)
    if m:
        day = int(m.group(1))
        month = int(m.group(2))
        year = _resolve_year(month, day, ref_date)
        result["date"] = f"{year:04d}-{month:02d}-{day:02d}"

    # Time: 🕓 02:00 PM - 03:30 PM
    m = re.search(r'🕓\s*(\d{1,2}:\d{2}\s*(?:AM|PM|am|pm))\s*-\s*(\d{1,2}:\d{2}\s*(?:AM|PM|am|pm))', content)
    if m:
        start_h, start_m = _parse_time_str(m.group(1))
        end_h, end_m = _parse_time_str(m.group(2))
        if start_h is not None and end_h is not None:
            result["time"] = f"{start_h:02d}:{start_m:02d}"
            duration = (end_h * 60 + end_m) - (start_h * 60 + start_m)
            if duration < 0:
                duration += 24 * 60
            result["duration_minutes"] = duration

    # Venue: 📍
    m = re.search(r'📍\s*(.+)', content)
    if m:
        result["venue"] = m.group(1).strip()

    # Level: 🎯 Level 2.8-4.2
    m = re.search(r'🎯\s*Level\s+(\d+\.?\d*)\s*-\s*(\d+\.?\d*)', content)
    if m:
        result["level_min"] = float(m.group(1))
        result["level_max"] = float(m.group(2))

    # Players: 🟢 Name (rating*)
    players = []
    for pm in re.finditer(r'🟢\s*(.+?)\s*\((\d+\.?\d*)\*?\)', content):
        name = pm.group(1).strip()
        rating = _parse_rating(pm.group(2))
        if rating is not None:
            players.append({"name": name, "rating": rating})

    # Open spots: count ⚪
    open_spots = len(re.findall(r'⚪', content))

    result["confirmed_players"] = players
    result["total_spots"] = len(players) + open_spots
    result["open_spots"] = open_spots

    # URL
    m = re.search(r'https://book\.pop-padel\.com/\S+', content)
    if m:
        result["join_url"] = m.group(0)

    return result if "join_url" in result else None


def _parse_match_message(content, ref_date):
    """Try all parsers, return first successful parse or None."""
    if not content:
        return None
    for parser in [_parse_prime_padel, _parse_playtomic, _parse_pop_padel]:
        result = parser(content, ref_date)
        if result:
            return result
    return None


def _deduplicate_matches(matches):
    """Keep only the most recently posted version of each match (by join_url)."""
    by_url = {}
    for match in matches:
        url = match.get("join_url")
        if not url:
            continue
        existing = by_url.get(url)
        if not existing or match.get("_message_timestamp", "") > existing.get("_message_timestamp", ""):
            by_url[url] = match
    return list(by_url.values())


def find_padel_matches(date_from, date_to, time_from="00:00", time_to="23:59",
                       level_min=0.0, level_max=10.0, only_available=True):
    """Find available padel matches across WhatsApp groups within a date/time window."""
    try:
        db_path = _active_db_path()
        conn = _connect_readonly(db_path)
        cursor = conn.cursor()

        locked_jids = whatsapp._get_locked_chat_jids(conn, db_path)
        group_jids = [g for g in _get_padel_match_groups(cursor) if g not in locked_jids]
        if not group_jids:
            return []
        now = datetime.now()
        ref_date = now

        # Query messages from unlocked padel groups in last 7 days with match URLs
        placeholders = ",".join("?" for _ in group_jids)
        url_conditions = " OR ".join(f"m.content LIKE '%{p}%'" for p in MATCH_URL_PATTERNS)
        lock_sql, lock_params = whatsapp._locked_clause("c", locked_jids)

        query = f"""
            SELECT m.content, m.timestamp, c.name
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE m.chat_jid IN ({placeholders})
              AND {lock_sql}
              AND m.timestamp >= datetime('now', '-7 days')
              AND ({url_conditions})
            ORDER BY m.timestamp DESC
        """
        cursor.execute(query, (*group_jids, *lock_params))
        rows = cursor.fetchall()

        matches = []
        for content, timestamp, group_name in rows:
            parsed = _parse_match_message(content, ref_date)
            if parsed:
                parsed["source_group"] = group_name or ""
                parsed["posted_at"] = timestamp
                parsed["_message_timestamp"] = timestamp
                matches.append(parsed)

        # Deduplicate by URL
        matches = _deduplicate_matches(matches)

        # Filter
        filtered = []
        for match in matches:
            match_date = match.get("date")
            match_time = match.get("time")
            if not match_date:
                continue

            # Date range filter
            if match_date < date_from or match_date > date_to:
                continue

            # Time range filter
            if match_time:
                if match_time < time_from or match_time > time_to:
                    continue

            # Future only — exclude past matches
            if match_date and match_time:
                try:
                    match_dt = datetime.strptime(f"{match_date} {match_time}", "%Y-%m-%d %H:%M")
                    if match_dt < now:
                        continue
                except ValueError:
                    pass

            # Level filter — check for overlap
            m_level_min = match.get("level_min")
            m_level_max = match.get("level_max")
            if m_level_min is not None and m_level_max is not None:
                if m_level_max < level_min or m_level_min > level_max:
                    continue

            # Availability filter
            if only_available and match.get("open_spots", 0) <= 0:
                continue

            # Remove internal field
            match.pop("_message_timestamp", None)
            filtered.append(match)

        # Sort by date/time ascending
        filtered.sort(key=lambda m: (m.get("date", ""), m.get("time", "")))

        return filtered

    except sqlite3.Error as e:
        return [{"error": f"Database error: {e}"}]
    finally:
        if 'conn' in locals():
            conn.close()


def discover_padel_groups(lookback_days=30):
    """Discover new padel groups by scanning all WhatsApp groups for match postings."""
    try:
        db_path = _active_db_path()
        conn = _connect_readonly(db_path)
        cursor = conn.cursor()

        locked_jids = whatsapp._get_locked_chat_jids(conn, db_path)
        known_jids = set(_get_padel_match_groups(cursor))

        url_conditions = " OR ".join(f"m.content LIKE '%{p}%'" for p in MATCH_URL_PATTERNS)
        lock_sql, lock_params = whatsapp._locked_clause("c", locked_jids)

        query = f"""
            SELECT c.jid, c.name, COUNT(*) as match_count, MAX(m.timestamp) as last_post
            FROM messages m
            JOIN chats c ON m.chat_jid = c.jid
            WHERE c.jid LIKE '%@g.us'
              AND {lock_sql}
              AND m.timestamp >= datetime('now', '-{int(lookback_days)} days')
              AND ({url_conditions})
            GROUP BY c.jid
            ORDER BY match_count DESC
        """
        cursor.execute(query, tuple(lock_params))
        rows = cursor.fetchall()

        known_groups = []
        new_groups = []

        for jid, name, match_count, last_post in rows:
            entry = {
                "jid": jid,
                "name": name or jid,
                "match_posts": match_count,
                "last_post": last_post[:10] if last_post else None,
            }
            if jid in known_jids:
                known_groups.append(entry)
            else:
                new_groups.append(entry)

        return {"known_groups": known_groups, "new_groups": new_groups}

    except sqlite3.Error as e:
        return {"error": f"Database error: {e}"}
    finally:
        if 'conn' in locals():
            conn.close()
