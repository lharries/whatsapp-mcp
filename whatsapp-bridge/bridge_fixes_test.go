package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	sqlite3 "github.com/mattn/go-sqlite3"
	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func TestExtractDirectPathFromURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "preserves signed query byte for byte",
			in:   "https://mmg.whatsapp.net/v/t62.7119-24/1234_n.enc?ccb=11-4&oh=01_Q5Aa%2Fabc==&oe=69ABCDEF&_nc_sid=5e03e0&mms3=true",
			want: "/v/t62.7119-24/1234_n.enc?ccb=11-4&oh=01_Q5Aa%2Fabc==&oe=69ABCDEF&_nc_sid=5e03e0&mms3=true",
		},
		{
			name: "preserves escaped path",
			in:   "https://mmg.whatsapp.net/v/t62.7119-24/a%20b.enc?ccb=11-4&oe=1",
			want: "/v/t62.7119-24/a%20b.enc?ccb=11-4&oe=1",
		},
		{
			name: "no query",
			in:   "https://mmg.whatsapp.net/v/t62.7119-24/plain.enc",
			want: "/v/t62.7119-24/plain.enc",
		},
		{
			name: "non-url relative string unchanged",
			in:   "wa_channel_static_some_opaque_path",
			want: "wa_channel_static_some_opaque_path",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractDirectPathFromURL(tc.in)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExtractMediaInfoUnwrapsDocumentWithCaption(t *testing.T) {
	msg := &waProto.Message{
		DocumentWithCaptionMessage: &waProto.FutureProofMessage{
			Message: &waProto.Message{
				DocumentMessage: &waProto.DocumentMessage{
					FileName:      proto.String("deck.pdf"),
					URL:           proto.String("https://mmg.whatsapp.net/v/t62/doc.enc?ccb=11-4&oh=x"),
					MediaKey:      []byte{1, 2, 3},
					FileSHA256:    []byte{4, 5, 6},
					FileEncSHA256: []byte{7, 8, 9},
					FileLength:    proto.Uint64(42),
				},
			},
		},
	}

	mt, fn, u, mk, sha, enc, fl := extractMediaInfo(msg)
	if mt != "document" || fn != "deck.pdf" || u != "https://mmg.whatsapp.net/v/t62/doc.enc?ccb=11-4&oh=x" || len(mk) != 3 || len(sha) != 3 || len(enc) != 3 || fl != 42 {
		t.Fatalf("unexpected media info: mt=%q fn=%q u=%q fl=%d", mt, fn, u, fl)
	}
}

func TestResolveHistorySender(t *testing.T) {
	lookup := func(jid types.JID) (types.JID, bool) {
		if jid.User == "36919723425905" {
			return types.NewJID("919986944415", types.DefaultUserServer), true
		}
		return types.EmptyJID, false
	}

	// Falls back to WebMessageInfo.Participant when Key.Participant is empty (mapped LID)
	if got := resolveHistorySender(false, "", "36919723425905@lid", "120363401146721328", "6597123912", lookup); got != "919986944415" {
		t.Fatalf("mapped fallback lid: got %q, want %q", got, "919986944415")
	}
	// Unmapped LID strips @lid suffix
	if got := resolveHistorySender(false, "", "99999999999999@lid", "120363401146721328", "6597123912", lookup); got != "99999999999999" {
		t.Fatalf("unmapped lid: got %q, want %q", got, "99999999999999")
	}
	// PN JID with device strips @s.whatsapp.net and device
	if got := resolveHistorySender(false, "919986944415:12@s.whatsapp.net", "other@lid", "120363401146721328", "6597123912", lookup); got != "919986944415" {
		t.Fatalf("pn key participant: got %q, want %q", got, "919986944415")
	}
	// isFromMe uses self user
	if got := resolveHistorySender(true, "36919723425905@lid", "36919723425905@lid", "120363401146721328", "6597123912", lookup); got != "6597123912" {
		t.Fatalf("from me: got %q, want %q", got, "6597123912")
	}
	// Neither participant set falls back to chatUser
	if got := resolveHistorySender(false, "", "", "120363401146721328", "6597123912", lookup); got != "120363401146721328" {
		t.Fatalf("empty participants: got %q, want %q", got, "120363401146721328")
	}
}

func TestStoreMessageConflictUpdatesGroupPrefixSender(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
		CREATE TABLE messages (
			id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
			is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT,
			media_key BLOB, file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
			PRIMARY KEY (id, chat_jid)
		);
		INSERT INTO chats (jid, name) VALUES ('120363401146721328@g.us', 'Group');
	`)
	if err != nil {
		t.Fatalf("init schema: %v", err)
	}

	store := &MessageStore{db: db}
	ts := time.Unix(1700000000, 0)

	// Initial insert with bad group-prefix sender and blank content
	if err := store.StoreMessage("m1", "120363401146721328@g.us", "120363401146721328", "", ts, false, "document", "a.pdf", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("insert 1: %v", err)
	}
	// Conflict with real sender and content replaces both
	if err := store.StoreMessage("m1", "120363401146721328@g.us", "36919723425905", "caption", ts, false, "document", "a.pdf", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("insert 2: %v", err)
	}
	// Later conflict with bad group-prefix sender must NOT overwrite real sender
	if err := store.StoreMessage("m1", "120363401146721328@g.us", "120363401146721328", "other", ts, false, "document", "a.pdf", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("insert 3: %v", err)
	}

	var sender, content string
	if err := db.QueryRow("SELECT sender, content FROM messages WHERE id='m1'").Scan(&sender, &content); err != nil {
		t.Fatalf("query: %v", err)
	}
	if sender != "36919723425905" || content != "caption" {
		t.Fatalf("got sender=%q content=%q, want sender=%q content=%q", sender, content, "36919723425905", "caption")
	}
}

func TestResolveLiveSender(t *testing.T) {
	lookup := func(lid types.JID) (types.JID, bool) {
		if lid.User == "11111111111111" {
			return types.JID{User: "919900000001", Server: "s.whatsapp.net"}, true
		}
		return types.JID{}, false
	}
	ownLID := types.JID{User: "22222222222222", Server: "lid"}
	mappedLID := types.JID{User: "11111111111111", Server: "lid"}
	unmappedLID := types.JID{User: "99999999999999", Server: "lid"}
	pnSender := types.JID{User: "919900000002", Server: "s.whatsapp.net"}
	pnAlt := types.JID{User: "919900000003", Server: "s.whatsapp.net"}
	dmChatPN := types.JID{User: "919900000004", Server: "s.whatsapp.net"}
	groupChat := types.JID{User: "120363000000000001", Server: "g.us"}
	newsletterSender := types.JID{User: "120363000000000099", Server: "newsletter"}

	// 1. isFromMe with own LID -> selfUser
	if got := resolveLiveSender(true, false, ownLID, types.JID{}, dmChatPN, "919611077833", lookup); got != "919611077833" {
		t.Fatalf("isFromMe with selfUser: got %q, want %q", got, "919611077833")
	}
	// 2. isFromMe with empty selfUser and LID -> lookupPN / senderAlt (not chat)
	if got := resolveLiveSender(true, false, mappedLID, types.JID{}, dmChatPN, "", lookup); got != "919900000001" {
		t.Fatalf("isFromMe empty selfUser lookupPN: got %q, want %q", got, "919900000001")
	}
	if got := resolveLiveSender(true, false, unmappedLID, pnAlt, dmChatPN, "", lookup); got != "919900000003" {
		t.Fatalf("isFromMe empty selfUser senderAlt: got %q, want %q", got, "919900000003")
	}
	if got := resolveLiveSender(true, false, unmappedLID, types.JID{}, dmChatPN, "", lookup); got != "99999999999999" {
		t.Fatalf("isFromMe empty selfUser unresolved should not use chat: got %q, want %q", got, "99999999999999")
	}
	// 3. 1:1 PN sender -> PN
	if got := resolveLiveSender(false, false, pnSender, types.JID{}, dmChatPN, "919611077833", lookup); got != "919900000002" {
		t.Fatalf("1:1 PN sender: got %q, want %q", got, "919900000002")
	}
	// 4. 1:1 LID sender resolved via lookupPN -> PN
	if got := resolveLiveSender(false, false, mappedLID, types.JID{}, dmChatPN, "919611077833", lookup); got != "919900000001" {
		t.Fatalf("1:1 LID lookupPN: got %q, want %q", got, "919900000001")
	}
	// 5. 1:1 LID sender unresolved by lookupPN, senderAlt is PN -> senderAlt.User
	if got := resolveLiveSender(false, false, unmappedLID, pnAlt, dmChatPN, "919611077833", lookup); got != "919900000003" {
		t.Fatalf("1:1 LID senderAlt: got %q, want %q", got, "919900000003")
	}
	// 6. 1:1 LID sender unresolved by both, with resolved PN chat -> chat.User
	if got := resolveLiveSender(false, false, unmappedLID, types.JID{}, dmChatPN, "919611077833", lookup); got != "919900000004" {
		t.Fatalf("1:1 LID chat fallback: got %q, want %q", got, "919900000004")
	}
	// 7. Group LID sender resolved via lookupPN -> PN
	if got := resolveLiveSender(false, true, mappedLID, types.JID{}, groupChat, "919611077833", lookup); got != "919900000001" {
		t.Fatalf("group LID lookupPN: got %q, want %q", got, "919900000001")
	}
	// 8. Group LID sender unresolved by lookupPN, senderAlt is PN -> senderAlt.User
	if got := resolveLiveSender(false, true, unmappedLID, pnAlt, groupChat, "919611077833", lookup); got != "919900000003" {
		t.Fatalf("group LID senderAlt: got %q, want %q", got, "919900000003")
	}
	// 9. Group LID sender unresolved by both -> raw LID (does NOT substitute group JID)
	if got := resolveLiveSender(false, true, unmappedLID, types.JID{}, groupChat, "919611077833", lookup); got != "99999999999999" {
		t.Fatalf("group LID unresolved: got %q, want %q", got, "99999999999999")
	}
	// 10. Empty / newsletter sender -> preserved cleanly
	if got := resolveLiveSender(false, false, types.JID{}, types.JID{}, dmChatPN, "919611077833", lookup); got != "" {
		t.Fatalf("empty sender: got %q, want empty", got)
	}
	if got := resolveLiveSender(false, false, newsletterSender, types.JID{}, newsletterSender, "919611077833", lookup); got != "120363000000000099" {
		t.Fatalf("newsletter sender: got %q, want %q", got, "120363000000000099")
	}
}

func newTestMessageStore(t *testing.T, chatJID, chatName string) *MessageStore {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	_, err = db.Exec(`
		CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP, locked BOOLEAN DEFAULT 0);
		CREATE TABLE messages (
			id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
			is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT,
			media_key BLOB, file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
			PRIMARY KEY (id, chat_jid)
		);
	`)
	if err != nil {
		t.Fatalf("init schema: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO chats (jid, name, locked) VALUES (?, ?, 0)`, chatJID, chatName); err != nil {
		t.Fatalf("seed chat: %v", err)
	}
	return &MessageStore{db: db}
}

func TestExtractContactSingleAndWrapped(t *testing.T) {
	vcard := strings.Join([]string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"N:Example;Alice;;;",
		"FN:Alice Example",
		"ORG:Example Labs;Platform;",
		"item1.TEL;type=CELL;type=VOICE;waid=15550100101:+1 555-010-0101",
		"TEL;type=WORK:+15550100101",
		"TEL;VALUE=uri:tel:+1 555-010-0102",
		"item2.EMAIL;type=INTERNET:alice@example.com",
		"PHOTO;ENCODING=b;TYPE=JPEG:AAAA",
		"END:VCARD",
	}, "\r\n")

	single := &waProto.Message{
		ContactMessage: &waProto.ContactMessage{
			DisplayName: proto.String("Alice Example"),
			Vcard:       proto.String(vcard),
		},
	}

	got, mt := extractContact(single)
	want := "[Contact] Alice Example | Tel: +1 555-010-0101, +1 555-010-0102 | Email: alice@example.com | Org: Example Labs, Platform"
	if got != want || mt != "vcard" {
		t.Fatalf("single contact: got (%q, %q), want (%q, %q)", got, mt, want, "vcard")
	}

	// Ephemeral wrapper around ContactMessage
	ephemeral := &waProto.Message{
		EphemeralMessage: &waProto.FutureProofMessage{
			Message: single,
		},
	}
	got, mt = extractContact(ephemeral)
	if got != want || mt != "vcard" {
		t.Fatalf("ephemeral contact: got (%q, %q), want (%q, %q)", got, mt, want, "vcard")
	}

	// ViewOnceV2 wrapper around ContactMessage with N fallback and waid-only TEL
	viewOnce := &waProto.Message{
		ViewOnceMessageV2: &waProto.FutureProofMessage{
			Message: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					Vcard: proto.String("BEGIN:VCARD\nVERSION:3.0\nN:Sample;Bob;;;\nTEL;waid=15550100103:\nEND:VCARD"),
				},
			},
		},
	}
	got, mt = extractContact(viewOnce)
	wantViewOnce := "[Contact] Bob Sample | Tel: +15550100103"
	if got != wantViewOnce || mt != "vcard" {
		t.Fatalf("viewOnce contact: got (%q, %q), want (%q, %q)", got, mt, wantViewOnce, "vcard")
	}

	// Non-contact message returns empty
	if c, m := extractContact(&waProto.Message{Conversation: proto.String("hello")}); c != "" || m != "" {
		t.Fatalf("non-contact: got (%q, %q), want empty", c, m)
	}
}

func TestExtractContactsArrayMessage(t *testing.T) {
	arr := &waProto.Message{
		ContactsArrayMessage: &waProto.ContactsArrayMessage{
			DisplayName: proto.String("Alice Example and 1 other contact"),
			Contacts: []*waProto.ContactMessage{
				{
					DisplayName: proto.String("Alice Example"),
					Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Alice Example\nTEL:+1 555-010-0101\nEND:VCARD"),
				},
				nil,
				{
					DisplayName: proto.String("Bob Sample"),
					Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Bob Sample\nTEL:+1 555-010-0102\nEND:VCARD"),
				},
			},
		},
	}

	got, mt := extractContact(arr)
	want := "[Contact] Alice Example | Tel: +1 555-010-0101\n[Contact] Bob Sample | Tel: +1 555-010-0102"
	if got != want || mt != "vcard" {
		t.Fatalf("contacts array: got (%q, %q), want (%q, %q)", got, mt, want, "vcard")
	}

	// Empty contacts slice falls back to array DisplayName
	emptyArr := &waProto.Message{
		ContactsArrayMessage: &waProto.ContactsArrayMessage{
			DisplayName: proto.String("2 shared contacts"),
		},
	}
	got, mt = extractContact(emptyArr)
	if got != "[Contact] 2 shared contacts" || mt != "vcard" {
		t.Fatalf("empty array with displayName: got (%q, %q)", got, mt)
	}
}

func TestExtractContactMissingAndMalformedVCards(t *testing.T) {
	tests := []struct {
		name string
		msg  *waProto.Message
		want string
	}{
		{
			name: "missing vcard with display name",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					DisplayName: proto.String("Carol Test"),
				},
			},
			want: "[Contact] Carol Test",
		},
		{
			name: "malformed vcard with display name",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					DisplayName: proto.String("Carol Test"),
					Vcard:       proto.String("not a valid vcard payload"),
				},
			},
			want: "[Contact] Carol Test",
		},
		{
			name: "malformed vcard without display name",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					Vcard: proto.String("broken\n  vcard   text"),
				},
			},
			want: "[Contact] broken vcard text",
		},
		{
			name: "completely empty contact message",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{},
			},
			want: "[Contact]",
		},
		{
			name: "folded vcard line",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					Vcard: proto.String("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Dana\r\n  Folded\r\nTEL:+1 555-010-0104\r\nEND:VCARD"),
				},
			},
			want: "[Contact] Dana Folded | Tel: +1 555-010-0104",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, mt := extractContact(tc.msg)
			if got != tc.want || mt != "vcard" {
				t.Fatalf("got (%q, %q), want (%q, %q)", got, mt, tc.want, "vcard")
			}
			if !utf8.ValidString(got) {
				t.Fatalf("got invalid UTF-8: %q", got)
			}
		})
	}
}

func TestExtractContactQuotedPrintableUTF8Safety(t *testing.T) {
	tests := []struct {
		name string
		msg  *waProto.Message
		want string
	}{
		{
			name: "iso-8859-1 quoted-printable converts to valid utf8",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					DisplayName: proto.String("Test Contact"),
					Vcard: proto.String(strings.Join([]string{
						"BEGIN:VCARD",
						"VERSION:2.1",
						"FN:Test Contact",
						"ORG;CHARSET=ISO-8859-1;ENCODING=QUOTED-PRINTABLE:Caf=E9",
						"TEL;CELL:+1 555-010-0110",
						"END:VCARD",
					}, "\n")),
				},
			},
			want: "[Contact] Test Contact | Tel: +1 555-010-0110 | Org: Café",
		},
		{
			name: "utf-8 quoted-printable decodes cleanly",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					Vcard: proto.String(strings.Join([]string{
						"BEGIN:VCARD",
						"VERSION:2.1",
						"FN;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:Ren=C3=A9 Sample",
						"TEL:+1 555-010-0111",
						"END:VCARD",
					}, "\n")),
				},
			},
			want: "[Contact] René Sample | Tel: +1 555-010-0111",
		},
		{
			name: "unknown charset non-utf8 quoted-printable retains printable value",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					DisplayName: proto.String("Test Contact"),
					Vcard: proto.String(strings.Join([]string{
						"BEGIN:VCARD",
						"VERSION:2.1",
						"ORG;CHARSET=X-UNKNOWN;ENCODING=QUOTED-PRINTABLE:Caf=E9",
						"TEL:+1 555-010-0112",
						"END:VCARD",
					}, "\n")),
				},
			},
			want: "[Contact] Test Contact | Tel: +1 555-010-0112 | Org: Caf=E9",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, mt := extractContact(tc.msg)
			if !utf8.ValidString(got) {
				t.Fatalf("expected valid UTF-8, got %q", got)
			}
			if got != tc.want || mt != "vcard" {
				t.Fatalf("got (%q, %q), want (%q, %q)", got, mt, tc.want, "vcard")
			}
		})
	}
}

func TestHandleMessageAndHistorySyncStoreContacts(t *testing.T) {
	chatJID := "15550100199@s.whatsapp.net"
	store := newTestMessageStore(t, chatJID, "Synthetic Contact")
	tsLive := time.Unix(1700000100, 0).UTC()
	tsHist := uint64(1700000200)

	// 1. Live single ContactMessage
	liveSingle := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     types.NewJID("15550100199", types.DefaultUserServer),
				Sender:   types.NewJID("15550100199", types.DefaultUserServer),
				IsFromMe: false,
			},
			ID:        "LIVE_VCARD_1",
			Timestamp: tsLive,
		},
		Message: &waProto.Message{
			ContactMessage: &waProto.ContactMessage{
				DisplayName: proto.String("Alice Example"),
				Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Alice Example\nTEL;waid=15550100101:+1 555-010-0101\nEND:VCARD"),
			},
		},
	}
	handleMessage(nil, store, liveSingle, waLog.Noop)

	// 2. Live wrapped ContactsArrayMessage
	liveArray := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     types.NewJID("15550100199", types.DefaultUserServer),
				Sender:   types.NewJID("15550100199", types.DefaultUserServer),
				IsFromMe: false,
			},
			ID:        "LIVE_VCARD_ARR_1",
			Timestamp: tsLive.Add(time.Second),
		},
		Message: &waProto.Message{
			EphemeralMessage: &waProto.FutureProofMessage{
				Message: &waProto.Message{
					ContactsArrayMessage: &waProto.ContactsArrayMessage{
						Contacts: []*waProto.ContactMessage{
							{
								DisplayName: proto.String("Bob Sample"),
								Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Bob Sample\nTEL:+1 555-010-0102\nEND:VCARD"),
							},
							{
								DisplayName: proto.String("Carol Test"),
								Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Carol Test\nTEL:+1 555-010-0103\nEND:VCARD"),
							},
						},
					},
				},
			},
		},
	}
	handleMessage(nil, store, liveArray, waLog.Noop)

	// 3. History sync ContactMessage + ContactsArrayMessage
	histEvt := &events.HistorySync{
		Data: &waHistorySync.HistorySync{
			Conversations: []*waHistorySync.Conversation{
				{
					ID: proto.String(chatJID),
					Messages: []*waHistorySync.HistorySyncMsg{
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waProto.MessageKey{
									RemoteJID: proto.String(chatJID),
									ID:        proto.String("HIST_VCARD_1"),
									FromMe:    proto.Bool(false),
								},
								MessageTimestamp: proto.Uint64(tsHist),
								Message: &waProto.Message{
									ContactMessage: &waProto.ContactMessage{
										DisplayName: proto.String("Dana History"),
										Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Dana History\nTEL:+1 555-010-0104\nEND:VCARD"),
									},
								},
							},
						},
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waProto.MessageKey{
									RemoteJID: proto.String(chatJID),
									ID:        proto.String("HIST_VCARD_ARR_1"),
									FromMe:    proto.Bool(false),
								},
								MessageTimestamp: proto.Uint64(tsHist + 1),
								Message: &waProto.Message{
									ContactsArrayMessage: &waProto.ContactsArrayMessage{
										Contacts: []*waProto.ContactMessage{
											{
												DisplayName: proto.String("Eve One"),
												Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Eve One\nTEL:+1 555-010-0105\nEND:VCARD"),
											},
											{
												DisplayName: proto.String("Frank Two"),
												Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Frank Two\nTEL:+1 555-010-0106\nEND:VCARD"),
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	handleHistorySync(nil, store, histEvt, waLog.Noop)

	wantRows := map[string]struct {
		content   string
		mediaType string
	}{
		"LIVE_VCARD_1": {
			content:   "[Contact] Alice Example | Tel: +1 555-010-0101",
			mediaType: "vcard",
		},
		"LIVE_VCARD_ARR_1": {
			content:   "[Contact] Bob Sample | Tel: +1 555-010-0102\n[Contact] Carol Test | Tel: +1 555-010-0103",
			mediaType: "vcard",
		},
		"HIST_VCARD_1": {
			content:   "[Contact] Dana History | Tel: +1 555-010-0104",
			mediaType: "vcard",
		},
		"HIST_VCARD_ARR_1": {
			content:   "[Contact] Eve One | Tel: +1 555-010-0105\n[Contact] Frank Two | Tel: +1 555-010-0106",
			mediaType: "vcard",
		},
	}

	for id, want := range wantRows {
		var content, mediaType string
		if err := store.db.QueryRow(
			"SELECT content, media_type FROM messages WHERE id = ? AND chat_jid = ?",
			id, chatJID,
		).Scan(&content, &mediaType); err != nil {
			t.Fatalf("query %s: %v", id, err)
		}
		if content != want.content || mediaType != want.mediaType {
			t.Fatalf("%s: got (%q, %q), want (%q, %q)", id, content, mediaType, want.content, want.mediaType)
		}
	}
}

func TestStoreMessageVCardUpgradeAndProtection(t *testing.T) {
	chatJID := "15550100201@s.whatsapp.net"
	store := newTestMessageStore(t, chatJID, "Synthetic Chat")
	ts := time.Unix(1700001000, 0).UTC()

	// 1. Name-only row (empty media_type) upgrades to full vcard.
	if err := store.StoreMessage("VC_UPGRADE_1", chatJID, "15550100201", "Alice Example", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("seed name-only row: %v", err)
	}
	fullVCard := "[Contact] Alice Example | Tel: +1 555-010-0202"
	if err := store.StoreMessage("VC_UPGRADE_1", chatJID, "15550100201", fullVCard, ts, false, "vcard", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("upgrade name-only row: %v", err)
	}
	var content, mediaType string
	if err := store.db.QueryRow("SELECT content, media_type FROM messages WHERE id = 'VC_UPGRADE_1' AND chat_jid = ?", chatJID).Scan(&content, &mediaType); err != nil {
		t.Fatalf("query upgraded row: %v", err)
	}
	if content != fullVCard || mediaType != "vcard" {
		t.Fatalf("upgraded row: got (%q, %q), want (%q, %q)", content, mediaType, fullVCard, "vcard")
	}

	// 2. Name-only row with SQL NULL media_type also upgrades to full vcard.
	if _, err := store.db.Exec(
		`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me, media_type) VALUES (?, ?, ?, ?, ?, ?, NULL)`,
		"VC_UPGRADE_NULL", chatJID, "15550100201", "Bob Sample", ts, false,
	); err != nil {
		t.Fatalf("seed null media_type row: %v", err)
	}
	fullVCardNull := "[Contact] Bob Sample | Tel: +1 555-010-0203"
	if err := store.StoreMessage("VC_UPGRADE_NULL", chatJID, "15550100201", fullVCardNull, ts, false, "vcard", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("upgrade null media_type row: %v", err)
	}
	if err := store.db.QueryRow("SELECT content, media_type FROM messages WHERE id = 'VC_UPGRADE_NULL' AND chat_jid = ?", chatJID).Scan(&content, &mediaType); err != nil {
		t.Fatalf("query upgraded null row: %v", err)
	}
	if content != fullVCardNull || mediaType != "vcard" {
		t.Fatalf("upgraded null row: got (%q, %q), want (%q, %q)", content, mediaType, fullVCardNull, "vcard")
	}

	// 3. Normal text message is NOT overwritten by another text message OR an unrelated vCard.
	if err := store.StoreMessage("TXT_1", chatJID, "15550100201", "original text", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("seed text row: %v", err)
	}
	if err := store.StoreMessage("TXT_1", chatJID, "15550100201", "replacement text", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("re-insert text row: %v", err)
	}
	if err := store.StoreMessage("TXT_1", chatJID, "15550100201", "[Contact] Alice Example | Tel: +1 555-010-0202", ts, false, "vcard", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("re-insert vcard over text row: %v", err)
	}
	if err := store.db.QueryRow("SELECT content, media_type FROM messages WHERE id = 'TXT_1' AND chat_jid = ?", chatJID).Scan(&content, &mediaType); err != nil {
		t.Fatalf("query text row: %v", err)
	}
	if content != "original text" || mediaType != "" {
		t.Fatalf("text row overwritten: got (%q, %q)", content, mediaType)
	}

	// 4. Existing vcard row is NOT overwritten by another vcard.
	if err := store.StoreMessage("VC_UPGRADE_1", chatJID, "15550100201", "[Contact] Alice Example | Tel: +1 555-010-9999", ts, false, "vcard", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("re-insert vcard row: %v", err)
	}
	if err := store.db.QueryRow("SELECT content, media_type FROM messages WHERE id = 'VC_UPGRADE_1' AND chat_jid = ?", chatJID).Scan(&content, &mediaType); err != nil {
		t.Fatalf("query existing vcard row: %v", err)
	}
	if content != fullVCard || mediaType != "vcard" {
		t.Fatalf("existing vcard overwritten: got (%q, %q), want (%q, %q)", content, mediaType, fullVCard, "vcard")
	}

	// 5. Existing media row (e.g. image) is NOT overwritten by a vcard.
	if err := store.StoreMessage("IMG_1", chatJID, "15550100201", "photo caption", ts, false, "image", "pic.jpg", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("seed image row: %v", err)
	}
	if err := store.StoreMessage("IMG_1", chatJID, "15550100201", "[Contact] Should Not Overwrite | Tel: +1 555-010-0204", ts, false, "vcard", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("re-insert image row: %v", err)
	}
	if err := store.db.QueryRow("SELECT content, media_type FROM messages WHERE id = 'IMG_1' AND chat_jid = ?", chatJID).Scan(&content, &mediaType); err != nil {
		t.Fatalf("query image row: %v", err)
	}
	if content != "photo caption" || mediaType != "image" {
		t.Fatalf("image row overwritten: got (%q, %q)", content, mediaType)
	}

	// 6. Malformed/empty "[Contact]" or display-name-only "[Contact] Carol Test" does NOT promote a legacy row,
	// leaving it eligible for a subsequent full vCard with phone details.
	if err := store.StoreMessage("VC_EMPTY_1", chatJID, "15550100201", "Carol Test", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("seed carol row: %v", err)
	}
	if err := store.StoreMessage("VC_EMPTY_1", chatJID, "15550100201", "[Contact]", ts, false, "vcard", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("re-insert empty contact row: %v", err)
	}
	if err := store.StoreMessage("VC_EMPTY_1", chatJID, "15550100201", "[Contact] Carol Test", ts, false, "vcard", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("re-insert name-only vcard row: %v", err)
	}
	if err := store.db.QueryRow("SELECT content, media_type FROM messages WHERE id = 'VC_EMPTY_1' AND chat_jid = ?", chatJID).Scan(&content, &mediaType); err != nil {
		t.Fatalf("query carol row after partial resend: %v", err)
	}
	if content != "Carol Test" || mediaType != "" {
		t.Fatalf("name-only row prematurely promoted: got (%q, %q)", content, mediaType)
	}
	carolFull := "[Contact] Carol Test | Tel: +1 555-010-0205"
	if err := store.StoreMessage("VC_EMPTY_1", chatJID, "15550100201", carolFull, ts, false, "vcard", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("upgrade carol row with full vcard: %v", err)
	}
	if err := store.db.QueryRow("SELECT content, media_type FROM messages WHERE id = 'VC_EMPTY_1' AND chat_jid = ?", chatJID).Scan(&content, &mediaType); err != nil {
		t.Fatalf("query carol row after full vcard: %v", err)
	}
	if content != carolFull || mediaType != "vcard" {
		t.Fatalf("carol row not upgraded after partial resend: got (%q, %q)", content, mediaType)
	}
}

type fakeUnavailableCall struct {
	chat   types.JID
	sender types.JID
	id     string
}

type fakeHistoryCall struct {
	info  types.MessageInfo
	count int
}

type fakeBackfillClient struct {
	mu               sync.Mutex
	connected        bool
	loggedIn         bool
	lidMap           map[string]types.JID
	resolvePNErr     error
	lookupLIDErr     error
	unavailableCalls []fakeUnavailableCall
	historyCalls     []fakeHistoryCall
	onUnavailable    func(chat, sender types.JID, id string) error
	onHistory        func(info *types.MessageInfo, count int) error
}

func (f *fakeBackfillClient) IsConnected() bool { return f.connected }
func (f *fakeBackfillClient) IsLoggedIn() bool  { return f.loggedIn }

func (f *fakeBackfillClient) ResolveChatJID(jid types.JID) types.JID {
	if jid.Server == "lid" && f.lidMap != nil {
		if pn, ok := f.lidMap[jid.String()]; ok {
			return pn
		}
	}
	return jid
}

func (f *fakeBackfillClient) ResolvePNForLID(lid types.JID) (types.JID, bool, error) {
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

func (f *fakeBackfillClient) LookupLIDForPN(pn types.JID) (types.JID, bool, error) {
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

func (f *fakeBackfillClient) GenerateMessageID() types.MessageID {
	return "SYNTHETIC_NOW_CURSOR_ID"
}

func (f *fakeBackfillClient) BuildUnavailableMessageRequest(chat, sender types.JID, id string) *waProto.Message {
	f.mu.Lock()
	f.unavailableCalls = append(f.unavailableCalls, fakeUnavailableCall{chat: chat, sender: sender, id: id})
	f.mu.Unlock()
	return &waProto.Message{
		Conversation: proto.String("unavail:" + chat.String() + "|" + sender.String() + "|" + id),
	}
}

func (f *fakeBackfillClient) BuildHistorySyncRequest(lastKnownMessageInfo *types.MessageInfo, count int) *waProto.Message {
	f.mu.Lock()
	f.historyCalls = append(f.historyCalls, fakeHistoryCall{info: *lastKnownMessageInfo, count: count})
	f.mu.Unlock()
	return &waProto.Message{
		Conversation: proto.String("history:" + lastKnownMessageInfo.Chat.String() + "|" + lastKnownMessageInfo.ID),
	}
}

func (f *fakeBackfillClient) SendPeerMessage(_ context.Context, msg *waProto.Message) (whatsmeow.SendResponse, error) {
	tag := msg.GetConversation()
	if strings.HasPrefix(tag, "unavail:") && f.onUnavailable != nil {
		f.mu.Lock()
		last := f.unavailableCalls[len(f.unavailableCalls)-1]
		f.mu.Unlock()
		if err := f.onUnavailable(last.chat, last.sender, last.id); err != nil {
			return whatsmeow.SendResponse{}, err
		}
	}
	if strings.HasPrefix(tag, "history:") && f.onHistory != nil {
		f.mu.Lock()
		last := f.historyCalls[len(f.historyCalls)-1]
		f.mu.Unlock()
		infoCopy := last.info
		if err := f.onHistory(&infoCopy, last.count); err != nil {
			return whatsmeow.SendResponse{}, err
		}
	}
	return whatsmeow.SendResponse{}, nil
}

func fastBackfillConfig(fixedNow time.Time) backfillVCardConfig {
	return backfillVCardConfig{
		unavailableWait: 30 * time.Millisecond,
		historySyncWait: 30 * time.Millisecond,
		pollInterval:    5 * time.Millisecond,
		requestSpacing:  0,
		now:             func() time.Time { return fixedNow },
	}
}

func postBackfill(handler http.HandlerFunc, body string, headers map[string]string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/backfill-vcard", strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	handler(rec, req)
	return rec
}

func TestBackfillVCardAuthAndValidation(t *testing.T) {
	defer func(old string, warn bool) { bridgeToken, bridgeTokenWarnOnly = old, warn }(bridgeToken, bridgeTokenWarnOnly)
	bridgeToken = "synthetic-bridge-token"
	bridgeTokenWarnOnly = false

	chatJID := "15550100301@s.whatsapp.net"
	store := newTestMessageStore(t, chatJID, "Synthetic Auth Chat")
	fake := &fakeBackfillClient{connected: true, loggedIn: true}
	handler := newBackfillVCardHandler(fake, store, fastBackfillConfig(time.Unix(1700005000, 0).UTC()))

	// 1. GET -> 405
	getRec := httptest.NewRecorder()
	handler(getRec, httptest.NewRequest(http.MethodGet, "/api/backfill-vcard", nil))
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", getRec.Code)
	}

	// 2. Missing / wrong token -> 401
	rec := postBackfill(handler, `{"targets":[{"chat_jid":"15550100301@s.whatsapp.net"}]}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", rec.Code)
	}
	rec = postBackfill(handler, `{"targets":[{"chat_jid":"15550100301@s.whatsapp.net"}]}`, map[string]string{"X-Bridge-Token": "wrong"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", rec.Code)
	}

	// 3. Empty targets / malformed JSON / too many targets -> 400
	authHeaders := map[string]string{"X-Bridge-Token": "synthetic-bridge-token"}
	if r := postBackfill(handler, `not json`, authHeaders); r.Code != http.StatusBadRequest {
		t.Fatalf("bad json status = %d, want 400", r.Code)
	}
	if r := postBackfill(handler, `{"targets":[]}`, authHeaders); r.Code != http.StatusBadRequest {
		t.Fatalf("empty targets status = %d, want 400", r.Code)
	}
	tooMany := make([]BackfillVCardTarget, maxBackfillVCardTargets+1)
	for i := range tooMany {
		tooMany[i] = BackfillVCardTarget{ChatJID: chatJID}
	}
	buf, _ := json.Marshal(BackfillVCardRequest{Targets: tooMany})
	if r := postBackfill(handler, string(buf), authHeaders); r.Code != http.StatusBadRequest {
		t.Fatalf("too many targets status = %d, want 400", r.Code)
	}

	// 4. Per-target validation errors (invalid chat_jid, negative count, anchor_timestamp without anchor_message_id, missing anchor_timestamp)
	rec = postBackfill(handler, `{
		"targets": [
			{"chat_jid": "not-a-jid"},
			{"chat_jid": "15550100301@s.whatsapp.net", "count": -5},
			{"chat_jid": "15550100301@s.whatsapp.net", "anchor_timestamp": 1700001000},
			{"chat_jid": "15550100301@s.whatsapp.net", "anchor_message_id": "UNKNOWN_ANCHOR"}
		]
	}`, map[string]string{"X-Inbox-Live-Token": "synthetic-bridge-token"})
	if rec.Code != http.StatusOK {
		t.Fatalf("validation batch status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp BackfillVCardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Results) != 4 {
		t.Fatalf("got %d results, want 4", len(resp.Results))
	}
	for i, res := range resp.Results {
		if res.Status != "invalid" || res.Stored {
			t.Fatalf("result[%d] = %+v, want status=invalid stored=false", i, res)
		}
	}
	if len(fake.unavailableCalls) != 0 || len(fake.historyCalls) != 0 {
		t.Fatalf("invalid targets should not send peer requests: unavail=%d history=%d", len(fake.unavailableCalls), len(fake.historyCalls))
	}
}

func TestBackfillVCardRefusesLockedChat(t *testing.T) {
	allowUnauthenticatedForTest(t)

	lockedPN := "15550100310@s.whatsapp.net"
	lockedLID := "99990000000310@lid"
	pnWithLockedLID := "15550100311@s.whatsapp.net"
	lockedAliasLID := "99990000000311@lid"
	store := newTestMessageStore(t, lockedPN, "Synthetic Locked Chat")
	if err := store.SetChatLocked(lockedPN, true); err != nil {
		t.Fatalf("lock chat: %v", err)
	}
	if err := store.SetChatLocked(lockedAliasLID, true); err != nil {
		t.Fatalf("lock lid alias: %v", err)
	}

	fake := &fakeBackfillClient{
		connected: true,
		loggedIn:  true,
		lidMap: map[string]types.JID{
			lockedLID:      types.NewJID("15550100310", types.DefaultUserServer),
			lockedAliasLID: types.NewJID("15550100311", types.DefaultUserServer),
		},
	}
	handler := newBackfillVCardHandler(fake, store, fastBackfillConfig(time.Unix(1700005000, 0).UTC()))

	rec := postBackfill(handler, `{
		"targets": [
			{"chat_jid": "15550100310@s.whatsapp.net", "message_id": "LOCKED_MSG_1"},
			{"chat_jid": "99990000000310@lid", "message_id": "LOCKED_MSG_2"},
			{"chat_jid": "`+pnWithLockedLID+`", "message_id": "LOCKED_MSG_3"}
		]
	}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp BackfillVCardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for i, res := range resp.Results {
		if res.Status != "refused_locked" || res.Stored {
			t.Fatalf("result[%d] = %+v, want status=refused_locked stored=false", i, res)
		}
	}
	if len(fake.unavailableCalls) != 0 || len(fake.historyCalls) != 0 {
		t.Fatalf("locked chats must not trigger any peer requests")
	}
}

func TestBackfillVCardUnavailableRequestFromMeAndUpgrade(t *testing.T) {
	allowUnauthenticatedForTest(t)

	chatJID := "15550100320@s.whatsapp.net"
	groupJID := "120363000000000320@g.us"
	store := newTestMessageStore(t, chatJID, "Synthetic DM")
	if _, err := store.db.Exec(`INSERT INTO chats (jid, name, locked) VALUES (?, ?, 0)`, groupJID, "Synthetic Group"); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	ts := time.Unix(1700002000, 0).UTC()

	// Seed a name-only row sent by self (is_from_me=true) and an already-stored vCard.
	if err := store.StoreMessage("SELF_CARD_1", chatJID, "15550100001", "Dana Example", ts, true, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("seed self name-only: %v", err)
	}
	if err := store.StoreMessage("ALREADY_VCARD", chatJID, "15550100320", "[Contact] Existing | Tel: +1 555-010-0399", ts, false, "vcard", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("seed existing vcard: %v", err)
	}

	fake := &fakeBackfillClient{
		connected: true,
		loggedIn:  true,
		onUnavailable: func(chat, sender types.JID, id string) error {
			switch id {
			case "SELF_CARD_1":
				// Simulate live resend arriving and upgrading the name-only row.
				return store.StoreMessage(id, chat.String(), "15550100001", "[Contact] Dana Example | Tel: +1 555-010-0321", ts, true, "vcard", "", "", nil, nil, nil, 0)
			case "GROUP_CARD_1":
				return store.StoreMessage(id, chat.String(), "15550100322", "[Contact] Eve Sample | Tel: +1 555-010-0323", ts, false, "vcard", "", "", nil, nil, nil, 0)
			}
			return nil
		},
	}
	handler := newBackfillVCardHandler(fake, store, fastBackfillConfig(time.Unix(1700005000, 0).UTC()))

	rec := postBackfill(handler, `{
		"targets": [
			{"chat_jid": "15550100320@s.whatsapp.net", "message_id": "SELF_CARD_1"},
			{"chat_jid": "120363000000000320@g.us", "message_id": "GROUP_CARD_1", "sender": "15550100322", "from_me": false},
			{"chat_jid": "15550100320@s.whatsapp.net", "message_id": "ALREADY_VCARD"}
		]
	}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp BackfillVCardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Results) != 3 {
		t.Fatalf("got %d results, want 3", len(resp.Results))
	}

	// Target 0: self card upgraded via unavailable_request, and EmptyJID passed so FromMe=true.
	if resp.Results[0].Status != "stored" || !resp.Results[0].Stored || resp.Results[0].Method != "unavailable_request" || resp.Results[0].MediaType != "vcard" {
		t.Fatalf("result[0] = %+v", resp.Results[0])
	}
	// Target 1: group card recovered via unavailable_request.
	if resp.Results[1].Status != "stored" || !resp.Results[1].Stored || resp.Results[1].Method != "unavailable_request" {
		t.Fatalf("result[1] = %+v", resp.Results[1])
	}
	// Target 2: already stored, no peer request sent.
	if resp.Results[2].Status != "already_stored" || !resp.Results[2].Stored || resp.Results[2].Method != "existing" {
		t.Fatalf("result[2] = %+v", resp.Results[2])
	}

	if len(fake.unavailableCalls) != 2 {
		t.Fatalf("got %d unavailable calls, want 2", len(fake.unavailableCalls))
	}
	if !fake.unavailableCalls[0].sender.IsEmpty() {
		t.Fatalf("SELF_CARD_1 sender should be EmptyJID so BuildMessageKey sets FromMe=true, got %s", fake.unavailableCalls[0].sender)
	}
	if fake.unavailableCalls[1].sender.String() != "15550100322@s.whatsapp.net" {
		t.Fatalf("GROUP_CARD_1 sender = %s, want 15550100322@s.whatsapp.net", fake.unavailableCalls[1].sender)
	}
	if len(fake.historyCalls) != 0 {
		t.Fatalf("expected 0 history sync calls when unavailable requests succeeded, got %d", len(fake.historyCalls))
	}
}

func TestBackfillVCardHistorySyncFallbackAnchorAndNow(t *testing.T) {
	allowUnauthenticatedForTest(t)

	chatAnchor := "15550100330@s.whatsapp.net"
	chatDBAnchor := "15550100331@s.whatsapp.net"
	chatNow := "15550100332@s.whatsapp.net"
	store := newTestMessageStore(t, chatAnchor, "Synthetic Anchor Chat")
	if _, err := store.db.Exec(`INSERT INTO chats (jid, name, locked) VALUES (?, ?, 0), (?, ?, 0)`, chatDBAnchor, "Synthetic DB Anchor", chatNow, "Synthetic Now Chat"); err != nil {
		t.Fatalf("seed chats: %v", err)
	}

	anchorTS := time.Unix(1700003000, 0).UTC()
	dbAnchorTS := time.Unix(1700003100, 0).UTC()
	fixedNow := time.Unix(1700005000, 0).UTC()

	// Seed a DB anchor message in chatDBAnchor and a pre-existing unrelated vcard in chatNow.
	if err := store.StoreMessage("DB_ANCHOR_1", chatDBAnchor, "15550100331", "message just after card", dbAnchorTS, true, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("seed db anchor: %v", err)
	}
	if err := store.StoreMessage("OLD_VCARD", chatNow, "15550100332", "[Contact] Old Card | Tel: +1 555-010-0000", anchorTS, false, "vcard", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("seed old vcard: %v", err)
	}

	fake := &fakeBackfillClient{
		connected: true,
		loggedIn:  true,
		onUnavailable: func(chat, sender types.JID, id string) error {
			// Force fallback to BuildHistorySyncRequest.
			return errors.New("placeholder unavailable")
		},
		onHistory: func(info *types.MessageInfo, count int) error {
			switch info.Chat.String() {
			case chatAnchor:
				return store.StoreMessage("DROPPED_WITH_ANCHOR", chatAnchor, "15550100330", "[Contact] Frank Anchor | Tel: +1 555-010-0335", anchorTS.Add(-time.Minute), false, "vcard", "", "", nil, nil, nil, 0)
			case chatDBAnchor:
				return store.StoreMessage("DROPPED_DB_ANCHOR", chatDBAnchor, "15550100331", "[Contact] Grace DB | Tel: +1 555-010-0336", dbAnchorTS.Add(-time.Minute), false, "vcard", "", "", nil, nil, nil, 0)
			case chatNow:
				return store.StoreMessage("NEW_LATEST_CARD", chatNow, "15550100332", "[Contact] Heidi Latest | Tel: +1 555-010-0337", fixedNow.Add(-time.Minute), false, "vcard", "", "", nil, nil, nil, 0)
			}
			return nil
		},
	}

	handler := newBackfillVCardHandler(fake, store, fastBackfillConfig(fixedNow))
	rec := postBackfill(handler, `{
		"targets": [
			{
				"chat_jid": "15550100330@s.whatsapp.net",
				"message_id": "DROPPED_WITH_ANCHOR",
				"from_me": false,
				"anchor_message_id": "CALLER_ANCHOR_1",
				"anchor_timestamp": 1700003000,
				"anchor_from_me": false,
				"count": 200
			},
			{
				"chat_jid": "15550100331@s.whatsapp.net",
				"message_id": "DROPPED_DB_ANCHOR",
				"anchor_message_id": "DB_ANCHOR_1",
				"count": 25
			},
			{
				"chat_jid": "15550100332@s.whatsapp.net"
			}
		]
	}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	var resp BackfillVCardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Results) != 3 {
		t.Fatalf("got %d results, want 3", len(resp.Results))
	}

	if !resp.Results[0].Stored || resp.Results[0].Method != "history_sync_anchor" || resp.Results[0].MatchedID != "DROPPED_WITH_ANCHOR" {
		t.Fatalf("result[0] = %+v", resp.Results[0])
	}
	if !resp.Results[1].Stored || resp.Results[1].Method != "history_sync_anchor" || resp.Results[1].MatchedID != "DROPPED_DB_ANCHOR" {
		t.Fatalf("result[1] = %+v", resp.Results[1])
	}
	if !resp.Results[2].Stored || resp.Results[2].Method != "history_sync_now" || resp.Results[2].MatchedID != "NEW_LATEST_CARD" {
		t.Fatalf("result[2] = %+v", resp.Results[2])
	}

	if len(fake.historyCalls) != 3 {
		t.Fatalf("got %d history calls, want 3", len(fake.historyCalls))
	}
	// Verify count capping (200 -> 50) and explicit caller anchor fields.
	if fake.historyCalls[0].count != maxBackfillVCardCount || fake.historyCalls[0].info.ID != "CALLER_ANCHOR_1" || fake.historyCalls[0].info.Timestamp.Unix() != 1700003000 || fake.historyCalls[0].info.IsFromMe != false {
		t.Fatalf("historyCalls[0] = %+v", fake.historyCalls[0])
	}
	// Verify DB-resolved anchor fields (timestamp and is_from_me=true from DB_ANCHOR_1).
	if fake.historyCalls[1].count != 25 || fake.historyCalls[1].info.ID != "DB_ANCHOR_1" || fake.historyCalls[1].info.Timestamp.Unix() != dbAnchorTS.Unix() || !fake.historyCalls[1].info.IsFromMe {
		t.Fatalf("historyCalls[1] = %+v", fake.historyCalls[1])
	}
	// Verify "now" cursor when no anchor was provided.
	if fake.historyCalls[2].count != defaultBackfillVCardCount || fake.historyCalls[2].info.ID != "SYNTHETIC_NOW_CURSOR_ID" || !fake.historyCalls[2].info.IsFromMe || fake.historyCalls[2].info.Timestamp.Unix() != fixedNow.Add(2*time.Second).Unix() {
		t.Fatalf("historyCalls[2] = %+v", fake.historyCalls[2])
	}
}

func TestBackfillVCardDisconnectedAndNotFound(t *testing.T) {
	allowUnauthenticatedForTest(t)

	chatJID := "15550100340@s.whatsapp.net"
	store := newTestMessageStore(t, chatJID, "Synthetic NotFound Chat")

	// 1. Disconnected client returns error without panicking.
	disconnected := &fakeBackfillClient{connected: false, loggedIn: false}
	h1 := newBackfillVCardHandler(disconnected, store, fastBackfillConfig(time.Unix(1700005000, 0).UTC()))
	rec := postBackfill(h1, `{"targets":[{"chat_jid":"15550100340@s.whatsapp.net","message_id":"MISSING_1"}]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("disconnected status = %d, want 200", rec.Code)
	}
	var resp1 BackfillVCardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp1.Results[0].Status != "error" || resp1.Results[0].Stored || resp1.Results[0].Error != "client not connected" {
		t.Fatalf("disconnected result = %+v", resp1.Results[0])
	}

	// 2. Connected client where neither peer request populates a vcard reports not_found.
	connected := &fakeBackfillClient{connected: true, loggedIn: true}
	h2 := newBackfillVCardHandler(connected, store, fastBackfillConfig(time.Unix(1700005000, 0).UTC()))
	rec2 := postBackfill(h2, `{"targets":[{"chat_jid":"15550100340@s.whatsapp.net","message_id":"STILL_MISSING"}]}`, nil)
	if rec2.Code != http.StatusOK {
		t.Fatalf("not_found status = %d, want 200", rec2.Code)
	}
	var resp2 BackfillVCardResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp2.Results[0].Status != "not_found" || resp2.Results[0].Stored {
		t.Fatalf("not_found result = %+v", resp2.Results[0])
	}
	if !bytes.Contains(rec2.Body.Bytes(), []byte(`"stored":false`)) {
		t.Fatalf("expected stored:false in JSON response: %s", rec2.Body.String())
	}
}

func TestBackfillVCardCandidateFilteringClaimingAndSelfSender(t *testing.T) {
	allowUnauthenticatedForTest(t)

	chatFilter := "15550100350@s.whatsapp.net"
	chatAmbig := "15550100351@s.whatsapp.net"
	chatSelfDM := "15550100352@s.whatsapp.net"
	store := newTestMessageStore(t, chatFilter, "Synthetic Filter Chat")
	if _, err := store.db.Exec(`INSERT INTO chats (jid, name, locked) VALUES (?, ?, 0), (?, ?, 0)`, chatAmbig, "Synthetic Ambig Chat", chatSelfDM, "Synthetic Self DM"); err != nil {
		t.Fatalf("seed chats: %v", err)
	}

	anchorTS := time.Unix(1700004000, 0).UTC()
	fixedNow := time.Unix(1700005000, 0).UTC()

	fake := &fakeBackfillClient{
		connected: true,
		loggedIn:  true,
		onUnavailable: func(chat, sender types.JID, id string) error {
			if id == "DROPPED_SELF_DM" {
				return store.StoreMessage(id, chat.String(), "15550100001", "[Contact] Self Sent | Tel: +1 555-010-0359", anchorTS, true, "vcard", "", "", nil, nil, nil, 0)
			}
			return nil
		},
		onHistory: func(info *types.MessageInfo, count int) error {
			switch info.Chat.String() {
			case chatFilter:
				// Insert a card NEWER than anchor (must be rejected), a card with wrong direction (must be rejected),
				// and ONE matching card older than anchor sent by self (must be claimed by only one target).
				_ = store.StoreMessage("TOO_NEW_CARD", chatFilter, "15550100001", "[Contact] Too New | Tel: +1 555-010-0351", anchorTS.Add(time.Minute), true, "vcard", "", "", nil, nil, nil, 0)
				_ = store.StoreMessage("WRONG_DIR_CARD", chatFilter, "15550100350", "[Contact] Wrong Dir | Tel: +1 555-010-0352", anchorTS.Add(-time.Minute), false, "vcard", "", "", nil, nil, nil, 0)
				_ = store.StoreMessage("MATCH_ONE_CARD", chatFilter, "15550100001", "[Contact] Matched One | Tel: +1 555-010-0353", anchorTS.Add(-2*time.Minute), true, "vcard", "", "", nil, nil, nil, 0)
			case chatAmbig:
				// Insert TWO unseen matching cards in the same chat -> must report ambiguous.
				_ = store.StoreMessage("AMBIG_1", chatAmbig, "15550100351", "[Contact] Ambig One | Tel: +1 555-010-0354", fixedNow.Add(-time.Minute), false, "vcard", "", "", nil, nil, nil, 0)
				_ = store.StoreMessage("AMBIG_2", chatAmbig, "15550100351", "[Contact] Ambig Two | Tel: +1 555-010-0355", fixedNow.Add(-2*time.Minute), false, "vcard", "", "", nil, nil, nil, 0)
			}
			return nil
		},
	}

	handler := newBackfillVCardHandler(fake, store, fastBackfillConfig(fixedNow))
	rec := postBackfill(handler, `{
		"targets": [
			{
				"chat_jid": "15550100350@s.whatsapp.net",
				"sender": "15550100001@s.whatsapp.net",
				"from_me": true,
				"anchor_message_id": "ANCHOR_F",
				"anchor_timestamp": 1700004000,
				"anchor_from_me": false
			},
			{
				"chat_jid": "15550100350@s.whatsapp.net",
				"sender": "15550100001@s.whatsapp.net",
				"from_me": true,
				"anchor_message_id": "ANCHOR_F",
				"anchor_timestamp": 1700004000,
				"anchor_from_me": false
			},
			{
				"chat_jid": "15550100351@s.whatsapp.net"
			},
			{
				"chat_jid": "15550100352@s.whatsapp.net",
				"message_id": "DROPPED_SELF_DM",
				"sender": "15550100001@s.whatsapp.net"
			}
		]
	}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	var resp BackfillVCardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Results) != 4 {
		t.Fatalf("got %d results, want 4", len(resp.Results))
	}

	// Target 0 claims MATCH_ONE_CARD (ignoring TOO_NEW_CARD and WRONG_DIR_CARD).
	if resp.Results[0].Status != "stored" || !resp.Results[0].Stored || resp.Results[0].MatchedID != "MATCH_ONE_CARD" {
		t.Fatalf("result[0] = %+v, want stored MATCH_ONE_CARD", resp.Results[0])
	}
	// Target 1 in the same chat cannot double-claim MATCH_ONE_CARD -> not_found.
	if resp.Results[1].Status != "not_found" || resp.Results[1].Stored || resp.Results[1].MatchedID != "" {
		t.Fatalf("result[1] = %+v, want not_found without double-claiming", resp.Results[1])
	}
	// Target 2 sees two matching cards -> ambiguous.
	if resp.Results[2].Status != "ambiguous" || resp.Results[2].Stored {
		t.Fatalf("result[2] = %+v, want ambiguous", resp.Results[2])
	}
	// Target 3 (missing DM card with sender supplied and from_me omitted) passes the supplied self JID through.
	if resp.Results[3].Status != "stored" || !resp.Results[3].Stored {
		t.Fatalf("result[3] = %+v, want stored", resp.Results[3])
	}
	if len(fake.unavailableCalls) != 1 || fake.unavailableCalls[0].sender.String() != "15550100001@s.whatsapp.net" {
		t.Fatalf("unavailableCalls = %+v, want supplied self sender preserved", fake.unavailableCalls)
	}
}

func TestStoreChatPreservesNewerLastMessageTime(t *testing.T) {
	chatLocked := "15550100360@s.whatsapp.net"
	chatActive := "15550100361@s.whatsapp.net"
	chatTZ := "15550100362@s.whatsapp.net"

	store := newTestMessageStore(t, chatActive, "Synthetic Active Chat")

	// 1. Existing chat with NULL last_message_time (e.g. created via SetChatLocked)
	// must accept the first non-null timestamp.
	if err := store.SetChatLocked(chatLocked, true); err != nil {
		t.Fatalf("SetChatLocked: %v", err)
	}
	firstTS := time.Unix(1700004000, 0).UTC()
	if err := store.StoreChat(chatLocked, "Synthetic Locked Chat", firstTS); err != nil {
		t.Fatalf("StoreChat null->ts: %v", err)
	}
	var gotLocked time.Time
	if err := store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid = ?`, chatLocked).Scan(&gotLocked); err != nil {
		t.Fatalf("query locked chat: %v", err)
	}
	if !gotLocked.Equal(firstTS) {
		t.Fatalf("locked chat last_message_time = %v, want %v", gotLocked, firstTS)
	}

	// 2. Active chat with newer timestamp must NOT move backwards when an older
	// timestamp is stored, and MUST advance when a newer timestamp arrives.
	recentTS := time.Unix(1700005000, 0).UTC()
	olderTS := time.Unix(1700002000, 0).UTC()
	newerTS := time.Unix(1700006000, 0).UTC()

	if err := store.StoreChat(chatActive, "Synthetic Active Chat", recentTS); err != nil {
		t.Fatalf("StoreChat recent: %v", err)
	}
	if err := store.StoreChat(chatActive, "Synthetic Active Chat", olderTS); err != nil {
		t.Fatalf("StoreChat older: %v", err)
	}
	var gotActive time.Time
	if err := store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid = ?`, chatActive).Scan(&gotActive); err != nil {
		t.Fatalf("query active chat after older: %v", err)
	}
	if !gotActive.Equal(recentTS) {
		t.Fatalf("after older StoreChat: last_message_time = %v, want %v", gotActive, recentTS)
	}

	if err := store.StoreChat(chatActive, "Synthetic Active Chat", newerTS); err != nil {
		t.Fatalf("StoreChat newer: %v", err)
	}
	if err := store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid = ?`, chatActive).Scan(&gotActive); err != nil {
		t.Fatalf("query active chat after newer: %v", err)
	}
	if !gotActive.Equal(newerTS) {
		t.Fatalf("after newer StoreChat: last_message_time = %v, want %v", gotActive, newerTS)
	}

	// 3. Timezone-aware comparison: an existing +08:00 timestamp (18:00+08:00 == 10:00Z)
	// must be advanced by a genuinely newer UTC timestamp (11:00Z), even though
	// "11:00" is lexicographically smaller than "18:00", and must NOT move backwards
	// for an older UTC timestamp (09:00Z).
	plus8 := time.FixedZone("UTC+8", 8*3600)
	t10ZInPlus8 := time.Date(2026, 12, 25, 18, 0, 0, 0, plus8)
	t09Z := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	t11Z := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	if err := store.StoreChat(chatTZ, "Synthetic TZ Chat", t10ZInPlus8); err != nil {
		t.Fatalf("StoreChat tz initial: %v", err)
	}
	if err := store.StoreChat(chatTZ, "Synthetic TZ Chat", t09Z); err != nil {
		t.Fatalf("StoreChat tz older: %v", err)
	}
	var gotTZ time.Time
	if err := store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid = ?`, chatTZ).Scan(&gotTZ); err != nil {
		t.Fatalf("query tz chat after older: %v", err)
	}
	if !gotTZ.Equal(t10ZInPlus8) {
		t.Fatalf("after older UTC StoreChat: last_message_time = %v, want %v", gotTZ, t10ZInPlus8)
	}

	if err := store.StoreChat(chatTZ, "Synthetic TZ Chat", t11Z); err != nil {
		t.Fatalf("StoreChat tz newer: %v", err)
	}
	if err := store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid = ?`, chatTZ).Scan(&gotTZ); err != nil {
		t.Fatalf("query tz chat after newer: %v", err)
	}
	if !gotTZ.Equal(t11Z) {
		t.Fatalf("after newer UTC StoreChat: last_message_time = %v, want %v", gotTZ, t11Z)
	}
}

func TestHandleHistorySyncOlderPagePreservesActiveChatLastMessageTime(t *testing.T) {
	activeChat := "15550100370@s.whatsapp.net"
	freshChat := "120363000000000371@g.us"
	store := newTestMessageStore(t, activeChat, "Synthetic Active History Chat")

	recentTS := time.Unix(1700005000, 0)
	if err := store.StoreChat(activeChat, "Synthetic Active History Chat", recentTS); err != nil {
		t.Fatalf("seed active chat: %v", err)
	}
	if err := store.StoreMessage("RECENT_MSG_1", activeChat, "15550100370", "recent text", recentTS, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("seed recent message: %v", err)
	}

	// Deliver an older history sync page for activeChat (with a recovered vCard)
	// plus a brand-new chat with two unsorted historical messages.
	olderTS1 := uint64(1700002000)
	olderTS2 := uint64(1700002500)
	freshTS1 := uint64(1700001000)
	freshTS2 := uint64(1700003000)

	histEvt := &events.HistorySync{
		Data: &waHistorySync.HistorySync{
			Conversations: []*waHistorySync.Conversation{
				{
					ID: proto.String(activeChat),
					Messages: []*waHistorySync.HistorySyncMsg{
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waProto.MessageKey{
									RemoteJID: proto.String(activeChat),
									ID:        proto.String("HIST_OLD_VCARD"),
									FromMe:    proto.Bool(false),
								},
								MessageTimestamp: proto.Uint64(olderTS1),
								Message: &waProto.Message{
									ContactMessage: &waProto.ContactMessage{
										DisplayName: proto.String("Synthetic Contact"),
										Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Synthetic Contact\nTEL:+1 555-010-0379\nEND:VCARD"),
									},
								},
							},
						},
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waProto.MessageKey{
									RemoteJID: proto.String(activeChat),
									ID:        proto.String("HIST_OLD_TEXT"),
									FromMe:    proto.Bool(false),
								},
								MessageTimestamp: proto.Uint64(olderTS2),
								Message: &waProto.Message{
									Conversation: proto.String("older historical message"),
								},
							},
						},
					},
				},
				{
					ID:   proto.String(freshChat),
					Name: proto.String("Synthetic Fresh Chat"),
					Messages: []*waHistorySync.HistorySyncMsg{
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waProto.MessageKey{
									RemoteJID: proto.String(freshChat),
									ID:        proto.String("FRESH_OLD"),
									FromMe:    proto.Bool(false),
								},
								MessageTimestamp: proto.Uint64(freshTS1),
								Message: &waProto.Message{
									Conversation: proto.String("first fresh msg"),
								},
							},
						},
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waProto.MessageKey{
									RemoteJID: proto.String(freshChat),
									ID:        proto.String("FRESH_NEW"),
									FromMe:    proto.Bool(false),
								},
								MessageTimestamp: proto.Uint64(freshTS2),
								Message: &waProto.Message{
									Conversation: proto.String("newer fresh msg"),
								},
							},
						},
					},
				},
			},
		},
	}

	handleHistorySync(nil, store, histEvt, waLog.Noop)

	// Historical vCard must have been stored, while activeChat's last_message_time stays at recentTS.
	var storedContent string
	if err := store.db.QueryRow(`SELECT content FROM messages WHERE id = 'HIST_OLD_VCARD' AND chat_jid = ?`, activeChat).Scan(&storedContent); err != nil {
		t.Fatalf("query recovered vcard: %v", err)
	}
	if storedContent != "[Contact] Synthetic Contact | Tel: +1 555-010-0379" {
		t.Fatalf("recovered vcard content = %q", storedContent)
	}

	var gotActive time.Time
	if err := store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid = ?`, activeChat).Scan(&gotActive); err != nil {
		t.Fatalf("query active chat: %v", err)
	}
	if !gotActive.Equal(recentTS) {
		t.Fatalf("active chat last_message_time = %v, want preserved %v", gotActive, recentTS)
	}

	// Brand-new chat gets the maximum timestamp from the history sync page.
	var gotFresh time.Time
	if err := store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid = ?`, freshChat).Scan(&gotFresh); err != nil {
		t.Fatalf("query fresh chat: %v", err)
	}
	if !gotFresh.Equal(time.Unix(int64(freshTS2), 0)) {
		t.Fatalf("fresh chat last_message_time = %v, want %v", gotFresh, time.Unix(int64(freshTS2), 0))
	}

	// A genuinely newer message must still advance activeChat's last_message_time.
	newerTS := time.Unix(1700006000, 0)
	if err := store.StoreChat(activeChat, "Synthetic Active History Chat", newerTS); err != nil {
		t.Fatalf("StoreChat newer live msg: %v", err)
	}
	if err := store.db.QueryRow(`SELECT last_message_time FROM chats WHERE jid = ?`, activeChat).Scan(&gotActive); err != nil {
		t.Fatalf("query active chat after newer msg: %v", err)
	}
	if !gotActive.Equal(newerTS) {
		t.Fatalf("active chat last_message_time after newer msg = %v, want %v", gotActive, newerTS)
	}
}

func TestNewMessageStoreEnablesWALAndBusyTimeout(t *testing.T) {
	origStoreDir := storeDir
	tmpDir := t.TempDir()
	storeDir = tmpDir
	t.Cleanup(func() { storeDir = origStoreDir })

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore() failed: %v", err)
	}
	defer store.Close()

	var journalMode string
	if err := store.db.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("journal_mode = %q, want %q", journalMode, "wal")
	}

	var busyTimeout int
	if err := store.db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatalf("query busy_timeout: %v", err)
	}
	if busyTimeout != 15000 {
		t.Fatalf("busy_timeout = %d, want 15000", busyTimeout)
	}

	var foreignKeys int
	if err := store.db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatalf("query foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}

	var synchronous int
	if err := store.db.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatalf("query synchronous: %v", err)
	}
	if synchronous != 1 { // NORMAL
		t.Fatalf("synchronous = %d, want 1 (NORMAL)", synchronous)
	}

	if got := store.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("MaxOpenConnections = %d, want 1", got)
	}
}

func TestConcurrentReadTransactionDoesNotBlockWrites(t *testing.T) {
	origStoreDir := storeDir
	tmpDir := t.TempDir()
	storeDir = tmpDir
	t.Cleanup(func() { storeDir = origStoreDir })

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore() failed: %v", err)
	}
	defer store.Close()

	chatJID := "15550100901@s.whatsapp.net"
	ts1 := time.Unix(1700010000, 0).UTC()
	if err := store.StoreChat(chatJID, "Synthetic WAL Chat", ts1); err != nil {
		t.Fatalf("seed StoreChat: %v", err)
	}
	if err := store.StoreMessage("WAL_SEED_1", chatJID, "15550100901", "seed message", ts1, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("seed StoreMessage: %v", err)
	}

	// Simulate an external read-only sqlite3 process holding an open read transaction.
	dbPath := filepath.Join(tmpDir, "messages.db")
	readerDB, err := sql.Open("sqlite3", fmt.Sprintf("file:%s?mode=ro", dbPath))
	if err != nil {
		t.Fatalf("open external reader: %v", err)
	}
	defer readerDB.Close()

	tx, err := readerDB.Begin()
	if err != nil {
		t.Fatalf("begin external read tx: %v", err)
	}
	defer tx.Rollback()

	// Execute a query inside the transaction so SQLite actually acquires the read lock/snapshot.
	var countBefore int
	if err := tx.QueryRow("SELECT COUNT(*) FROM messages WHERE chat_jid = ?", chatJID).Scan(&countBefore); err != nil {
		t.Fatalf("external reader select: %v", err)
	}
	if countBefore != 1 {
		t.Fatalf("countBefore = %d, want 1", countBefore)
	}

	// While the external read transaction is open, StoreChat and StoreMessage must succeed without locking out.
	ts2 := ts1.Add(10 * time.Second)
	if err := store.StoreChat(chatJID, "Synthetic WAL Chat Updated", ts2); err != nil {
		t.Fatalf("StoreChat under concurrent read tx failed: %v", err)
	}
	if err := store.StoreMessage("WAL_CONCURRENT_1", chatJID, "15550100901", "incoming while reader active", ts2, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage under concurrent read tx failed: %v", err)
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("commit external read tx: %v", err)
	}

	// Verify the new message is visible to a fresh read from the external connection.
	var gotContent string
	if err := readerDB.QueryRow("SELECT content FROM messages WHERE id = ? AND chat_jid = ?", "WAL_CONCURRENT_1", chatJID).Scan(&gotContent); err != nil {
		t.Fatalf("external reader verify new message: %v", err)
	}
	if gotContent != "incoming while reader active" {
		t.Fatalf("gotContent = %q, want %q", gotContent, "incoming while reader active")
	}
}

func TestRetrySQLiteBusy(t *testing.T) {
	t.Run("retries transient lock errors and succeeds once cleared", func(t *testing.T) {
		transientErrs := []error{
			errors.New("database is locked"),
			errors.New("database table is locked"),
			sqlite3.Error{Code: sqlite3.ErrBusy},
			sqlite3.Error{Code: sqlite3.ErrLocked},
		}
		attempts := 0
		var sleeps []time.Duration
		err := retrySQLiteBusyWith(func() error {
			attempts++
			if attempts <= len(transientErrs) {
				return transientErrs[attempts-1]
			}
			return nil
		}, 5, 10*time.Millisecond, 50*time.Millisecond, func(d time.Duration) {
			sleeps = append(sleeps, d)
		})
		if err != nil {
			t.Fatalf("expected success after retries, got %v", err)
		}
		if attempts != 5 {
			t.Fatalf("attempts = %d, want 5", attempts)
		}
		if len(sleeps) != 4 {
			t.Fatalf("sleeps = %d, want 4", len(sleeps))
		}
		for i, d := range sleeps {
			if d <= 0 || d > 50*time.Millisecond {
				t.Fatalf("sleep[%d] = %v, want in (0, 50ms]", i, d)
			}
		}
	})

	t.Run("returns last error when retries exhausted", func(t *testing.T) {
		attempts := 0
		sleepCount := 0
		lockErr := errors.New("database is locked")
		err := retrySQLiteBusyWith(func() error {
			attempts++
			return lockErr
		}, 3, 5*time.Millisecond, 20*time.Millisecond, func(time.Duration) {
			sleepCount++
		})
		if !errors.Is(err, lockErr) {
			t.Fatalf("got err = %v, want %v", err, lockErr)
		}
		if attempts != 3 || sleepCount != 2 {
			t.Fatalf("got attempts=%d sleeps=%d, want 3 and 2", attempts, sleepCount)
		}
	})

	t.Run("fails immediately on non-lock errors", func(t *testing.T) {
		nonLockErrs := []error{
			errors.New("UNIQUE constraint failed: messages.id"),
			sqlite3.Error{Code: sqlite3.ErrConstraint},
		}
		for _, wantErr := range nonLockErrs {
			attempts := 0
			sleepCount := 0
			err := retrySQLiteBusyWith(func() error {
				attempts++
				return wantErr
			}, 5, 10*time.Millisecond, 50*time.Millisecond, func(time.Duration) {
				sleepCount++
			})
			if !errors.Is(err, wantErr) {
				t.Fatalf("got err = %v, want %v", err, wantErr)
			}
			if attempts != 1 || sleepCount != 0 {
				t.Fatalf("non-lock err retried: attempts=%d sleeps=%d, want 1 and 0", attempts, sleepCount)
			}
		}
	})
}
