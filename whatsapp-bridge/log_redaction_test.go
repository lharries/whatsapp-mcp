package main

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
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

type recordingLogger struct {
	mu    sync.Mutex
	lines []string
}

func (r *recordingLogger) record(level, msg string, args ...interface{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, fmt.Sprintf("[%s] "+msg, append([]interface{}{level}, args...)...))
}

func (r *recordingLogger) Errorf(msg string, args ...interface{}) { r.record("ERROR", msg, args...) }
func (r *recordingLogger) Warnf(msg string, args ...interface{})  { r.record("WARN", msg, args...) }
func (r *recordingLogger) Infof(msg string, args ...interface{})  { r.record("INFO", msg, args...) }
func (r *recordingLogger) Debugf(msg string, args ...interface{}) { r.record("DEBUG", msg, args...) }
func (r *recordingLogger) Sub(module string) waLog.Logger         { return r }

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()

	fn()
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out
}

type failingHistorySyncClient struct {
	err error
}

func (f failingHistorySyncClient) IsConnected() bool { return true }
func (f failingHistorySyncClient) HasID() bool       { return true }
func (f failingHistorySyncClient) BuildHistorySyncRequest(_ *types.MessageInfo, _ int) *waProto.Message {
	return &waProto.Message{}
}
func (f failingHistorySyncClient) SendPeerMessage(_ context.Context, _ *waProto.Message) (whatsmeow.SendResponse, error) {
	return whatsmeow.SendResponse{}, f.err
}

type failingDownloadClient struct {
	fakeDownloadClient
	downloadErr error
}

func (f *failingDownloadClient) Download(_ context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
	return nil, f.downloadErr
}

// unmaskedJIDPattern matches any JID whose user part is NOT masked with "***".
var unmaskedJIDPattern = regexp.MustCompile(`(?:^|[^*0-9A-Za-z._:+-])([0-9A-Za-z._:+-]+@(?:s\.whatsapp\.net|lid|g\.us))`)

func assertNoRawJIDOrPhoneInLogs(t *testing.T, label string, lines []string, forbiddenDigits []string) {
	t.Helper()
	for _, line := range lines {
		if matches := unmaskedJIDPattern.FindAllStringSubmatch(line, -1); len(matches) > 0 {
			for _, m := range matches {
				if !strings.HasPrefix(m[1], "***") {
					t.Errorf("%s emitted raw JID %q in log line: %q", label, m[1], line)
				}
			}
		}
		for _, digits := range forbiddenDigits {
			if strings.Contains(line, digits) {
				t.Errorf("%s emitted raw phone/ID digits %q in log line: %q", label, digits, line)
			}
		}
	}
}

func assertMarkersPresent(t *testing.T, lines []string, markers []string) {
	t.Helper()
	joined := strings.Join(lines, "\n")
	for _, marker := range markers {
		if !strings.Contains(joined, marker) {
			t.Errorf("expected exercised log marker %q to be captured, but it was missing", marker)
		}
	}
}

func TestLoggedErrorsRedactRawJIDsAndPhoneDigits(t *testing.T) {
	const (
		pnDigits    = "15550109101"
		pnJID       = "15550109101@s.whatsapp.net"
		lidDigits   = "910000000911"
		lidJID      = "910000000911@lid"
		groupDigits = "120363000000009102"
		groupJID    = "120363000000009102@g.us"
	)
	forbidden := []string{pnDigits, lidDigits, groupDigits}

	// 1. Direct helper checks for @s.whatsapp.net, @lid, @g.us, formatted phone
	//    numbers with separators (e.g. +1 555-010-0101), and phone digits
	//    adjacent to underscores or letters (e.g. filenames).
	formattedPhone := "+1 555-010-0101"
	formattedPhoneDigits := "15550100101"
	parenPhone := "+1 (555) 010-9101"
	sampleErr := fmt.Errorf("failed for %s, %s, %s, %s, %s, contact_%s.txt, user%sabc and path /tmp/%s/doc.pdf at 2026-12-27 16:27:05 on 127.0.0.1:8080",
		pnJID, lidJID, groupJID, formattedPhone, parenPhone, pnDigits, pnDigits, pnJID)
	redacted := redactErr(sampleErr)
	assertNoRawJIDOrPhoneInLogs(t, "redactErr", []string{redacted}, append(forbidden, formattedPhoneDigits))
	if strings.Contains(digitsOnly(redacted), formattedPhoneDigits) || strings.Contains(digitsOnly(redacted), pnDigits) {
		t.Fatalf("redactErr allowed recovering complete phone digits after stripping separators: %q", redacted)
	}
	if !strings.Contains(redacted, "***101@s.whatsapp.net") ||
		!strings.Contains(redacted, "***911@lid") ||
		!strings.Contains(redacted, "***102@g.us") ||
		!strings.Contains(redacted, "contact_***101.txt") ||
		!strings.Contains(redacted, "2026-12-27 16:27:05") ||
		!strings.Contains(redacted, "127.0.0.1:8080") {
		t.Fatalf("redactErr did not preserve expected masked/non-PII forms: %q", redacted)
	}

	// 2. Production redactingLogger boundary (including Sub loggers used by whatsmeow)
	//    with both raw JIDs and formatted phone identities in errors.
	rawSink := &recordingLogger{}
	prodLogger := newRedactingLogger(rawSink)
	subLogger := prodLogger.Sub("Group")
	subLogger.Warnf("Failed to store LID mappings for members of %s: contact_%s.txt", groupJID, pnDigits)
	prodLogger.Errorf("failed to create store directory: mkdir /store/%s: permission denied (%s, %s)", formattedPhone, pnJID, lidJID)
	assertMarkersPresent(t, rawSink.lines, []string{
		"Failed to store LID mappings for members of",
		"failed to create store directory:",
	})
	assertNoRawJIDOrPhoneInLogs(t, "redactingLogger", rawSink.lines, append(forbidden, formattedPhoneDigits))
	for _, line := range rawSink.lines {
		if strings.Contains(digitsOnly(line), formattedPhoneDigits) || strings.Contains(digitsOnly(line), pnDigits) {
			t.Fatalf("redactingLogger leaked formatted phone digits in line: %q", line)
		}
	}

	// 3. Behavioral error-path checks across bridge components (using unredacted sink
	//    to prove call sites themselves also redact before passing to logger/stdout).
	dir := t.TempDir()
	store, err := NewMessageStore(dir)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	ts := time.Unix(1700060000, 0).UTC()
	for _, c := range []struct{ jid, name string }{
		{pnJID, "Synthetic Redact PN"},
		{lidJID, "Synthetic Redact LID"},
		{groupJID, "Synthetic Redact Group"},
	} {
		if err := store.StoreChat(c.jid, c.name, ts); err != nil {
			t.Fatalf("StoreChat %s: %v", c.jid, err)
		}
	}
	if err := store.StoreMessage("m-red-pn", pnJID, pnDigits, "hello", ts, false, "image", "img.jpg",
		"https://mmg.whatsapp.net/v/t62/synth.enc?ccb=11-4", []byte{1}, []byte{2}, []byte{3}, 10); err != nil {
		t.Fatalf("StoreMessage pn: %v", err)
	}
	if err := store.StoreMessage("m-red-fn", pnJID, pnDigits, "doc", ts, false, "document",
		pnJID+"/contact_"+pnDigits+".pdf",
		"https://mmg.whatsapp.net/v/t62/synth.enc?ccb=11-4", []byte{1}, []byte{2}, []byte{3}, 10); err != nil {
		t.Fatalf("StoreMessage pn filename: %v", err)
	}
	if err := store.StoreMessage("m-red-grp", groupJID, pnDigits, "hello group", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage group: %v", err)
	}

	// Trigger to force MigrateLidJID failure in reconcileLidAlias and migrateLidJIDs.
	if _, err := store.db.Exec(`
		CREATE TRIGGER fail_redact_lid_delete
		BEFORE DELETE ON chats
		WHEN OLD.jid = '` + lidJID + `'
		BEGIN
			SELECT RAISE(ABORT, 'trigger failure for ` + lidJID + ` -> ` + pnJID + `');
		END;
	`); err != nil {
		t.Fatalf("create lid trigger: %v", err)
	}

	// Trigger to force StoreMessage failure in handleMessage with raw JID/phone in error.
	if _, err := store.db.Exec(`
		CREATE TRIGGER fail_redact_live_store
		BEFORE INSERT ON messages
		WHEN NEW.id = 'm-store-fail'
		BEGIN
			SELECT RAISE(ABORT, 'store failed for contact_` + pnDigits + `.txt (` + pnJID + `)');
		END;
	`); err != nil {
		t.Fatalf("create store trigger: %v", err)
	}

	// Genuinely malformed JID whose device component fails types.ParseJID.
	badJID := "15550109101:notanumber@s.whatsapp.net"
	if _, parseErr := types.ParseJID(badJID); parseErr == nil {
		t.Fatalf("fixture %q unexpectedly parsed cleanly in types.ParseJID", badJID)
	}

	recLog := &recordingLogger{}
	stdout := captureStdout(t, func() {
		// a. reconcileLidAlias failure
		parsedLID, _ := types.ParseJID(lidJID)
		parsedPN, _ := types.ParseJID(pnJID)
		_ = reconcileLidAlias(store, parsedLID, parsedPN, nil, recLog)

		// b. handleMessage: skipped empty message + storage failure with raw JID/phone
		parsedGroup, _ := types.ParseJID(groupJID)
		handleMessage(nil, store, &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{Chat: parsedPN, Sender: parsedPN},
				ID:            "m-skip-pn",
				Timestamp:     ts,
			},
			Message: &waProto.Message{},
		}, recLog, nil)
		handleMessage(nil, store, &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{Chat: parsedPN, Sender: parsedPN},
				ID:            "m-store-fail",
				Timestamp:     ts,
			},
			Message: &waProto.Message{Conversation: proto.String("trigger store error")},
		}, recLog, nil)
		handleMessage(nil, store, &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{Chat: parsedGroup, Sender: parsedPN, IsGroup: true},
				ID:            "m-skip-grp",
				Timestamp:     ts,
			},
			Message: &waProto.Message{},
		}, recLog, nil)

		// c. handleHistorySyncContext: genuinely invalid JID parse, unresolvable @lid, skipped message
		badCopy := badJID
		lidCopy := lidJID
		grpCopy := groupJID
		tsUnix := uint64(ts.Unix())
		handleHistorySyncContext(context.Background(), nil, store, &events.HistorySync{
			Data: &waHistorySync.HistorySync{
				Conversations: []*waHistorySync.Conversation{
					{ID: &badCopy},
					{ID: &lidCopy},
					{
						ID: &grpCopy,
						Messages: []*waHistorySync.HistorySyncMsg{
							{
								Message: &waWeb.WebMessageInfo{
									Key:              &waCommon.MessageKey{ID: proto.String("m-hist-skip")},
									MessageTimestamp: &tsUnix,
									Message:          &waProto.Message{},
								},
							},
						},
					},
				},
			},
		}, recLog, nil)

		// d. requestHistorySyncWithClient failing with an error containing raw JID + phone digits
		requestHistorySyncWithClient(
			context.Background(),
			failingHistorySyncClient{err: fmt.Errorf("peer error for %s (contact_%s.txt) and %s", pnJID, pnDigits, groupJID)},
			store,
			0,
			0,
		)

		// e. migrateLidJIDs on unresolvable @lid
		offlineClient := newSyntheticOfflineClient(t)
		migrateLidJIDs(context.Background(), offlineClient, store, recLog)

		// f. downloadMediaWithClient: failed download + successful download with raw JID/phone in filename
		dlFailClient := &failingDownloadClient{
			downloadErr: fmt.Errorf("cdn failed for %s (contact_%s.txt)", pnJID, pnDigits),
		}
		_, _, _, _, dlErr := downloadMediaWithClient(context.Background(), dlFailClient, store, "m-red-pn", pnJID)
		if dlErr != nil {
			recLog.Errorf("download error: %s", dlErr.Error())
		}

		dlOkClient := &fakeDownloadClient{payload: []byte("synthetic-pdf-bytes")}
		ok, _, _, _, okErr := downloadMediaWithClient(context.Background(), dlOkClient, store, "m-red-fn", pnJID)
		if !ok || okErr != nil {
			t.Errorf("successful download with sensitive filename failed: ok=%v err=%v", ok, okErr)
		}

		// g. /api/send local-persistence failure warning
		if _, err := store.db.Exec(`
			CREATE TRIGGER fail_redact_send_insert
			BEFORE INSERT ON messages
			WHEN NEW.id = 'WA-REDACT-SEND-FAIL'
			BEGIN
				SELECT RAISE(ABORT, 'insert failed for ` + pnJID + `');
			END;
		`); err != nil {
			t.Fatalf("create send trigger: %v", err)
		}
		fc := &fakeSendClient{
			connected: true,
			selfUser:  "15550100000",
			nextResp:  whatsmeow.SendResponse{ID: "WA-REDACT-SEND-FAIL", Timestamp: ts},
		}
		cfg := allowUnauthenticatedConfig(dir)
		sendHandler := newSendHandler(fc, store, cfg)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(
			`{"recipient":"`+pnJID+`","message":"redact test"}`,
		))
		sendHandler.ServeHTTP(rec, req)
	})

	allLines := append([]string{}, recLog.lines...)
	for _, l := range strings.Split(stdout, "\n") {
		if strings.TrimSpace(l) != "" {
			allLines = append(allLines, l)
		}
	}
	assertMarkersPresent(t, allLines, []string{
		"Failed to reconcile @lid alias",
		"Failed to store message:",
		"Failed to parse JID",
		"Could not resolve @lid JID",
		"Failed to request history for",
		"download error:",
		"Successfully downloaded document media for",
		"Warning: sent message",
	})
	assertNoRawJIDOrPhoneInLogs(t, "bridge logs", allLines, forbidden)
}

// TestLogStatementsUseMaskJIDForJIDVariables statically guards against adding
// new log statements in whatsapp-bridge that pass raw JID or phone variables
// directly without maskJID(...) or redactLogText(...), and ensures production
// waLog.Stdout loggers are wrapped in newRedactingLogger.
func TestLogStatementsUseMaskJIDForJIDVariables(t *testing.T) {
	sensitiveIdents := map[string]bool{
		"chatJID":     true,
		"lidJID":      true,
		"pnJID":       true,
		"resolvedJID": true,
		"sender":      true,
		"recipient":   true,
		"chatStr":     true,
		"absPath":     true,
		"localPath":   true,
		"filename":    true,
	}
	sensitiveSelectors := map[string]bool{
		"oldest.jid":    true,
		"req.Recipient": true,
		"req.ChatJID":   true,
	}

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	stdoutWrappedCount := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		var parentStack []ast.Node
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				parentStack = parentStack[:len(parentStack)-1]
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					fnName := exprString(sel.X) + "." + sel.Sel.Name
					if fnName == "waLog.Stdout" {
						wrapped := false
						if len(parentStack) > 0 {
							if pCall, ok := parentStack[len(parentStack)-1].(*ast.CallExpr); ok {
								if exprString(pCall.Fun) == "newRedactingLogger" {
									wrapped = true
								}
							}
						}
						if !wrapped {
							pos := fset.Position(call.Pos())
							t.Errorf("waLog.Stdout at %s:%d must be wrapped in newRedactingLogger(...)", pos.Filename, pos.Line)
						} else {
							stdoutWrappedCount++
						}
					}
					isLogCall := fnName == "fmt.Printf" || fnName == "fmt.Println" ||
						fnName == "logger.Errorf" || fnName == "logger.Warnf" ||
						fnName == "logger.Infof" || fnName == "logger.Debugf"
					if isLogCall {
						for _, arg := range call.Args {
							switch a := arg.(type) {
							case *ast.Ident:
								if sensitiveIdents[a.Name] {
									pos := fset.Position(a.Pos())
									t.Errorf("unmasked sensitive variable %q passed to %s at %s:%d (wrap with maskJID/redactLogText)",
										a.Name, fnName, pos.Filename, pos.Line)
								}
							case *ast.SelectorExpr:
								ref := exprString(a)
								if sensitiveSelectors[ref] {
									pos := fset.Position(a.Pos())
									t.Errorf("unmasked sensitive field %q passed to %s at %s:%d (wrap with maskJID)",
										ref, fnName, pos.Filename, pos.Line)
								}
							}
						}
					}
				}
			}
			parentStack = append(parentStack, n)
			return true
		})
	}
	if stdoutWrappedCount == 0 {
		t.Fatal("expected to verify at least one wrapped waLog.Stdout logger")
	}
}
