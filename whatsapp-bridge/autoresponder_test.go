package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestExtractContextInfo(t *testing.T) {
	msg := &waProto.Message{
		ExtendedTextMessage: &waProto.ExtendedTextMessage{
			Text: proto.String("Olá @pedro"),
			ContextInfo: &waProto.ContextInfo{
				StanzaID:     proto.String("MSG123"),
				Participant:  proto.String("5561992393717@s.whatsapp.net"),
				MentionedJID: []string{"5561992393717@s.whatsapp.net"},
			},
		},
	}

	stanzaID, participant, mentioned := extractContextInfo(msg)
	if stanzaID != "MSG123" || participant != "5561992393717@s.whatsapp.net" {
		t.Fatalf("unexpected context info: stanza=%q participant=%q", stanzaID, participant)
	}
	if len(mentioned) != 1 || mentioned[0] != "5561992393717@s.whatsapp.net" {
		t.Fatalf("unexpected mentioned JIDs: %v", mentioned)
	}
}

func TestSameWhatsAppUser(t *testing.T) {
	withDevice := types.JID{User: "5561992393717", Device: 12, Server: types.DefaultUserServer}
	withoutDevice := types.JID{User: "5561992393717", Server: types.DefaultUserServer}
	other := types.JID{User: "5511999999999", Server: types.DefaultUserServer}

	if !sameWhatsAppUser(withDevice, withoutDevice) {
		t.Fatal("esperava correspondência ignorando Device")
	}
	if sameWhatsAppUser(withDevice, other) {
		t.Fatal("não esperava correspondência entre usuários diferentes")
	}
}

func TestCompileCollectiveMentionRegexes(t *testing.T) {
	regexes := compileCollectiveMentionRegexes([]string{"@todos", "@all"})
	match := func(text string) bool {
		for _, re := range regexes {
			if re.MatchString(text) {
				return true
			}
		}
		return false
	}

	if !match("Pessoal @todos vejam isso") {
		t.Fatal("esperava match para @todos")
	}
	if !match("@ALL atenção") {
		t.Fatal("esperava match para @ALL")
	}
	if match("email@todos.com") {
		t.Fatal("não esperava match dentro de endereço de e-mail")
	}
}

func TestBuildAgentCommandPresets(t *testing.T) {
	dirs := []string{"/tmp/vault"}

	bin, args, err := buildAgentCommand(AutoResponderConfig{Agent: "claude", Model: "sonnet"}, "oi", dirs)
	if err != nil {
		t.Fatalf("claude error: %v", err)
	}
	wantClaude := []string{"-p", "oi", "--dangerously-skip-permissions", "--model", "sonnet", "--add-dir", "/tmp/vault"}
	if bin != "claude" || !reflect.DeepEqual(args, wantClaude) {
		t.Fatalf("claude got (%s, %v), want (%s, %v)", bin, args, "claude", wantClaude)
	}

	bin, args, err = buildAgentCommand(AutoResponderConfig{Agent: "codex"}, "oi", dirs)
	if err != nil {
		t.Fatalf("codex error: %v", err)
	}
	wantCodex := []string{"exec", "--full-auto", "--add-dir", "/tmp/vault", "oi"}
	if bin != "codex" || !reflect.DeepEqual(args, wantCodex) {
		t.Fatalf("codex got (%s, %v), want (%s, %v)", bin, args, "codex", wantCodex)
	}

	bin, args, err = buildAgentCommand(AutoResponderConfig{Agent: "opencode", Model: "gpt-5"}, "oi", nil)
	if err != nil {
		t.Fatalf("opencode error: %v", err)
	}
	wantOC := []string{"run", "--model", "gpt-5", "oi"}
	if bin != "opencode" || !reflect.DeepEqual(args, wantOC) {
		t.Fatalf("opencode got (%s, %v), want (%s, %v)", bin, args, "opencode", wantOC)
	}

	bin, args, err = buildAgentCommand(AutoResponderConfig{
		Agent:     "custom",
		AgentBin:  "/usr/local/bin/my-agent",
		AgentArgs: []string{"--ask", "{{PROMPT}}"},
	}, "olá", nil)
	if err != nil {
		t.Fatalf("custom error: %v", err)
	}
	if bin != "/usr/local/bin/my-agent" || !reflect.DeepEqual(args, []string{"--ask", "olá"}) {
		t.Fatalf("custom got (%s, %v)", bin, args)
	}
}

func TestRenderPromptWithContextAndOverride(t *testing.T) {
	tmpDir := t.TempDir()
	agentsPath := filepath.Join(tmpDir, "AGENTS.md")
	if err := os.WriteFile(agentsPath, []byte("Tom informal"), 0644); err != nil {
		t.Fatal(err)
	}
	promptPath := filepath.Join(tmpDir, "custom.md")
	if err := os.WriteFile(promptPath, []byte("Chat={{CHAT_JID}} Sender={{SENDER}}"), 0644); err != nil {
		t.Fatal(err)
	}

	r := &AutoResponder{
		configDir: tmpDir,
		cfg: AutoResponderConfig{
			ContextFiles:        []string{"AGENTS.md"},
			KnowledgeDirs:       []string{"./kb"},
			MaxContextFileBytes: 1024,
			ChatOverrides: map[string]ChatOverride{
				"123@g.us": {
					PromptFile: "custom.md",
				},
			},
		},
	}

	rendered, dirs := r.renderPrompt("123@g.us", "MSG1", "5561999", "DM", false)
	if !strings.Contains(rendered, "Chat=123@g.us Sender=5561999") {
		t.Fatalf("override de prompt não aplicado: %q", rendered)
	}
	if !strings.Contains(rendered, "Tom informal") {
		t.Fatalf("context_file não injetado no prompt: %q", rendered)
	}
	wantDir := filepath.Join(tmpDir, "kb")
	if len(dirs) != 1 || dirs[0] != wantDir {
		t.Fatalf("knowledgeDirs got %v, want [%s]", dirs, wantDir)
	}
}

func TestTypingDelayFor(t *testing.T) {
	r := &AutoResponder{
		cfg: AutoResponderConfig{TypingSeconds: 1.5},
		inFlight: map[string]bool{
			"5561992393717@s.whatsapp.net": true,
		},
	}

	if d := r.TypingDelayFor("5561992393717"); d != 1500*time.Millisecond {
		t.Fatalf("esperava 1.5s para número normalizado, obteve %v", d)
	}
	if d := r.TypingDelayFor("5561992393717:12@s.whatsapp.net"); d != 1500*time.Millisecond {
		t.Fatalf("esperava 1.5s para JID com device, obteve %v", d)
	}
	if d := r.TypingDelayFor("5511999999999@s.whatsapp.net"); d != 0 {
		t.Fatalf("esperava 0 para chat fora de inFlight, obteve %v", d)
	}
}
