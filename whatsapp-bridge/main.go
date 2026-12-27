package main

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"mime/quotedprintable"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	sqlite3 "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"

	"bytes"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// buildCommit is injected at build time via -ldflags "-X main.buildCommit=...".
var buildCommit = "dev"

type statusSource interface {
	IsConnected() bool
	IsLoggedIn() bool
	LinkedJID() string
}

type whatsmeowStatusSource struct {
	client *whatsmeow.Client
}

func (s whatsmeowStatusSource) IsConnected() bool {
	return s.client != nil && s.client.IsConnected()
}

func (s whatsmeowStatusSource) IsLoggedIn() bool {
	return s.client != nil && s.client.IsLoggedIn()
}

func (s whatsmeowStatusSource) LinkedJID() string {
	if s.client != nil && s.client.Store != nil && s.client.Store.ID != nil {
		return s.client.Store.ID.String()
	}
	return ""
}

func newStatusHandler(client *whatsmeow.Client) http.HandlerFunc {
	return newStatusHandlerWithSource(whatsmeowStatusSource{client: client})
}

func newStatusHandlerWithSource(src statusSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		connected := false
		loggedIn := false
		linkedJID := ""
		if src != nil {
			connected = src.IsConnected()
			loggedIn = src.IsLoggedIn()
			linkedJID = src.LinkedJID()
		}
		configured, identityStatus, identityMatch := evaluateIdentityMatch(expectedIdentity, linkedJID)
		ok := connected && loggedIn && (identityMatch == nil || *identityMatch)
		resp := map[string]interface{}{
			"ok":                  ok,
			"connected":           connected,
			"logged_in":           loggedIn,
			"commit":              buildCommit,
			"identity_configured": configured,
			"identity_status":     identityStatus,
			"identity_match":      identityMatch,
		}
		if accountName != "" {
			resp["account"] = accountName
		}
		json.NewEncoder(w).Encode(resp)
	}
}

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
	busySleep func(time.Duration)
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
func NewMessageStore() (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(storeDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages with WAL mode, busy timeout, and foreign keys
	dbPath := filepath.Join(storeDir, "messages.db")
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

	return &MessageStore{db: db}, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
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

// resolveToPN maps a @lid JID to the phone-number JID when the mapping exists.
// Live messages, history, and lock events must all use the same chat key.
func resolveToPN(client *whatsmeow.Client, jid types.JID) types.JID {
	if client == nil || jid.Server != "lid" {
		return jid
	}
	pn, err := client.Store.LIDs.GetPNForLID(context.Background(), jid)
	if err == nil && !pn.IsEmpty() {
		return pn
	}
	return jid
}

// resolveLiveSender returns the phone-number user string for a live message sender
// whenever resolvable, falling back to the raw sender user (e.g. unmapped LID or newsletter).
func resolveLiveSender(
	isFromMe bool,
	isGroup bool,
	sender types.JID,
	senderAlt types.JID,
	resolvedChat types.JID,
	selfUser string,
	lookupPN func(types.JID) (types.JID, bool),
) string {
	if isFromMe && selfUser != "" {
		return selfUser
	}
	if sender.Server == "s.whatsapp.net" && sender.User != "" {
		return sender.User
	}
	if sender.Server == "lid" {
		if lookupPN != nil {
			if pn, ok := lookupPN(sender); ok && !pn.IsEmpty() && pn.User != "" {
				return pn.User
			}
		}
		if senderAlt.Server == "s.whatsapp.net" && senderAlt.User != "" {
			return senderAlt.User
		}
		if !isFromMe && !isGroup && resolvedChat.Server == "s.whatsapp.net" && resolvedChat.User != "" {
			return resolvedChat.User
		}
	}
	return sender.User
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

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	}
	if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		if text := extendedText.GetText(); text != "" {
			return text
		}
	}
	if img := msg.GetImageMessage(); img != nil {
		if cap := img.GetCaption(); cap != "" {
			return cap
		}
	}
	if vid := msg.GetVideoMessage(); vid != nil {
		if cap := vid.GetCaption(); cap != "" {
			return cap
		}
	}
	if doc := msg.GetDocumentMessage(); doc != nil {
		if cap := doc.GetCaption(); cap != "" {
			return cap
		}
	}
	// History sync may still wrap documents this way; live events are usually unwrapped already.
	if dwc := msg.GetDocumentWithCaptionMessage(); dwc != nil {
		if inner := dwc.GetMessage(); inner != nil && inner != msg {
			if cap := extractTextContent(inner); cap != "" {
				return cap
			}
		}
	}

	return ""
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
}

// sendClient abstracts the WhatsApp client operations needed to send and record
// outbound messages so /api/send persistence can be tested without a live session.
type sendClient interface {
	IsConnected() bool
	Upload(ctx context.Context, plaintext []byte, appInfo whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	SendMessage(ctx context.Context, to types.JID, message *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	ResolveChatJID(jid types.JID) types.JID
	LookupLIDForPN(pn types.JID) (types.JID, bool)
	SelfUser() string
	LookupChatName(messageStore *MessageStore, jid types.JID, chatJID, sender string) string
}

type whatsmeowSendClient struct {
	client *whatsmeow.Client
}

func (w whatsmeowSendClient) IsConnected() bool {
	return w.client != nil && w.client.IsConnected()
}

func (w whatsmeowSendClient) Upload(ctx context.Context, plaintext []byte, appInfo whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	return w.client.Upload(ctx, plaintext, appInfo)
}

func (w whatsmeowSendClient) SendMessage(ctx context.Context, to types.JID, message *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	return w.client.SendMessage(ctx, to, message, extra...)
}

func (w whatsmeowSendClient) ResolveChatJID(jid types.JID) types.JID {
	return resolveToPN(w.client, jid)
}

func (w whatsmeowSendClient) LookupLIDForPN(pn types.JID) (types.JID, bool) {
	if w.client == nil || w.client.Store == nil || w.client.Store.LIDs == nil {
		return types.JID{}, false
	}
	lid, err := w.client.Store.LIDs.GetLIDForPN(context.Background(), pn)
	if err != nil || lid.IsEmpty() {
		return types.JID{}, false
	}
	return lid, true
}

func (w whatsmeowSendClient) SelfUser() string {
	if w.client != nil && w.client.Store != nil && w.client.Store.ID != nil {
		return w.client.Store.ID.User
	}
	return ""
}

func (w whatsmeowSendClient) LookupChatName(messageStore *MessageStore, jid types.JID, chatJID, sender string) string {
	return GetChatName(w.client, messageStore, jid, chatJID, nil, sender, waLog.Noop)
}

func recordSentMessage(sc sendClient, messageStore *MessageStore, recipientJID types.JID, sendResp whatsmeow.SendResponse, msg *waProto.Message) error {
	if messageStore == nil {
		return nil
	}
	msgID := string(sendResp.ID)
	if msgID == "" {
		return errors.New("send response missing message ID")
	}

	resolvedChat := sc.ResolveChatJID(recipientJID)
	chatJID := resolvedChat.String()
	if err := reconcileLidAlias(messageStore, recipientJID, resolvedChat, sc.LookupLIDForPN, nil); err != nil {
		return fmt.Errorf("reconcile alias for %s: %w", maskJID(chatJID), err)
	}
	sender := sc.SelfUser()
	ts := sendResp.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	chatName := sc.LookupChatName(messageStore, resolvedChat, chatJID, resolvedChat.User)
	content := extractTextContent(msg)
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg)
	if err := messageStore.StoreChatAndMessage(
		chatJID,
		chatName,
		msgID,
		sender,
		content,
		ts,
		true,
		mediaType,
		filename,
		url,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
	); err != nil {
		return fmt.Errorf("store sent message %s for %s: %w", msgID, maskJID(chatJID), err)
	}
	return nil
}

// Function to send a WhatsApp message and record it in messages.db.
func sendWhatsAppMessage(client *whatsmeow.Client, messageStore *MessageStore, recipient string, message string, mediaPath string) (bool, string) {
	return sendWhatsAppMessageWithClient(whatsmeowSendClient{client: client}, messageStore, recipient, message, mediaPath)
}

func sendWhatsAppMessageWithClient(sc sendClient, messageStore *MessageStore, recipient string, message string, mediaPath string) (bool, string) {
	if sc == nil || !sc.IsConnected() {
		return false, "Not connected to WhatsApp"
	}

	// Create JID for recipient
	var recipientJID types.JID
	var err error

	// Check if recipient is a JID
	isJID := strings.Contains(recipient, "@")

	if isJID {
		// Parse the JID string
		recipientJID, err = types.ParseJID(recipient)
		if err != nil {
			return false, fmt.Sprintf("Error parsing JID: %v", err)
		}
	} else {
		// Create JID from phone number
		recipientJID = types.JID{
			User:   recipient,
			Server: "s.whatsapp.net", // For personal chats
		}
	}

	msg := &waProto.Message{}

	// Check if we have media to send
	if mediaPath != "" {
		// Validate and read media file strictly inside the allowed staging dir
		mediaData, safeName, err := readStagedMediaFile(mediaPath)
		if err != nil {
			if errors.Is(err, errMediaPathNotAllowed) {
				return false, err.Error()
			}
			return false, fmt.Sprintf("Error reading media file: %v", err)
		}

		// Determine media type and mime type based on file extension
		fileExt := strings.TrimPrefix(strings.ToLower(filepath.Ext(safeName)), ".")
		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		// Named document types
		case "pdf":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/pdf"
		case "docx":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
		case "xlsx":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
		case "pptx":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
		case "doc":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/msword"
		case "xls":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/vnd.ms-excel"
		case "ppt":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/vnd.ms-powerpoint"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/octet-stream"
		}

		// Upload media to WhatsApp servers
		resp, err := sc.Upload(context.Background(), mediaData, mediaType)
		if err != nil {
			return false, fmt.Sprintf("Error uploading media: %v", err)
		}

		fmt.Println("Media uploaded")
		fmt.Printf("Media mimetype=%s\n", mimeType)

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaAudio:
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err)
				}
			} else {
				fmt.Printf("Not an Ogg Opus file: %s\n", mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaDocument:
			msg.DocumentMessage = &waProto.DocumentMessage{
				Title:         proto.String(safeName),
				FileName:      proto.String(safeName),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		}
	} else {
		msg.Conversation = proto.String(message)
	}

	// Send message
	sendResp, err := sc.SendMessage(context.Background(), recipientJID, msg)

	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err)
	}

	if err := recordSentMessage(sc, messageStore, recipientJID, sendResp, msg); err != nil {
		fmt.Printf("Warning: sent message id=%s to=%s but failed to record locally: %v\n", sendResp.ID, maskJID(recipient), err)
		return true, fmt.Sprintf("Message sent to %s (warning: failed to persist locally)", recipient)
	}

	return true, fmt.Sprintf("Message sent to %s", recipient)
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}

	// Unwrap documents sent with captions so media metadata isn't dropped
	if dwc := msg.GetDocumentWithCaptionMessage(); dwc != nil {
		if inner := dwc.GetMessage(); inner != nil && inner != msg {
			return extractMediaInfo(inner)
		}
	}

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + time.Now().Format("20060102_150405") + ".jpg",
			img.GetURL(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + time.Now().Format("20060102_150405") + ".mp4",
			vid.GetURL(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + time.Now().Format("20060102_150405") + ".ogg",
			aud.GetURL(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = "document_" + time.Now().Format("20060102_150405")
		}
		return "document", filename,
			doc.GetURL(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	// Check for sticker message
	if stk := msg.GetStickerMessage(); stk != nil {
		return "sticker", "sticker_" + time.Now().Format("20060102_150405") + ".webp",
			stk.GetURL(), stk.GetMediaKey(), stk.GetFileSHA256(), stk.GetFileEncSHA256(), stk.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

// unwrapMessage unwraps FutureProofMessage containers (ephemeral, view-once,
// document-with-caption) so inner payloads like ContactMessage are visible.
func unwrapMessage(msg *waProto.Message) *waProto.Message {
	curr := msg
	for i := 0; i < 8 && curr != nil; i++ {
		var next *waProto.Message
		switch {
		case curr.GetEphemeralMessage().GetMessage() != nil:
			next = curr.GetEphemeralMessage().GetMessage()
		case curr.GetViewOnceMessage().GetMessage() != nil:
			next = curr.GetViewOnceMessage().GetMessage()
		case curr.GetViewOnceMessageV2().GetMessage() != nil:
			next = curr.GetViewOnceMessageV2().GetMessage()
		case curr.GetViewOnceMessageV2Extension().GetMessage() != nil:
			next = curr.GetViewOnceMessageV2Extension().GetMessage()
		case curr.GetDocumentWithCaptionMessage().GetMessage() != nil:
			next = curr.GetDocumentWithCaptionMessage().GetMessage()
		}
		if next == nil || next == curr {
			break
		}
		curr = next
	}
	return curr
}

type parsedVCard struct {
	name   string
	phones []string
	emails []string
	org    string
}

func unescapeVCardValue(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case 'n', 'N':
				b.WriteByte(' ')
				i++
				continue
			case ',', ';', '\\':
				b.WriteByte(s[i+1])
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return strings.TrimSpace(b.String())
}

func splitUnescapedSemicolons(s string) []string {
	var parts []string
	var cur strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			cur.WriteByte(s[i])
			cur.WriteByte(s[i+1])
			i++
			continue
		}
		if s[i] == ';' {
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(s[i])
	}
	parts = append(parts, cur.String())
	return parts
}

func normalizePhoneKey(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else if r == '+' && b.Len() == 0 && i == 0 {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return strings.TrimSpace(s)
	}
	return b.String()
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func parseVCard(vcard string) parsedVCard {
	var res parsedVCard
	if strings.TrimSpace(vcard) == "" {
		return res
	}

	// Normalize CRLF and CR to LF, then unfold folded continuation lines.
	normalized := strings.ReplaceAll(vcard, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	rawLines := strings.Split(normalized, "\n")
	lines := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		if len(lines) > 0 && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
			lines[len(lines)-1] += line[1:]
			continue
		}
		lines = append(lines, line)
	}

	var fnName, nName string
	seenPhones := make(map[string]bool)
	seenEmails := make(map[string]bool)

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		colonIdx := strings.IndexByte(line, ':')
		if colonIdx <= 0 {
			continue
		}
		propSection := line[:colonIdx]
		rawVal := strings.TrimSpace(line[colonIdx+1:])

		propParts := strings.Split(propSection, ";")
		propName := strings.TrimSpace(propParts[0])
		if dotIdx := strings.LastIndexByte(propName, '.'); dotIdx >= 0 {
			propName = propName[dotIdx+1:]
		}
		propName = strings.ToUpper(propName)

		var waid, charset string
		isQP := false
		for _, param := range propParts[1:] {
			p := strings.TrimSpace(param)
			upperP := strings.ToUpper(p)
			if strings.HasPrefix(upperP, "WAID=") {
				waid = strings.TrimSpace(p[5:])
			}
			if strings.HasPrefix(upperP, "CHARSET=") {
				charset = strings.Trim(strings.TrimSpace(upperP[8:]), `"'`)
			}
			if upperP == "QUOTED-PRINTABLE" || strings.HasPrefix(upperP, "ENCODING=QUOTED-PRINTABLE") {
				isQP = true
			}
		}

		if isQP && rawVal != "" {
			var decoded bytes.Buffer
			if _, err := decoded.ReadFrom(quotedprintable.NewReader(strings.NewReader(rawVal))); err == nil {
				decodedBytes := decoded.Bytes()
				switch {
				case utf8.Valid(decodedBytes):
					rawVal = strings.TrimSpace(string(decodedBytes))
				case charset == "ISO-8859-1" || charset == "LATIN1" || charset == "LATIN-1":
					var b strings.Builder
					b.Grow(len(decodedBytes))
					for _, c := range decodedBytes {
						b.WriteRune(rune(c))
					}
					rawVal = strings.TrimSpace(b.String())
				}
			}
		}

		switch propName {
		case "FN":
			if fnName == "" {
				fnName = unescapeVCardValue(rawVal)
			}
		case "N":
			if nName == "" {
				comps := splitUnescapedSemicolons(rawVal)
				// vCard N order: Family;Given;Additional;Prefix;Suffix
				order := []int{3, 1, 2, 0, 4}
				var nameParts []string
				for _, idx := range order {
					if idx < len(comps) {
						if v := unescapeVCardValue(comps[idx]); v != "" {
							nameParts = append(nameParts, v)
						}
					}
				}
				nName = strings.Join(nameParts, " ")
			}
		case "TEL":
			phone := rawVal
			if len(phone) >= 4 && strings.EqualFold(phone[:4], "tel:") {
				phone = strings.TrimSpace(phone[4:])
			}
			phone = unescapeVCardValue(phone)
			if phone == "" && waid != "" {
				if isDigitsOnly(waid) {
					phone = "+" + waid
				} else {
					phone = waid
				}
			}
			if phone != "" {
				key := normalizePhoneKey(phone)
				if !seenPhones[key] {
					seenPhones[key] = true
					res.phones = append(res.phones, phone)
				}
			}
		case "EMAIL":
			email := unescapeVCardValue(rawVal)
			if email != "" {
				key := strings.ToLower(email)
				if !seenEmails[key] {
					seenEmails[key] = true
					res.emails = append(res.emails, email)
				}
			}
		case "ORG":
			if res.org == "" {
				comps := splitUnescapedSemicolons(rawVal)
				var orgParts []string
				for _, c := range comps {
					if v := unescapeVCardValue(c); v != "" {
						orgParts = append(orgParts, v)
					}
				}
				res.org = strings.Join(orgParts, ", ")
			}
		}
	}

	if fnName != "" {
		res.name = fnName
	} else {
		res.name = nName
	}
	return res
}

func formatContactCard(cm *waProto.ContactMessage) string {
	if cm == nil {
		return ""
	}
	displayName := strings.TrimSpace(cm.GetDisplayName())
	vcard := strings.TrimSpace(cm.GetVcard())
	parsed := parseVCard(vcard)

	name := displayName
	if name == "" {
		name = parsed.name
	}

	var parts []string
	if name != "" {
		parts = append(parts, name)
	}
	if len(parsed.phones) > 0 {
		parts = append(parts, "Tel: "+strings.Join(parsed.phones, ", "))
	}
	if len(parsed.emails) > 0 {
		parts = append(parts, "Email: "+strings.Join(parsed.emails, ", "))
	}
	if parsed.org != "" && parsed.org != name {
		parts = append(parts, "Org: "+parsed.org)
	}

	if len(parts) > 0 {
		return strings.ToValidUTF8("[Contact] "+strings.Join(parts, " | "), "\uFFFD")
	}
	if vcard != "" {
		if snippet := collapseWhitespace(vcard); snippet != "" {
			return strings.ToValidUTF8("[Contact] "+truncateRunes(snippet, 200), "\uFFFD")
		}
	}
	return "[Contact]"
}

// extractContact returns a readable text form and media_type "vcard" for a
// ContactMessage or ContactsArrayMessage (including wrapped ephemeral/view-once messages).
func extractContact(msg *waProto.Message) (content string, mediaType string) {
	inner := unwrapMessage(msg)
	if inner == nil {
		return "", ""
	}
	if cm := inner.GetContactMessage(); cm != nil {
		return formatContactCard(cm), "vcard"
	}
	if arr := inner.GetContactsArrayMessage(); arr != nil {
		var cards []string
		for _, cm := range arr.GetContacts() {
			if cm == nil {
				continue
			}
			cards = append(cards, formatContactCard(cm))
		}
		if len(cards) > 0 {
			return strings.Join(cards, "\n"), "vcard"
		}
		if dn := strings.TrimSpace(arr.GetDisplayName()); dn != "" {
			return strings.ToValidUTF8("[Contact] "+dn, "\uFFFD"), "vcard"
		}
		return "[Contact]", "vcard"
	}
	return "", ""
}

// extractReaction returns a stored text form and media_type "reaction" for a
// ReactionMessage. An empty emoji means the reaction was removed.
func extractReaction(msg *waProto.Message) (content string, mediaType string) {
	if msg == nil {
		return "", ""
	}
	r := msg.GetReactionMessage()
	if r == nil {
		return "", ""
	}
	target := r.GetKey().GetID()
	if r.GetText() == "" {
		return fmt.Sprintf("[reaction removed from %s]", target), "reaction"
	}
	return fmt.Sprintf("[reaction %s to %s]", r.GetText(), target), "reaction"
}

// messageFieldNames lists which top-level fields are set on a message proto,
// so a skipped message's type shows up in the log.
func messageFieldNames(msg *waProto.Message) string {
	if msg == nil {
		return "nil"
	}
	var names []string
	msg.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		names = append(names, string(fd.Name()))
		return true
	})
	if len(names) == 0 {
		return "empty"
	}
	return strings.Join(names, ",")
}

// reconcileLidAlias atomically merges any pre-existing @lid chat/messages into
// the canonical @s.whatsapp.net chat once a verified LID-to-PN mapping is known.
func reconcileLidAlias(
	messageStore *MessageStore,
	rawChat, resolvedChat types.JID,
	lookupLID func(types.JID) (types.JID, bool),
	logger waLog.Logger,
) error {
	if messageStore == nil {
		return nil
	}
	pnJID := resolvedChat.String()
	if rawChat.Server == "lid" && resolvedChat.Server == "s.whatsapp.net" && rawChat.String() != pnJID {
		if err := messageStore.MigrateLidJID(rawChat.String(), pnJID); err != nil {
			if logger != nil {
				logger.Warnf("Failed to reconcile @lid alias %s -> %s: %v", maskJID(rawChat.String()), maskJID(pnJID), err)
			}
			return err
		}
		return nil
	}
	if resolvedChat.Server == "s.whatsapp.net" && lookupLID != nil {
		if lid, ok := lookupLID(resolvedChat); ok && !lid.IsEmpty() && lid.Server == "lid" {
			if err := messageStore.MigrateLidJID(lid.String(), pnJID); err != nil {
				if logger != nil {
					logger.Warnf("Failed to reconcile @lid alias %s -> %s: %v", maskJID(lid.String()), maskJID(pnJID), err)
				}
				return err
			}
		}
	}
	return nil
}

// Handle regular incoming messages with media support
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) {
	// Save message to database. Always store under the phone JID so lock
	// status (written on the PN) applies to the live thread, not a LID twin.
	chat := resolveToPN(client, msg.Info.Chat)
	chatJID := chat.String()
	var selfUser string
	var lookupPN func(types.JID) (types.JID, bool)
	var lookupLID func(types.JID) (types.JID, bool)
	if client != nil && client.Store != nil {
		if client.Store.ID != nil {
			selfUser = client.Store.ID.User
		}
		if client.Store.LIDs != nil {
			lookupPN = func(lid types.JID) (types.JID, bool) {
				pn, err := client.Store.LIDs.GetPNForLID(context.Background(), lid)
				if err != nil || pn.IsEmpty() {
					return types.JID{}, false
				}
				return pn, true
			}
			lookupLID = func(pn types.JID) (types.JID, bool) {
				lid, err := client.Store.LIDs.GetLIDForPN(context.Background(), pn)
				if err != nil || lid.IsEmpty() {
					return types.JID{}, false
				}
				return lid, true
			}
		}
	}
	if err := reconcileLidAlias(messageStore, msg.Info.Chat, chat, lookupLID, logger); err != nil {
		return
	}
	sender := resolveLiveSender(
		msg.Info.IsFromMe,
		msg.Info.IsGroup,
		msg.Info.Sender,
		msg.Info.SenderAlt,
		chat,
		selfUser,
		lookupPN,
	)

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages)
	name := GetChatName(client, messageStore, chat, chatJID, nil, sender, logger)

	// Update chat in database with the message timestamp (keeps last message time updated)
	err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp)
	if err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	// Extract text content
	content := extractTextContent(msg.Message)
	notifyLiveCaption(chatJID, msg.Info.ID, content)

	// Extract media info
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message)

	// Contact cards and reactions have no text or downloadable media of their own
	if content == "" && mediaType == "" {
		content, mediaType = extractContact(msg.Message)
	}
	if content == "" && mediaType == "" {
		content, mediaType = extractReaction(msg.Message)
	}

	// Skip if there's no content and no media, but log it so drops are visible
	if content == "" && mediaType == "" {
		fmt.Printf("[%s] SKIP live msg id=%s chat=%s from_me=%v type=%s\n",
			msg.Info.Timestamp.Format("2006-01-02 15:04:05"), msg.Info.ID, chatJID, msg.Info.IsFromMe, messageFieldNames(msg.Message))
		return
	}

	// Store message in database
	err = messageStore.StoreMessage(
		msg.Info.ID,
		chatJID,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
	)

	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
	} else {
		// Log message reception
		timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
		direction := "←"
		if msg.Info.IsFromMe {
			direction = "→"
		}

		// Log based on message type
		if mediaType != "" {
			fmt.Printf("[%s] %s %s: [%s] text_len=%d\n", timestamp, direction, maskJID(sender), mediaType, len(content))
		} else if content != "" {
			fmt.Printf("[%s] %s %s: text_len=%d\n", timestamp, direction, maskJID(sender), len(content))
		}
	}
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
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

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

type downloadClient interface {
	lidResolver
	Download(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error)
}

type whatsmeowDownloadClient struct {
	client *whatsmeow.Client
}

func (c whatsmeowDownloadClient) ResolvePNForLID(lid types.JID) (types.JID, bool, error) {
	return whatsmeowLIDResolver{client: c.client}.ResolvePNForLID(lid)
}

func (c whatsmeowDownloadClient) LookupLIDForPN(pn types.JID) (types.JID, bool, error) {
	return whatsmeowLIDResolver{client: c.client}.LookupLIDForPN(pn)
}

func (c whatsmeowDownloadClient) Download(ctx context.Context, msg whatsmeow.DownloadableMessage) ([]byte, error) {
	if c.client == nil {
		return nil, errors.New("not connected to WhatsApp")
	}
	return c.client.Download(ctx, msg)
}

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
	return downloadMediaWithClient(whatsmeowDownloadClient{client: client}, messageStore, messageID, chatJID)
}

func downloadMediaWithClient(client downloadClient, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
	locked, err := isChatLocked(client, messageStore, chatJID)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to check chat lock status: %w", err)
	}
	if locked {
		return false, "", "", "", errChatLocked
	}

	// Query the database for the message
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	// First, check if we already have this file
	chatDir := fmt.Sprintf("%s/%s", storeDir, strings.ReplaceAll(chatJID, ":", "_"))
	localPath := ""

	// Get media info from the database
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// Try to get basic info if extended info isn't available
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)

		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to find message: %v", err)
		}
	}

	// Check if this is a media message
	if mediaType == "" {
		return false, "", "", "", fmt.Errorf("not a media message")
	}

	// Create directory for the chat if it doesn't exist
	if err := os.MkdirAll(chatDir, 0755); err != nil {
		return false, "", "", "", fmt.Errorf("failed to create chat directory: %v", err)
	}

	// Sanitize filename so path separators cannot escape chatDir
	safeFilename := filepath.Base(filename)
	if safeFilename == "" || safeFilename == "." || safeFilename == ".." || safeFilename == string(filepath.Separator) {
		safeFilename = fmt.Sprintf("media_%s", messageID)
	}
	// Generate a local path for the file
	localPath = filepath.Join(chatDir, safeFilename)

	// Get absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}

	// Check if file already exists
	if _, err := os.Stat(localPath); err == nil {
		// File exists, return it
		return true, mediaType, filename, absPath, nil
	}

	// If we don't have all the media info we need, we can't download
	if url == "" || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", fmt.Errorf("incomplete media information for download")
	}

	fmt.Printf("Attempting to download media for message %s in chat %s...\n", messageID, maskJID(chatJID))

	// Extract direct path from URL
	directPath := extractDirectPathFromURL(url)

	// Create a downloader that implements DownloadableMessage
	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	case "sticker":
		waMediaType = whatsmeow.MediaImage
	default:
		return false, "", "", "", fmt.Errorf("unsupported media type: %s", mediaType)
	}

	downloader := &MediaDownloader{
		URL:           url,
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	if client == nil {
		return false, "", "", "", fmt.Errorf("not connected to WhatsApp")
	}

	// Download the media using whatsmeow client
	mediaData, err := client.Download(context.Background(), downloader)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	// Save the downloaded media to file
	if err := os.WriteFile(localPath, mediaData, 0644); err != nil {
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}

	fmt.Printf("Successfully downloaded %s media to %s (%d bytes)\n", mediaType, absPath, len(mediaData))
	return true, mediaType, filename, absPath, nil
}

// Extract direct path from a WhatsApp media URL, keeping the signed query
// string byte-for-byte so WhatsApp's CDN does not reject history-synced media
// with HTTP 403.
func extractDirectPathFromURL(rawURL string) string {
	// Example URL: https://mmg.whatsapp.net/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=...
	parsed, err := neturl.Parse(rawURL)
	if err != nil {
		parts := strings.SplitN(rawURL, ".net/", 2)
		if len(parts) < 2 {
			return rawURL
		}
		return "/" + parts[1]
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return rawURL
	}
	pathPart := parsed.EscapedPath()
	if pathPart == "" {
		return rawURL
	}
	if !strings.HasPrefix(pathPart, "/") {
		pathPart = "/" + pathPart
	}
	if parsed.RawQuery != "" {
		return pathPart + "?" + parsed.RawQuery
	}
	return pathPart
}

type liveCaptionWaitKey struct {
	chatJID   string
	messageID string
}

// liveCaptionWaits lets /api/refetch-caption observe captions from a live proto
// (placeholder resend or on-demand history), not from a store recopy.
var liveCaptionWaits sync.Map // map[liveCaptionWaitKey]chan string

func normalizeCaptionChatJID(rawChatJID string) string {
	trimmed := strings.TrimSpace(rawChatJID)
	if trimmed == "" {
		return ""
	}
	if parsed, err := types.ParseJID(trimmed); err == nil && parsed.User != "" && parsed.Server != "" {
		return parsed.ToNonAD().String()
	}
	return trimmed
}

func canonicalCaptionChatJID(resolver lidResolver, chatJID types.JID) string {
	nonAD := chatJID.ToNonAD()
	if resolver != nil && nonAD.Server == types.HiddenUserServer {
		if pn, ok, err := resolver.ResolvePNForLID(nonAD); err == nil && ok && !pn.IsEmpty() {
			return pn.ToNonAD().String()
		}
	}
	return nonAD.String()
}

func notifyLiveCaption(chatJID, id, caption string) {
	chatKey := normalizeCaptionChatJID(chatJID)
	id = strings.TrimSpace(id)
	if chatKey == "" || id == "" {
		return
	}
	if ch, ok := liveCaptionWaits.Load(liveCaptionWaitKey{chatJID: chatKey, messageID: id}); ok {
		select {
		case ch.(chan string) <- caption:
		default:
		}
	}
}

func parseProbablySenderJID(raw, chatJID string) types.JID {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		jid, err := types.ParseJID(chatJID)
		if err == nil {
			return jid
		}
		return types.EmptyJID
	}
	if strings.Contains(raw, "@") {
		jid, err := types.ParseJID(raw)
		if err == nil {
			return jid
		}
	}
	// Stored senders are often a LID user part with no server.
	if len(raw) >= 13 {
		if jid, err := types.ParseJID(raw + "@lid"); err == nil {
			return jid
		}
	}
	if jid, err := types.ParseJID(raw + "@s.whatsapp.net"); err == nil {
		return jid
	}
	return types.EmptyJID
}

func newSendHandler(sc sendClient, messageStore *MessageStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !requireBridgeToken(w, r) {
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" {
			http.Error(w, "Message or media path is required", http.StatusBadRequest)
			return
		}

		if req.MediaPath != "" {
			if _, _, err := validateStagedMediaPath(req.MediaPath); err != nil {
				w.Header().Set("Content-Type", "application/json")
				if errors.Is(err, errMediaPathNotAllowed) {
					w.WriteHeader(http.StatusForbidden)
					json.NewEncoder(w).Encode(SendMessageResponse{
						Success: false,
						Message: err.Error(),
					})
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(SendMessageResponse{
					Success: false,
					Message: fmt.Sprintf("Error reading media file: %v", err),
				})
				return
			}
		}

		fmt.Printf("Send request to=%s text_len=%d media=%v\n", maskJID(req.Recipient), len(req.Message), req.MediaPath != "")

		// Send the message and persist it to messages.db on success
		success, message := sendWhatsAppMessageWithClient(sc, messageStore, req.Recipient, req.Message, req.MediaPath)
		fmt.Printf("Send result to=%s success=%v\n", maskJID(req.Recipient), success)
		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Set appropriate status code
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}

		// Send response
		json.NewEncoder(w).Encode(SendMessageResponse{
			Success: success,
			Message: message,
		})
	}
}

func newDownloadHandler(client downloadClient, messageStore *MessageStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !requireBridgeToken(w, r) {
			return
		}

		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		req.MessageID = strings.TrimSpace(req.MessageID)
		req.ChatJID = strings.TrimSpace(req.ChatJID)
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		success, mediaType, filename, path, err := downloadMediaWithClient(client, messageStore, req.MessageID, req.ChatJID)
		w.Header().Set("Content-Type", "application/json")

		if errors.Is(err, errChatLocked) {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: "chat is locked",
			})
			return
		}

		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filename,
			Path:     path,
		})
	}
}

type refetchCaptionClient interface {
	IsConnected() bool
	IsLoggedIn() bool
	ResolvePNForLID(lid types.JID) (types.JID, bool, error)
	LookupLIDForPN(pn types.JID) (types.JID, bool, error)
	GenerateMessageID() types.MessageID
	BuildUnavailableMessageRequest(chat, sender types.JID, id string) *waProto.Message
	BuildHistorySyncRequest(lastKnownMessageInfo *types.MessageInfo, count int) *waProto.Message
	SendPeerMessage(ctx context.Context, msg *waProto.Message) (whatsmeow.SendResponse, error)
}

func newRefetchCaptionHandler(client refetchCaptionClient, messageStore *MessageStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !requireBridgeToken(w, r) {
			return
		}
		var req struct {
			Messages []struct {
				ChatJID   string `json:"chat_jid"`
				MessageID string `json:"message_id"`
				Sender    string `json:"sender"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		type itemResult struct {
			ChatJID   string `json:"chat_jid"`
			MessageID string `json:"message_id"`
			Caption   string `json:"caption"`
			Source    string `json:"source"`
			Error     string `json:"error,omitempty"`
		}
		results := make([]itemResult, len(req.Messages))
		waiters := make([]chan string, len(req.Messages))
		waitKeys := make([]liveCaptionWaitKey, len(req.Messages))
		chatsToFallback := map[string]types.JID{}

		for i, item := range req.Messages {
			chatStr := strings.TrimSpace(item.ChatJID)
			msgID := strings.TrimSpace(item.MessageID)
			results[i] = itemResult{ChatJID: chatStr, MessageID: msgID, Source: "not_fetched"}
			if chatStr == "" || msgID == "" {
				results[i].Error = "chat_jid and message_id are required"
				continue
			}
			chatJID, err := types.ParseJID(chatStr)
			if err != nil || chatJID.User == "" || chatJID.Server == "" {
				results[i].Error = "invalid chat_jid"
				continue
			}
			locked, err := isChatLocked(client, messageStore, chatStr)
			if err != nil {
				results[i].Error = fmt.Sprintf("failed to check chat lock status: %v", err)
				continue
			}
			if locked {
				results[i].Source = "refused_locked"
				results[i].Error = "chat is locked"
				continue
			}
			if client == nil || !client.IsConnected() || !client.IsLoggedIn() {
				results[i].Error = "client not connected"
				continue
			}
			senderJID := parseProbablySenderJID(item.Sender, chatStr)
			ch := make(chan string, 1)
			waitKey := liveCaptionWaitKey{
				chatJID:   canonicalCaptionChatJID(client, chatJID),
				messageID: msgID,
			}
			waiters[i] = ch
			waitKeys[i] = waitKey
			liveCaptionWaits.Store(waitKey, ch)
			peerMsg := client.BuildUnavailableMessageRequest(chatJID, senderJID, msgID)
			if _, err := client.SendPeerMessage(context.Background(), peerMsg); err != nil {
				results[i].Error = fmt.Sprintf("placeholder resend request failed: %v", err)
				liveCaptionWaits.Delete(waitKey)
				waiters[i] = nil
				continue
			}
			chatsToFallback[chatStr] = chatJID
			fmt.Printf("Requested live proto resend for %s in %s\n", msgID, maskJID(chatStr))
		}

		deadline := time.Now().Add(18 * time.Second)
		for i, ch := range waiters {
			msgID := results[i].MessageID
			if ch == nil || msgID == "" {
				continue
			}
			wait := time.Until(deadline)
			if wait < 0 {
				wait = 0
			}
			select {
			case cap := <-ch:
				results[i].Caption = cap
				results[i].Source = "live_proto"
				results[i].Error = ""
				liveCaptionWaits.Delete(waitKeys[i])
				waiters[i] = nil
			case <-time.After(wait):
			}
		}

		// Fallback: ask the phone for recent history in chats still missing a proto.
		// Use a synthetic "now" cursor so the response can include the target
		// (history-on-demand returns messages immediately before the cursor).
		needFallback := false
		for _, ch := range waiters {
			if ch != nil {
				needFallback = true
				break
			}
		}
		if needFallback && client != nil && client.IsConnected() && client.IsLoggedIn() {
			for chatStr, chatJID := range chatsToFallback {
				stillNeed := false
				for i := range req.Messages {
					if results[i].ChatJID == chatStr && waiters[i] != nil {
						stillNeed = true
						break
					}
				}
				if !stillNeed {
					continue
				}
				msgInfo := &types.MessageInfo{
					MessageSource: types.MessageSource{Chat: chatJID, IsFromMe: true},
					ID:            client.GenerateMessageID(),
					Timestamp:     time.Now().Add(2 * time.Second),
				}
				histMsg := client.BuildHistorySyncRequest(msgInfo, 50)
				if _, err := client.SendPeerMessage(context.Background(), histMsg); err != nil {
					fmt.Printf("Fallback history request failed for %s: %v\n", maskJID(chatStr), err)
				} else {
					fmt.Printf("Requested on-demand history for %s to recover captions\n", maskJID(chatStr))
				}
				time.Sleep(300 * time.Millisecond)
			}
			deadline = time.Now().Add(20 * time.Second)
			for i, ch := range waiters {
				msgID := results[i].MessageID
				if ch == nil || msgID == "" {
					continue
				}
				wait := time.Until(deadline)
				if wait < 0 {
					wait = 0
				}
				select {
				case cap := <-ch:
					results[i].Caption = cap
					results[i].Source = "live_proto"
					results[i].Error = ""
				case <-time.After(wait):
					if results[i].Error == "" {
						results[i].Error = "could not read the live proto"
					}
					results[i].Source = "not_fetched"
				}
				liveCaptionWaits.Delete(waitKeys[i])
			}
		} else {
			for i, ch := range waiters {
				if ch == nil {
					continue
				}
				if results[i].Source != "live_proto" {
					results[i].Source = "not_fetched"
					if results[i].Error == "" {
						results[i].Error = "could not read the live proto"
					}
				}
				liveCaptionWaits.Delete(waitKeys[i])
			}
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":      true,
			"results": results,
		})
	}
}

// newRESTMux builds the HTTP handler mux for the bridge REST API.
func newRESTMux(client *whatsmeow.Client, messageStore *MessageStore) *http.ServeMux {
	mux := http.NewServeMux()

	// Handler for sending messages
	mux.HandleFunc("/api/send", newSendHandler(whatsmeowSendClient{client: client}, messageStore))

	// Handler for downloading media
	mux.HandleFunc("/api/download", newDownloadHandler(whatsmeowDownloadClient{client: client}, messageStore))

	// Handler for lightweight liveness/session status — used by CoS watchdog
	mux.HandleFunc("/api/status", newStatusHandler(client))

	// Ask the linked primary phone for the original message proto (caption),
	// then return ImageMessage/VideoMessage/DocumentMessage.GetCaption().
	// This sends a peer-data request to Binny's own device only — it does not
	// send a chat message to the contact.
	mux.HandleFunc("/api/refetch-caption", newRefetchCaptionHandler(whatsmeowBackfillClient{client: client}, messageStore))

	// Backfill previously dropped or name-only WhatsApp contact cards.
	mux.HandleFunc("/api/backfill-vcard", newBackfillVCardHandler(
		whatsmeowBackfillClient{client: client},
		messageStore,
		defaultBackfillVCardConfig(),
	))

	return mux
}

// Start a REST API server to expose the WhatsApp client functionality.
// Port 0 binds an OS-assigned ephemeral loopback port (127.0.0.1:0).
func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, port int) (*http.Server, net.Listener, error) {
	if bridgeToken == "" {
		if bridgeAllowUnauthenticated {
			fmt.Println("auth: BRIDGE_TOKEN is empty; BRIDGE_ALLOW_UNAUTHENTICATED enabled (local dev/test only)")
		} else {
			fmt.Println("auth: BRIDGE_TOKEN is empty; protected endpoints will fail closed with 401")
		}
	}
	mux := newRESTMux(client, messageStore)
	serverAddr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", serverAddr)
	if err != nil {
		return nil, nil, err
	}
	srv := &http.Server{Handler: mux}
	fmt.Printf("REST API server listening on http://%s\n", ln.Addr().String())

	// Run server in a goroutine so it doesn't block
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Printf("REST API server error: %v\n", err)
		}
	}()

	return srv, ln, nil
}

var storeDir = "store"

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

func waitForShutdown(srv *http.Server) {
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)
	<-exitChan
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
}

func main() {
	if v := os.Getenv("WHATSAPP_STORE_DIR"); v != "" {
		storeDir = v
	}
	port := 8080
	if v := os.Getenv("WHATSAPP_PORT"); v != "" {
		if p, err := fmt.Sscanf(v, "%d", &port); p != 1 || err != nil || port < 0 {
			port = 8080
		}
	}

	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	if os.Getenv("WHATSAPP_OFFLINE") == "1" || strings.EqualFold(os.Getenv("WHATSAPP_OFFLINE"), "true") {
		messageStore, err := NewMessageStore()
		if err != nil {
			logger.Errorf("Failed to initialize message store: %v", err)
			os.Exit(1)
		}
		defer messageStore.Close()

		srv, ln, err := startRESTServer(nil, messageStore, port)
		if err != nil {
			logger.Errorf("Failed to start REST API server: %v", err)
			os.Exit(1)
		}

		fmt.Printf("Offline REST server is running on http://%s. Press Ctrl+C to exit.\n", ln.Addr().String())
		waitForShutdown(srv)
		return
	}

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	container, err := openWhatsAppSessionStore(context.Background(), storeDir, dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	client.EmitAppStateEventsOnFullSync = true
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}

	// Initialize message store
	messageStore, err := NewMessageStore()
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.AppState:
			if len(v.Index) >= 2 && v.Index[0] == "lock" {
				chatJID := v.Index[1]
				action := v.GetLockChatAction()
				if action != nil {
					locked := action.GetLocked()
					resolvedJID := chatJID
					parsedJID, err := types.ParseJID(chatJID)
					if err == nil {
						resolvedJID = resolveToPN(client, parsedJID).String()
					}
					logger.Infof("Chat %s (resolved: %s) lock status changed to: %v", chatJID, resolvedJID, locked)
					if err := messageStore.SetChatLocked(resolvedJID, locked); err != nil {
						logger.Warnf("Failed to update lock status for %s: %v", resolvedJID, err)
					}
					if resolvedJID != chatJID {
						if err := messageStore.SetChatLocked(chatJID, locked); err != nil {
							logger.Warnf("Failed to update lock status for %s: %v", chatJID, err)
						}
					}
				}
			}

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")
			if client.IsLoggedIn() || (client.Store != nil && client.Store.ID != nil) {
				if err := removePairingQR(storeDir); err != nil {
					logger.Warnf("Failed to remove pairing QR file: %v", err)
				}
			}
			// Migrate any @lid JIDs from previous syncs to @s.whatsapp.net
			go migrateLidJIDs(client, messageStore, logger)
			// Request history sync to backfill chats with few stored messages
			go requestHistorySync(client, messageStore)
			go syncContactNames(client, messageStore, logger)
			// Fetch app state to get current lock status for all chats
			go func() {
				time.Sleep(3 * time.Second)
				logger.Infof("Fetching app state for lock status...")
				err := client.FetchAppState(context.Background(), appstate.WAPatchRegularLow, true, false)
				if err != nil {
					logger.Warnf("Failed to fetch app state for lock status: %v", err)
				} else {
					logger.Infof("App state fetch complete")
				}
			}()

		case *events.LoggedOut:
			logger.Warnf("Device logged out, please scan QR code to log in again")
		}
	})

	// Create channel to track connection success
	connected := make(chan bool, 1)

	// Connect to WhatsApp
	if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		// Print QR code for pairing with phone; ensure last-qr.txt is removed once pairing finishes or exits.
		if consumePairingQR(
			storeDir,
			qrChan,
			func(code string) {
				fmt.Println("\nScan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(code, qrterminal.L, os.Stdout)
			},
			func(op string, err error) {
				logger.Warnf("Failed to %s pairing QR file: %v", op, err)
			},
		) {
			connected <- true
		}

		// Wait for connection
		select {
		case <-connected:
			fmt.Println("\nSuccessfully connected and authenticated!")
		case <-time.After(3 * time.Minute):
			_ = removePairingQR(storeDir)
			logger.Errorf("Timeout waiting for QR code scan")
			return
		}
	} else {
		// Already logged in, remove any stale pairing QR and connect
		if err := removePairingQR(storeDir); err != nil {
			logger.Warnf("Failed to remove stale pairing QR file: %v", err)
		}
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}
		connected <- true
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if !client.IsConnected() {
		logger.Errorf("Failed to establish stable connection")
		return
	}

	fmt.Println("\n✓ Connected to WhatsApp! Type 'help' for commands.")

	// Start REST API server. In production (non-offline) mode, keep WhatsApp
	// event ingestion running even if the REST listener fails to bind.
	srv, _, err := startRESTServer(client, messageStore, port)
	if err != nil {
		logger.Errorf("Failed to start REST API server on 127.0.0.1:%d (WhatsApp ingestion will continue): %v", port, err)
	}

	if srv != nil {
		fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")
	} else {
		fmt.Println("WhatsApp client is running without REST server. Press Ctrl+C to disconnect and exit.")
	}

	waitForShutdown(srv)
	fmt.Println("Disconnecting...")
	client.Disconnect()
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", chatJID, existingName)
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", chatJID)

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			if client != nil {
				groupInfo, err := client.GetGroupInfo(context.Background(), jid)
				if err == nil && groupInfo.Name != "" {
					name = groupInfo.Name
				}
			}
			if name == "" {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", name)
	} else {
		// This is an individual contact
		logger.Infof("Getting name for contact: %s", chatJID)

		// Just use contact info (full name)
		if client != nil && client.Store != nil && client.Store.Contacts != nil {
			contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
			if err == nil && contact.FullName != "" {
				name = contact.FullName
			}
		}
		if name == "" {
			if sender != "" {
				// Fallback to sender
				name = sender
			} else {
				// Last fallback to JID
				name = jid.User
			}
		}

		logger.Infof("Using contact name: %s", name)
	}

	return name
}

func syncContactNames(client *whatsmeow.Client, messageStore *MessageStore, logger waLog.Logger) {
	contacts, err := client.Store.Contacts.GetAllContacts(context.Background())
	if err != nil {
		logger.Warnf("Failed to get contacts: %v", err)
		return
	}

	updated := 0
	for jid, contact := range contacts {
		// Skip locked ID contacts
		if jid.Server == "lid" {
			continue
		}

		name := contact.FullName
		if name == "" {
			name = contact.PushName
		}
		if name == "" {
			name = contact.BusinessName
		}
		if name == "" {
			continue
		}

		chatJID := jid.String()
		err := messageStore.UpdateChatName(chatJID, name)
		if err != nil {
			logger.Warnf("Failed to update name for %s: %v", chatJID, err)
		} else {
			updated++
		}
	}
	logger.Infof("Contact sync: updated %d names from %d contacts", updated, len(contacts))
}

// Handle history sync events
// resolveHistorySender picks the stored sender value for a history-synced message.
// On history-synced group messages, Key.Participant is often empty and the sender
// sits on WebMessageInfo.Participant (field 5).
func resolveHistorySender(isFromMe bool, keyParticipant, infoParticipant, chatUser, selfUser string, lookupPN func(types.JID) (types.JID, bool)) string {
	if isFromMe {
		if selfUser != "" {
			return selfUser
		}
		return chatUser
	}
	rawParticipant := keyParticipant
	if rawParticipant == "" {
		rawParticipant = infoParticipant
	}
	if rawParticipant == "" {
		return chatUser
	}
	senderJID, err := types.ParseJID(rawParticipant)
	if err != nil {
		return rawParticipant
	}
	if senderJID.Server == "lid" && lookupPN != nil {
		if pn, ok := lookupPN(senderJID); ok && !pn.IsEmpty() && pn.User != "" {
			return pn.User
		}
	}
	if senderJID.User != "" {
		return senderJID.User
	}
	return rawParticipant
}

func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger) {
	fmt.Printf("Received history sync event with %d conversations\n", len(historySync.Data.Conversations))

	syncedCount := 0
	for _, conversation := range historySync.Data.Conversations {
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		chatJID := *conversation.ID

		// Try to parse the JID
		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", chatJID, err)
			continue
		}

		rawJID := jid
		var lookupLID func(types.JID) (types.JID, bool)
		if client != nil && client.Store != nil && client.Store.LIDs != nil {
			lookupLID = func(pn types.JID) (types.JID, bool) {
				lid, err := client.Store.LIDs.GetLIDForPN(context.Background(), pn)
				if err != nil || lid.IsEmpty() {
					return types.JID{}, false
				}
				return lid, true
			}
		}

		// Resolve @lid JID to @s.whatsapp.net JID
		if jid.Server == "lid" {
			if client == nil || client.Store == nil || client.Store.LIDs == nil {
				logger.Warnf("Could not resolve @lid JID %s, skipping conversation", maskJID(chatJID))
				continue
			}
			pn, err := client.Store.LIDs.GetPNForLID(context.Background(), jid)
			if err == nil && !pn.IsEmpty() {
				logger.Infof("Resolved @lid JID %s -> %s", maskJID(chatJID), maskJID(pn.String()))
				chatJID = pn.String()
				jid = pn
			} else {
				logger.Warnf("Could not resolve @lid JID %s, skipping conversation", maskJID(chatJID))
				continue
			}
		}

		if err := reconcileLidAlias(messageStore, rawJID, jid, lookupLID, logger); err != nil {
			continue
		}

		// Get appropriate chat name by passing the history sync conversation directly
		name := GetChatName(client, messageStore, jid, chatJID, conversation, "", logger)

		// Process messages
		messages := conversation.Messages
		if len(messages) > 0 {
			// Update chat with the latest message timestamp in this history page;
			// StoreChat preserves any newer timestamp already recorded.
			var maxTS uint64
			for _, m := range messages {
				if m == nil || m.Message == nil {
					continue
				}
				if ts := m.Message.GetMessageTimestamp(); ts > maxTS {
					maxTS = ts
				}
			}
			if maxTS == 0 {
				continue
			}

			timestamp := time.Unix(int64(maxTS), 0)
			if err := messageStore.StoreChat(chatJID, name, timestamp); err != nil {
				logger.Warnf("Failed to store chat: %v", err)
			}

			// Store messages
			for _, msg := range messages {
				if msg == nil || msg.Message == nil {
					continue
				}

				// Extract text content (includes image/video/document captions)
				var content string
				if msg.Message.Message != nil {
					content = extractTextContent(msg.Message.Message)
				}

				// Extract media info
				var mediaType, filename, url string
				var mediaKey, fileSHA256, fileEncSHA256 []byte
				var fileLength uint64

				if msg.Message.Message != nil {
					mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength = extractMediaInfo(msg.Message.Message)
				}

				// Log the message content for debugging
				logger.Debugf("History message text_len=%d media_type=%v", len(content), mediaType)

				// Contact cards and reactions have no text or downloadable media of their own
				if content == "" && mediaType == "" && msg.Message.Message != nil {
					content, mediaType = extractContact(msg.Message.Message)
				}
				if content == "" && mediaType == "" && msg.Message.Message != nil {
					content, mediaType = extractReaction(msg.Message.Message)
				}

				// Skip messages with no content and no media, but log it
				if content == "" && mediaType == "" {
					fmt.Printf("SKIP history msg id=%s chat=%s from_me=%v type=%s\n",
						msg.Message.GetKey().GetID(), chatJID, msg.Message.GetKey().GetFromMe(), messageFieldNames(msg.Message.Message))
					continue
				}

				// Determine sender
				isFromMe := msg.Message.GetKey().GetFromMe()
				selfUser := ""
				if client != nil && client.Store != nil && client.Store.ID != nil {
					selfUser = client.Store.ID.User
				}
				var lookupPN func(types.JID) (types.JID, bool)
				if client != nil && client.Store != nil && client.Store.LIDs != nil {
					lookupPN = func(lid types.JID) (types.JID, bool) {
						pn, err := client.Store.LIDs.GetPNForLID(context.Background(), lid)
						if err == nil && !pn.IsEmpty() {
							return pn, true
						}
						return types.EmptyJID, false
					}
				}
				sender := resolveHistorySender(
					isFromMe,
					msg.Message.GetKey().GetParticipant(),
					msg.Message.GetParticipant(),
					jid.User,
					selfUser,
					lookupPN,
				)

				// Store message
				msgID := ""
				if msg.Message.Key != nil && msg.Message.Key.ID != nil {
					msgID = *msg.Message.Key.ID
				}
				notifyLiveCaption(chatJID, msgID, content)

				// Get message timestamp
				timestamp := time.Time{}
				if ts := msg.Message.GetMessageTimestamp(); ts != 0 {
					timestamp = time.Unix(int64(ts), 0)
				} else {
					continue
				}

				err = messageStore.StoreMessage(
					msgID,
					chatJID,
					sender,
					content,
					timestamp,
					isFromMe,
					mediaType,
					filename,
					url,
					mediaKey,
					fileSHA256,
					fileEncSHA256,
					fileLength,
				)
				if err != nil {
					logger.Warnf("Failed to store history message: %v", err)
				} else {
					syncedCount++
					// Log successful message storage
					if mediaType != "" {
						logger.Infof("Stored message: [%s] %s -> %s: [%s] text_len=%d",
							timestamp.Format("2006-01-02 15:04:05"), maskJID(sender), maskJID(chatJID), mediaType, len(content))
					} else {
						logger.Infof("Stored message: [%s] %s -> %s: text_len=%d",
							timestamp.Format("2006-01-02 15:04:05"), maskJID(sender), maskJID(chatJID), len(content))
					}
				}
			}
		}
	}

	fmt.Printf("History sync complete. Stored %d messages.\n", syncedCount)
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

// migrateLidJIDs resolves any existing @lid JIDs in the database to @s.whatsapp.net JIDs.
// This is a one-time cleanup for data stored before @lid resolution was added to history sync.
func migrateLidJIDs(client *whatsmeow.Client, messageStore *MessageStore, logger waLog.Logger) {
	if client == nil || client.Store == nil || client.Store.LIDs == nil || messageStore == nil {
		return
	}

	// Find all @lid chat JIDs
	rows, err := messageStore.db.Query(`SELECT DISTINCT jid FROM chats WHERE jid LIKE '%@lid'`)
	if err != nil {
		logger.Warnf("Failed to query @lid chats for migration: %v", err)
		return
	}
	defer rows.Close()

	var lidJIDs []string
	for rows.Next() {
		var jid string
		if err := rows.Scan(&jid); err != nil {
			logger.Warnf("Failed to scan @lid chat JID: %v", err)
			return
		}
		lidJIDs = append(lidJIDs, jid)
	}
	if err := rows.Err(); err != nil {
		logger.Warnf("Failed iterating @lid chats for migration: %v", err)
		return
	}
	rows.Close()

	if len(lidJIDs) == 0 {
		return
	}

	logger.Infof("Migrating %d @lid JIDs to @s.whatsapp.net...", len(lidJIDs))
	migrated := 0

	for _, lidJID := range lidJIDs {
		parsedJID, err := types.ParseJID(lidJID)
		if err != nil {
			logger.Warnf("Failed to parse @lid JID %s: %v", lidJID, err)
			continue
		}

		pn, err := client.Store.LIDs.GetPNForLID(context.Background(), parsedJID)
		if err != nil || pn.IsEmpty() {
			logger.Warnf("Could not resolve @lid JID %s, skipping", lidJID)
			continue
		}

		pnJID := pn.String()
		logger.Infof("Migrating @lid JID %s -> %s", lidJID, pnJID)

		if err := messageStore.MigrateLidJID(lidJID, pnJID); err != nil {
			logger.Warnf("Failed to migrate @lid JID %s -> %s: %v", maskJID(lidJID), maskJID(pnJID), err)
			continue
		}

		migrated++
	}

	logger.Infof("@lid migration complete: %d/%d JIDs migrated", migrated, len(lidJIDs))
}

// Request on-demand history sync for chats that have few stored messages.
// For each chat, finds the oldest known message and requests older history.
func requestHistorySync(client *whatsmeow.Client, messageStore *MessageStore) {
	if client == nil || !client.IsConnected() || client.Store.ID == nil {
		fmt.Println("Client not ready for history sync.")
		return
	}

	// Wait for connection to stabilize
	time.Sleep(5 * time.Second)

	if !client.IsConnected() {
		fmt.Println("Client disconnected before history sync could start.")
		return
	}

	// Query chats and their oldest message
	rows, err := messageStore.db.Query(`
		SELECT m.chat_jid, m.id, m.is_from_me, m.timestamp, COUNT(*) as msg_count
		FROM messages m
		JOIN chats c ON m.chat_jid = c.jid
		GROUP BY m.chat_jid
		HAVING msg_count < 20
		ORDER BY c.last_message_time DESC
		LIMIT 50
	`)
	if err != nil {
		fmt.Printf("Failed to query chats for history sync: %v\n", err)
		return
	}
	defer rows.Close()

	type chatInfo struct {
		jid       string
		msgID     string
		fromMe    bool
		timestamp time.Time
	}

	// For each chat, find the oldest message
	var chats []chatInfo
	for rows.Next() {
		var ci chatInfo
		var msgCount int
		if err := rows.Scan(&ci.jid, &ci.msgID, &ci.fromMe, &ci.timestamp, &msgCount); err != nil {
			continue
		}
		chats = append(chats, ci)
	}
	rows.Close()

	// Now get the actual oldest message per chat
	for _, ci := range chats {
		var oldest chatInfo
		oldest.jid = ci.jid
		err := messageStore.db.QueryRow(`
			SELECT id, is_from_me, timestamp FROM messages
			WHERE chat_jid = ? ORDER BY timestamp ASC LIMIT 1
		`, ci.jid).Scan(&oldest.msgID, &oldest.fromMe, &oldest.timestamp)
		if err != nil {
			continue
		}

		chatJID, err := types.ParseJID(oldest.jid)
		if err != nil {
			continue
		}

		msgInfo := &types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     chatJID,
				IsFromMe: oldest.fromMe,
			},
			ID:        oldest.msgID,
			Timestamp: oldest.timestamp,
		}

		historyMsg := client.BuildHistorySyncRequest(msgInfo, 50)
		if historyMsg == nil {
			continue
		}

		_, err = client.SendPeerMessage(context.Background(), historyMsg)
		if err != nil {
			fmt.Printf("Failed to request history for %s: %v\n", oldest.jid, err)
		} else {
			fmt.Printf("Requested history sync for %s (before %s)\n", oldest.jid, oldest.timestamp.Format("2006-01-02 15:04:05"))
		}

		// Rate limit to avoid flooding
		time.Sleep(2 * time.Second)
	}

	fmt.Printf("History sync requests complete for %d chats.\n", len(chats))
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	var sampleRate uint32 = 48000 // Default Opus sample rate
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Check if we have enough data to read Ogg page header
		if i+27 >= len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// Look for "OpusHead" marker in this page
			pageData := data[i : i+pageSize]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+12 < len(pageData) {
				// Found OpusHead, extract sample rate and pre-skip
				// OpusHead format: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
				headPos += 8 // Skip "OpusHead" marker
				// PreSkip is 2 bytes at offset 10
				if headPos+12 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					fmt.Printf("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
				}
			}
		}

		// Keep track of last valid granule position
		if granulePos != 0 {
			lastGranule = granulePos
		}

		// Move to next page
		i += pageSize
	}

	if !foundOpusHead {
		fmt.Println("Warning: OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		fmt.Printf("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		fmt.Println("Warning: No valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	fmt.Printf("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}
