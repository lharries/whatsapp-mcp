import sqlite3
from datetime import datetime, timedelta, timezone

import pytest

import access_control
from conftest import COMMUNITY, GROUP, OTHER_GROUP

UNLINKED = "120363000000000003@g.us"
MEMBER = "447700900020@s.whatsapp.net"
ELSEWHERE = "120363000000000300@g.us"


def _ago(days):
    return (datetime.now(timezone.utc) - timedelta(days=days)).strftime("%Y-%m-%d %H:%M:%S+00:00")


@pytest.fixture
def unlinked(store):
    """UNLINKED left COMMUNITY 3 days ago and is in no community now."""
    conn = sqlite3.connect(store)
    conn.execute("INSERT INTO group_links (group_jid, parent_jid) VALUES (?, '')", (UNLINKED,))
    conn.execute("INSERT INTO group_events VALUES (?, 'unlink', ?, '', '', ?)", (COMMUNITY, UNLINKED, _ago(3)))
    conn.executemany("INSERT INTO group_participants VALUES (?, ?)", [(GROUP, MEMBER), (UNLINKED, MEMBER)])
    conn.execute("INSERT INTO chats VALUES (?, 'Member', ?)", (MEMBER, _ago(1)))
    conn.commit()
    conn.close()
    return store


def _config(grace=14, **extra):
    config = {
        "name": "test",
        "allowRead": [{"id": GROUP}, {"id": COMMUNITY, "include": "community"}],
        "allowWrite": [{"id": COMMUNITY, "include": "community"}],
        "memberDMs": True,
        **extra,
    }
    if grace is not None:
        config["unlinkGraceDays"] = grace
    return config


def _readable(jid):
    try:
        access_control.check_readable(jid)
        return True
    except PermissionError:
        return False


def test_recently_unlinked_group_stays_readable(unlinked, allowlist):
    allowlist(_config())
    assert _readable(UNLINKED)


def test_its_members_dms_stay_readable(unlinked, allowlist):
    allowlist(_config())
    assert _readable(MEMBER)


def test_off_by_default(unlinked, allowlist):
    allowlist(_config(grace=None))
    assert not _readable(UNLINKED)
    assert not _readable(MEMBER)


def test_ends_after_the_window(unlinked, allowlist):
    conn = sqlite3.connect(unlinked)
    conn.execute("UPDATE group_events SET timestamp = ? WHERE kind = 'unlink'", (_ago(15),))
    conn.commit()
    conn.close()
    allowlist(_config())
    assert not _readable(UNLINKED)


def test_ends_when_linked_to_another_community(unlinked, allowlist):
    conn = sqlite3.connect(unlinked)
    conn.execute("UPDATE group_links SET parent_jid = ? WHERE group_jid = ?", (ELSEWHERE, UNLINKED))
    conn.commit()
    conn.close()
    allowlist(_config())
    assert not _readable(UNLINKED)


def test_only_unlinks_from_readable_communities_count(unlinked, allowlist):
    conn = sqlite3.connect(unlinked)
    conn.execute(
        "INSERT INTO group_events VALUES (?, 'unlink', ?, '', '', ?)", (ELSEWHERE, OTHER_GROUP, _ago(1))
    )
    conn.commit()
    conn.close()
    allowlist(_config())
    assert not _readable(OTHER_GROUP)


def test_writes_are_unaffected(unlinked, allowlist):
    allowlist(_config())
    with pytest.raises(PermissionError):
        access_control.check_writable(UNLINKED)


@pytest.mark.parametrize("value", ["14", -1, True, 1.5])
def test_invalid_value_is_a_config_error(unlinked, allowlist, value):
    allowlist(_config(grace=value))
    with pytest.raises(PermissionError, match="unlinkGraceDays"):
        access_control.check_readable(GROUP)


def test_report_agrees(unlinked, allowlist):
    from access_report import member_dm_report

    allowlist(_config())
    assert MEMBER in {r["jid"] for r in member_dm_report()["admitted"]}
