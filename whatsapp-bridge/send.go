package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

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
func sendWhatsAppMessage(client *whatsmeow.Client, messageStore *MessageStore, cfg bridgeConfig, recipient string, message string, mediaPath string) (bool, string) {
	return sendWhatsAppMessageWithClient(context.Background(), whatsmeowSendClient{client: client}, messageStore, cfg, recipient, message, mediaPath)
}

func sendWhatsAppMessageWithClient(ctx context.Context, sc sendClient, messageStore *MessageStore, cfg bridgeConfig, recipient string, message string, mediaPath string) (bool, string) {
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
		mediaData, safeName, err := cfg.readStagedMediaFile(mediaPath)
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
		resp, err := sc.Upload(ctx, mediaData, mediaType)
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
	sendResp, err := sc.SendMessage(ctx, recipientJID, msg)

	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err)
	}

	if err := recordSentMessage(sc, messageStore, recipientJID, sendResp, msg); err != nil {
		fmt.Printf("Warning: sent message id=%s to=%s but failed to record locally: %s\n", sendResp.ID, maskJID(recipient), redactErr(err))
		return true, fmt.Sprintf("Message sent to %s (warning: failed to persist locally)", recipient)
	}

	return true, fmt.Sprintf("Message sent to %s", recipient)
}
