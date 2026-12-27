package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
)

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

func newStatusHandler(client *whatsmeow.Client, cfg bridgeConfig) http.HandlerFunc {
	return newStatusHandlerWithSource(whatsmeowStatusSource{client: client}, cfg)
}

func newStatusHandlerWithSource(src statusSource, cfg bridgeConfig) http.HandlerFunc {
	commit := cfg.Commit
	if commit == "" {
		commit = buildCommit
	}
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
		configured, identityStatus, identityMatch := evaluateIdentityMatch(cfg.ExpectedIdentity, linkedJID)
		ok := connected && loggedIn && (identityMatch == nil || *identityMatch)
		resp := map[string]interface{}{
			"ok":                  ok,
			"connected":           connected,
			"logged_in":           loggedIn,
			"commit":              commit,
			"identity_configured": configured,
			"identity_status":     identityStatus,
			"identity_match":      identityMatch,
		}
		if cfg.AccountName != "" {
			resp["account"] = cfg.AccountName
		}
		json.NewEncoder(w).Encode(resp)
	}
}

type liveCaptionWaitKey struct {
	chatJID   string
	messageID string
}

// captionWaiters lets /api/refetch-caption observe captions from a live proto
// (placeholder resend or on-demand history), not from a store recopy.
type captionWaiters struct {
	waits sync.Map // map[liveCaptionWaitKey]chan string
}

func newCaptionWaiters() *captionWaiters {
	return &captionWaiters{}
}

func (cw *captionWaiters) store(key liveCaptionWaitKey, ch chan string) {
	if cw == nil {
		return
	}
	cw.waits.Store(key, ch)
}

func (cw *captionWaiters) delete(key liveCaptionWaitKey) {
	if cw == nil {
		return
	}
	cw.waits.Delete(key)
}

func (cw *captionWaiters) load(key liveCaptionWaitKey) (chan string, bool) {
	if cw == nil {
		return nil, false
	}
	v, ok := cw.waits.Load(key)
	if !ok {
		return nil, false
	}
	return v.(chan string), true
}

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

func (cw *captionWaiters) notify(chatJID, id, caption string) {
	if cw == nil {
		return
	}
	chatKey := normalizeCaptionChatJID(chatJID)
	id = strings.TrimSpace(id)
	if chatKey == "" || id == "" {
		return
	}
	if ch, ok := cw.load(liveCaptionWaitKey{chatJID: chatKey, messageID: id}); ok {
		select {
		case ch <- caption:
		default:
		}
	}
}

func newSendHandler(sc sendClient, messageStore *MessageStore, cfg bridgeConfig) http.HandlerFunc {
	return newSendHandlerWithContext(context.Background(), sc, messageStore, cfg)
}

func newSendHandlerWithContext(shutdownCtx context.Context, sc sendClient, messageStore *MessageStore, cfg bridgeConfig) http.HandlerFunc {
	if shutdownCtx == nil {
		shutdownCtx = context.Background()
	}
	return func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !cfg.requireBridgeToken(w, r) {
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
			if _, _, err := cfg.validateStagedMediaPath(req.MediaPath); err != nil {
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

		// Send the message using the bridge-owned shutdown context so an ordinary
		// HTTP caller disconnect does not cancel an accepted send or skip
		// recordSentMessage, while forced shutdown after drain timeout still cancels it.
		success, message := sendWhatsAppMessageWithClient(shutdownCtx, sc, messageStore, cfg, req.Recipient, req.Message, req.MediaPath)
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

func newDownloadHandler(client downloadClient, messageStore *MessageStore, cfg bridgeConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !cfg.requireBridgeToken(w, r) {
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

		success, mediaType, filename, path, err := downloadMediaWithClient(r.Context(), client, messageStore, req.MessageID, req.ChatJID)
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

func newRefetchCaptionHandler(client refetchCaptionClient, messageStore *MessageStore, cfg bridgeConfig, captions *captionWaiters) http.HandlerFunc {
	if captions == nil {
		captions = newCaptionWaiters()
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !cfg.requireBridgeToken(w, r) {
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
			captions.store(waitKey, ch)
			peerMsg := client.BuildUnavailableMessageRequest(chatJID, senderJID, msgID)
			if _, err := client.SendPeerMessage(r.Context(), peerMsg); err != nil {
				results[i].Error = fmt.Sprintf("placeholder resend request failed: %v", err)
				captions.delete(waitKey)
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
				captions.delete(waitKeys[i])
				waiters[i] = nil
			case <-r.Context().Done():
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
		if needFallback && r.Context().Err() == nil && client != nil && client.IsConnected() && client.IsLoggedIn() {
			for chatStr, chatJID := range chatsToFallback {
				if r.Context().Err() != nil {
					break
				}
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
				if _, err := client.SendPeerMessage(r.Context(), histMsg); err != nil {
					fmt.Printf("Fallback history request failed for %s: %s\n", maskJID(chatStr), redactErr(err))
				} else {
					fmt.Printf("Requested on-demand history for %s to recover captions\n", maskJID(chatStr))
				}
				if !sleepContext(r.Context(), 300*time.Millisecond) {
					break
				}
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
				case <-r.Context().Done():
					if results[i].Error == "" {
						results[i].Error = "request cancelled"
					}
					results[i].Source = "not_fetched"
				case <-time.After(wait):
					if results[i].Error == "" {
						results[i].Error = "could not read the live proto"
					}
					results[i].Source = "not_fetched"
				}
				captions.delete(waitKeys[i])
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
				captions.delete(waitKeys[i])
			}
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":      true,
			"results": results,
		})
	}
}

type lockedChatPolicy string

const (
	lockedChatPolicyBlock     lockedChatPolicy = "block"
	lockedChatPolicyException lockedChatPolicy = "exception"
)

type restRoute struct {
	pattern          string
	lockedChatPolicy lockedChatPolicy
	policyReason     string
	handler          http.HandlerFunc
}

// restRoutesWithContext is the single registry of HTTP routes exposed by the
// bridge REST API. Every route must declare its lockedChatPolicy so new
// endpoints cannot silently skip locked-chat protection.
func restRoutesWithContext(shutdownCtx context.Context, client *whatsmeow.Client, messageStore *MessageStore, cfg bridgeConfig, captions *captionWaiters) []restRoute {
	return []restRoute{
		{
			pattern:          "/api/send",
			lockedChatPolicy: lockedChatPolicyException,
			policyReason:     "outbound sends to locked chats are explicitly allowed",
			handler:          newSendHandlerWithContext(shutdownCtx, whatsmeowSendClient{client: client}, messageStore, cfg),
		},
		{
			pattern:          "/api/download",
			lockedChatPolicy: lockedChatPolicyBlock,
			policyReason:     "refuses media download for locked chats and @lid aliases",
			handler:          newDownloadHandler(whatsmeowDownloadClient{client: client}, messageStore, cfg),
		},
		{
			pattern:          "/api/status",
			lockedChatPolicy: lockedChatPolicyException,
			policyReason:     "liveness and session status only; reads no chat or message data",
			handler:          newStatusHandler(client, cfg),
		},
		{
			pattern:          "/api/refetch-caption",
			lockedChatPolicy: lockedChatPolicyBlock,
			policyReason:     "refuses caption refetch for locked chats and @lid aliases",
			handler:          newRefetchCaptionHandler(whatsmeowBackfillClient{client: client}, messageStore, cfg, captions),
		},
		{
			pattern:          "/api/backfill-vcard",
			lockedChatPolicy: lockedChatPolicyBlock,
			policyReason:     "refuses vCard backfill for locked chats and @lid aliases",
			handler:          newBackfillVCardHandler(whatsmeowBackfillClient{client: client}, messageStore, defaultBackfillVCardConfig(), cfg),
		},
	}
}

// newRESTMux builds the HTTP handler mux for the bridge REST API.
func newRESTMux(client *whatsmeow.Client, messageStore *MessageStore, cfg bridgeConfig, captions *captionWaiters) *http.ServeMux {
	return newRESTMuxWithContext(context.Background(), client, messageStore, cfg, captions)
}

func newRESTMuxWithContext(shutdownCtx context.Context, client *whatsmeow.Client, messageStore *MessageStore, cfg bridgeConfig, captions *captionWaiters) *http.ServeMux {
	mux := http.NewServeMux()
	for _, rt := range restRoutesWithContext(shutdownCtx, client, messageStore, cfg, captions) {
		mux.HandleFunc(rt.pattern, rt.handler)
	}
	return mux
}

// Start a REST API server to expose the WhatsApp client functionality.
// Port 0 binds an OS-assigned ephemeral loopback port (127.0.0.1:0).
func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, cfg bridgeConfig, captions *captionWaiters) (*http.Server, net.Listener, error) {
	managed, err := startManagedRESTServer(client, messageStore, cfg, captions)
	if err != nil {
		return nil, nil, err
	}
	return managed.server, managed.ln, nil
}

func startManagedRESTServer(client *whatsmeow.Client, messageStore *MessageStore, cfg bridgeConfig, captions *captionWaiters) (*managedHTTPServer, error) {
	if cfg.Token == "" {
		if cfg.AllowUnauthenticated {
			fmt.Println("auth: BRIDGE_TOKEN is empty; BRIDGE_ALLOW_UNAUTHENTICATED enabled (local dev/test only)")
		} else {
			fmt.Println("auth: BRIDGE_TOKEN is empty; protected endpoints will fail closed with 401")
		}
	}
	shutdownCtx, cancelReqs := context.WithCancel(context.Background())
	mux := newRESTMuxWithContext(shutdownCtx, client, messageStore, cfg, captions)
	serverAddr := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	ln, err := net.Listen("tcp", serverAddr)
	if err != nil {
		cancelReqs()
		return nil, err
	}
	managed := newManagedHTTPServerWithContext(shutdownCtx, cancelReqs, mux)
	managed.ln = ln
	fmt.Printf("REST API server listening on http://%s\n", ln.Addr().String())

	// Run server in a goroutine so it doesn't block
	go func() {
		if err := managed.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Printf("REST API server error: %v\n", err)
		}
	}()

	return managed, nil
}
