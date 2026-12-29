//! Writing `messages.db`, as the bridge does: the schema and migrations it
//! applies on start, and storing chats, messages and media details. The
//! schema and the time format are the ones the Go bridge used before 1.0, so
//! existing databases keep working unchanged.

use std::path::Path;

use jiff::ZonedDateTime;
use rusqlite::{Connection, OptionalExtension, params};

use crate::Result;

const TABLES_SQL: &str = include_str!("schema/tables.sql");
const FTS_SQL: &str = include_str!("schema/fts.sql");
const NAMES_SQL: &str = include_str!("schema/names.sql");
const ACTIONS_SQL: &str = include_str!("schema/actions.sql");

/// A message to store. Text fields are empty, not absent, when there is
/// nothing.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct NewMessage {
    pub id: String,
    pub chat_jid: String,
    pub sender: String,
    pub content: String,
    pub timestamp: Option<ZonedDateTime>,
    pub is_from_me: bool,
    pub media_type: String,
    pub filename: String,
    pub url: String,
    pub media_key: Vec<u8>,
    pub file_sha256: Vec<u8>,
    pub file_enc_sha256: Vec<u8>,
    pub file_length: u64,
    /// The message this one replies to; empty when it is not a reply.
    pub quoted_message_id: String,
}

/// What is needed to download a message's media again.
#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub struct MediaInfo {
    pub media_type: String,
    pub filename: String,
    pub url: String,
    pub media_key: Vec<u8>,
    pub file_sha256: Vec<u8>,
    pub file_enc_sha256: Vec<u8>,
    pub file_length: u64,
}

/// Who sent a stored message, as stored.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StoredSender {
    pub sender: Option<String>,
    pub is_from_me: Option<bool>,
}

/// A contact's names: saved first and full name, push name and business name.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ContactNames {
    pub first_name: String,
    pub full_name: String,
    pub push_name: String,
    pub business_name: String,
}

/// `messages.db` opened for writing.
pub struct Writer {
    conn: Connection,
}

impl Writer {
    /// Opens (or creates) `messages.db` in the store folder and brings its
    /// schema up to date. The folder and the file are made readable by the
    /// owner only.
    pub fn open(store_dir: &Path) -> Result<Writer> {
        ensure_private_dir(store_dir).map_err(io_error)?;
        let path = store_dir.join("messages.db");
        ensure_private_file(&path).map_err(io_error)?;
        let conn = Connection::open(&path)?;
        Writer::from_connection(conn)
    }

    /// Like [`Writer::open`], for a connection opened elsewhere (tests).
    pub fn from_connection(conn: Connection) -> Result<Writer> {
        // Foreign keys on; WAL with normal sync, so `serve` can read while the
        // bridge writes; wait up to 5 s for a lock.
        conn.pragma_update(None, "foreign_keys", "on")?;
        conn.pragma_update(None, "journal_mode", "WAL")?;
        conn.pragma_update(None, "synchronous", "NORMAL")?;
        conn.busy_timeout(std::time::Duration::from_secs(5))?;
        migrate(&conn)?;
        Ok(Writer { conn })
    }

    pub fn connection(&self) -> &Connection {
        &self.conn
    }

    /// Stores a chat, or updates it: a new non-empty name replaces the old
    /// one, a later time the earlier one. A history sync chunk with older
    /// messages must not move the chat back in time. Times are compared
    /// with `julianday`, because their UTC offsets differ.
    pub fn store_chat(
        &self,
        jid: &str,
        name: &str,
        last_message_time: &ZonedDateTime,
    ) -> Result<()> {
        self.conn.execute(
            "INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)
		 ON CONFLICT(jid) DO UPDATE SET
		   name = COALESCE(NULLIF(excluded.name, ''), chats.name),
		   last_message_time = CASE
		     WHEN chats.last_message_time IS NULL
		       OR julianday(excluded.last_message_time) > julianday(chats.last_message_time)
		     THEN excluded.last_message_time
		     ELSE chats.last_message_time
		   END",
            params![jid, name, stored_time(last_message_time)],
        )?;
        Ok(())
    }

    /// Stores a message, replacing one with the same ID in the same chat
    /// from the same sender. A message from another sender that reuses the
    /// ID changes nothing: the sender's client chooses the ID, so it must not
    /// overwrite someone else's message. A message without text and without
    /// media is not stored. Says whether the message was stored (#182).
    ///
    /// Senders are compared by their user part: live messages store the
    /// sender's user, the history sync a group participant's whole JID.
    ///
    /// An upsert, not `INSERT OR REPLACE`: REPLACE deletes the old row
    /// without firing the delete trigger, which left its entry in the
    /// full-text index, and gave the row a new rowid.
    pub fn store_message(&self, m: &NewMessage) -> Result<bool> {
        if m.content.is_empty() && m.media_type.is_empty() {
            return Ok(false);
        }
        let quoted = (!m.quoted_message_id.is_empty()).then_some(m.quoted_message_id.as_str());
        let changed = self.conn.execute(
            "INSERT INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, quoted_message_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id, chat_jid) DO UPDATE SET
		  sender = excluded.sender, content = excluded.content, timestamp = excluded.timestamp,
		  is_from_me = excluded.is_from_me, media_type = excluded.media_type,
		  filename = excluded.filename, url = excluded.url, media_key = excluded.media_key,
		  file_sha256 = excluded.file_sha256, file_enc_sha256 = excluded.file_enc_sha256,
		  file_length = excluded.file_length, quoted_message_id = excluded.quoted_message_id
		WHERE substr(messages.sender, 1, instr(messages.sender || '@', '@') - 1)
		      IS substr(excluded.sender, 1, instr(excluded.sender || '@', '@') - 1)
		  AND messages.is_from_me IS excluded.is_from_me",
            params![
                m.id,
                m.chat_jid,
                m.sender,
                m.content,
                m.timestamp.as_ref().map(stored_time),
                m.is_from_me,
                m.media_type,
                m.filename,
                m.url,
                m.media_key,
                m.file_sha256,
                m.file_enc_sha256,
                sql_length(m.file_length)?,
                quoted,
            ],
        )?;
        Ok(changed > 0)
    }

    /// A message's media details, or `None` when the message is not stored.
    pub fn media_info(&self, id: &str, chat_jid: &str) -> Result<Option<MediaInfo>> {
        self.conn
            .query_row(
                "SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
                params![id, chat_jid],
                |row| {
                    Ok(MediaInfo {
                        media_type: row.get::<_, Option<String>>(0)?.unwrap_or_default(),
                        filename: row.get::<_, Option<String>>(1)?.unwrap_or_default(),
                        url: row.get::<_, Option<String>>(2)?.unwrap_or_default(),
                        media_key: row.get::<_, Option<Vec<u8>>>(3)?.unwrap_or_default(),
                        file_sha256: row.get::<_, Option<Vec<u8>>>(4)?.unwrap_or_default(),
                        file_enc_sha256: row.get::<_, Option<Vec<u8>>>(5)?.unwrap_or_default(),
                        file_length: stored_length(row.get::<_, Option<i64>>(6)?)?,
                    })
                },
            )
            .optional()
    }

    /// Whether a chat with this JID is stored.
    pub fn chat_exists(&self, jid: &str) -> Result<bool> {
        Ok(self
            .conn
            .query_row("SELECT 1 FROM chats WHERE jid = ?", [jid], |_| Ok(()))
            .optional()?
            .is_some())
    }

    /// A chat's stored name; `None` when the chat is not stored or has no
    /// name.
    pub fn chat_name(&self, jid: &str) -> Result<Option<String>> {
        Ok(self
            .conn
            .query_row("SELECT name FROM chats WHERE jid = ?", [jid], |row| {
                row.get::<_, Option<String>>(0)
            })
            .optional()?
            .flatten()
            .filter(|name| !name.is_empty()))
    }

    /// A contact's full name (the name saved in the phone's address book);
    /// `None` when there is none.
    pub fn contact_full_name(&self, jid: &str) -> Result<Option<String>> {
        Ok(self
            .conn
            .query_row(
                "SELECT full_name FROM contacts WHERE jid = ?",
                [jid],
                |row| row.get::<_, Option<String>>(0),
            )
            .optional()?
            .flatten()
            .filter(|name| !name.is_empty()))
    }

    /// The phone number (user part) for a LID, or the LID for a phone
    /// number, as stored in `lid_map`.
    pub fn lid_counterpart(&self, user: &str, is_lid: bool) -> Result<Option<String>> {
        let sql = if is_lid {
            "SELECT pn FROM lid_map WHERE lid = ?"
        } else {
            "SELECT lid FROM lid_map WHERE pn = ?"
        };
        self.conn
            .query_row(sql, [user], |row| row.get::<_, String>(0))
            .optional()
    }

    /// A stored message's sender and whether it is from me, as stored
    /// (either may be NULL in a damaged row); `None` when the message is not
    /// stored in this chat.
    pub fn message_sender(&self, id: &str, chat_jid: &str) -> Result<Option<StoredSender>> {
        self.conn
            .query_row(
                "SELECT sender, is_from_me FROM messages WHERE id = ? AND chat_jid = ?",
                params![id, chat_jid],
                |row| {
                    Ok(StoredSender {
                        sender: row.get(0)?,
                        is_from_me: row.get(1)?,
                    })
                },
            )
            .optional()
    }

    /// When a stored message was sent, as stored; `None` when the message
    /// is not stored in this chat or its time cannot be read.
    pub fn message_time(&self, id: &str, chat_jid: &str) -> Result<Option<ZonedDateTime>> {
        Ok(self
            .conn
            .query_row(
                "SELECT timestamp FROM messages WHERE id = ? AND chat_jid = ?",
                params![id, chat_jid],
                |row| row.get::<_, Option<String>>(0),
            )
            .optional()?
            .flatten()
            .and_then(|text| crate::Timestamp::parse_stored(&text))
            .map(|t| t.0))
    }

    /// Stores a contact's names; empty names do not replace known ones.
    pub fn store_contact(&self, jid: &str, names: &ContactNames) -> Result<()> {
        self.conn.execute(
            "INSERT INTO contacts (jid, first_name, full_name, push_name, business_name) VALUES (?, ?, ?, ?, ?)
             ON CONFLICT(jid) DO UPDATE SET
               first_name = COALESCE(NULLIF(excluded.first_name, ''), contacts.first_name),
               full_name = COALESCE(NULLIF(excluded.full_name, ''), contacts.full_name),
               push_name = COALESCE(NULLIF(excluded.push_name, ''), contacts.push_name),
               business_name = COALESCE(NULLIF(excluded.business_name, ''), contacts.business_name)",
            params![
                jid,
                names.first_name,
                names.full_name,
                names.push_name,
                names.business_name
            ],
        )?;
        Ok(())
    }

    /// Records a successful send, reaction, edit or delete through the
    /// bridge's API (#141): `action` is `send`, `react`, `edit` or `delete`.
    pub fn store_action(
        &self,
        action: &str,
        chat_jid: &str,
        message_id: &str,
        at: &ZonedDateTime,
    ) -> Result<()> {
        self.conn.execute(
            "INSERT INTO bridge_actions (time, action, chat_jid, message_id) VALUES (?, ?, ?, ?)",
            params![stored_time(at), action, chat_jid, message_id],
        )?;
        Ok(())
    }

    /// Stores that a LID belongs to a phone number. A number maps to one
    /// LID: a newer mapping for the same number replaces the older one.
    pub fn store_lid_mapping(&self, lid: &str, pn: &str) -> Result<()> {
        self.conn.execute(
            "INSERT OR REPLACE INTO lid_map (lid, pn) VALUES (?, ?)",
            params![lid, pn],
        )?;
        Ok(())
    }
}

/// Creates the tables, indexes and full-text index, and brings an older
/// database up to date. Safe to run on every start.
pub fn migrate(conn: &Connection) -> Result<()> {
    conn.execute_batch(TABLES_SQL)?;
    // Older databases predate quoted_message_id (upstream #325).
    let has_quoted = conn
        .query_row(
            "SELECT 1 FROM pragma_table_info('messages') WHERE name = 'quoted_message_id'",
            [],
            |_| Ok(()),
        )
        .optional()?
        .is_some();
    if !has_quoted {
        conn.execute_batch("ALTER TABLE messages ADD COLUMN quoted_message_id TEXT")?;
    }
    // SQLite is bundled with FTS5, so the index is always created. It is
    // rebuilt only when it may be stale: its triggers were missing (a Go
    // bridge without FTS5 ran), or the database predates the upsert in
    // `store_message` (`user_version` below FTS_CLEAN), whose REPLACE left
    // stale entries.
    let had_triggers = conn
        .query_row(
            "SELECT 1 FROM sqlite_master WHERE type = 'trigger' AND name = 'messages_ai'",
            [],
            |_| Ok(()),
        )
        .optional()?
        .is_some();
    let version: i64 = conn.query_row("PRAGMA user_version", [], |row| row.get(0))?;
    conn.execute_batch(FTS_SQL)?;
    if !had_triggers || version < FTS_CLEAN {
        conn.execute_batch("INSERT INTO messages_fts(messages_fts) VALUES ('rebuild')")?;
    }
    if version < FTS_CLEAN {
        conn.pragma_update(None, "user_version", FTS_CLEAN)?;
    }
    conn.execute_batch(NAMES_SQL)?;
    conn.execute_batch(ACTIONS_SQL)?;
    Ok(())
}

/// The `user_version` from which the full-text index has no stale entries.
const FTS_CLEAN: i64 = 1;

/// A time as `messages.db` stores it, the form Go's SQLite driver wrote
/// (`2006-01-02 15:04:05.999999999-07:00`): a fraction only when there is
/// one, without trailing zeros.
pub fn stored_time(moment: &ZonedDateTime) -> String {
    let mut text = moment.strftime("%Y-%m-%d %H:%M:%S").to_string();
    let nanos = moment.subsec_nanosecond();
    if nanos != 0 {
        let fraction = format!("{nanos:09}");
        text.push('.');
        text.push_str(fraction.trim_end_matches('0'));
    }
    text.push_str(&moment.strftime("%:z").to_string());
    text
}

/// A file size for SQLite, which stores signed 64-bit integers. A size that
/// does not fit is refused rather than stored as a negative number.
fn sql_length(length: u64) -> Result<i64> {
    i64::try_from(length).map_err(|e| rusqlite::Error::ToSqlConversionFailure(Box::new(e)))
}

/// A stored file size; a negative one means the row is damaged.
fn stored_length(length: Option<i64>) -> rusqlite::Result<u64> {
    let length = length.unwrap_or_default();
    u64::try_from(length).map_err(|e| {
        rusqlite::Error::FromSqlConversionFailure(6, rusqlite::types::Type::Integer, Box::new(e))
    })
}

fn io_error(e: std::io::Error) -> rusqlite::Error {
    rusqlite::Error::ToSqlConversionFailure(Box::new(e))
}

/// Creates the folder if needed and makes it readable by the owner only.
pub fn ensure_private_dir(dir: &Path) -> std::io::Result<()> {
    std::fs::create_dir_all(dir)?;
    set_mode(dir, 0o700)
}

/// Creates the file if needed and makes it readable by the owner only.
pub fn ensure_private_file(path: &Path) -> std::io::Result<()> {
    let mut options = std::fs::OpenOptions::new();
    options.create(true).append(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    options.open(path)?;
    set_mode(path, 0o600)
}

#[cfg(unix)]
fn set_mode(path: &Path, mode: u32) -> std::io::Result<()> {
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(path, std::fs::Permissions::from_mode(mode))
}

#[cfg(not(unix))]
fn set_mode(_path: &Path, _mode: u32) -> std::io::Result<()> {
    Ok(())
}
