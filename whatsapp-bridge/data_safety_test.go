package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func TestMigrateLidJIDAtomicAndLockPreserving(t *testing.T) {
	origStoreDir := storeDir
	storeDir = t.TempDir()
	t.Cleanup(func() { storeDir = origStoreDir })

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	lidJID := "999000111222@lid"
	pnJID := "15550100777@s.whatsapp.net"
	older := time.Unix(1700000100, 0).UTC()
	newer := time.Unix(1700000200, 0).UTC()

	// Seed target PN chat (unlocked, older) with a blank-content media row for overlapping ID.
	if err := store.StoreChat(pnJID, "Target Contact", older); err != nil {
		t.Fatalf("StoreChat pn: %v", err)
	}
	if err := store.StoreMessage("m-shared", pnJID, "15550100777", "", older, false, "image", "img.jpg", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage pn: %v", err)
	}

	// Seed @lid chat (locked, newer) with the caption for m-shared plus a second unique message.
	if err := store.StoreChat(lidJID, "LID Contact", newer); err != nil {
		t.Fatalf("StoreChat lid: %v", err)
	}
	if err := store.SetChatLocked(lidJID, true); err != nil {
		t.Fatalf("SetChatLocked lid: %v", err)
	}
	if err := store.StoreMessage("m-shared", lidJID, "999000111222", "caption from lid", older, false, "image", "img.jpg", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage lid shared: %v", err)
	}
	if err := store.StoreMessage("m-lid-only", lidJID, "999000111222", "only on lid", newer, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage lid only: %v", err)
	}

	// Inject a real SQLite failure right at the final DELETE step so every prior
	// copy/update statement runs inside the transaction before aborting.
	_, err = store.db.Exec(`
		CREATE TRIGGER fail_lid_chat_delete
		BEFORE DELETE ON chats
		WHEN OLD.jid LIKE '%@lid'
		BEGIN
			SELECT RAISE(ABORT, 'simulated mid-migration failure');
		END;
	`)
	if err != nil {
		t.Fatalf("create abort trigger: %v", err)
	}

	err = store.MigrateLidJID(lidJID, pnJID)
	if err == nil || !strings.Contains(err.Error(), "simulated mid-migration failure") {
		t.Fatalf("MigrateLidJID error = %v, want simulated mid-migration failure", err)
	}

	// Verify full rollback: @lid chat and messages intact; pnJID untouched.
	var lidCount, lidMsgCount, pnMsgCount int
	var pnLocked, lidLocked bool
	var pnSharedContent string
	if err := store.db.QueryRow("SELECT COUNT(*) FROM chats WHERE jid = ?", lidJID).Scan(&lidCount); err != nil {
		t.Fatalf("query lid chat: %v", err)
	}
	if err := store.db.QueryRow("SELECT COUNT(*) FROM messages WHERE chat_jid = ?", lidJID).Scan(&lidMsgCount); err != nil {
		t.Fatalf("query lid msgs: %v", err)
	}
	if err := store.db.QueryRow("SELECT COUNT(*) FROM messages WHERE chat_jid = ?", pnJID).Scan(&pnMsgCount); err != nil {
		t.Fatalf("query pn msgs: %v", err)
	}
	if err := store.db.QueryRow("SELECT locked FROM chats WHERE jid = ?", pnJID).Scan(&pnLocked); err != nil {
		t.Fatalf("query pn locked: %v", err)
	}
	if err := store.db.QueryRow("SELECT locked FROM chats WHERE jid = ?", lidJID).Scan(&lidLocked); err != nil {
		t.Fatalf("query lid locked: %v", err)
	}
	if err := store.db.QueryRow("SELECT content FROM messages WHERE id = 'm-shared' AND chat_jid = ?", pnJID).Scan(&pnSharedContent); err != nil {
		t.Fatalf("query pn shared content: %v", err)
	}
	if lidCount != 1 || lidMsgCount != 2 || !lidLocked {
		t.Fatalf("rollback failed for @lid: chatCount=%d msgCount=%d locked=%v, want 1, 2, true", lidCount, lidMsgCount, lidLocked)
	}
	if pnMsgCount != 1 || pnLocked || pnSharedContent != "" {
		t.Fatalf("rollback leaked partial writes to pnJID: msgCount=%d locked=%v content=%q, want 1, false, \"\"", pnMsgCount, pnLocked, pnSharedContent)
	}

	// Drop trigger and run clean migration.
	if _, err := store.db.Exec(`DROP TRIGGER fail_lid_chat_delete`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if err := store.MigrateLidJID(lidJID, pnJID); err != nil {
		t.Fatalf("MigrateLidJID after trigger drop: %v", err)
	}

	if err := store.db.QueryRow("SELECT COUNT(*) FROM chats WHERE jid = ?", lidJID).Scan(&lidCount); err != nil {
		t.Fatalf("query lid chat post-migration: %v", err)
	}
	if err := store.db.QueryRow("SELECT COUNT(*) FROM messages WHERE chat_jid = ?", lidJID).Scan(&lidMsgCount); err != nil {
		t.Fatalf("query lid msgs post-migration: %v", err)
	}
	if err := store.db.QueryRow("SELECT COUNT(*) FROM messages WHERE chat_jid = ?", pnJID).Scan(&pnMsgCount); err != nil {
		t.Fatalf("query pn msgs post-migration: %v", err)
	}
	var pnLastTime time.Time
	if err := store.db.QueryRow("SELECT locked, last_message_time FROM chats WHERE jid = ?", pnJID).Scan(&pnLocked, &pnLastTime); err != nil {
		t.Fatalf("query pn chat post-migration: %v", err)
	}
	if err := store.db.QueryRow("SELECT content FROM messages WHERE id = 'm-shared' AND chat_jid = ?", pnJID).Scan(&pnSharedContent); err != nil {
		t.Fatalf("query pn shared content post-migration: %v", err)
	}

	if lidCount != 0 || lidMsgCount != 0 {
		t.Fatalf("@lid records not cleaned up: chatCount=%d msgCount=%d", lidCount, lidMsgCount)
	}
	if pnMsgCount != 2 || !pnLocked || pnSharedContent != "caption from lid" {
		t.Fatalf("post-migration pn state wrong: msgCount=%d locked=%v content=%q", pnMsgCount, pnLocked, pnSharedContent)
	}
	if !pnLastTime.Equal(newer) {
		t.Fatalf("post-migration last_message_time = %v, want %v", pnLastTime, newer)
	}

	// Self-migration guard must be a safe no-op.
	if err := store.MigrateLidJID(pnJID, pnJID); err != nil {
		t.Fatalf("self MigrateLidJID: %v", err)
	}
	if err := store.db.QueryRow("SELECT COUNT(*) FROM messages WHERE chat_jid = ?", pnJID).Scan(&pnMsgCount); err != nil {
		t.Fatalf("query pn msgs after self-migration: %v", err)
	}
	if pnMsgCount != 2 {
		t.Fatalf("self-migration modified pnJID messages: got %d, want 2", pnMsgCount)
	}

	// Stricter lock also preserved when target PN is locked and @lid is unlocked.
	lid2 := "999000333444@lid"
	pn2 := "15550100888@s.whatsapp.net"
	if err := store.StoreChat(pn2, "Locked Target", older); err != nil {
		t.Fatalf("StoreChat pn2: %v", err)
	}
	if err := store.SetChatLocked(pn2, true); err != nil {
		t.Fatalf("SetChatLocked pn2: %v", err)
	}
	if err := store.StoreChat(lid2, "Unlocked LID", newer); err != nil {
		t.Fatalf("StoreChat lid2: %v", err)
	}
	if err := store.StoreMessage("m-lid2", lid2, "999000333444", "from unlocked lid", newer, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage lid2: %v", err)
	}
	if err := store.MigrateLidJID(lid2, pn2); err != nil {
		t.Fatalf("MigrateLidJID lid2->pn2: %v", err)
	}
	var pn2Locked bool
	if err := store.db.QueryRow("SELECT locked FROM chats WHERE jid = ?", pn2).Scan(&pn2Locked); err != nil {
		t.Fatalf("query pn2 locked: %v", err)
	}
	if !pn2Locked {
		t.Fatalf("pn2 lock lost after merging unlocked @lid")
	}
}

type fakeSendClient struct {
	connected  bool
	selfUser   string
	lidToPN    map[string]types.JID
	nextResp   whatsmeow.SendResponse
	uploadResp whatsmeow.UploadResponse
	sentMsgs   []*waProto.Message
}

func (f *fakeSendClient) IsConnected() bool { return f.connected }

func (f *fakeSendClient) Upload(_ context.Context, _ []byte, _ whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	return f.uploadResp, nil
}

func (f *fakeSendClient) SendMessage(_ context.Context, _ types.JID, message *waProto.Message, _ ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	f.sentMsgs = append(f.sentMsgs, message)
	return f.nextResp, nil
}

func (f *fakeSendClient) ResolveChatJID(jid types.JID) types.JID {
	if pn, ok := f.lidToPN[jid.String()]; ok {
		return pn
	}
	return jid
}

func (f *fakeSendClient) LookupLIDForPN(pn types.JID) (types.JID, bool) {
	pnStr := pn.String()
	for lidStr, mappedPN := range f.lidToPN {
		if mappedPN.String() == pnStr {
			lid, err := types.ParseJID(lidStr)
			if err == nil && !lid.IsEmpty() {
				return lid, true
			}
		}
	}
	return types.JID{}, false
}

func (f *fakeSendClient) SelfUser() string { return f.selfUser }

func (f *fakeSendClient) LookupChatName(messageStore *MessageStore, jid types.JID, chatJID, sender string) string {
	return GetChatName(nil, messageStore, jid, chatJID, nil, sender, waLog.Noop)
}

func TestSendHandlerRecordsMessageAndDeduplicatesEcho(t *testing.T) {
	origStoreDir := storeDir
	origToken := bridgeToken
	origWarn := bridgeTokenWarnOnly
	dir := t.TempDir()
	storeDir = dir
	bridgeToken = ""
	bridgeTokenWarnOnly = false
	t.Cleanup(func() {
		storeDir = origStoreDir
		bridgeToken = origToken
		bridgeTokenWarnOnly = origWarn
	})

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	pnJID := "15550100123@s.whatsapp.net"
	lidJID := "888000111222@lid"
	parsedPN, _ := types.ParseJID(pnJID)
	sentTS := time.Unix(1700001234, 0).UTC()

	fc := &fakeSendClient{
		connected: true,
		selfUser:  "15550100000",
		lidToPN:   map[string]types.JID{lidJID: parsedPN},
		nextResp: whatsmeow.SendResponse{
			ID:        types.MessageID("WA-SENT-001"),
			Timestamp: sentTS,
		},
	}

	handler := newSendHandler(fc, store)

	// Send via /api/send using @lid recipient; should resolve and store under pnJID.
	req := httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(
		`{"recipient":"`+lidJID+`","message":"hello from api send"}`,
	))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/send status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp SendMessageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode /api/send: %v", err)
	}
	if !resp.Success {
		t.Fatalf("expected success=true, got %+v", resp)
	}

	// Verify immediate visibility in messages.db under canonical pnJID, and that
	// unsaved direct chat name falls back to recipient user (not SelfUser).
	var gotID, gotSender, gotContent string
	var gotTS time.Time
	var gotFromMe bool
	if err := store.db.QueryRow(
		`SELECT id, sender, content, timestamp, is_from_me FROM messages WHERE id = ? AND chat_jid = ?`,
		"WA-SENT-001", pnJID,
	).Scan(&gotID, &gotSender, &gotContent, &gotTS, &gotFromMe); err != nil {
		t.Fatalf("read sent message from db: %v", err)
	}
	if gotID != "WA-SENT-001" || gotSender != "15550100000" || gotContent != "hello from api send" || !gotFromMe || !gotTS.Equal(sentTS) {
		t.Fatalf("unexpected stored sent row: id=%q sender=%q content=%q fromMe=%v ts=%v", gotID, gotSender, gotContent, gotFromMe, gotTS)
	}
	var gotChatName string
	if err := store.db.QueryRow(`SELECT name FROM chats WHERE jid = ?`, pnJID).Scan(&gotChatName); err != nil {
		t.Fatalf("read chat name: %v", err)
	}
	if gotChatName != "15550100123" {
		t.Fatalf("chat name = %q, want recipient user %q (must not store SelfUser)", gotChatName, "15550100123")
	}

	// Unmapped @lid send followed by phone-resolved echo must reconcile into one row.
	unmappedLID := "888000999111@lid"
	latePN := "15550100456@s.whatsapp.net"
	parsedLatePN, _ := types.ParseJID(latePN)
	parsedUnmappedLID, _ := types.ParseJID(unmappedLID)
	lateTS := time.Unix(1700001250, 0).UTC()
	fc.nextResp = whatsmeow.SendResponse{ID: "WA-SENT-UNMAPPED-LID", Timestamp: lateTS}

	req = httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(
		`{"recipient":"`+unmappedLID+`","message":"sent before lid mapping existed"}`,
	))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unmapped @lid /api/send status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	// Mapping becomes known when echo arrives under latePN.
	if err := reconcileLidAlias(store, parsedUnmappedLID, parsedLatePN, nil, waLog.Noop); err != nil {
		t.Fatalf("reconcileLidAlias: %v", err)
	}
	handleMessage(nil, store, &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     parsedLatePN,
				Sender:   types.JID{User: "15550100000", Server: "s.whatsapp.net"},
				IsFromMe: true,
			},
			ID:        "WA-SENT-UNMAPPED-LID",
			Timestamp: lateTS,
		},
		Message: &waProto.Message{
			Conversation: proto.String("sent before lid mapping existed"),
		},
	}, waLog.Noop)

	var totalAcrossChats, lidChatLeft int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id = 'WA-SENT-UNMAPPED-LID'`).Scan(&totalAcrossChats); err != nil {
		t.Fatalf("count across chats: %v", err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM chats WHERE jid = ?`, unmappedLID).Scan(&lidChatLeft); err != nil {
		t.Fatalf("count unmapped lid chat: %v", err)
	}
	if totalAcrossChats != 1 || lidChatLeft != 0 {
		t.Fatalf("late LID reconciliation failed: totalAcrossChats=%d lidChatLeft=%d, want 1, 0", totalAcrossChats, lidChatLeft)
	}

	// Interrupted/failed outbound persistence must roll back the chat timestamp,
	// mask the JID in the error, and still return success=true with a local-persistence warning.
	if _, err := store.db.Exec(`
		CREATE TRIGGER fail_outbound_insert
		BEFORE INSERT ON messages
		WHEN NEW.id = 'WA-SENT-FAIL-LOCAL'
		BEGIN
			SELECT RAISE(ABORT, 'simulated outbound insert failure');
		END;
	`); err != nil {
		t.Fatalf("create outbound abort trigger: %v", err)
	}
	failTS := time.Unix(1700009999, 0).UTC()
	fc.nextResp = whatsmeow.SendResponse{ID: "WA-SENT-FAIL-LOCAL", Timestamp: failTS}

	recErr := recordSentMessage(fc, store, parsedPN, fc.nextResp, &waProto.Message{Conversation: proto.String("will fail locally")})
	if recErr == nil || !strings.Contains(recErr.Error(), "simulated outbound insert failure") {
		t.Fatalf("recordSentMessage err = %v, want simulated outbound insert failure", recErr)
	}
	if strings.Contains(recErr.Error(), pnJID) {
		t.Fatalf("recordSentMessage error leaked raw JID %q: %v", pnJID, recErr)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(
		`{"recipient":"`+pnJID+`","message":"will fail locally"}`,
	))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("failed-local-persist /api/send status = %d, want 200", rec.Code)
	}
	var failResp SendMessageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &failResp); err != nil {
		t.Fatalf("decode failed-local-persist resp: %v", err)
	}
	if !failResp.Success || !strings.Contains(failResp.Message, "failed to persist locally") {
		t.Fatalf("unexpected failed-local-persist response: %+v", failResp)
	}
	var pnLastTime time.Time
	if err := store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid = ?`, pnJID).Scan(&pnLastTime); err != nil {
		t.Fatalf("read pn last_message_time: %v", err)
	}
	if !pnLastTime.Equal(sentTS) {
		t.Fatalf("chats.last_message_time advanced to %v on aborted message insert, want rollback to %v", pnLastTime, sentTS)
	}
	if _, err := store.db.Exec(`DROP TRIGGER fail_outbound_insert`); err != nil {
		t.Fatalf("drop outbound trigger: %v", err)
	}

	// Simulate an echoed live event with the same WhatsApp message ID -> no duplicate row.
	echoEvt := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     parsedPN,
				Sender:   types.JID{User: "15550100000", Server: "s.whatsapp.net"},
				IsFromMe: true,
			},
			ID:        "WA-SENT-001",
			Timestamp: sentTS,
		},
		Message: &waProto.Message{
			Conversation: proto.String("hello from api send"),
		},
	}
	handleMessage(nil, store, echoEvt, waLog.Noop)

	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid = ?`, pnJID).Scan(&count); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if count != 1 {
		t.Fatalf("message count after echo = %d, want 1", count)
	}

	// Also verify media send records media metadata and caption.
	pdfPath := filepath.Join(dir, "sample.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4 synthetic"), 0644); err != nil {
		t.Fatalf("write sample.pdf: %v", err)
	}
	mediaTS := time.Unix(1700001300, 0).UTC()
	fc.nextResp = whatsmeow.SendResponse{ID: "WA-SENT-DOC-002", Timestamp: mediaTS}
	fc.uploadResp = whatsmeow.UploadResponse{
		URL:           "https://mmg.whatsapp.net/v/synthetic.enc",
		DirectPath:    "/v/synthetic.enc",
		MediaKey:      []byte{1, 2, 3},
		FileSHA256:    []byte{4, 5, 6},
		FileEncSHA256: []byte{7, 8, 9},
		FileLength:    18,
	}
	mediaBody, _ := json.Marshal(SendMessageRequest{
		Recipient: pnJID,
		Message:   "attached pdf",
		MediaPath: pdfPath,
	})
	req = httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewReader(mediaBody))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("media /api/send status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	var mType, mFile, mContent, mURL string
	var mLen uint64
	if err := store.db.QueryRow(
		`SELECT media_type, filename, content, url, file_length FROM messages WHERE id = ? AND chat_jid = ?`,
		"WA-SENT-DOC-002", pnJID,
	).Scan(&mType, &mFile, &mContent, &mURL, &mLen); err != nil {
		t.Fatalf("read sent media message: %v", err)
	}
	if mType != "document" || mFile != "sample.pdf" || mContent != "attached pdf" || mURL != fc.uploadResp.URL || mLen != 18 {
		t.Fatalf("unexpected media row: type=%q file=%q content=%q url=%q len=%d", mType, mFile, mContent, mURL, mLen)
	}
}

func runUnderRealSQLiteBusy(t *testing.T, store *MessageStore, dbPath string, writeOp func() error) {
	t.Helper()
	if _, err := store.db.Exec("PRAGMA busy_timeout=5"); err != nil {
		t.Fatalf("set short busy_timeout: %v", err)
	}

	holder, err := sql.Open("sqlite3", "file:"+dbPath+"?_busy_timeout=15000")
	if err != nil {
		t.Fatalf("open holder: %v", err)
	}
	defer holder.Close()
	holder.SetMaxOpenConns(1)

	holderConn, err := holder.Conn(context.Background())
	if err != nil {
		t.Fatalf("holder.Conn: %v", err)
	}
	defer holderConn.Close()

	if _, err := holderConn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("holder BEGIN IMMEDIATE: %v", err)
	}

	busyObserved := make(chan struct{})
	lockReleased := make(chan struct{})
	var busyOnce sync.Once
	store.busySleep = func(time.Duration) {
		busyOnce.Do(func() { close(busyObserved) })
		select {
		case <-lockReleased:
		case <-time.After(5 * time.Second):
		}
	}
	defer func() { store.busySleep = nil }()

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- writeOp()
	}()

	select {
	case <-busyObserved:
	case err := <-writeDone:
		t.Fatalf("write returned before SQLITE_BUSY contention was observed (err=%v)", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for write to encounter SQLITE_BUSY")
	}

	if _, err := holderConn.ExecContext(context.Background(), "COMMIT"); err != nil {
		t.Fatalf("holder COMMIT: %v", err)
	}
	close(lockReleased)

	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("write under real SQLITE_BUSY failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for write to retry after lock release")
	}
}

func TestSQLiteBusyRetryOnRemainingWrites(t *testing.T) {
	origStoreDir := storeDir
	dir := t.TempDir()
	storeDir = dir
	t.Cleanup(func() { storeDir = origStoreDir })

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	dbPath := filepath.Join(dir, "messages.db")
	chatJID := "15550100666@s.whatsapp.net"
	ts := time.Unix(1700000500, 0).UTC()
	if err := store.StoreChat(chatJID, "Initial Name", ts); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	if err := store.StoreMessage("m-media-1", chatJID, "15550100666", "caption", ts, false, "image", "a.jpg", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}

	t.Run("UpdateChatName", func(t *testing.T) {
		runUnderRealSQLiteBusy(t, store, dbPath, func() error {
			return store.UpdateChatName(chatJID, "Renamed After Busy")
		})
		var got string
		if err := store.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&got); err != nil {
			t.Fatalf("read name: %v", err)
		}
		if got != "Renamed After Busy" {
			t.Fatalf("name = %q, want %q", got, "Renamed After Busy")
		}
	})

	t.Run("SetChatLocked", func(t *testing.T) {
		runUnderRealSQLiteBusy(t, store, dbPath, func() error {
			return store.SetChatLocked(chatJID, true)
		})
		var locked bool
		if err := store.db.QueryRow("SELECT locked FROM chats WHERE jid = ?", chatJID).Scan(&locked); err != nil {
			t.Fatalf("read locked: %v", err)
		}
		if !locked {
			t.Fatal("expected locked=true after busy retry")
		}
	})

	t.Run("StoreMediaInfo", func(t *testing.T) {
		runUnderRealSQLiteBusy(t, store, dbPath, func() error {
			return store.StoreMediaInfo("m-media-1", chatJID, "https://example.invalid/m.enc", []byte{1}, []byte{2}, []byte{3}, 42)
		})
		var gotURL string
		var gotLen uint64
		if err := store.db.QueryRow("SELECT url, file_length FROM messages WHERE id = ? AND chat_jid = ?", "m-media-1", chatJID).Scan(&gotURL, &gotLen); err != nil {
			t.Fatalf("read media info: %v", err)
		}
		if gotURL != "https://example.invalid/m.enc" || gotLen != 42 {
			t.Fatalf("media info = (%q, %d), want (%q, 42)", gotURL, gotLen, "https://example.invalid/m.enc")
		}
	})

	t.Run("MigrateLidJID", func(t *testing.T) {
		lidJID := "777000111222@lid"
		if err := store.StoreChat(lidJID, "Busy LID", ts); err != nil {
			t.Fatalf("StoreChat lid: %v", err)
		}
		if err := store.StoreMessage("m-busy-lid", lidJID, "777000111222", "from busy lid", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
			t.Fatalf("StoreMessage lid: %v", err)
		}
		runUnderRealSQLiteBusy(t, store, dbPath, func() error {
			return store.MigrateLidJID(lidJID, chatJID)
		})
		var migratedCount int
		if err := store.db.QueryRow("SELECT COUNT(*) FROM messages WHERE id = 'm-busy-lid' AND chat_jid = ?", chatJID).Scan(&migratedCount); err != nil {
			t.Fatalf("read migrated msg: %v", err)
		}
		if migratedCount != 1 {
			t.Fatalf("migratedCount = %d, want 1", migratedCount)
		}
	})
}

func TestOpenWhatsAppSessionStoreEnablesWALAndBusyTimeout(t *testing.T) {
	dir := t.TempDir()
	container, prodDB, err := openWhatsAppSessionStoreWithDB(context.Background(), dir, waLog.Noop)
	if err != nil {
		t.Fatalf("openWhatsAppSessionStoreWithDB: %v", err)
	}
	defer container.Close()

	// Verify connection-scoped pragmas directly on the production *sql.DB handle.
	var busyTimeout int
	if err := prodDB.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout on prod handle: %v", err)
	}
	if busyTimeout != sqliteBusyTimeoutMS {
		t.Fatalf("whatsapp.db busy_timeout = %d, want %d", busyTimeout, sqliteBusyTimeoutMS)
	}

	var foreignKeys int
	if err := prodDB.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatalf("PRAGMA foreign_keys on prod handle: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("whatsapp.db foreign_keys = %d, want 1", foreignKeys)
	}

	// Verify persistent WAL mode through a plain unconfigured connection (no DSN pragmas).
	plainDB, err := sql.Open("sqlite3", filepath.Join(dir, "whatsapp.db"))
	if err != nil {
		t.Fatalf("open plain whatsapp.db: %v", err)
	}
	defer plainDB.Close()

	var journalMode string
	if err := plainDB.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode on plain handle: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("whatsapp.db journal_mode = %q, want wal", journalMode)
	}
}

type captureLogger struct {
	mu       sync.Mutex
	warnings []string
}

func (c *captureLogger) Errorf(msg string, args ...interface{}) {}
func (c *captureLogger) Infof(msg string, args ...interface{})  {}
func (c *captureLogger) Debugf(msg string, args ...interface{}) {}
func (c *captureLogger) Sub(module string) waLog.Logger         { return c }
func (c *captureLogger) Warnf(msg string, args ...interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.warnings = append(c.warnings, fmt.Sprintf(msg, args...))
}

func newSyntheticOfflineClient(t *testing.T) *whatsmeow.Client {
	t.Helper()
	container, _, err := openWhatsAppSessionStoreWithDB(context.Background(), t.TempDir(), waLog.Noop)
	if err != nil {
		t.Fatalf("openWhatsAppSessionStoreWithDB: %v", err)
	}
	t.Cleanup(func() { _ = container.Close() })
	device := container.NewDevice()
	device.ID = &types.JID{User: "15550100000", Server: "s.whatsapp.net"}
	if device.LIDs == nil {
		device.LIDs = container.LIDMap
	}
	return whatsmeow.NewClient(device, waLog.Noop)
}

func TestSendHandlerReconcilesLockedLIDAndPropagatesMigrationFailure(t *testing.T) {
	origStoreDir := storeDir
	origToken := bridgeToken
	origWarn := bridgeTokenWarnOnly
	storeDir = t.TempDir()
	bridgeToken = ""
	bridgeTokenWarnOnly = false
	t.Cleanup(func() {
		storeDir = origStoreDir
		bridgeToken = origToken
		bridgeTokenWarnOnly = origWarn
	})

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	// Case 1: Send to @lid recipient whose previously locked @lid chat now maps to pnJID.
	lid1 := "911000111222@lid"
	pn1 := "15550100911@s.whatsapp.net"
	parsedPN1, _ := types.ParseJID(pn1)
	earlier := time.Unix(1700002000, 0).UTC()
	sentTS := time.Unix(1700002100, 0).UTC()

	if err := store.StoreChat(lid1, "Locked LID 1", earlier); err != nil {
		t.Fatalf("StoreChat lid1: %v", err)
	}
	if err := store.SetChatLocked(lid1, true); err != nil {
		t.Fatalf("SetChatLocked lid1: %v", err)
	}
	if err := store.StoreMessage("WA-OLD-LOCKED-1", lid1, "911000111222", "prior locked msg", earlier, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage lid1: %v", err)
	}

	// Case 2: Send to phone-number recipient whose reverse lookup finds a locked @lid chat.
	lid2 := "922000333444@lid"
	pn2 := "15550100922@s.whatsapp.net"
	parsedPN2, _ := types.ParseJID(pn2)

	if err := store.StoreChat(lid2, "Locked LID 2", earlier); err != nil {
		t.Fatalf("StoreChat lid2: %v", err)
	}
	if err := store.SetChatLocked(lid2, true); err != nil {
		t.Fatalf("SetChatLocked lid2: %v", err)
	}
	if err := store.StoreMessage("WA-OLD-LOCKED-2", lid2, "922000333444", "prior locked msg 2", earlier, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage lid2: %v", err)
	}

	fc := &fakeSendClient{
		connected: true,
		selfUser:  "15550100000",
		lidToPN: map[string]types.JID{
			lid1: parsedPN1,
			lid2: parsedPN2,
		},
	}
	handler := newSendHandler(fc, store)

	fc.nextResp = whatsmeow.SendResponse{ID: "WA-SENT-LOCKED-1", Timestamp: sentTS}
	req := httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(
		`{"recipient":"`+lid1+`","message":"outbound to newly mapped locked lid"}`,
	))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("send to lid1 status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	fc.nextResp = whatsmeow.SendResponse{ID: "WA-SENT-LOCKED-2", Timestamp: sentTS}
	req = httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(
		`{"recipient":"`+pn2+`","message":"outbound to pn with locked lid alias"}`,
	))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("send to pn2 status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	// Both chats must be reconciled to their canonical PN JIDs and remain locked;
	// zero messages may be exposed via unlocked chats.
	var unlockedExposed int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM chats JOIN messages ON jid = chat_jid WHERE locked = 0`).Scan(&unlockedExposed); err != nil {
		t.Fatalf("query unlocked exposed: %v", err)
	}
	if unlockedExposed != 0 {
		t.Fatalf("unlocked exposed messages = %d, want 0", unlockedExposed)
	}
	for _, tc := range []struct {
		lid string
		pn  string
	}{{lid1, pn1}, {lid2, pn2}} {
		var lidLeft, pnMsgs int
		var pnLocked bool
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM chats WHERE jid = ?`, tc.lid).Scan(&lidLeft); err != nil {
			t.Fatalf("count lid %s: %v", tc.lid, err)
		}
		if err := store.db.QueryRow(`SELECT locked FROM chats WHERE jid = ?`, tc.pn).Scan(&pnLocked); err != nil {
			t.Fatalf("read locked %s: %v", tc.pn, err)
		}
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid = ?`, tc.pn).Scan(&pnMsgs); err != nil {
			t.Fatalf("count pn msgs %s: %v", tc.pn, err)
		}
		if lidLeft != 0 || !pnLocked || pnMsgs != 2 {
			t.Fatalf("reconciliation for %s->%s: lidLeft=%d pnLocked=%v pnMsgs=%d, want 0, true, 2", tc.lid, tc.pn, lidLeft, pnLocked, pnMsgs)
		}
	}

	// Case 3: Migration failure during /api/send must propagate local-persistence warning
	// and must not create an unlocked PN chat row.
	lid3 := "933000555666@lid"
	pn3 := "15550100933@s.whatsapp.net"
	parsedPN3, _ := types.ParseJID(pn3)
	fc.lidToPN[lid3] = parsedPN3

	if err := store.StoreChat(lid3, "Locked LID 3", earlier); err != nil {
		t.Fatalf("StoreChat lid3: %v", err)
	}
	if err := store.SetChatLocked(lid3, true); err != nil {
		t.Fatalf("SetChatLocked lid3: %v", err)
	}
	if _, err := store.db.Exec(`
		CREATE TRIGGER fail_lid_chat_delete_send
		BEFORE DELETE ON chats
		WHEN OLD.jid = '` + lid3 + `'
		BEGIN
			SELECT RAISE(ABORT, 'simulated send migration failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	fc.nextResp = whatsmeow.SendResponse{ID: "WA-SENT-LOCKED-3-FAIL", Timestamp: sentTS}
	req = httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(
		`{"recipient":"`+lid3+`","message":"must not leak to unlocked pn3"}`,
	))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("failed-reconcile send status = %d, want 200", rec.Code)
	}
	var failResp SendMessageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &failResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !failResp.Success || !strings.Contains(failResp.Message, "failed to persist locally") {
		t.Fatalf("unexpected failed-reconcile response: %+v", failResp)
	}

	var pn3Count int
	var lid3Locked bool
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM chats WHERE jid = ?`, pn3).Scan(&pn3Count); err != nil {
		t.Fatalf("count pn3 chat: %v", err)
	}
	if err := store.db.QueryRow(`SELECT locked FROM chats WHERE jid = ?`, lid3).Scan(&lid3Locked); err != nil {
		t.Fatalf("read lid3 locked: %v", err)
	}
	if pn3Count != 0 || !lid3Locked {
		t.Fatalf("failed send reconciliation leaked state: pn3Count=%d lid3Locked=%v, want 0, true", pn3Count, lid3Locked)
	}
}

func TestHistorySyncReconcilesUnmappedLIDOutboundSend(t *testing.T) {
	origStoreDir := storeDir
	origToken := bridgeToken
	origWarn := bridgeTokenWarnOnly
	storeDir = t.TempDir()
	bridgeToken = ""
	bridgeTokenWarnOnly = false
	t.Cleanup(func() {
		storeDir = origStoreDir
		bridgeToken = origToken
		bridgeTokenWarnOnly = origWarn
	})

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	client := newSyntheticOfflineClient(t)

	// Send an outbound message to an unmapped @lid via /api/send.
	unmappedLID := "944000111222@lid"
	pnJID := "15550100944@s.whatsapp.net"
	parsedLID, _ := types.ParseJID(unmappedLID)
	parsedPN, _ := types.ParseJID(pnJID)
	sentTS := time.Unix(1700003000, 0).UTC()

	fc := &fakeSendClient{
		connected: true,
		selfUser:  "15550100000",
		lidToPN:   map[string]types.JID{}, // unmapped at send time
		nextResp:  whatsmeow.SendResponse{ID: "WA-HIST-DEDUP-1", Timestamp: sentTS},
	}
	handler := newSendHandler(fc, store)

	req := httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(
		`{"recipient":"`+unmappedLID+`","message":"sent while lid was unmapped"}`,
	))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/send status = %d, want 200", rec.Code)
	}

	// Now LID->PN mapping becomes available before history sync replays the conversation.
	if err := client.Store.LIDs.PutLIDMapping(context.Background(), parsedLID, parsedPN); err != nil {
		t.Fatalf("PutLIDMapping: %v", err)
	}

	histEvt := &events.HistorySync{
		Data: &waHistorySync.HistorySync{
			Conversations: []*waHistorySync.Conversation{
				{
					ID: proto.String(unmappedLID),
					Messages: []*waHistorySync.HistorySyncMsg{
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waCommon.MessageKey{
									RemoteJID: proto.String(unmappedLID),
									ID:        proto.String("WA-HIST-DEDUP-1"),
									FromMe:    proto.Bool(true),
								},
								MessageTimestamp: proto.Uint64(uint64(sentTS.Unix())),
								Message: &waProto.Message{
									Conversation: proto.String("sent while lid was unmapped"),
								},
							},
						},
					},
				},
			},
		},
	}
	handleHistorySync(client, store, histEvt, waLog.Noop)

	var totalRows, pnRows, lidChats int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id = 'WA-HIST-DEDUP-1'`).Scan(&totalRows); err != nil {
		t.Fatalf("count total rows: %v", err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id = 'WA-HIST-DEDUP-1' AND chat_jid = ?`, pnJID).Scan(&pnRows); err != nil {
		t.Fatalf("count pn rows: %v", err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM chats WHERE jid = ?`, unmappedLID).Scan(&lidChats); err != nil {
		t.Fatalf("count lid chats: %v", err)
	}
	if totalRows != 1 || pnRows != 1 || lidChats != 0 {
		t.Fatalf("history sync LID reconciliation failed: totalRows=%d pnRows=%d lidChats=%d, want 1, 1, 0", totalRows, pnRows, lidChats)
	}
}

func TestLiveMessageReconcileFailureAbortsWriteAndMasksLogs(t *testing.T) {
	origStoreDir := storeDir
	storeDir = t.TempDir()
	t.Cleanup(func() { storeDir = origStoreDir })

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	client := newSyntheticOfflineClient(t)

	lidJID := "955000777888@lid"
	pnJID := "15550100955@s.whatsapp.net"
	parsedLID, _ := types.ParseJID(lidJID)
	parsedPN, _ := types.ParseJID(pnJID)
	if err := client.Store.LIDs.PutLIDMapping(context.Background(), parsedLID, parsedPN); err != nil {
		t.Fatalf("PutLIDMapping: %v", err)
	}

	ts := time.Unix(1700004000, 0).UTC()
	if err := store.StoreChat(lidJID, "Locked LID", ts); err != nil {
		t.Fatalf("StoreChat lid: %v", err)
	}
	if err := store.SetChatLocked(lidJID, true); err != nil {
		t.Fatalf("SetChatLocked lid: %v", err)
	}
	if err := store.StoreMessage("WA-LOCKED-ORIG", lidJID, "955000777888", "secret original", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage lid: %v", err)
	}

	if _, err := store.db.Exec(`
		CREATE TRIGGER fail_lid_chat_delete_live
		BEFORE DELETE ON chats
		WHEN OLD.jid LIKE '%@lid'
		BEGIN
			SELECT RAISE(ABORT, 'simulated live migration failure');
		END;
	`); err != nil {
		t.Fatalf("create abort trigger: %v", err)
	}

	// Direct MigrateLidJID error must mask both raw identifiers.
	migErr := store.MigrateLidJID(lidJID, pnJID)
	if migErr == nil || !strings.Contains(migErr.Error(), "simulated live migration failure") {
		t.Fatalf("MigrateLidJID err = %v, want simulated live migration failure", migErr)
	}
	for _, raw := range []string{lidJID, pnJID, "955000777888", "15550100955"} {
		if strings.Contains(migErr.Error(), raw) {
			t.Fatalf("MigrateLidJID error leaked raw identifier %q: %v", raw, migErr)
		}
	}

	// Live message arriving under @lid (resolved to pnJID) and under pnJID (reverse lookup)
	// must NOT write an unlocked pnJID chat or message when migration fails.
	capLog := &captureLogger{}
	for idx, incomingChat := range []types.JID{parsedLID, parsedPN} {
		handleMessage(client, store, &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{
					Chat:     incomingChat,
					Sender:   parsedPN,
					IsFromMe: false,
				},
				ID:        types.MessageID(fmt.Sprintf("WA-LIVE-AFTER-FAIL-%d", idx)),
				Timestamp: ts.Add(time.Duration(idx+1) * time.Minute),
			},
			Message: &waProto.Message{
				Conversation: proto.String("must not appear in unlocked pn chat"),
			},
		}, capLog)
	}

	var pnChats, pnMsgs, lidMsgs int
	var lidLocked bool
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM chats WHERE jid = ?`, pnJID).Scan(&pnChats); err != nil {
		t.Fatalf("count pn chats: %v", err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid = ?`, pnJID).Scan(&pnMsgs); err != nil {
		t.Fatalf("count pn msgs: %v", err)
	}
	if err := store.db.QueryRow(`SELECT locked FROM chats WHERE jid = ?`, lidJID).Scan(&lidLocked); err != nil {
		t.Fatalf("read lid locked: %v", err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid = ?`, lidJID).Scan(&lidMsgs); err != nil {
		t.Fatalf("count lid msgs: %v", err)
	}
	if pnChats != 0 || pnMsgs != 0 || !lidLocked || lidMsgs != 1 {
		t.Fatalf("failed live reconciliation leaked writes: pnChats=%d pnMsgs=%d lidLocked=%v lidMsgs=%d, want 0, 0, true, 1", pnChats, pnMsgs, lidLocked, lidMsgs)
	}

	// Captured reconciliation warnings must be present and mask both raw identifiers.
	if len(capLog.warnings) < 2 {
		t.Fatalf("captured warnings = %d, want >= 2", len(capLog.warnings))
	}
	for _, w := range capLog.warnings {
		if !strings.Contains(w, "Failed to reconcile @lid alias") {
			t.Fatalf("unexpected warning: %q", w)
		}
		for _, raw := range []string{lidJID, pnJID, "955000777888", "15550100955"} {
			if strings.Contains(w, raw) {
				t.Fatalf("reconciliation warning leaked raw identifier %q: %q", raw, w)
			}
		}
	}
}
