package main

// Ajudas dos testes: banco de mensagens e cliente do whatsmeow em pasta temporária. Nada aqui
// toca em store/ (sessão e conversas reais) nem conecta ao WhatsApp.

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
	grupoTeste  = "120363000000000001@g.us"
	grupoUser   = "120363000000000001"
	euTelefone  = "5511900000000"
	euLID       = "900000000000001"
	autorFone   = "5511988887777"
	autorLID    = "777000000000001" // tem telefone no mapa
	autorLIDFon = "5511977777777"   // o telefone dele
	semMapaLID  = "888000000000001" // LID sem telefone conhecido
	outroFone   = "5511966665555"   // outro participante
)

func storeDeTeste(t *testing.T) *MessageStore {
	t.Helper()
	s, err := abrirMessageStore(filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatalf("abrir banco: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// clienteDeTeste: cliente com sessão falsa (meu número e LID) e um mapa LID -> telefone. Não conecta.
func clienteDeTeste(t *testing.T) *whatsmeow.Client {
	t.Helper()
	ctx := context.Background()
	container, err := sqlstore.New(ctx, "sqlite3", "file:"+filepath.Join(t.TempDir(), "whatsapp.db")+"?_foreign_keys=on", waLog.Noop)
	if err != nil {
		t.Fatalf("sqlstore: %v", err)
	}
	t.Cleanup(func() { container.Close() })
	device := container.NewDevice()
	eu := types.NewJID(euTelefone, types.DefaultUserServer)
	device.ID = &eu
	device.LID = types.NewJID(euLID, types.HiddenUserServer)
	// Assinaturas falsas só com o tamanho que o esquema do whatsmeow confere
	device.Account = &waAdv.ADVSignedDeviceIdentity{Details: []byte{0}, AccountSignature: make([]byte, 64),
		AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err := container.PutDevice(ctx, device); err != nil {
		t.Fatalf("device: %v", err)
	}
	if err := device.LIDs.PutLIDMapping(ctx, types.NewJID(autorLID, types.HiddenUserServer), types.NewJID(autorLIDFon, types.DefaultUserServer)); err != nil {
		t.Fatalf("mapa LID: %v", err)
	}
	client := whatsmeow.NewClient(device, waLog.Noop)
	return client
}

// linhaDe lê uma mensagem gravada.
type linha struct {
	sender, content  string
	editada, apagada bool
}

func lerLinha(t *testing.T, s *MessageStore, id, chat string) (linha, bool) {
	t.Helper()
	var l linha
	var editedAt, deletedAt *time.Time
	err := s.db.QueryRow("SELECT sender, content, edited_at, deleted_at FROM messages WHERE id = ? AND chat_jid = ?", id, chat).
		Scan(&l.sender, &l.content, &editedAt, &deletedAt)
	if err != nil {
		return linha{}, false
	}
	l.editada, l.apagada = editedAt != nil, deletedAt != nil
	return l, true
}

func gravar(t *testing.T, s *MessageStore, id, chat, sender, content string, minha bool) {
	t.Helper()
	if err := s.StoreChat(chat, "Conversa", time.Unix(1000, 0)); err != nil {
		t.Fatal(err)
	}
	if err := s.StoreMessage(id, chat, sender, content, time.Unix(1000, 0), minha, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
}
