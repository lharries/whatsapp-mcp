//! The activity report (#141): messages and bridge actions counted in total,
//! per period and per chat, from a database the bridge wrote.

use whatsapp_mcp_store::{ActivityCounts, NewMessage, Period, Store, Writer, moment_for_sql};

const MARIA: &str = "31600000001@s.whatsapp.net";
const CLUB: &str = "120363000000000001@g.us";

fn time(text: &str) -> jiff::ZonedDateTime {
    whatsapp_mcp_store::Timestamp::parse_stored(text).unwrap().0
}

fn counts(sent: i64, received: i64, mcp: [i64; 4]) -> ActivityCounts {
    ActivityCounts {
        sent,
        received,
        mcp_sends: mcp[0],
        mcp_reactions: mcp[1],
        mcp_edits: mcp[2],
        mcp_deletes: mcp[3],
    }
}

fn fill(writer: &Writer) {
    writer
        .store_chat(MARIA, "Maria", &time("2026-12-10 09:00:00+01:00"))
        .unwrap();
    writer
        .store_chat(CLUB, "Book club", &time("2026-12-10 09:00:00+01:00"))
        .unwrap();
    for (id, chat, from_me, at) in [
        // Before the range.
        ("OLD", MARIA, false, "2026-11-30 23:00:00+01:00"),
        ("M1", MARIA, false, "2026-12-07 09:00:00+01:00"),
        ("M2", MARIA, true, "2026-12-07 09:30:00+01:00"),
        // Late on the 10th in local time, the 10th in the report too.
        ("M3", MARIA, true, "2026-12-10 23:30:00+01:00"),
        ("G1", CLUB, false, "2026-12-14 10:00:00+01:00"),
        ("G2", CLUB, false, "2026-12-14 10:05:00+01:00"),
        ("G3", CLUB, false, "2026-12-14 11:00:00+01:00"),
        ("G4", CLUB, true, "2026-12-14 11:10:00+01:00"),
    ] {
        writer
            .store_message(&NewMessage {
                id: id.into(),
                chat_jid: chat.into(),
                sender: if from_me {
                    "31600000000"
                } else {
                    "31600000009"
                }
                .into(),
                content: "text".into(),
                timestamp: Some(time(at)),
                is_from_me: from_me,
                ..Default::default()
            })
            .unwrap();
    }
    for (action, chat, id, at) in [
        ("send", MARIA, "M2", "2026-12-07 09:30:00+01:00"),
        ("send", MARIA, "M3", "2026-12-10 23:30:00+01:00"),
        ("react", CLUB, "G4", "2026-12-14 11:10:00+01:00"),
    ] {
        writer.store_action(action, chat, id, &time(at)).unwrap();
    }
}

#[test]
fn counts_messages_and_bridge_actions() {
    let dir = tempfile::tempdir().unwrap();
    let writer = Writer::open(dir.path()).unwrap();
    fill(&writer);
    let db = Store::new(dir.path()).open().unwrap();
    let after = moment_for_sql("2026-12-01T00:00:00+01:00", "after").unwrap();

    let report = db.activity_report(&after, None, Period::Day, 10).unwrap();
    assert_eq!(report.total, counts(3, 4, [2, 1, 0, 0]));
    let days: Vec<(&str, &ActivityCounts)> = report
        .over_time
        .iter()
        .map(|p| (p.period.as_str(), &p.counts))
        .collect();
    assert_eq!(
        days,
        [
            ("2026-12-07", &counts(1, 1, [1, 0, 0, 0])),
            ("2026-12-10", &counts(1, 0, [1, 0, 0, 0])),
            ("2026-12-14", &counts(1, 3, [0, 1, 0, 0])),
        ]
    );
    // The busiest chat first, with its name.
    let chats: Vec<(&str, Option<&str>, i64, i64)> = report
        .chats
        .iter()
        .map(|c| {
            (
                c.jid.as_str(),
                c.name.as_deref(),
                c.counts.sent,
                c.counts.received,
            )
        })
        .collect();
    assert_eq!(
        chats,
        [
            (CLUB, Some("Book club"), 1, 3),
            (MARIA, Some("Maria"), 2, 1)
        ]
    );

    // Weeks start on Monday; hours keep the local hour.
    let weeks = db.activity_report(&after, None, Period::Week, 1).unwrap();
    let periods: Vec<&str> = weeks.over_time.iter().map(|p| p.period.as_str()).collect();
    assert_eq!(periods, ["2026-12-07", "2026-12-14"]);
    assert_eq!(weeks.chats.len(), 1, "top 1");
    let hours = db.activity_report(&after, None, Period::Hour, 10).unwrap();
    assert_eq!(hours.over_time[0].period, "2026-12-07 09:00");

    // `before` leaves out the 14th.
    let before = moment_for_sql("2026-12-14", "before").unwrap();
    let report = db
        .activity_report(&after, Some(&before), Period::Day, 10)
        .unwrap();
    assert_eq!(report.total, counts(2, 1, [2, 0, 0, 0]));
}

/// A database from an older bridge has no bridge_actions: the messages are
/// still counted.
#[test]
fn a_database_without_bridge_actions_counts_messages() {
    let dir = tempfile::tempdir().unwrap();
    let writer = Writer::open(dir.path()).unwrap();
    fill(&writer);
    writer
        .connection()
        .execute_batch("DROP TABLE bridge_actions")
        .unwrap();
    let db = Store::new(dir.path()).open().unwrap();
    let after = moment_for_sql("2026-12-01T00:00:00+01:00", "after").unwrap();
    let report = db.activity_report(&after, None, Period::Day, 10).unwrap();
    assert_eq!(report.total, counts(3, 4, [0, 0, 0, 0]));
}
