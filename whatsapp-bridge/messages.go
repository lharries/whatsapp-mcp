package main

import (
	"bytes"
	"context"
	"fmt"
	"mime/quotedprintable"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/reflect/protoreflect"
)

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

// Handle regular incoming messages with media support
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger, captions *captionWaiters) {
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
		logger.Warnf("Failed to store chat: %s", redactErr(err))
	}

	// Extract text content
	content := extractTextContent(msg.Message)
	captions.notify(chatJID, msg.Info.ID, content)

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
			msg.Info.Timestamp.Format("2006-01-02 15:04:05"), msg.Info.ID, maskJID(chatJID), msg.Info.IsFromMe, messageFieldNames(msg.Message))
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
		logger.Warnf("Failed to store message: %s", redactErr(err))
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
