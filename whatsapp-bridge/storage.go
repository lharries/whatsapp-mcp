package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Database handler for storing message history
type MessageStore struct {
	db        *sql.DB
	dir       string
	busySleep func(time.Duration)
	closeOnce sync.Once
	closeErr  error
}

const (
	sqliteBusyTimeoutMS   = 15000
	sqliteBusyMaxAttempts = 5
	sqliteBusyBaseDelay   = 25 * time.Millisecond
	sqliteBusyMaxDelay    = 400 * time.Millisecond
)

func isSQLiteBusyError(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) {
		if sqliteErr.Code == sqlite3.ErrBusy || sqliteErr.Code == sqlite3.ErrLocked {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked")
}

func (store *MessageStore) retrySQLiteBusy(op func() error) error {
	return retrySQLiteBusyWith(op, sqliteBusyMaxAttempts, sqliteBusyBaseDelay, sqliteBusyMaxDelay, store.busySleep)
}

func retrySQLiteBusyWith(op func() error, maxAttempts int, baseDelay, maxDelay time.Duration, sleep func(time.Duration)) error {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if sleep == nil {
		sleep = time.Sleep
	}
	var err error
	delay := baseDelay
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err = op()
		if err == nil || !isSQLiteBusyError(err) {
			return err
		}
		if attempt == maxAttempts-1 {
			break
		}
		wait := delay
		if maxDelay > 0 && wait > maxDelay {
			wait = maxDelay
		}
		if wait > 0 {
			jitter := time.Duration(rand.Int63n(int64(wait/2) + 1))
			wait += jitter
			if maxDelay > 0 && wait > maxDelay {
				wait = maxDelay
			}
			sleep(wait)
		}
		if delay > 0 {
			delay *= 2
			if maxDelay > 0 && delay > maxDelay {
				delay = maxDelay
			}
		}
	}
	return err
}

// Initialize message store
func NewMessageStore(dir string) (*MessageStore, error) {
	if dir == "" {
		dir = "store"
	}
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages with WAL mode, busy timeout, and foreign keys
	dbPath := filepath.Join(dir, "messages.db")
	dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=%d&_foreign_keys=on", dbPath, sqliteBusyTimeoutMS)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Serialize access through a single connection so connection-scoped pragmas always apply.
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(fmt.Sprintf("PRAGMA busy_timeout=%d", sqliteBusyTimeoutMS)); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to set busy_timeout pragma: %v", err)
	}
	var busyTimeout int
	if err := db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to verify busy_timeout pragma: %v", err)
	}
	if busyTimeout != sqliteBusyTimeoutMS {
		db.Close()
		return nil, fmt.Errorf("unexpected busy_timeout pragma: got %d, want %d", busyTimeout, sqliteBusyTimeoutMS)
	}

	var journalMode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&journalMode); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to enable WAL journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		db.Close()
		return nil, fmt.Errorf("unexpected journal_mode: got %q, want %q", journalMode, "wal")
	}

	if _, err := db.Exec("PRAGMA synchronous=NORMAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to set synchronous pragma: %v", err)
	}

	if _, err := db.Exec("PRAGMA foreign_keys=ON"); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to enable foreign_keys pragma: %v", err)
	}
	var foreignKeys int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to verify foreign_keys pragma: %v", err)
	}
	if foreignKeys != 1 {
		db.Close()
		return nil, fmt.Errorf("unexpected foreign_keys pragma: got %d, want 1", foreignKeys)
	}

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);
		
		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	// Add locked column if it doesn't exist
	db.Exec("ALTER TABLE chats ADD COLUMN locked BOOLEAN DEFAULT 0")

	return &MessageStore{db: db, dir: dir}, nil
}

// Close closes the database connection once (safe to call multiple times).
func (store *MessageStore) Close() error {
	if store == nil || store.db == nil {
		return nil
	}
	store.closeOnce.Do(func() {
		store.closeErr = store.db.Close()
	})
	return store.closeErr
}

const upsertChatSQL = `INSERT INTO chats (jid, name, last_message_time, locked) VALUES (?, ?, ?, 0)
		 ON CONFLICT(jid) DO UPDATE SET
		   name = excluded.name,
		   last_message_time = CASE
		     WHEN chats.last_message_time IS NULL OR chats.last_message_time = '' THEN excluded.last_message_time
		     WHEN excluded.last_message_time IS NULL OR excluded.last_message_time = '' THEN chats.last_message_time
		     WHEN julianday(chats.last_message_time) IS NOT NULL AND julianday(excluded.last_message_time) IS NOT NULL THEN
		       CASE
		         WHEN julianday(excluded.last_message_time) > julianday(chats.last_message_time) THEN excluded.last_message_time
		         ELSE chats.last_message_time
		       END
		     WHEN excluded.last_message_time > chats.last_message_time THEN excluded.last_message_time
		     ELSE chats.last_message_time
		   END`

const upsertMessageSQL = `INSERT INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id, chat_jid) DO UPDATE SET
			content = CASE
				WHEN (messages.content IS NULL OR messages.content = '')
					AND excluded.content IS NOT NULL
					AND excluded.content != ''
				THEN excluded.content
				WHEN (messages.media_type IS NULL OR messages.media_type = '')
					AND trim(coalesce(messages.content, '')) != ''
					AND excluded.media_type = 'vcard'
					AND length(excluded.content) > 13 + length(trim(messages.content))
					AND lower(substr(excluded.content, 1, 13 + length(trim(messages.content)))) =
						lower('[Contact] ' || trim(messages.content) || ' | ')
				THEN excluded.content
				ELSE messages.content
			END,
			media_type = CASE
				WHEN (messages.media_type IS NULL OR messages.media_type = '')
					AND trim(coalesce(messages.content, '')) != ''
					AND excluded.media_type = 'vcard'
					AND length(excluded.content) > 13 + length(trim(messages.content))
					AND lower(substr(excluded.content, 1, 13 + length(trim(messages.content)))) =
						lower('[Contact] ' || trim(messages.content) || ' | ')
				THEN excluded.media_type
				ELSE messages.media_type
			END,
			sender = CASE
				WHEN (messages.sender IS NULL OR messages.sender = ''
					OR (messages.chat_jid LIKE '%@g.us'
						AND messages.sender = substr(messages.chat_jid, 1, instr(messages.chat_jid, '@') - 1)))
					AND excluded.sender IS NOT NULL
					AND excluded.sender != ''
					AND NOT (messages.chat_jid LIKE '%@g.us'
						AND excluded.sender = substr(messages.chat_jid, 1, instr(messages.chat_jid, '@') - 1))
				THEN excluded.sender
				ELSE messages.sender
			END`

// Store a chat in the database
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	return store.retrySQLiteBusy(func() error {
		_, err := store.db.Exec(upsertChatSQL, jid, name, lastMessageTime)
		return err
	})
}

// StoreChatAndMessage atomically upserts a chat and its message in one transaction.
func (store *MessageStore) StoreChatAndMessage(
	chatJID, chatName string,
	id, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64,
) error {
	if content == "" && mediaType == "" {
		return nil
	}
	return store.retrySQLiteBusy(func() error {
		tx, err := store.db.Begin()
		if err != nil {
			return fmt.Errorf("begin store chat+message tx: %w", err)
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()

		if _, err := tx.Exec(upsertChatSQL, chatJID, chatName, timestamp); err != nil {
			return err
		}
		if _, err := tx.Exec(
			upsertMessageSQL,
			id, chatJID, sender, content, timestamp, isFromMe,
			mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength,
		); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		committed = true
		return nil
	})
}

func (store *MessageStore) UpdateChatName(jid, name string) error {
	return store.retrySQLiteBusy(func() error {
		_, err := store.db.Exec(
			"UPDATE chats SET name = ? WHERE jid = ?",
			name, jid,
		)
		return err
	})
}

func (store *MessageStore) SetChatLocked(jid string, locked bool) error {
	return store.retrySQLiteBusy(func() error {
		_, err := store.db.Exec(
			`INSERT INTO chats (jid, locked) VALUES (?, ?)
		 ON CONFLICT(jid) DO UPDATE SET locked = excluded.locked`,
			jid, locked,
		)
		return err
	})
}

// Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	return store.retrySQLiteBusy(func() error {
		_, err := store.db.Exec(
			upsertMessageSQL,
			id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength,
		)
		return err
	})
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	return store.retrySQLiteBusy(func() error {
		_, err := store.db.Exec(
			"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
			url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
		)
		return err
	})
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

func whatsappSessionDBDSN(dir string) string {
	dbPath := filepath.Join(dir, "whatsapp.db")
	return fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=%d&_foreign_keys=on", dbPath, sqliteBusyTimeoutMS)
}

func openWhatsAppSessionStoreWithDB(ctx context.Context, dir string, dbLog waLog.Logger) (*sqlstore.Container, *sql.DB, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, nil, fmt.Errorf("failed to create store directory: %w", err)
	}
	db, err := sql.Open("sqlite3", whatsappSessionDBDSN(dir))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open whatsapp session database: %w", err)
	}
	container := sqlstore.NewWithDB(db, "sqlite3", dbLog)
	if err := container.Upgrade(ctx); err != nil {
		_ = container.Close()
		return nil, nil, fmt.Errorf("failed to upgrade whatsapp session database: %w", err)
	}
	return container, db, nil
}

func openWhatsAppSessionStore(ctx context.Context, dir string, dbLog waLog.Logger) (*sqlstore.Container, error) {
	container, _, err := openWhatsAppSessionStoreWithDB(ctx, dir, dbLog)
	return container, err
}

// MigrateLidJID atomically merges a @lid chat and its messages into pnJID.
// Any failure rolls back the transaction so original records stay intact.
func (store *MessageStore) MigrateLidJID(lidJID, pnJID string) error {
	if lidJID == "" || pnJID == "" || lidJID == pnJID {
		return nil
	}

	return store.retrySQLiteBusy(func() error {
		tx, err := store.db.Begin()
		if err != nil {
			return fmt.Errorf("begin lid migration tx: %w", err)
		}
		committed := false
		defer func() {
			if !committed {
				_ = tx.Rollback()
			}
		}()

		// No-op if the @lid chat does not exist.
		var exists int
		if err := tx.QueryRow(`SELECT 1 FROM chats WHERE jid = ?`, lidJID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("check lid chat %s: %w", maskJID(lidJID), err)
		}

		// Ensure the target chat exists
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO chats (jid, name, last_message_time, locked)
			 SELECT ?, name, last_message_time, locked FROM chats WHERE jid = ?`,
			pnJID, lidJID,
		); err != nil {
			return fmt.Errorf("ensure target chat %s: %w", maskJID(pnJID), err)
		}

		// If either side is locked, the merged phone chat stays locked
		if _, err := tx.Exec(
			`UPDATE chats SET locked = 1
			 WHERE jid = ? AND EXISTS (
				SELECT 1 FROM chats WHERE jid IN (?, ?) AND locked = 1
			 )`,
			pnJID, lidJID, pnJID,
		); err != nil {
			return fmt.Errorf("preserve lock state for %s: %w", maskJID(pnJID), err)
		}

		// Migrate messages that don't already exist under the target JID
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length)
			 SELECT id, ?, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length
			 FROM messages WHERE chat_jid = ?`,
			pnJID, lidJID,
		); err != nil {
			return fmt.Errorf("copy messages %s -> %s: %w", maskJID(lidJID), maskJID(pnJID), err)
		}

		// If the phone-JID row already exists with blank content, copy caption text from the @lid row
		if _, err := tx.Exec(
			`UPDATE messages
			 SET content = (
				SELECT src.content FROM messages src
				WHERE src.id = messages.id AND src.chat_jid = ?
				  AND src.content IS NOT NULL AND src.content != ''
			 )
			 WHERE chat_jid = ?
			   AND (content IS NULL OR content = '')
			   AND EXISTS (
				SELECT 1 FROM messages src
				WHERE src.id = messages.id AND src.chat_jid = ?
				  AND src.content IS NOT NULL AND src.content != ''
			   )`,
			lidJID, pnJID, lidJID,
		); err != nil {
			return fmt.Errorf("backfill blank content %s -> %s: %w", maskJID(lidJID), maskJID(pnJID), err)
		}

		// Update last_message_time on target chat if @lid had a newer timestamp
		if _, err := tx.Exec(
			`UPDATE chats SET last_message_time = (
				SELECT last_message_time FROM chats
				WHERE jid IN (?, ?) AND last_message_time IS NOT NULL AND last_message_time != ''
				ORDER BY julianday(last_message_time) DESC, last_message_time DESC
				LIMIT 1
			 ) WHERE jid = ?`,
			lidJID, pnJID, pnJID,
		); err != nil {
			return fmt.Errorf("update last_message_time for %s: %w", maskJID(pnJID), err)
		}

		// Delete old @lid data only after all copies and updates succeed
		if _, err := tx.Exec(`DELETE FROM messages WHERE chat_jid = ?`, lidJID); err != nil {
			return fmt.Errorf("delete old lid messages %s: %w", maskJID(lidJID), err)
		}
		if _, err := tx.Exec(`DELETE FROM chats WHERE jid = ?`, lidJID); err != nil {
			return fmt.Errorf("delete old lid chat %s: %w", maskJID(lidJID), err)
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit lid migration %s -> %s: %w", maskJID(lidJID), maskJID(pnJID), err)
		}
		committed = true
		return nil
	})
}
