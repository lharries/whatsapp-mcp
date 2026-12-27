package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// pipeListener is an in-memory net.Listener backed by net.Pipe so HTTP server
// shutdown tests run real http.Server/http.Client traffic without OS sockets.
type pipeListener struct {
	mu     sync.Mutex
	closed bool
	ch     chan net.Conn
	done   chan struct{}
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		ch:   make(chan net.Conn),
		done: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		close(l.done)
	}
	l.mu.Unlock()
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr("in-memory-pipe") }

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	select {
	case l.ch <- serverConn:
		return clientConn, nil
	case <-l.done:
		clientConn.Close()
		serverConn.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		clientConn.Close()
		serverConn.Close()
		return nil, ctx.Err()
	}
}

func TestShutdownBridgeOrderAndCleanup(t *testing.T) {
	store, err := NewMessageStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(inFlightStarted)
		<-releaseInFlight
		w.WriteHeader(http.StatusOK)
	})
	ln := newPipeListener()
	srv := newManagedHTTPServer(mux)
	srv.ln = ln
	go func() { _ = srv.server.Serve(ln) }()

	bg := newBGTracker(context.Background())

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	bgStarted := make(chan struct{})
	bgCancelled := make(chan struct{})
	if !bg.Go(func(ctx context.Context) {
		close(bgStarted)
		<-ctx.Done()
		record("bg_done")
		close(bgCancelled)
	}) {
		t.Fatal("expected bg.Go to accept task before shutdown")
	}
	<-bgStarted

	// Start an in-flight HTTP request before triggering shutdown.
	client := &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{DialContext: ln.DialContext},
	}
	type httpResult struct {
		code int
		err  error
	}
	inFlightDone := make(chan httpResult, 1)
	go func() {
		resp, err := client.Get("http://bridge.local/slow")
		if err != nil {
			inFlightDone <- httpResult{err: err}
			return
		}
		resp.Body.Close()
		inFlightDone <- httpResult{code: resp.StatusCode}
	}()
	select {
	case <-inFlightStarted:
	case res := <-inFlightDone:
		t.Fatalf("in-flight request ended before reaching handler: code=%d err=%v", res.code, res.err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight request to reach handler")
	}

	shutdownDone := make(chan bool, 1)
	go func() {
		ok := shutdownBridge(
			srv,
			bg,
			func() { record("disconnect") },
			func() {
				record("close_storage")
				_ = store.Close()
			},
			3*time.Second,
		)
		shutdownDone <- ok
	}()

	// Background work should be cancelled immediately without waiting for HTTP drain.
	select {
	case <-bgCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("background task was not cancelled promptly on shutdown")
	}

	// New tasks must be rejected once shutdown has started.
	if bg.Go(func(context.Context) { t.Error("task should not run after shutdown") }) {
		t.Fatal("bg.Go accepted a task after shutdown began")
	}

	// Release the in-flight HTTP request and verify it finishes cleanly.
	close(releaseInFlight)
	select {
	case res := <-inFlightDone:
		if res.err != nil || res.code != http.StatusOK {
			t.Fatalf("in-flight request = (code=%d, err=%v), want (200, nil)", res.code, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight request did not finish")
	}

	select {
	case ok := <-shutdownDone:
		if !ok {
			t.Fatal("shutdownBridge returned false, want true")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdownBridge timed out")
	}

	// Verify shutdown ordering: bg_done before disconnect before close_storage.
	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()
	want := []string{"bg_done", "disconnect", "close_storage"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("shutdown order = %v, want %v", got, want)
	}

	// New HTTP requests must be refused after shutdown.
	if resp, err := client.Get("http://bridge.local/slow"); err == nil {
		resp.Body.Close()
		t.Fatal("expected HTTP connection to fail after shutdown")
	}

	// Storage must be closed (subsequent query fails) and Close() must be idempotent.
	if _, err := store.GetChats(); err == nil {
		t.Fatal("expected GetChats to fail after storage close")
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second store.Close() returned error: %v", err)
	}
}

type fakeHistorySyncClient struct {
	connected bool
	hasID     bool
	sent      atomic.Int32
	onSend    func()
}

func (f *fakeHistorySyncClient) IsConnected() bool { return f.connected }
func (f *fakeHistorySyncClient) HasID() bool       { return f.hasID }
func (f *fakeHistorySyncClient) BuildHistorySyncRequest(_ *types.MessageInfo, _ int) *waProto.Message {
	return &waProto.Message{}
}
func (f *fakeHistorySyncClient) SendPeerMessage(ctx context.Context, _ *waProto.Message) (whatsmeow.SendResponse, error) {
	if err := ctx.Err(); err != nil {
		return whatsmeow.SendResponse{}, err
	}
	f.sent.Add(1)
	if f.onSend != nil {
		f.onSend()
	}
	return whatsmeow.SendResponse{}, nil
}

func TestRequestHistorySyncCancelsPromptlyOnShutdown(t *testing.T) {
	store, err := NewMessageStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	ts := time.Unix(1700050000, 0).UTC()
	for i, jid := range []string{
		"15550100701@s.whatsapp.net",
		"15550100702@s.whatsapp.net",
		"15550100703@s.whatsapp.net",
	} {
		if err := store.StoreChatAndMessage(
			jid, "Synth Contact",
			"HIST-MSG-"+string(rune('1'+i)), "15550100701", "hello",
			ts.Add(time.Duration(i)*time.Minute), false, "", "", "", nil, nil, nil, 0,
		); err != nil {
			t.Fatalf("seed chat %s: %v", jid, err)
		}
	}

	// 1. Cancel during initial stabilization delay: 0 peer messages sent, exits immediately.
	bg1 := newBGTracker(context.Background())
	fc1 := &fakeHistorySyncClient{connected: true, hasID: true}
	bg1.Go(func(ctx context.Context) {
		requestHistorySyncWithClient(ctx, fc1, store, 10*time.Second, 10*time.Second)
	})
	if !bg1.CancelAndWait(1 * time.Second) {
		t.Fatal("requestHistorySync did not abort during initial delay")
	}
	if got := fc1.sent.Load(); got != 0 {
		t.Fatalf("sent = %d during cancelled initial delay, want 0", got)
	}

	// 2. Cancel during rate-limit sleep after first peer message: stops before remaining chats.
	bg2 := newBGTracker(context.Background())
	firstSent := make(chan struct{})
	var once sync.Once
	fc2 := &fakeHistorySyncClient{
		connected: true,
		hasID:     true,
		onSend: func() {
			once.Do(func() { close(firstSent) })
		},
	}
	bg2.Go(func(ctx context.Context) {
		requestHistorySyncWithClient(ctx, fc2, store, 0, 10*time.Second)
	})
	select {
	case <-firstSent:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first history sync peer message")
	}
	if !bg2.CancelAndWait(1 * time.Second) {
		t.Fatal("requestHistorySync did not abort during rate-limit sleep")
	}
	if got := fc2.sent.Load(); got != 1 {
		t.Fatalf("sent = %d after cancellation, want 1", got)
	}
}

func TestRefetchCaptionExitsPromptlyOnContextCancel(t *testing.T) {
	dir := t.TempDir()
	cfg := allowUnauthenticatedConfig(dir)
	captions := newCaptionWaiters()

	store, err := NewMessageStore(dir)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	chatJID := "15550100750@s.whatsapp.net"
	if err := store.StoreChat(chatJID, "Cancel Test", time.Unix(1700051000, 0).UTC()); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()

	fake := &fakeBackfillClient{
		connected: true,
		loggedIn:  true,
		onUnavailable: func(_ types.JID, _ types.JID, _ string) error {
			cancelReq()
			return nil
		},
	}

	handler := newRefetchCaptionHandler(fake, store, cfg, captions)
	req := httptest.NewRequest(http.MethodPost, "/api/refetch-caption", strings.NewReader(
		`{"messages":[{"chat_jid":"`+chatJID+`","message_id":"CANCEL_CAP_1"}]}`,
	)).WithContext(reqCtx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(rec, req)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("refetch-caption handler did not exit promptly on request context cancellation")
	}

	if _, leaked := captions.load(liveCaptionWaitKey{chatJID: chatJID, messageID: "CANCEL_CAP_1"}); leaked {
		t.Fatal("waiter key leaked in captionWaiters after cancellation")
	}
}

func TestShutdownBridgeCancelsSlowHandlerOnDrainTimeout(t *testing.T) {
	store, err := NewMessageStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	handlerStarted := make(chan struct{})
	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/long-wait", func(w http.ResponseWriter, r *http.Request) {
		close(handlerStarted)
		<-r.Context().Done()
		// Touch store before exiting to prove storage is still open until handler exits.
		if _, err := store.GetChats(); err != nil {
			t.Errorf("store closed while handler was still unwinding: %v", err)
		}
		record("handler_exited")
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	ln := newPipeListener()
	srv := newManagedHTTPServer(mux)
	srv.ln = ln
	go func() { _ = srv.server.Serve(ln) }()

	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DialContext: ln.DialContext},
	}
	go func() {
		resp, err := client.Get("http://bridge.local/long-wait")
		if err == nil {
			resp.Body.Close()
		}
	}()

	select {
	case <-handlerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow handler to start")
	}

	ok := shutdownBridge(
		srv,
		newBGTracker(context.Background()),
		func() { record("disconnect") },
		func() {
			record("close_storage")
			_ = store.Close()
		},
		80*time.Millisecond,
	)
	if !ok {
		t.Fatal("shutdownBridge returned false after handler unwound on context cancel")
	}

	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()
	want := []string{"handler_exited", "disconnect", "close_storage"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("shutdown order = %v, want %v", got, want)
	}
}

func TestConsumePairingQRContextExitsOnCancel(t *testing.T) {
	dir := t.TempDir()
	qrChan := make(chan whatsmeow.QRChannelItem, 1)
	qrChan <- whatsmeow.QRChannelItem{Event: "code", Code: "synthetic-qr-pending"}

	ctx, cancel := context.WithCancel(context.Background())
	codeSeen := make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		done <- consumePairingQRContext(ctx, dir, qrChan, func(string) {
			close(codeSeen)
		}, nil)
	}()

	select {
	case <-codeSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for QR code event")
	}

	cancel()
	select {
	case paired := <-done:
		if paired {
			t.Fatal("consumePairingQRContext returned true on cancellation, want false")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("consumePairingQRContext did not exit promptly on context cancel")
	}

	if _, err := os.Stat(pairingQRPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("expected pairing QR file to be removed on cancel, got err=%v", err)
	}
}

func TestHandleHistorySyncContextCancelsBetweenConversations(t *testing.T) {
	store, err := NewMessageStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	conv1 := "15550100801@s.whatsapp.net"
	conv2 := "15550100802@s.whatsapp.net"
	histEvt := &events.HistorySync{
		Data: &waProto.HistorySync{
			Conversations: []*waProto.Conversation{
				{
					ID: proto.String(conv1),
					Messages: []*waProto.HistorySyncMsg{
						{
							Message: &waProto.WebMessageInfo{
								Key: &waProto.MessageKey{
									RemoteJID: proto.String(conv1),
									ID:        proto.String("CANCEL-HIST-1"),
								},
								MessageTimestamp: proto.Uint64(1700060000),
								Message:          &waProto.Message{Conversation: proto.String("should not store")},
							},
						},
					},
				},
				{
					ID: proto.String(conv2),
					Messages: []*waProto.HistorySyncMsg{
						{
							Message: &waProto.WebMessageInfo{
								Key: &waProto.MessageKey{
									RemoteJID: proto.String(conv2),
									ID:        proto.String("CANCEL-HIST-2"),
								},
								MessageTimestamp: proto.Uint64(1700060001),
								Message:          &waProto.Message{Conversation: proto.String("should not store")},
							},
						},
					},
				},
			},
		},
	}

	handleHistorySyncContext(ctx, nil, store, histEvt, waLog.Noop, nil)

	chats, err := store.GetChats()
	if err != nil {
		t.Fatalf("GetChats: %v", err)
	}
	if len(chats) != 0 {
		t.Fatalf("expected 0 chats stored after cancelled history sync, got %d", len(chats))
	}
}

func TestConnectionLifetimePreservesStartupCancelAndSurvivesHTTPDrain(t *testing.T) {
	// 1. Before DetachFromStartup, cancelling rootCtx cancels connLife immediately.
	startupCtx, cancelStartup := context.WithCancel(context.Background())
	startupConn := newConnectionLifetime(startupCtx)
	defer startupConn.Cancel()

	cancelStartup()
	select {
	case <-startupConn.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("connectionLifetime was not cancelled during startup when rootCtx fired")
	}
	if startupConn.DetachFromStartup() {
		t.Fatal("DetachFromStartup returned true after startupCtx already fired")
	}

	// 2. After DetachFromStartup, rootCtx firing leaves connLife alive through HTTP
	// drain and cancels it only at the explicit disconnect step.
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	connLife := newConnectionLifetime(rootCtx)
	defer connLife.Cancel()

	if !connLife.DetachFromStartup() {
		t.Fatal("DetachFromStartup returned false before rootCtx fired")
	}

	inFlightStarted := make(chan struct{})
	shutdownTriggered := make(chan struct{})
	var connAliveDuringDrain atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/inflight", func(w http.ResponseWriter, r *http.Request) {
		close(inFlightStarted)
		<-shutdownTriggered
		// Give shutdownBridge a moment to enter HTTP drain after rootCtx cancelled.
		time.Sleep(25 * time.Millisecond)
		connAliveDuringDrain.Store(connLife.Context().Err() == nil)
		w.WriteHeader(http.StatusOK)
	})
	ln := newPipeListener()
	srv := newManagedHTTPServer(mux)
	srv.ln = ln
	go func() { _ = srv.server.Serve(ln) }()

	client := &http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{DialContext: ln.DialContext},
	}
	reqDone := make(chan error, 1)
	go func() {
		resp, err := client.Get("http://bridge.local/inflight")
		if err != nil {
			reqDone <- err
			return
		}
		resp.Body.Close()
		reqDone <- nil
	}()

	select {
	case <-inFlightStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight request")
	}

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	// Simulate SIGINT/SIGTERM cancelling rootCtx and triggering shutdownBridge.
	cancelRoot()
	shutdownDone := make(chan bool, 1)
	go func() {
		ok := shutdownBridge(
			srv,
			newBGTracker(rootCtx),
			func() {
				if connLife.Context().Err() != nil {
					t.Error("connLife was cancelled before disconnect ran")
				}
				connLife.Cancel()
				record("disconnect")
			},
			func() {
				if connLife.Context().Err() == nil {
					t.Error("connLife was still active when closeStorage ran")
				}
				record("close_storage")
			},
			3*time.Second,
		)
		shutdownDone <- ok
	}()
	close(shutdownTriggered)

	select {
	case err := <-reqDone:
		if err != nil {
			t.Fatalf("in-flight request failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight request to finish")
	}

	select {
	case ok := <-shutdownDone:
		if !ok {
			t.Fatal("shutdownBridge returned false, want true")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdownBridge timed out")
	}

	if !connAliveDuringDrain.Load() {
		t.Fatal("connection context was cancelled before HTTP drain completed")
	}
	if connLife.Context().Err() == nil {
		t.Fatal("connection context was not cancelled by disconnect")
	}

	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "disconnect" || got[1] != "close_storage" {
		t.Fatalf("shutdown order = %v, want [disconnect close_storage]", got)
	}
}

type blockingSendClient struct {
	fakeSendClient
	started     chan struct{}
	release     chan struct{}
	ctxErr      atomic.Value
	sendCalled  atomic.Int32
	startOnce   sync.Once
}

func (b *blockingSendClient) SendMessage(ctx context.Context, to types.JID, message *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	b.sendCalled.Add(1)
	b.startOnce.Do(func() { close(b.started) })
	select {
	case <-b.release:
		return b.fakeSendClient.SendMessage(ctx, to, message, extra...)
	case <-ctx.Done():
		b.ctxErr.Store(ctx.Err())
		return whatsmeow.SendResponse{}, ctx.Err()
	}
}

func TestSendHandlerSurvivesCallerDisconnect(t *testing.T) {
	dir := t.TempDir()
	cfg := allowUnauthenticatedConfig(dir)
	store, err := NewMessageStore(dir)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	recipient := "15550100910@s.whatsapp.net"
	sc := &blockingSendClient{
		fakeSendClient: fakeSendClient{
			connected: true,
			selfUser:  "15550100000",
			nextResp: whatsmeow.SendResponse{
				ID:        "WA-CALLER-DISC-1",
				Timestamp: time.Unix(1700070000, 0).UTC(),
			},
		},
		started: make(chan struct{}),
		release: make(chan struct{}),
	}

	shutdownCtx, cancelShutdown := context.WithCancel(context.Background())
	defer cancelShutdown()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/send", newSendHandlerWithContext(shutdownCtx, sc, store, cfg))
	ln := newPipeListener()
	srv := newManagedHTTPServerWithContext(shutdownCtx, cancelShutdown, mux)
	srv.ln = ln
	go func() { _ = srv.server.Serve(ln) }()
	defer shutdownBridge(srv, nil, nil, nil, 2*time.Second)

	callerCtx, cancelCaller := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(
		callerCtx,
		http.MethodPost,
		"http://bridge.local/api/send",
		bytes.NewBufferString(`{"recipient":"`+recipient+`","message":"survive caller disconnect"}`),
	)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	client := &http.Client{
		Transport: &http.Transport{DialContext: ln.DialContext},
	}
	clientDone := make(chan error, 1)
	go func() {
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		clientDone <- err
	}()

	select {
	case <-sc.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SendMessage to start")
	}

	// Disconnect the HTTP caller while SendMessage is awaiting acknowledgement.
	cancelCaller()
	select {
	case err := <-clientDone:
		if err == nil {
			t.Fatal("expected caller request to fail on caller disconnect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("caller request did not return after cancel")
	}

	// Give any spurious cancellation time to propagate; SendMessage must stay alive.
	time.Sleep(30 * time.Millisecond)
	if v := sc.ctxErr.Load(); v != nil {
		t.Fatalf("caller disconnect cancelled SendMessage context: %v", v)
	}

	// Release acknowledgement and wait for the handler to persist the message.
	close(sc.release)
	if !srv.waitHandlers(2 * time.Second) {
		t.Fatal("send handler did not finish after release")
	}

	var storedContent string
	if err := store.db.QueryRow(
		"SELECT content FROM messages WHERE id = ? AND chat_jid = ?",
		"WA-CALLER-DISC-1", recipient,
	).Scan(&storedContent); err != nil {
		t.Fatalf("expected sent message to be persisted after caller disconnect: %v", err)
	}
	if storedContent != "survive caller disconnect" {
		t.Fatalf("stored content = %q, want %q", storedContent, "survive caller disconnect")
	}
}

func TestSendHandlerCancelsOnForcedShutdown(t *testing.T) {
	dir := t.TempDir()
	cfg := allowUnauthenticatedConfig(dir)
	store, err := NewMessageStore(dir)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	recipient := "15550100911@s.whatsapp.net"
	sc := &blockingSendClient{
		fakeSendClient: fakeSendClient{
			connected: true,
			selfUser:  "15550100000",
			nextResp: whatsmeow.SendResponse{
				ID:        "WA-FORCED-SHUTDOWN-1",
				Timestamp: time.Unix(1700070100, 0).UTC(),
			},
		},
		started: make(chan struct{}),
		release: make(chan struct{}),
	}

	shutdownCtx, cancelShutdown := context.WithCancel(context.Background())
	mux := http.NewServeMux()
	mux.HandleFunc("/api/send", newSendHandlerWithContext(shutdownCtx, sc, store, cfg))
	ln := newPipeListener()
	srv := newManagedHTTPServerWithContext(shutdownCtx, cancelShutdown, mux)
	srv.ln = ln
	go func() { _ = srv.server.Serve(ln) }()

	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DialContext: ln.DialContext},
	}
	go func() {
		resp, err := client.Post(
			"http://bridge.local/api/send",
			"application/json",
			bytes.NewBufferString(`{"recipient":"`+recipient+`","message":"cancel on forced shutdown"}`),
		)
		if err == nil {
			resp.Body.Close()
		}
	}()

	select {
	case <-sc.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SendMessage to start")
	}

	ok := shutdownBridge(srv, newBGTracker(context.Background()), nil, func() { _ = store.Close() }, 80*time.Millisecond)
	if !ok {
		t.Fatal("shutdownBridge returned false after forced shutdown cancelled /api/send")
	}
	if v := sc.ctxErr.Load(); v == nil {
		t.Fatal("expected SendMessage context to be cancelled on forced shutdown")
	}
}

type blockingDownloadClient struct {
	started   chan struct{}
	cancelled atomic.Bool
	onCancel  func()
	startOnce sync.Once
}

func (b *blockingDownloadClient) ResolvePNForLID(types.JID) (types.JID, bool, error) {
	return types.JID{}, false, nil
}

func (b *blockingDownloadClient) LookupLIDForPN(types.JID) (types.JID, bool, error) {
	return types.JID{}, false, nil
}

func (b *blockingDownloadClient) Download(ctx context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
	b.startOnce.Do(func() { close(b.started) })
	<-ctx.Done()
	b.cancelled.Store(true)
	if b.onCancel != nil {
		b.onCancel()
	}
	return nil, ctx.Err()
}

func TestDownloadHandlerCancelsOnForcedShutdown(t *testing.T) {
	dir := t.TempDir()
	cfg := allowUnauthenticatedConfig(dir)
	store, err := NewMessageStore(dir)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	chatJID := "15550100920@s.whatsapp.net"
	ts := time.Unix(1700070200, 0).UTC()
	if err := store.StoreChat(chatJID, "Download Shutdown Test", ts); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	if err := store.StoreMessage(
		"DL-SHUTDOWN-1", chatJID, "15550100920", "caption", ts, false,
		"image", "blocked.jpg", "https://mmg.whatsapp.net/v/t62/synth.enc?ccb=11-4",
		[]byte{1, 2}, []byte{3, 4}, []byte{5, 6}, 12,
	); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}

	var mu sync.Mutex
	var events []string
	record := func(ev string) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}

	dl := &blockingDownloadClient{
		started: make(chan struct{}),
		onCancel: func() {
			record("download_cancelled")
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/download", newDownloadHandler(dl, store, cfg))
	ln := newPipeListener()
	srv := newManagedHTTPServer(mux)
	srv.ln = ln
	go func() { _ = srv.server.Serve(ln) }()

	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DialContext: ln.DialContext},
	}
	body, _ := json.Marshal(DownloadMediaRequest{MessageID: "DL-SHUTDOWN-1", ChatJID: chatJID})
	go func() {
		resp, err := client.Post("http://bridge.local/api/download", "application/json", bytes.NewReader(body))
		if err == nil {
			resp.Body.Close()
		}
	}()

	select {
	case <-dl.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Download to start")
	}

	ok := shutdownBridge(
		srv,
		newBGTracker(context.Background()),
		func() { record("disconnect") },
		func() {
			record("close_storage")
			_ = store.Close()
		},
		80*time.Millisecond,
	)
	if !ok {
		t.Fatal("shutdownBridge returned false after forced shutdown cancelled /api/download")
	}
	if !dl.cancelled.Load() {
		t.Fatal("expected Download context to be cancelled on forced shutdown")
	}

	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()
	want := []string{"download_cancelled", "disconnect", "close_storage"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("shutdown order = %v, want %v", got, want)
	}
}
