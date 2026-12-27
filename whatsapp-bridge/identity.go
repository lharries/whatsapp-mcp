package main

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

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
				logger.Warnf("Failed to reconcile @lid alias %s -> %s: %s", maskJID(rawChat.String()), maskJID(pnJID), redactErr(err))
			}
			return err
		}
		return nil
	}
	if resolvedChat.Server == "s.whatsapp.net" && lookupLID != nil {
		if lid, ok := lookupLID(resolvedChat); ok && !lid.IsEmpty() && lid.Server == "lid" {
			if err := messageStore.MigrateLidJID(lid.String(), pnJID); err != nil {
				if logger != nil {
					logger.Warnf("Failed to reconcile @lid alias %s -> %s: %s", maskJID(lid.String()), maskJID(pnJID), redactErr(err))
				}
				return err
			}
		}
	}
	return nil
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

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	return GetChatNameWithContext(context.Background(), client, messageStore, jid, chatJID, conversation, sender, logger)
}

// GetChatNameWithContext determines the chat name while honouring ctx for any
// network or store lookups (such as GetGroupInfo).
func GetChatNameWithContext(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	if ctx == nil {
		ctx = context.Background()
	}
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRowContext(ctx, "SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", maskJID(chatJID), redactLogText(existingName))
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", maskJID(chatJID))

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
			if client != nil && ctx.Err() == nil {
				groupInfo, err := client.GetGroupInfo(ctx, jid)
				if err == nil && groupInfo.Name != "" {
					name = groupInfo.Name
				}
			}
			if name == "" {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", redactLogText(name))
	} else {
		// This is an individual contact
		logger.Infof("Getting name for contact: %s", maskJID(chatJID))

		// Just use contact info (full name)
		if client != nil && client.Store != nil && client.Store.Contacts != nil && ctx.Err() == nil {
			contact, err := client.Store.Contacts.GetContact(ctx, jid)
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

		logger.Infof("Using contact name: %s", redactLogText(name))
	}

	return name
}

func syncContactNames(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, logger waLog.Logger) {
	if ctx.Err() != nil {
		return
	}
	contacts, err := client.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warnf("Failed to get contacts: %v", err)
		}
		return
	}

	updated := 0
	for jid, contact := range contacts {
		if ctx.Err() != nil {
			return
		}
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
			logger.Warnf("Failed to update name for %s: %s", maskJID(chatJID), redactErr(err))
		} else {
			updated++
		}
	}
	logger.Infof("Contact sync: updated %d names from %d contacts", updated, len(contacts))
}

// migrateLidJIDs resolves any existing @lid JIDs in the database to @s.whatsapp.net JIDs.
// This is a one-time cleanup for data stored before @lid resolution was added to history sync.
func migrateLidJIDs(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, logger waLog.Logger) {
	if ctx.Err() != nil || client == nil || client.Store == nil || client.Store.LIDs == nil || messageStore == nil {
		return
	}

	// Find all @lid chat JIDs
	rows, err := messageStore.db.QueryContext(ctx, `SELECT DISTINCT jid FROM chats WHERE jid LIKE '%@lid'`)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warnf("Failed to query @lid chats for migration: %v", err)
		}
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
		if ctx.Err() != nil {
			return
		}
		parsedJID, err := types.ParseJID(lidJID)
		if err != nil {
			logger.Warnf("Failed to parse @lid JID %s: %s", maskJID(lidJID), redactErr(err))
			continue
		}

		pn, err := client.Store.LIDs.GetPNForLID(ctx, parsedJID)
		if err != nil || pn.IsEmpty() {
			if ctx.Err() != nil {
				return
			}
			logger.Warnf("Could not resolve @lid JID %s, skipping", maskJID(lidJID))
			continue
		}

		pnJID := pn.String()
		logger.Infof("Migrating @lid JID %s -> %s", maskJID(lidJID), maskJID(pnJID))

		if err := messageStore.MigrateLidJID(lidJID, pnJID); err != nil {
			logger.Warnf("Failed to migrate @lid JID %s -> %s: %s", maskJID(lidJID), maskJID(pnJID), redactErr(err))
			continue
		}

		migrated++
	}

	logger.Infof("@lid migration complete: %d/%d JIDs migrated", migrated, len(lidJIDs))
}
