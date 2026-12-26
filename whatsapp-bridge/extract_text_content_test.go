package main

import (
	"testing"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"google.golang.org/protobuf/proto"
)

func TestExtractTextContentCaptions(t *testing.T) {
	want := "Wish you and your family a very happy and prosperous Deepavali!"

	if got := extractTextContent(&waProto.Message{
		ImageMessage: &waProto.ImageMessage{Caption: proto.String(want)},
	}); got != want {
		t.Fatalf("image: got %q", got)
	}
	if got := extractTextContent(&waProto.Message{
		VideoMessage: &waProto.VideoMessage{Caption: proto.String(want)},
	}); got != want {
		t.Fatalf("video: got %q", got)
	}
	if got := extractTextContent(&waProto.Message{
		DocumentMessage: &waProto.DocumentMessage{Caption: proto.String(want)},
	}); got != want {
		t.Fatalf("document: got %q", got)
	}
	if got := extractTextContent(&waProto.Message{
		DocumentWithCaptionMessage: &waProto.FutureProofMessage{
			Message: &waProto.Message{
				DocumentMessage: &waProto.DocumentMessage{Caption: proto.String(want)},
			},
		},
	}); got != want {
		t.Fatalf("documentWithCaption: got %q", got)
	}
	if got := extractTextContent(&waProto.Message{Conversation: proto.String("plain")}); got != "plain" {
		t.Fatalf("conversation: got %q", got)
	}
	if got := extractTextContent(&waProto.Message{
		ExtendedTextMessage: &waProto.ExtendedTextMessage{Text: proto.String("extended")},
	}); got != "extended" {
		t.Fatalf("extended: got %q", got)
	}
	if got := extractTextContent(&waProto.Message{ImageMessage: &waProto.ImageMessage{}}); got != "" {
		t.Fatalf("image without caption: got %q", got)
	}
}
