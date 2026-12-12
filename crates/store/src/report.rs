//! The activity report (#141): messages sent and received, and what the
//! bridge sent, reacted, edited and deleted through its API, in total, per
//! period and per chat.

use std::collections::BTreeMap;

use rusqlite::params;
use serde::Serialize;

use crate::{Db, Result};

/// How the report groups messages over time. A period is taken from the
/// stored time, which is in the bridge's local time with that moment's
/// offset, so days follow the clock changes.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Period {
    /// `2026-12-11 14:00`
    Hour,
    /// `2026-12-11`
    Day,
    /// The Monday the week starts on: `2026-12-07`.
    Week,
}

impl Period {
    pub fn parse(text: &str) -> Option<Period> {
        match text {
            "hour" => Some(Period::Hour),
            "day" => Some(Period::Day),
            "week" => Some(Period::Week),
            _ => None,
        }
    }

    fn of(self, column: &str) -> String {
        match self {
            Period::Hour => format!("substr({column}, 1, 13) || ':00'"),
            Period::Day => format!("substr({column}, 1, 10)"),
            Period::Week => format!("date(substr({column}, 1, 10), '-6 days', 'weekday 1')"),
        }
    }
}

/// Counts for one period, one chat or the total. Field order is the order
/// of the JSON output.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize)]
pub struct ActivityCounts {
    /// Messages from me, including reactions, edits and deletes, which
    /// WhatsApp sends as messages.
    pub sent: i64,
    /// Messages from others, the same way.
    pub received: i64,
    /// Of `sent`, what the bridge sent through its API (the MCP server).
    pub mcp_sends: i64,
    pub mcp_reactions: i64,
    pub mcp_edits: i64,
    pub mcp_deletes: i64,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct PeriodActivity {
    pub period: String,
    #[serde(flatten)]
    pub counts: ActivityCounts,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct ChatCounts {
    pub jid: String,
    pub name: Option<String>,
    #[serde(flatten)]
    pub counts: ActivityCounts,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct ActivityReport {
    pub total: ActivityCounts,
    /// Periods with activity, oldest first.
    pub over_time: Vec<PeriodActivity>,
    /// The most active chats, most messages and actions first.
    pub chats: Vec<ChatCounts>,
}

impl Db {
    /// The report for messages after `after` and before `before` (both
    /// UTC text for `julianday`, as `moment_for_sql` gives), with the
    /// `top_chats` most active chats.
    pub fn activity_report(
        &self,
        after: &str,
        before: Option<&str>,
        period: Period,
        top_chats: usize,
    ) -> Result<ActivityReport> {
        let total = self
            .counts_by("''", "''", after, before)?
            .remove("")
            .unwrap_or_default();
        let over_time = self
            .counts_by(&period.of("timestamp"), &period.of("time"), after, before)?
            .into_iter()
            .map(|(period, counts)| PeriodActivity { period, counts })
            .collect();
        let mut chats: Vec<(String, ActivityCounts)> = self
            .counts_by("chat_jid", "chat_jid", after, before)?
            .into_iter()
            .collect();
        let size = |c: &ActivityCounts| {
            c.sent + c.received + c.mcp_sends + c.mcp_reactions + c.mcp_edits + c.mcp_deletes
        };
        chats.sort_by(|(a_jid, a), (b_jid, b)| size(b).cmp(&size(a)).then(a_jid.cmp(b_jid)));
        chats.truncate(top_chats);
        let chats = chats
            .into_iter()
            .map(|(jid, counts)| {
                let name = self.conn.query_row(
                    "SELECT display_name(?1, (SELECT name FROM chats WHERE jid = ?1))",
                    [&jid],
                    |row| row.get(0),
                )?;
                Ok(ChatCounts { jid, name, counts })
            })
            .collect::<Result<_>>()?;
        Ok(ActivityReport {
            total,
            over_time,
            chats,
        })
    }

    /// Counts grouped by `message_key` over messages and `action_key` over
    /// bridge actions. A database from an older bridge has no actions.
    fn counts_by(
        &self,
        message_key: &str,
        action_key: &str,
        after: &str,
        before: Option<&str>,
    ) -> Result<BTreeMap<String, ActivityCounts>> {
        let mut counts: BTreeMap<String, ActivityCounts> = BTreeMap::new();
        let mut statement = self.conn.prepare(&format!(
            "SELECT {message_key}, SUM(CASE WHEN is_from_me THEN 1 ELSE 0 END), SUM(CASE WHEN is_from_me THEN 0 ELSE 1 END) FROM messages WHERE julianday(timestamp) > julianday(?1) AND (?2 IS NULL OR julianday(timestamp) < julianday(?2)) GROUP BY 1"
        ))?;
        let rows = statement.query_map(params![after, before], |row| {
            Ok((row.get::<_, String>(0)?, row.get(1)?, row.get(2)?))
        })?;
        for row in rows {
            let (key, sent, received) = row?;
            let entry = counts.entry(key).or_default();
            entry.sent = sent;
            entry.received = received;
        }
        if !self.schema()?.bridge_actions {
            return Ok(counts);
        }
        let mut statement = self.conn.prepare(&format!(
            "SELECT {action_key}, action, COUNT(*) FROM bridge_actions WHERE julianday(time) > julianday(?1) AND (?2 IS NULL OR julianday(time) < julianday(?2)) GROUP BY 1, 2"
        ))?;
        let rows = statement.query_map(params![after, before], |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, String>(1)?,
                row.get::<_, i64>(2)?,
            ))
        })?;
        for row in rows {
            let (key, action, n) = row?;
            let entry = counts.entry(key).or_default();
            match action.as_str() {
                "send" => entry.mcp_sends = n,
                "react" => entry.mcp_reactions = n,
                "edit" => entry.mcp_edits = n,
                "delete" => entry.mcp_deletes = n,
                _ => {}
            }
        }
        Ok(counts)
    }
}
