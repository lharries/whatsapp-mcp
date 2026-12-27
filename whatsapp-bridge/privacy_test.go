package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

type fakeDownloadClient struct {
	lidMap        map[string]types.JID
	resolvePNErr  error
	lookupLIDErr  error
	downloadCalls int
	payload       []byte
}

func (f *fakeDownloadClient) ResolvePNForLID(lid types.JID) (types.JID, bool, error) {
	if f.resolvePNErr != nil {
		return types.JID{}, false, f.resolvePNErr
	}
	if f.lidMap != nil {
		if pn, ok := f.lidMap[lid.ToNonAD().String()]; ok && !pn.IsEmpty() {
			return pn, true, nil
		}
	}
	return types.JID{}, false, nil
}

func (f *fakeDownloadClient) LookupLIDForPN(pn types.JID) (types.JID, bool, error) {
	if f.lookupLIDErr != nil {
		return types.JID{}, false, f.lookupLIDErr
	}
	pnStr := pn.ToNonAD().String()
	for lidStr, mappedPN := range f.lidMap {
		if mappedPN.ToNonAD().String() == pnStr {
			if lid, err := types.ParseJID(lidStr); err == nil && !lid.IsEmpty() {
				return lid, true, nil
			}
		}
	}
	return types.JID{}, false, nil
}

func (f *fakeDownloadClient) Download(_ context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
	f.downloadCalls++
	return f.payload, nil
}

func TestDownloadHandlerRefusesLockedChatAndAliases(t *testing.T) {
	origStoreDir := storeDir
	dir := t.TempDir()
	storeDir = dir
	t.Cleanup(func() { storeDir = origStoreDir })
	allowUnauthenticatedForTest(t)

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	ts := time.Unix(1700010000, 0).UTC()
	unlockedJID := "15550100401@s.whatsapp.net"
	lockedPN := "15550100402@s.whatsapp.net"
	lockedPNMappedLID := "910000000402@lid"
	pnWithLockedLID := "15550100403@s.whatsapp.net"
	lockedAliasLID := "910000000403@lid"

	for _, c := range []struct {
		jid    string
		name   string
		locked bool
	}{
		{unlockedJID, "Unlocked Control", false},
		{lockedPN, "Locked Direct", true},
		{pnWithLockedLID, "Unlocked PN With Locked LID", false},
		{lockedAliasLID, "Locked LID Alias", true},
	} {
		if err := store.StoreChat(c.jid, c.name, ts); err != nil {
			t.Fatalf("StoreChat %s: %v", c.jid, err)
		}
		if c.locked {
			if err := store.SetChatLocked(c.jid, true); err != nil {
				t.Fatalf("SetChatLocked %s: %v", c.jid, err)
			}
		}
	}

	// Seed downloadable media on unlocked control, locked PN, and PN with locked @lid alias.
	for _, m := range []struct {
		id   string
		chat string
		file string
	}{
		{"m-unlocked-dl", unlockedJID, "unlocked.jpg"},
		{"m-locked-cached", lockedPN, "locked_secret.txt"},
		{"m-locked-alias", pnWithLockedLID, "alias_secret.jpg"},
	} {
		if err := store.StoreMessage(
			m.id, m.chat, "15550100401", "caption", ts, false,
			"image", m.file, "https://mmg.whatsapp.net/v/t62/synth.enc?ccb=11-4",
			[]byte{1, 2}, []byte{3, 4}, []byte{5, 6}, 12,
		); err != nil {
			t.Fatalf("StoreMessage %s: %v", m.id, err)
		}
	}

	// Even a pre-cached file on disk for the locked chat must be refused.
	lockedCacheDir := filepath.Join(dir, lockedPN)
	if err := os.MkdirAll(lockedCacheDir, 0755); err != nil {
		t.Fatalf("mkdir locked cache: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lockedCacheDir, "locked_secret.txt"), []byte("secret"), 0644); err != nil {
		t.Fatalf("write locked cache: %v", err)
	}

	fake := &fakeDownloadClient{
		lidMap: map[string]types.JID{
			lockedPNMappedLID: types.NewJID("15550100402", types.DefaultUserServer),
			lockedAliasLID:    types.NewJID("15550100403", types.DefaultUserServer),
		},
		payload: []byte("synthetic-image-bytes"),
	}
	handler := newDownloadHandler(fake, store)

	postDownload := func(msgID, chatJID string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(DownloadMediaRequest{MessageID: msgID, ChatJID: chatJID})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/download", bytes.NewReader(body))
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Unlocked control succeeds and downloads media.
	rec := postDownload("m-unlocked-dl", unlockedJID)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlocked download status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if fake.downloadCalls != 1 {
		t.Fatalf("downloadCalls = %d, want 1", fake.downloadCalls)
	}

	// 2. All locked variants return 403 and never invoke Download.
	lockedCases := []struct {
		name  string
		msgID string
		chat  string
	}{
		{"locked direct cached", "m-locked-cached", lockedPN},
		{"locked direct with device suffix", "m-locked-cached", "15550100402:0@s.whatsapp.net"},
		{"locked via mapped @lid", "m-locked-cached", lockedPNMappedLID},
		{"unlocked PN with locked @lid alias", "m-locked-alias", pnWithLockedLID},
	}
	for _, tc := range lockedCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postDownload(tc.msgID, tc.chat)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
			}
			var resp DownloadMediaResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Success || resp.Message != "chat is locked" || resp.Path != "" {
				t.Fatalf("unexpected locked download response: %+v", resp)
			}
		})
	}
	if fake.downloadCalls != 1 {
		t.Fatalf("locked downloads must not call Download: got %d calls, want 1", fake.downloadCalls)
	}
}

func TestRefetchCaptionRefusesLockedChatAndAliases(t *testing.T) {
	allowUnauthenticatedForTest(t)

	unlockedJID := "15550100410@s.whatsapp.net"
	lockedPN := "15550100411@s.whatsapp.net"
	lockedPNMappedLID := "910000000411@lid"
	pnWithLockedLID := "15550100412@s.whatsapp.net"
	lockedAliasLID := "910000000412@lid"

	store := newTestMessageStore(t, unlockedJID, "Unlocked Control")
	if err := store.SetChatLocked(lockedPN, true); err != nil {
		t.Fatalf("lock lockedPN: %v", err)
	}
	if err := store.SetChatLocked(lockedAliasLID, true); err != nil {
		t.Fatalf("lock lockedAliasLID: %v", err)
	}

	fake := &fakeBackfillClient{
		connected: true,
		loggedIn:  true,
		lidMap: map[string]types.JID{
			lockedPNMappedLID: types.NewJID("15550100411", types.DefaultUserServer),
			lockedAliasLID:    types.NewJID("15550100412", types.DefaultUserServer),
		},
		onUnavailable: func(chat, sender types.JID, id string) error {
			if id == "UNLOCKED_CAP_1" {
				notifyLiveCaption(chat.String(), id, "recovered unlocked caption")
			}
			return nil
		},
	}

	handler := newRefetchCaptionHandler(fake, store)
	reqBody := `{
		"messages": [
			{"chat_jid": "` + unlockedJID + `", "message_id": "UNLOCKED_CAP_1"},
			{"chat_jid": "` + lockedPN + `", "message_id": "LOCKED_CAP_1"},
			{"chat_jid": "` + lockedPNMappedLID + `", "message_id": "LOCKED_CAP_2"},
			{"chat_jid": "` + pnWithLockedLID + `", "message_id": "LOCKED_CAP_3"}
		]
	}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/refetch-caption", strings.NewReader(reqBody))
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	var resp struct {
		OK      bool `json:"ok"`
		Results []struct {
			ChatJID   string `json:"chat_jid"`
			MessageID string `json:"message_id"`
			Caption   string `json:"caption"`
			Source    string `json:"source"`
			Error     string `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.OK || len(resp.Results) != 4 {
		t.Fatalf("unexpected response: %+v", resp)
	}

	// Unlocked control succeeded.
	if resp.Results[0].Source != "live_proto" || resp.Results[0].Caption != "recovered unlocked caption" {
		t.Fatalf("unlocked control result = %+v", resp.Results[0])
	}
	// All 3 locked variants were refused without sending peer requests.
	for i := 1; i < 4; i++ {
		if resp.Results[i].Source != "refused_locked" || resp.Results[i].Error != "chat is locked" || resp.Results[i].Caption != "" {
			t.Fatalf("result[%d] = %+v, want refused_locked", i, resp.Results[i])
		}
	}
	if len(fake.unavailableCalls) != 1 || fake.unavailableCalls[0].id != "UNLOCKED_CAP_1" {
		t.Fatalf("unavailableCalls = %+v, want only UNLOCKED_CAP_1", fake.unavailableCalls)
	}
	if len(fake.historyCalls) != 0 {
		t.Fatalf("historyCalls = %d, want 0", len(fake.historyCalls))
	}
}

func TestSendHandlerAllowsLockedChat(t *testing.T) {
	origStoreDir := storeDir
	storeDir = t.TempDir()
	t.Cleanup(func() { storeDir = origStoreDir })
	allowUnauthenticatedForTest(t)

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	lockedJID := "15550100420@s.whatsapp.net"
	if err := store.SetChatLocked(lockedJID, true); err != nil {
		t.Fatalf("SetChatLocked: %v", err)
	}

	fc := &fakeSendClient{
		connected: true,
		selfUser:  "15550100000",
		nextResp: whatsmeow.SendResponse{
			ID:        "WA-LOCKED-SEND-1",
			Timestamp: time.Unix(1700020000, 0).UTC(),
		},
	}
	handler := newSendHandler(fc, store)

	req := httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(
		`{"recipient":"`+lockedJID+`","message":"outbound to locked chat allowed"}`,
	))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/send to locked chat status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if len(fc.sentMsgs) != 1 {
		t.Fatalf("sentMsgs = %d, want 1", len(fc.sentMsgs))
	}
}

type uploadCountingSendClient struct {
	fakeSendClient
	uploadCalls int
	lastUpload  []byte
}

func (u *uploadCountingSendClient) Upload(ctx context.Context, plaintext []byte, appInfo whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	u.uploadCalls++
	u.lastUpload = append([]byte(nil), plaintext...)
	return u.fakeSendClient.Upload(ctx, plaintext, appInfo)
}

func TestSendHandlerMediaPathStagingConfinement(t *testing.T) {
	origStoreDir := storeDir
	origStaging := mediaStagingDirOverride
	base := t.TempDir()
	storeDir = filepath.Join(base, "store")
	mediaStagingDirOverride = ""
	t.Cleanup(func() {
		storeDir = origStoreDir
		mediaStagingDirOverride = origStaging
	})
	allowUnauthenticatedForTest(t)

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	// Create default staging directory plus an outside directory and secret file.
	stagingDir := filepath.Join(storeDir, "staging")
	subDir := filepath.Join(stagingDir, "nested")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{stagingDir, subDir, outsideDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP-SECRET"), 0600); err != nil {
		t.Fatalf("write outsideFile: %v", err)
	}
	validFile := filepath.Join(subDir, "note.pdf")
	if err := os.WriteFile(validFile, []byte("%PDF-1.4 allowed"), 0644); err != nil {
		t.Fatalf("write validFile: %v", err)
	}

	symlinkFile := filepath.Join(stagingDir, "escape-link.txt")
	if err := os.Symlink(outsideFile, symlinkFile); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	symlinkDir := filepath.Join(stagingDir, "escape-dir")
	if err := os.Symlink(outsideDir, symlinkDir); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	danglingLink := filepath.Join(stagingDir, "dangling.txt")
	if err := os.Symlink(filepath.Join(outsideDir, "missing.txt"), danglingLink); err != nil {
		t.Fatalf("dangling symlink: %v", err)
	}

	uc := &uploadCountingSendClient{
		fakeSendClient: fakeSendClient{
			connected: true,
			selfUser:  "15550100000",
			nextResp: whatsmeow.SendResponse{
				ID:        "WA-STAGED-1",
				Timestamp: time.Unix(1700021000, 0).UTC(),
			},
			uploadResp: whatsmeow.UploadResponse{
				URL:        "https://mmg.whatsapp.net/v/staged.enc",
				DirectPath: "/v/staged.enc",
				FileLength: 16,
			},
		},
	}
	handler := newSendHandler(uc, store)

	postSend := func(mediaPath string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(SendMessageRequest{
			Recipient: "15550100430@s.whatsapp.net",
			Message:   "attachment",
			MediaPath: mediaPath,
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewReader(body))
		handler.ServeHTTP(rec, req)
		return rec
	}

	refusedPaths := []struct {
		name string
		path string
	}{
		{"outside existing file", outsideFile},
		{"outside nonexistent file (no existence oracle)", filepath.Join(outsideDir, "does-not-exist.txt")},
		{"store messages.db outside staging subdir", filepath.Join(storeDir, "messages.db")},
		{"dot-dot escape from staging", stagingDir + "/../messages.db"},
		{"dot-dot inside staging path", subDir + "/../nested/note.pdf"},
		{"relative path", "note.pdf"},
		{"symlink to outside file", symlinkFile},
		{"file through symlinked dir", filepath.Join(symlinkDir, "secret.txt")},
		{"dangling symlink", danglingLink},
		{"staging directory itself", stagingDir},
	}
	for _, tc := range refusedPaths {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			rec := postSend(tc.path)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("path %q: status = %d, want 403 (body=%s)", tc.path, rec.Code, rec.Body.String())
			}
			var resp SendMessageResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Success || !strings.Contains(resp.Message, "outside allowed staging directory") {
				t.Fatalf("path %q: unexpected response %+v", tc.path, resp)
			}
		})
	}
	if uc.uploadCalls != 0 {
		t.Fatalf("refused media_path must never trigger Upload: got %d calls", uc.uploadCalls)
	}

	// Valid staged file succeeds and uploads exact bytes.
	rec := postSend(validFile)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid staged file status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if uc.uploadCalls != 1 || string(uc.lastUpload) != "%PDF-1.4 allowed" {
		t.Fatalf("uploadCalls=%d lastUpload=%q", uc.uploadCalls, string(uc.lastUpload))
	}

	// Custom WHATSAPP_MEDIA_STAGING_DIR override restricts reads to the override directory only.
	customStaging := filepath.Join(base, "custom-staging")
	if err := os.MkdirAll(customStaging, 0755); err != nil {
		t.Fatalf("mkdir custom staging: %v", err)
	}
	customFile := filepath.Join(customStaging, "allowed.txt")
	if err := os.WriteFile(customFile, []byte("custom staged"), 0644); err != nil {
		t.Fatalf("write custom file: %v", err)
	}
	mediaStagingDirOverride = customStaging

	if rec := postSend(validFile); rec.Code != http.StatusForbidden {
		t.Fatalf("old default staging file under override: status = %d, want 403", rec.Code)
	}
	uc.nextResp.ID = "WA-STAGED-2"
	if rec := postSend(customFile); rec.Code != http.StatusOK {
		t.Fatalf("custom staged file status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestPairingQRPermissionsAndLifecycle(t *testing.T) {
	dir := t.TempDir()
	qrFile := pairingQRPath(dir)

	// Pre-seed a legacy 0644 file to prove writePairingQR tightens permissions to 0600.
	if err := os.WriteFile(qrFile, []byte("stale-qr"), 0644); err != nil {
		t.Fatalf("seed legacy qr: %v", err)
	}
	if err := writePairingQR(dir, "synthetic-qr-code-1"); err != nil {
		t.Fatalf("writePairingQR: %v", err)
	}
	info, err := os.Stat(qrFile)
	if err != nil {
		t.Fatalf("stat qrFile: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Fatalf("last-qr.txt permissions = %04o, want 0600", mode)
	}
	data, err := os.ReadFile(qrFile)
	if err != nil || string(data) != "synthetic-qr-code-1" {
		t.Fatalf("last-qr.txt content = %q (err=%v), want synthetic-qr-code-1", string(data), err)
	}

	// Pairing channel: "code" writes 0600 file; "success" removes it.
	ch := make(chan whatsmeow.QRChannelItem, 2)
	seenCode := false
	ch <- whatsmeow.QRChannelItem{Event: "code", Code: "synthetic-qr-code-2"}
	ch <- whatsmeow.QRChannelItem{Event: "success"}
	close(ch)

	if ok := consumePairingQR(dir, ch, func(code string) {
		if code == "synthetic-qr-code-2" {
			seenCode = true
		}
	}, func(op string, err error) {
		t.Errorf("unexpected QR error during %s: %v", op, err)
	}); !ok {
		t.Fatal("consumePairingQR returned false on success event")
	}
	if !seenCode {
		t.Fatal("expected onCode callback for code event")
	}
	if _, err := os.Stat(qrFile); !os.IsNotExist(err) {
		t.Fatalf("last-qr.txt must be removed after pairing success, stat err=%v", err)
	}

	// Timeout / closed channel without success also cleans up last-qr.txt.
	chTimeout := make(chan whatsmeow.QRChannelItem, 1)
	chTimeout <- whatsmeow.QRChannelItem{Event: "code", Code: "synthetic-qr-timeout"}
	close(chTimeout)
	if ok := consumePairingQR(dir, chTimeout, nil, nil); ok {
		t.Fatal("consumePairingQR returned true without success event")
	}
	if _, err := os.Stat(qrFile); !os.IsNotExist(err) {
		t.Fatalf("last-qr.txt must be removed when QR channel exits, stat err=%v", err)
	}

	// Idempotent removal when already logged in and no file exists.
	if err := removePairingQR(dir); err != nil {
		t.Fatalf("removePairingQR on missing file: %v", err)
	}
}

func TestLockedGuardFailsClosedOnAliasLookupError(t *testing.T) {
	origStoreDir := storeDir
	dir := t.TempDir()
	storeDir = dir
	t.Cleanup(func() { storeDir = origStoreDir })
	allowUnauthenticatedForTest(t)

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	ts := time.Unix(1700030000, 0).UTC()
	pnChat := "15550100450@s.whatsapp.net"
	lidChat := "910000000450@lid"
	if err := store.StoreChat(pnChat, "Unlocked PN", ts); err != nil {
		t.Fatalf("StoreChat pn: %v", err)
	}
	if err := store.StoreChat(lidChat, "Unlocked LID", ts); err != nil {
		t.Fatalf("StoreChat lid: %v", err)
	}
	if err := store.StoreMessage(
		"m-err-dl", pnChat, "15550100450", "caption", ts, false,
		"image", "img.jpg", "https://mmg.whatsapp.net/v/t62/synth.enc?ccb=11-4",
		[]byte{1}, []byte{2}, []byte{3}, 8,
	); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
	if err := store.StoreMessage(
		"m-err-lid-dl", lidChat, "910000000450", "caption", ts, false,
		"image", "img2.jpg", "https://mmg.whatsapp.net/v/t62/synth.enc?ccb=11-4",
		[]byte{1}, []byte{2}, []byte{3}, 8,
	); err != nil {
		t.Fatalf("StoreMessage lid: %v", err)
	}

	lookupErr := errors.New("simulated lid_map read failure")

	// 1. /api/download fails closed on both PN->LID and LID->PN lookup errors.
	dlClient := &fakeDownloadClient{
		lookupLIDErr: lookupErr,
		resolvePNErr: lookupErr,
		payload:      []byte("bytes"),
	}
	dlHandler := newDownloadHandler(dlClient, store)
	for _, tc := range []struct {
		id   string
		chat string
	}{
		{"m-err-dl", pnChat},
		{"m-err-lid-dl", lidChat},
	} {
		body, _ := json.Marshal(DownloadMediaRequest{MessageID: tc.id, ChatJID: tc.chat})
		rec := httptest.NewRecorder()
		dlHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/download", bytes.NewReader(body)))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("/api/download %s on lookup error: code = %d, want 500 (body=%s)", tc.chat, rec.Code, rec.Body.String())
		}
	}
	if dlClient.downloadCalls != 0 {
		t.Fatalf("downloadCalls on lookup error = %d, want 0", dlClient.downloadCalls)
	}

	// Clearing the lookup errors allows the legitimately unmapped unlocked control.
	dlClient.lookupLIDErr = nil
	dlClient.resolvePNErr = nil
	okBody, _ := json.Marshal(DownloadMediaRequest{MessageID: "m-err-dl", ChatJID: pnChat})
	okRec := httptest.NewRecorder()
	dlHandler.ServeHTTP(okRec, httptest.NewRequest(http.MethodPost, "/api/download", bytes.NewReader(okBody)))
	if okRec.Code != http.StatusOK || dlClient.downloadCalls != 1 {
		t.Fatalf("unlocked unmapped control failed: code=%d calls=%d body=%s", okRec.Code, dlClient.downloadCalls, okRec.Body.String())
	}

	// 2. /api/refetch-caption fails closed on alias lookup errors without sending peer messages.
	bfClient := &fakeBackfillClient{
		connected:    true,
		loggedIn:     true,
		lookupLIDErr: lookupErr,
		resolvePNErr: lookupErr,
	}
	capHandler := newRefetchCaptionHandler(bfClient, store)
	capRec := httptest.NewRecorder()
	capReq := httptest.NewRequest(http.MethodPost, "/api/refetch-caption", strings.NewReader(
		`{"messages":[{"chat_jid":"`+pnChat+`","message_id":"m1"},{"chat_jid":"`+lidChat+`","message_id":"m2"}]}`,
	))
	capHandler.ServeHTTP(capRec, capReq)
	if capRec.Code != http.StatusOK {
		t.Fatalf("/api/refetch-caption code = %d, want 200", capRec.Code)
	}
	var capResp struct {
		Results []struct {
			Source string `json:"source"`
			Error  string `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal(capRec.Body.Bytes(), &capResp); err != nil {
		t.Fatalf("decode refetch-caption: %v", err)
	}
	for i, res := range capResp.Results {
		if res.Source != "not_fetched" || !strings.Contains(res.Error, "failed to check chat lock status") {
			t.Fatalf("refetch result[%d] = %+v, want lock check error", i, res)
		}
	}
	if len(bfClient.unavailableCalls) != 0 || len(bfClient.historyCalls) != 0 {
		t.Fatalf("refetch-caption sent peer messages despite alias lookup error")
	}

	// 3. /api/backfill-vcard fails closed on alias lookup errors without sending peer messages.
	bfHandler := newBackfillVCardHandler(bfClient, store, fastBackfillConfig(time.Unix(1700030100, 0).UTC()))
	bfRec := postBackfill(bfHandler, `{"targets":[{"chat_jid":"`+pnChat+`","message_id":"m1"},{"chat_jid":"`+lidChat+`","message_id":"m2"}]}`, nil)
	if bfRec.Code != http.StatusOK {
		t.Fatalf("/api/backfill-vcard code = %d, want 200", bfRec.Code)
	}
	var bfResp BackfillVCardResponse
	if err := json.Unmarshal(bfRec.Body.Bytes(), &bfResp); err != nil {
		t.Fatalf("decode backfill: %v", err)
	}
	for i, res := range bfResp.Results {
		if res.Status != "error" || !strings.Contains(res.Error, "failed to check chat lock status") {
			t.Fatalf("backfill result[%d] = %+v, want lock check error", i, res)
		}
	}
	if len(bfClient.unavailableCalls) != 0 || len(bfClient.historyCalls) != 0 {
		t.Fatalf("backfill-vcard sent peer messages despite alias lookup error")
	}
}

func TestRefetchCaptionCorrelatesByCanonicalChatAndMessageID(t *testing.T) {
	origStoreDir := storeDir
	storeDir = t.TempDir()
	t.Cleanup(func() { storeDir = origStoreDir })
	allowUnauthenticatedForTest(t)

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	ts := time.Unix(1700031000, 0).UTC()
	unlockedGroup := "120363000000009999@g.us"
	lockedChat := "15550100999@s.whatsapp.net"
	unlockedPN := "15550100460@s.whatsapp.net"
	unlockedLID := "910000000460@lid"

	for _, c := range []struct {
		jid, name string
		locked    bool
	}{
		{unlockedGroup, "Unlocked Group", false},
		{lockedChat, "Locked Vault", true},
		{unlockedPN, "Unlocked Direct", false},
	} {
		if err := store.StoreChat(c.jid, c.name, ts); err != nil {
			t.Fatalf("StoreChat %s: %v", c.jid, err)
		}
		if c.locked {
			if err := store.SetChatLocked(c.jid, true); err != nil {
				t.Fatalf("SetChatLocked %s: %v", c.jid, err)
			}
		}
	}

	// 1. Different chat's notification with the same message ID must not satisfy
	// the unlocked waiter, while the matching unlocked notification still succeeds.
	dupMsgID := "msg-dup-caption-1"
	var wrongDelivered bool
	client := &fakeBackfillClient{
		connected: true,
		loggedIn:  true,
		onUnavailable: func(_ types.JID, _ types.JID, id string) error {
			notifyLiveCaption(lockedChat, id, "LOCKED_SECRET_CAPTION")
			if ch, ok := liveCaptionWaits.Load(liveCaptionWaitKey{chatJID: unlockedGroup, messageID: id}); ok {
				if len(ch.(chan string)) > 0 {
					wrongDelivered = true
				}
			}
			notifyLiveCaption(unlockedGroup, id, "UNLOCKED_EXPECTED_CAPTION")
			return nil
		},
	}
	handler := newRefetchCaptionHandler(client, store)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/refetch-caption", strings.NewReader(
		`{"messages":[{"chat_jid":"`+unlockedGroup+`","message_id":"`+dupMsgID+`","sender":"15550100202"}]}`,
	))
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if wrongDelivered {
		t.Fatal("notification from locked chat satisfied unlocked waiter")
	}
	var resp struct {
		OK      bool `json:"ok"`
		Results []struct {
			ChatJID   string `json:"chat_jid"`
			MessageID string `json:"message_id"`
			Caption   string `json:"caption"`
			Source    string `json:"source"`
			Error     string `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Results) != 1 || resp.Results[0].Source != "live_proto" || resp.Results[0].Caption != "UNLOCKED_EXPECTED_CAPTION" {
		t.Fatalf("unexpected refetch result: %+v", resp.Results)
	}
	if _, leaked := liveCaptionWaits.Load(liveCaptionWaitKey{chatJID: unlockedGroup, messageID: dupMsgID}); leaked {
		t.Fatal("waiter key leaked in liveCaptionWaits")
	}

	// 2. Unlocked @lid request correlates canonically with its resolved PN chat
	// (including AD suffix stripping) while ignoring colliding IDs from other chats.
	lidMsgID := "msg-dup-caption-2"
	wrongDelivered = false
	lidClient := &fakeBackfillClient{
		connected: true,
		loggedIn:  true,
		lidMap: map[string]types.JID{
			unlockedLID: types.NewJID("15550100460", types.DefaultUserServer),
		},
		onUnavailable: func(_ types.JID, _ types.JID, id string) error {
			notifyLiveCaption(lockedChat, id, "LOCKED_SECRET_2")
			if ch, ok := liveCaptionWaits.Load(liveCaptionWaitKey{chatJID: unlockedPN, messageID: id}); ok {
				if len(ch.(chan string)) > 0 {
					wrongDelivered = true
				}
			}
			notifyLiveCaption("15550100460:3@s.whatsapp.net", id, "UNLOCKED_PN_CAPTION")
			return nil
		},
	}
	lidHandler := newRefetchCaptionHandler(lidClient, store)
	lidRec := httptest.NewRecorder()
	lidReq := httptest.NewRequest(http.MethodPost, "/api/refetch-caption", strings.NewReader(
		`{"messages":[{"chat_jid":"`+unlockedLID+`","message_id":"`+lidMsgID+`","sender":"`+unlockedLID+`"}]}`,
	))
	lidHandler.ServeHTTP(lidRec, lidReq)
	if lidRec.Code != http.StatusOK {
		t.Fatalf("lid status = %d, want 200 (body=%s)", lidRec.Code, lidRec.Body.String())
	}
	if wrongDelivered {
		t.Fatal("notification from locked chat satisfied LID-canonicalized unlocked waiter")
	}
	resp.Results = nil
	if err := json.Unmarshal(lidRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode lid response: %v", err)
	}
	if len(resp.Results) != 1 || resp.Results[0].Source != "live_proto" || resp.Results[0].Caption != "UNLOCKED_PN_CAPTION" {
		t.Fatalf("unexpected lid refetch result: %+v", resp.Results)
	}
}
