package main

import (
	"strings"
	"testing"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"google.golang.org/protobuf/proto"
)

func TestExtractReaction(t *testing.T) {
	m := &waProto.Message{ReactionMessage: &waProto.ReactionMessage{
		Text: proto.String("🙏"),
		Key:  &waProto.MessageKey{ID: proto.String("ABC123")},
	}}
	c, mt := extractReaction(m)
	if c != "[reaction 🙏 to ABC123]" || mt != "reaction" {
		t.Fatalf("got %q %q", c, mt)
	}
	m.ReactionMessage.Text = proto.String("")
	c, mt = extractReaction(m)
	if c != "[reaction removed from ABC123]" || mt != "reaction" {
		t.Fatalf("removed: got %q %q", c, mt)
	}
	if c, mt := extractReaction(&waProto.Message{Conversation: proto.String("hi")}); c != "" || mt != "" {
		t.Fatalf("non-reaction: %q %q", c, mt)
	}
}

func TestStickerMediaInfo(t *testing.T) {
	m := &waProto.Message{StickerMessage: &waProto.StickerMessage{
		URL: proto.String("https://mmg.whatsapp.net/x"), MediaKey: []byte{1, 2},
		FileSHA256: []byte{3}, FileEncSHA256: []byte{4}, FileLength: proto.Uint64(99),
	}}
	mt, fn, url, key, _, _, ln := extractMediaInfo(m)
	if mt != "sticker" || !strings.HasSuffix(fn, ".webp") || url == "" || len(key) != 2 || ln != 99 {
		t.Fatalf("got %q %q %q %v %d", mt, fn, url, key, ln)
	}
}

func TestMessageFieldNames(t *testing.T) {
	m := &waProto.Message{ProtocolMessage: &waProto.ProtocolMessage{}}
	if got := messageFieldNames(m); got != "protocolMessage" {
		t.Fatalf("got %q", got)
	}
}
