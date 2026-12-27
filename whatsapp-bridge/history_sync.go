package main

import (
	"context"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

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

func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger, captions *captionWaiters) {
	handleHistorySyncContext(context.Background(), client, messageStore, historySync, logger, captions)
}

func handleHistorySyncContext(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger, captions *captionWaiters) {
	if ctx == nil {
		ctx = context.Background()
	}
	fmt.Printf("Received history sync event with %d conversations\n", len(historySync.Data.Conversations))

	syncedCount := 0
	for _, conversation := range historySync.Data.Conversations {
		if ctx.Err() != nil {
			logger.Infof("History sync cancelled after storing %d messages", syncedCount)
			return
		}
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		chatJID := *conversation.ID

		// Try to parse the JID
		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %s", maskJID(chatJID), redactErr(err))
			continue
		}

		rawJID := jid
		var lookupLID func(types.JID) (types.JID, bool)
		if client != nil && client.Store != nil && client.Store.LIDs != nil {
			lookupLID = func(pn types.JID) (types.JID, bool) {
				lid, err := client.Store.LIDs.GetLIDForPN(ctx, pn)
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
			pn, err := client.Store.LIDs.GetPNForLID(ctx, jid)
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
		name := GetChatNameWithContext(ctx, client, messageStore, jid, chatJID, conversation, "", logger)
		if ctx.Err() != nil {
			logger.Infof("History sync cancelled after storing %d messages", syncedCount)
			return
		}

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
				logger.Warnf("Failed to store chat: %s", redactErr(err))
			}

			// Store messages
			for _, msg := range messages {
				if ctx.Err() != nil {
					logger.Infof("History sync cancelled after storing %d messages", syncedCount)
					return
				}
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
						msg.Message.GetKey().GetID(), maskJID(chatJID), msg.Message.GetKey().GetFromMe(), messageFieldNames(msg.Message.Message))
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
				captions.notify(chatJID, msgID, content)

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
					logger.Warnf("Failed to store history message: %s", redactErr(err))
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

type historySyncClient interface {
	IsConnected() bool
	HasID() bool
	BuildHistorySyncRequest(lastKnownMessageInfo *types.MessageInfo, count int) *waProto.Message
	SendPeerMessage(ctx context.Context, msg *waProto.Message) (whatsmeow.SendResponse, error)
}

type whatsmeowHistorySyncClient struct {
	client *whatsmeow.Client
}

func (c whatsmeowHistorySyncClient) IsConnected() bool {
	return c.client != nil && c.client.IsConnected()
}

func (c whatsmeowHistorySyncClient) HasID() bool {
	return c.client != nil && c.client.Store != nil && c.client.Store.ID != nil
}

func (c whatsmeowHistorySyncClient) BuildHistorySyncRequest(lastKnownMessageInfo *types.MessageInfo, count int) *waProto.Message {
	if c.client == nil {
		return nil
	}
	return c.client.BuildHistorySyncRequest(lastKnownMessageInfo, count)
}

func (c whatsmeowHistorySyncClient) SendPeerMessage(ctx context.Context, msg *waProto.Message) (whatsmeow.SendResponse, error) {
	return c.client.SendPeerMessage(ctx, msg)
}

// Request on-demand history sync for chats that have few stored messages.
// For each chat, finds the oldest known message and requests older history.
func requestHistorySync(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore) {
	requestHistorySyncWithClient(ctx, whatsmeowHistorySyncClient{client: client}, messageStore, 5*time.Second, 2*time.Second)
}

func requestHistorySyncWithClient(ctx context.Context, client historySyncClient, messageStore *MessageStore, initialDelay, rateLimit time.Duration) {
	if client == nil || !client.IsConnected() || !client.HasID() || messageStore == nil || messageStore.db == nil {
		fmt.Println("Client not ready for history sync.")
		return
	}

	// Wait for connection to stabilize (abort promptly on shutdown).
	if !sleepContext(ctx, initialDelay) {
		return
	}

	if !client.IsConnected() {
		fmt.Println("Client disconnected before history sync could start.")
		return
	}

	// Query chats and their oldest message
	rows, err := messageStore.db.QueryContext(ctx, `
		SELECT m.chat_jid, m.id, m.is_from_me, m.timestamp, COUNT(*) as msg_count
		FROM messages m
		JOIN chats c ON m.chat_jid = c.jid
		GROUP BY m.chat_jid
		HAVING msg_count < 20
		ORDER BY c.last_message_time DESC
		LIMIT 50
	`)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Printf("Failed to query chats for history sync: %v\n", err)
		}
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
		if ctx.Err() != nil {
			return
		}
		var oldest chatInfo
		oldest.jid = ci.jid
		err := messageStore.db.QueryRowContext(ctx, `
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

		_, err = client.SendPeerMessage(ctx, historyMsg)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			fmt.Printf("Failed to request history for %s: %s\n", maskJID(oldest.jid), redactErr(err))
		} else {
			fmt.Printf("Requested history sync for %s (before %s)\n", maskJID(oldest.jid), oldest.timestamp.Format("2006-01-02 15:04:05"))
		}

		// Rate limit to avoid flooding (abort promptly on shutdown).
		if !sleepContext(ctx, rateLimit) {
			return
		}
	}

	fmt.Printf("History sync requests complete for %d chats.\n", len(chats))
}
