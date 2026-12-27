package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
)

const (
	defaultBackfillVCardCount = 50
	maxBackfillVCardCount     = 50
	maxBackfillVCardTargets   = 50
)

// FlexibleTimestamp accepts Unix seconds (JSON number or digit string) as well
// as RFC3339 / SQLite timestamp strings.
type FlexibleTimestamp struct {
	Time time.Time
}

func (ft FlexibleTimestamp) IsZero() bool {
	return ft.Time.IsZero()
}

func (ft *FlexibleTimestamp) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		ft.Time = time.Time{}
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			ft.Time = time.Time{}
			return nil
		}
		if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
			if secs <= 0 {
				return fmt.Errorf("timestamp must be positive")
			}
			ft.Time = time.Unix(secs, 0).UTC()
			return nil
		}
		layouts := []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02 15:04:05-07:00",
			"2006-01-02 15:04:05Z07:00",
			"2006-01-02 15:04:05",
		}
		for _, layout := range layouts {
			if parsed, err := time.Parse(layout, s); err == nil {
				ft.Time = parsed.UTC()
				return nil
			}
		}
		return fmt.Errorf("invalid timestamp %q", s)
	}

	var secs int64
	if err := json.Unmarshal(trimmed, &secs); err != nil {
		return fmt.Errorf("timestamp must be an integer unix timestamp or RFC3339 string")
	}
	if secs <= 0 {
		return fmt.Errorf("timestamp must be positive")
	}
	ft.Time = time.Unix(secs, 0).UTC()
	return nil
}

type BackfillVCardTarget struct {
	ChatJID         string            `json:"chat_jid"`
	MessageID       string            `json:"message_id,omitempty"`
	Sender          string            `json:"sender,omitempty"`
	FromMe          *bool             `json:"from_me,omitempty"`
	AnchorMessageID string            `json:"anchor_message_id,omitempty"`
	AnchorTimestamp FlexibleTimestamp `json:"anchor_timestamp,omitempty"`
	AnchorFromMe    *bool             `json:"anchor_from_me,omitempty"`
	Count           int               `json:"count,omitempty"`
}

type BackfillVCardRequest struct {
	Targets []BackfillVCardTarget `json:"targets"`
}

type BackfillVCardResult struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id,omitempty"`
	Status    string `json:"status"`
	Stored    bool   `json:"stored"`
	MediaType string `json:"media_type,omitempty"`
	Content   string `json:"content,omitempty"`
	MatchedID string `json:"matched_id,omitempty"`
	Method    string `json:"method,omitempty"`
	Error     string `json:"error,omitempty"`
}

type BackfillVCardResponse struct {
	OK      bool                  `json:"ok"`
	Results []BackfillVCardResult `json:"results"`
}

type vcardBackfillClient interface {
	IsConnected() bool
	IsLoggedIn() bool
	ResolveChatJID(jid types.JID) types.JID
	ResolvePNForLID(lid types.JID) (types.JID, bool, error)
	LookupLIDForPN(pn types.JID) (types.JID, bool, error)
	GenerateMessageID() types.MessageID
	BuildUnavailableMessageRequest(chat, sender types.JID, id string) *waProto.Message
	BuildHistorySyncRequest(lastKnownMessageInfo *types.MessageInfo, count int) *waProto.Message
	SendPeerMessage(ctx context.Context, msg *waProto.Message) (whatsmeow.SendResponse, error)
}

type whatsmeowBackfillClient struct {
	client *whatsmeow.Client
}

func (c whatsmeowBackfillClient) IsConnected() bool {
	return c.client != nil && c.client.IsConnected()
}

func (c whatsmeowBackfillClient) IsLoggedIn() bool {
	return c.client != nil && c.client.IsLoggedIn()
}

func (c whatsmeowBackfillClient) ResolveChatJID(jid types.JID) types.JID {
	return resolveToPN(c.client, jid)
}

func (c whatsmeowBackfillClient) ResolvePNForLID(lid types.JID) (types.JID, bool, error) {
	return whatsmeowLIDResolver{client: c.client}.ResolvePNForLID(lid)
}

func (c whatsmeowBackfillClient) LookupLIDForPN(pn types.JID) (types.JID, bool, error) {
	return whatsmeowLIDResolver{client: c.client}.LookupLIDForPN(pn)
}

func (c whatsmeowBackfillClient) GenerateMessageID() types.MessageID {
	return c.client.GenerateMessageID()
}

func (c whatsmeowBackfillClient) BuildUnavailableMessageRequest(chat, sender types.JID, id string) *waProto.Message {
	return c.client.BuildUnavailableMessageRequest(chat, sender, id)
}

func (c whatsmeowBackfillClient) BuildHistorySyncRequest(lastKnownMessageInfo *types.MessageInfo, count int) *waProto.Message {
	return c.client.BuildHistorySyncRequest(lastKnownMessageInfo, count)
}

func (c whatsmeowBackfillClient) SendPeerMessage(ctx context.Context, msg *waProto.Message) (whatsmeow.SendResponse, error) {
	return c.client.SendPeerMessage(ctx, msg)
}

type backfillVCardConfig struct {
	unavailableWait time.Duration
	historySyncWait time.Duration
	pollInterval    time.Duration
	requestSpacing  time.Duration
	now             func() time.Time
}

func defaultBackfillVCardConfig() backfillVCardConfig {
	return backfillVCardConfig{
		unavailableWait: 10 * time.Second,
		historySyncWait: 15 * time.Second,
		pollInterval:    200 * time.Millisecond,
		requestSpacing:  300 * time.Millisecond,
		now:             time.Now,
	}
}

// IsChatLocked reports whether the chat has coalesce(locked, 0) != 0.
func (store *MessageStore) IsChatLocked(chatJID string) (bool, error) {
	var locked int
	err := store.db.QueryRow(
		"SELECT coalesce(locked, 0) FROM chats WHERE jid = ?",
		chatJID,
	).Scan(&locked)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return locked != 0, nil
}

type storedMessageMeta struct {
	Content   string
	MediaType string
	Sender    string
	IsFromMe  bool
	Timestamp time.Time
}

func (store *MessageStore) getStoredMessageMeta(messageID, chatJID string) (storedMessageMeta, bool, error) {
	var m storedMessageMeta
	err := store.db.QueryRow(
		"SELECT coalesce(content, ''), coalesce(media_type, ''), coalesce(sender, ''), coalesce(is_from_me, 0), timestamp FROM messages WHERE id = ? AND chat_jid = ?",
		messageID, chatJID,
	).Scan(&m.Content, &m.MediaType, &m.Sender, &m.IsFromMe, &m.Timestamp)
	if err == sql.ErrNoRows {
		return storedMessageMeta{}, false, nil
	}
	if err != nil {
		return storedMessageMeta{}, false, err
	}
	return m, true, nil
}

func (store *MessageStore) listVCardMessageIDs(chatJID string) (map[string]bool, error) {
	rows, err := store.db.Query(
		"SELECT id FROM messages WHERE chat_jid = ? AND media_type = 'vcard'",
		chatJID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ids := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

type vcardCandidateFilter struct {
	anchorMessageID string
	anchorTimestamp time.Time
	fromMe          *bool
	senderUser      string
}

type vcardCandidate struct {
	ID        string
	Content   string
	Sender    string
	IsFromMe  bool
	Timestamp time.Time
}

func normalizeSenderUser(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "@") {
		if jid, err := types.ParseJID(raw); err == nil && jid.User != "" {
			return jid.User
		}
	}
	if idx := strings.IndexByte(raw, ':'); idx >= 0 {
		raw = raw[:idx]
	}
	return strings.TrimSpace(raw)
}

func (store *MessageStore) findMatchingNewVCardMessages(chatJID string, claimedIDs map[string]bool, filter vcardCandidateFilter) ([]vcardCandidate, error) {
	rows, err := store.db.Query(
		"SELECT id, coalesce(content, ''), coalesce(sender, ''), coalesce(is_from_me, 0), timestamp FROM messages WHERE chat_jid = ? AND media_type = 'vcard' ORDER BY timestamp DESC",
		chatJID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var matches []vcardCandidate
	for rows.Next() {
		var c vcardCandidate
		if err := rows.Scan(&c.ID, &c.Content, &c.Sender, &c.IsFromMe, &c.Timestamp); err != nil {
			return nil, err
		}
		if claimedIDs[c.ID] {
			continue
		}
		if filter.anchorMessageID != "" {
			if c.ID == filter.anchorMessageID || c.Timestamp.Unix() > filter.anchorTimestamp.Unix() {
				continue
			}
		}
		if filter.fromMe != nil && c.IsFromMe != *filter.fromMe {
			continue
		}
		if filter.senderUser != "" && normalizeSenderUser(c.Sender) != filter.senderUser {
			continue
		}
		matches = append(matches, c)
	}
	return matches, rows.Err()
}

func parseStrictChatJID(raw string) (types.JID, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "@") {
		return types.EmptyJID, fmt.Errorf("chat_jid must include @server")
	}
	jid, err := types.ParseJID(raw)
	if err != nil || jid.User == "" || jid.Server == "" {
		return types.EmptyJID, fmt.Errorf("invalid chat_jid")
	}
	return jid, nil
}

// resolveUnavailableSenderJID returns the sender JID to pass to
// whatsmeow's BuildUnavailableMessageRequest so BuildMessageKey sets
// FromMe accurately. When direction is known: fromMe=true passes EmptyJID
// (FromMe=true), fromMe=false passes chatJID for DMs or participant for groups.
// When direction is unknown (fromMe == nil), a supplied sender is parsed and
// passed through so BuildMessageKey can match it against the client's own ID/LID.
func resolveUnavailableSenderJID(chatJID types.JID, sender string, fromMe *bool) types.JID {
	if fromMe != nil {
		if *fromMe {
			return types.EmptyJID
		}
		if chatJID.Server == types.DefaultUserServer || chatJID.Server == types.HiddenUserServer {
			return chatJID
		}
		return parseProbablySenderJID(sender, chatJID.String())
	}
	if strings.TrimSpace(sender) != "" {
		return parseProbablySenderJID(sender, chatJID.String())
	}
	return chatJID
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func newBackfillVCardHandler(client vcardBackfillClient, messageStore *MessageStore, cfg backfillVCardConfig, authCfg bridgeConfig) http.HandlerFunc {
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if cfg.pollInterval <= 0 {
		cfg.pollInterval = 200 * time.Millisecond
	}

	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !authCfg.requireBridgeToken(w, r) {
			return
		}
		if messageStore == nil || messageStore.db == nil {
			http.Error(w, "Message store unavailable", http.StatusInternalServerError)
			return
		}

		var req BackfillVCardRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}
		if len(req.Targets) == 0 {
			http.Error(w, "targets must not be empty", http.StatusBadRequest)
			return
		}
		if len(req.Targets) > maxBackfillVCardTargets {
			http.Error(w, fmt.Sprintf("too many targets (max %d)", maxBackfillVCardTargets), http.StatusBadRequest)
			return
		}

		type pendingTarget struct {
			idx             int
			chatJID         types.JID
			dbChatJID       string
			messageID       string
			sender          string
			fromMe          *bool
			anchorMessageID string
			anchorTimestamp time.Time
			anchorFromMe    bool
			count           int
			unavailableSent bool
			unavailableErr  string
			historySent     bool
			historyMethod   string
			historyErr      string
			ambiguous       bool
			done            bool
		}

		results := make([]BackfillVCardResult, len(req.Targets))
		pending := make([]*pendingTarget, 0, len(req.Targets))
		claimedByChat := make(map[string]map[string]bool)

		for i, rawTarget := range req.Targets {
			chatStr := strings.TrimSpace(rawTarget.ChatJID)
			msgID := strings.TrimSpace(rawTarget.MessageID)
			senderStr := strings.TrimSpace(rawTarget.Sender)
			anchorID := strings.TrimSpace(rawTarget.AnchorMessageID)

			results[i] = BackfillVCardResult{
				ChatJID:   chatStr,
				MessageID: msgID,
			}

			parsedChat, err := parseStrictChatJID(chatStr)
			if err != nil {
				results[i].Status = "invalid"
				results[i].Method = "none"
				results[i].Error = err.Error()
				continue
			}

			resolvedChat := parsedChat
			if client != nil {
				resolvedChat = client.ResolveChatJID(parsedChat)
			}
			dbChatJID := resolvedChat.String()

			locked, err := isChatLocked(client, messageStore, chatStr)
			if err != nil {
				results[i].Status = "error"
				results[i].Method = "none"
				results[i].Error = fmt.Sprintf("failed to check chat lock status: %v", err)
				continue
			}
			if locked {
				results[i].Status = "refused_locked"
				results[i].Method = "none"
				results[i].Error = "chat is locked"
				continue
			}

			if rawTarget.Count < 0 {
				results[i].Status = "invalid"
				results[i].Method = "none"
				results[i].Error = "count must be non-negative"
				continue
			}
			count := rawTarget.Count
			if count == 0 {
				count = defaultBackfillVCardCount
			}
			if count > maxBackfillVCardCount {
				count = maxBackfillVCardCount
			}

			if anchorID == "" && (!rawTarget.AnchorTimestamp.IsZero() || rawTarget.AnchorFromMe != nil) {
				results[i].Status = "invalid"
				results[i].Method = "none"
				results[i].Error = "anchor_message_id is required when anchor_timestamp or anchor_from_me is provided"
				continue
			}

			var anchorTS time.Time
			var anchorFromMe bool
			if anchorID != "" {
				var dbAnchor storedMessageMeta
				var foundAnchor bool
				if rawTarget.AnchorTimestamp.IsZero() || rawTarget.AnchorFromMe == nil {
					dbAnchor, foundAnchor, err = messageStore.getStoredMessageMeta(anchorID, dbChatJID)
					if err != nil {
						results[i].Status = "error"
						results[i].Method = "none"
						results[i].Error = fmt.Sprintf("failed to query anchor message: %v", err)
						continue
					}
				}
				if !rawTarget.AnchorTimestamp.IsZero() {
					anchorTS = rawTarget.AnchorTimestamp.Time
				} else if foundAnchor && !dbAnchor.Timestamp.IsZero() {
					anchorTS = dbAnchor.Timestamp
				} else {
					results[i].Status = "invalid"
					results[i].Method = "none"
					results[i].Error = "anchor_timestamp is required when anchor_message_id is not in messages.db"
					continue
				}
				if rawTarget.AnchorFromMe != nil {
					anchorFromMe = *rawTarget.AnchorFromMe
				} else if foundAnchor {
					anchorFromMe = dbAnchor.IsFromMe
				}
			}

			var fromMePtr *bool
			if rawTarget.FromMe != nil {
				v := *rawTarget.FromMe
				fromMePtr = &v
			}
			if msgID != "" {
				existing, found, err := messageStore.getStoredMessageMeta(msgID, dbChatJID)
				if err != nil {
					results[i].Status = "error"
					results[i].Method = "none"
					results[i].Error = fmt.Sprintf("failed to query message: %v", err)
					continue
				}
				if found && existing.MediaType == "vcard" {
					results[i].Status = "already_stored"
					results[i].Stored = true
					results[i].MediaType = existing.MediaType
					results[i].Content = existing.Content
					results[i].MatchedID = msgID
					results[i].Method = "existing"
					continue
				}
				if fromMePtr == nil && found {
					v := existing.IsFromMe
					fromMePtr = &v
				}
				if senderStr == "" && found {
					senderStr = existing.Sender
				}
			} else {
				if _, ok := claimedByChat[dbChatJID]; !ok {
					existingIDs, err := messageStore.listVCardMessageIDs(dbChatJID)
					if err != nil {
						results[i].Status = "error"
						results[i].Method = "none"
						results[i].Error = fmt.Sprintf("failed to list existing vcards: %v", err)
						continue
					}
					claimedByChat[dbChatJID] = existingIDs
				}
			}

			pending = append(pending, &pendingTarget{
				idx:             i,
				chatJID:         resolvedChat,
				dbChatJID:       dbChatJID,
				messageID:       msgID,
				sender:          senderStr,
				fromMe:          fromMePtr,
				anchorMessageID: anchorID,
				anchorTimestamp: anchorTS,
				anchorFromMe:    anchorFromMe,
				count:           count,
			})
		}

		checkTargetStored := func(pt *pendingTarget, method string) bool {
			if pt.messageID != "" {
				meta, found, err := messageStore.getStoredMessageMeta(pt.messageID, pt.dbChatJID)
				if err == nil && found && meta.MediaType == "vcard" {
					results[pt.idx].Status = "stored"
					results[pt.idx].Stored = true
					results[pt.idx].MediaType = meta.MediaType
					results[pt.idx].Content = meta.Content
					results[pt.idx].MatchedID = pt.messageID
					results[pt.idx].Method = method
					results[pt.idx].Error = ""
					if claimed, ok := claimedByChat[pt.dbChatJID]; ok {
						claimed[pt.messageID] = true
					}
					pt.done = true
					return true
				}
				return false
			}
			filter := vcardCandidateFilter{
				anchorMessageID: pt.anchorMessageID,
				anchorTimestamp: pt.anchorTimestamp,
				fromMe:          pt.fromMe,
				senderUser:      normalizeSenderUser(pt.sender),
			}
			matches, err := messageStore.findMatchingNewVCardMessages(pt.dbChatJID, claimedByChat[pt.dbChatJID], filter)
			if err != nil || len(matches) == 0 {
				return false
			}
			if len(matches) > 1 {
				pt.ambiguous = true
				results[pt.idx].Status = "ambiguous"
				results[pt.idx].Stored = false
				results[pt.idx].Method = method
				results[pt.idx].Error = "multiple candidate vcard rows matched; specify message_id or narrower filters"
				pt.done = true
				return true
			}
			claimedByChat[pt.dbChatJID][matches[0].ID] = true
			results[pt.idx].Status = "stored"
			results[pt.idx].Stored = true
			results[pt.idx].MediaType = "vcard"
			results[pt.idx].Content = matches[0].Content
			results[pt.idx].MatchedID = matches[0].ID
			results[pt.idx].Method = method
			results[pt.idx].Error = ""
			pt.done = true
			return true
		}

		if len(pending) > 0 && (client == nil || !client.IsConnected() || !client.IsLoggedIn()) {
			for _, pt := range pending {
				results[pt.idx].Status = "error"
				results[pt.idx].Method = "none"
				results[pt.idx].Error = "client not connected"
			}
			pending = nil
		}

		// Phase 1: Request exact messages via BuildUnavailableMessageRequest when message_id is given.
		unavailableCount := 0
		for _, pt := range pending {
			if pt.messageID == "" {
				continue
			}
			senderJID := resolveUnavailableSenderJID(pt.chatJID, pt.sender, pt.fromMe)
			peerMsg := client.BuildUnavailableMessageRequest(pt.chatJID, senderJID, pt.messageID)
			if _, err := client.SendPeerMessage(r.Context(), peerMsg); err != nil {
				pt.unavailableErr = fmt.Sprintf("unavailable message request failed: %v", err)
				continue
			}
			pt.unavailableSent = true
			unavailableCount++
			fromMeLog := "unknown"
			if pt.fromMe != nil {
				fromMeLog = strconv.FormatBool(*pt.fromMe)
			}
			fmt.Printf("backfill-vcard: requested unavailable message %s in %s (from_me=%s)\n",
				pt.messageID, maskJID(pt.dbChatJID), fromMeLog)
		}

		if unavailableCount > 0 {
			deadline := time.Now().Add(cfg.unavailableWait)
			for {
				allDone := true
				for _, pt := range pending {
					if pt.done || !pt.unavailableSent {
						continue
					}
					if !checkTargetStored(pt, "unavailable_request") {
						allDone = false
					}
				}
				if allDone || !time.Now().Before(deadline) {
					break
				}
				wait := time.Until(deadline)
				if wait > cfg.pollInterval {
					wait = cfg.pollInterval
				}
				if !sleepWithContext(r.Context(), wait) {
					break
				}
			}
		}

		// Phase 2: Fall back to BuildHistorySyncRequest for any target still not stored.
		type historyCursorKey struct {
			chatJID         string
			anchorMessageID string
			anchorUnix      int64
			anchorFromMe    bool
		}
		type historyGroup struct {
			chatJID         types.JID
			dbChatJID       string
			anchorMessageID string
			anchorTimestamp time.Time
			anchorFromMe    bool
			count           int
			targets         []*pendingTarget
		}
		groupOrder := make([]historyCursorKey, 0)
		groups := make(map[historyCursorKey]*historyGroup)

		for _, pt := range pending {
			if pt.done {
				continue
			}
			key := historyCursorKey{
				chatJID:         pt.dbChatJID,
				anchorMessageID: pt.anchorMessageID,
				anchorUnix:      pt.anchorTimestamp.Unix(),
				anchorFromMe:    pt.anchorFromMe,
			}
			g, ok := groups[key]
			if !ok {
				g = &historyGroup{
					chatJID:         pt.chatJID,
					dbChatJID:       pt.dbChatJID,
					anchorMessageID: pt.anchorMessageID,
					anchorTimestamp: pt.anchorTimestamp,
					anchorFromMe:    pt.anchorFromMe,
					count:           pt.count,
				}
				groups[key] = g
				groupOrder = append(groupOrder, key)
			} else if pt.count > g.count {
				g.count = pt.count
			}
			g.targets = append(g.targets, pt)
		}

		historySentCount := 0
		for gi, key := range groupOrder {
			g := groups[key]
			if gi > 0 && !sleepWithContext(r.Context(), cfg.requestSpacing) {
				for _, pt := range g.targets {
					pt.historyErr = "request cancelled"
				}
				continue
			}

			var msgInfo *types.MessageInfo
			var method string
			if g.anchorMessageID != "" {
				msgInfo = &types.MessageInfo{
					MessageSource: types.MessageSource{
						Chat:     g.chatJID,
						IsFromMe: g.anchorFromMe,
					},
					ID:        g.anchorMessageID,
					Timestamp: g.anchorTimestamp,
				}
				method = "history_sync_anchor"
			} else {
				msgInfo = &types.MessageInfo{
					MessageSource: types.MessageSource{
						Chat:     g.chatJID,
						IsFromMe: true,
					},
					ID:        client.GenerateMessageID(),
					Timestamp: cfg.now().Add(2 * time.Second),
				}
				method = "history_sync_now"
			}

			histMsg := client.BuildHistorySyncRequest(msgInfo, g.count)
			if _, err := client.SendPeerMessage(r.Context(), histMsg); err != nil {
				errMsg := fmt.Sprintf("history sync request failed: %v", err)
				for _, pt := range g.targets {
					pt.historyErr = errMsg
				}
				continue
			}

			historySentCount++
			for _, pt := range g.targets {
				pt.historySent = true
				pt.historyMethod = method
			}
			fmt.Printf("backfill-vcard: requested history sync for %s (method=%s count=%d)\n",
				maskJID(g.dbChatJID), method, g.count)
		}

		if historySentCount > 0 {
			deadline := time.Now().Add(cfg.historySyncWait)
			for {
				allDone := true
				for _, pt := range pending {
					if pt.done || !pt.historySent {
						continue
					}
					if !checkTargetStored(pt, pt.historyMethod) {
						allDone = false
					}
				}
				if allDone || !time.Now().Before(deadline) {
					break
				}
				wait := time.Until(deadline)
				if wait > cfg.pollInterval {
					wait = cfg.pollInterval
				}
				if !sleepWithContext(r.Context(), wait) {
					break
				}
			}
		}

		// Finalize any targets still not stored in messages.db.
		for _, pt := range pending {
			if pt.done {
				continue
			}
			method := pt.historyMethod
			if method == "" && pt.unavailableSent {
				method = "unavailable_request"
			}
			if method != "" && checkTargetStored(pt, method) {
				continue
			}
			if !pt.unavailableSent && !pt.historySent {
				results[pt.idx].Status = "error"
				results[pt.idx].Method = "none"
				if pt.historyErr != "" {
					results[pt.idx].Error = pt.historyErr
				} else if pt.unavailableErr != "" {
					results[pt.idx].Error = pt.unavailableErr
				} else {
					results[pt.idx].Error = "backfill request failed"
				}
				continue
			}
			results[pt.idx].Status = "not_found"
			results[pt.idx].Stored = false
			results[pt.idx].Method = method
			if pt.messageID != "" {
				if meta, found, err := messageStore.getStoredMessageMeta(pt.messageID, pt.dbChatJID); err == nil && found {
					results[pt.idx].MediaType = meta.MediaType
				}
			}
			results[pt.idx].Error = "vcard not stored in messages.db after backfill"
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(BackfillVCardResponse{
			OK:      true,
			Results: results,
		})
	}
}
