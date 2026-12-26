from typing import List, Dict, Any
from main import mcp
from padel import find_padel_matches as _find_padel_matches
from padel import discover_padel_groups as _discover_padel_groups


@mcp.tool()
def find_padel_matches(
    date_from: str,
    date_to: str,
    time_from: str = "00:00",
    time_to: str = "23:59",
    level_min: float = 0.0,
    level_max: float = 10.0,
    only_available: bool = True
) -> List[Dict[str, Any]]:
    """Find available padel matches across WhatsApp groups within a date/time window.

    Scans 14 padel group chats for match postings from Prime Padel, Playtomic, and Pop Padel.
    Returns structured match data: date, time, venue, level, open spots, players, join URL.
    Deduplicates cross-posted matches by URL and excludes past matches.

    Args:
        date_from: Start date (ISO-8601, e.g. "2026-03-07")
        date_to: End date (ISO-8601, e.g. "2026-03-10")
        time_from: Earliest match start time (HH:MM, default "00:00")
        time_to: Latest match start time (HH:MM, default "23:59")
        level_min: Minimum level filter (default 0.0)
        level_max: Maximum level filter (default 10.0)
        only_available: Only return matches with open spots (default True)
    """
    return _find_padel_matches(date_from, date_to, time_from, time_to, level_min, level_max, only_available)


@mcp.tool()
def discover_padel_groups(lookback_days: int = 30) -> Dict[str, Any]:
    """Discover new padel groups by scanning all WhatsApp groups for match postings.

    Searches all group chats for Playtomic, Prime Padel, and Pop Padel URLs.
    Returns known groups (already in scan list) and new groups found.

    Args:
        lookback_days: How many days back to search (default 30)
    """
    return _discover_padel_groups(lookback_days)


if __name__ == "__main__":
    mcp.run(transport='stdio')
