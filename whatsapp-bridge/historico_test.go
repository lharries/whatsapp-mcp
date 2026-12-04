package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func webMsg(chat, id string, fromMe bool, keyParticipant, participant string, msg *waE2E.Message) *waWeb.WebMessageInfo {
	w := &waWeb.WebMessageInfo{
		Key: &waCommon.MessageKey{
			RemoteJID: proto.String(chat),
			FromMe:    proto.Bool(fromMe),
			ID:        proto.String(id),
		},
		Message:          msg,
		MessageTimestamp: proto.Uint64(1700000000),
	}
	if keyParticipant != "" {
		w.Key.Participant = proto.String(keyParticipant)
	}
	if participant != "" {
		w.Participant = proto.String(participant)
	}
	return w
}

func texto(s string) *waE2E.Message { return &waE2E.Message{Conversation: proto.String(s)} }

// O autor em grupo vem de WebMessageInfo.Participant e, sem ele, de Key.Participant; LID com
// telefone conhecido vira o telefone; sem autor nenhum fica o grupo (o erro antigo).
func TestRemetenteDoHistorico(t *testing.T) {
	client := clienteDeTeste(t)
	grupo, _ := types.ParseJID(grupoTeste)
	individual := types.NewJID(outroFone, types.DefaultUserServer)
	casos := []struct {
		nome string
		chat types.JID
		w    *waWeb.WebMessageInfo
		quer string
	}{
		{"grupo, Participant de fora da key", grupo, webMsg(grupoTeste, "A1", false, "", autorFone+"@s.whatsapp.net", texto("x")), autorFone},
		{"grupo, só Key.Participant", grupo, webMsg(grupoTeste, "A2", false, outroFone+"@s.whatsapp.net", "", texto("x")), outroFone},
		{"grupo, Participant ganha da key", grupo, webMsg(grupoTeste, "A3", false, outroFone+"@s.whatsapp.net", autorFone+"@s.whatsapp.net", texto("x")), autorFone},
		{"grupo, LID com telefone", grupo, webMsg(grupoTeste, "A4", false, "", autorLID+"@lid", texto("x")), autorLIDFon},
		{"grupo, LID sem telefone", grupo, webMsg(grupoTeste, "A5", false, "", semMapaLID+"@lid", texto("x")), semMapaLID + "@lid"},
		{"grupo, sem autor nenhum", grupo, webMsg(grupoTeste, "A6", false, "", "", texto("x")), grupoUser},
		{"grupo, minha", grupo, webMsg(grupoTeste, "A7", true, "", "", texto("x")), euTelefone},
		{"individual, do outro", individual, webMsg(individual.String(), "A8", false, "", "", texto("x")), outroFone},
		{"individual, minha", individual, webMsg(individual.String(), "A9", true, "", "", texto("x")), euTelefone},
	}
	for _, c := range casos {
		t.Run(c.nome, func(t *testing.T) {
			evt, sender := eventoDoHistorico(client, c.chat, c.w)
			if sender != c.quer {
				t.Fatalf("remetente = %q, quer %q", sender, c.quer)
			}
			if evt.Info.ID != c.w.GetKey().GetID() {
				t.Fatalf("id = %q", evt.Info.ID)
			}
		})
	}
}

// Ephemeral, viewOnce (v1/v2/ext), documentWithCaption e deviceSent saem desembrulhados no
// histórico: texto e mídia não se perdem mais.
func TestDesembrulhoNoHistorico(t *testing.T) {
	client := clienteDeTeste(t)
	chat := types.NewJID(outroFone, types.DefaultUserServer)
	img := &waE2E.ImageMessage{Caption: proto.String("legenda"), URL: proto.String("https://mmg.whatsapp.net/v/x.enc?a=1"),
		MediaKey: []byte{1}, FileSHA256: []byte{2}, FileEncSHA256: []byte{3}, FileLength: proto.Uint64(10)}
	doc := &waE2E.DocumentMessage{Caption: proto.String("leia"), FileName: proto.String("contrato.pdf"), URL: proto.String("https://mmg.whatsapp.net/v/d.enc")}
	casos := []struct {
		nome      string
		msg       *waE2E.Message
		texto     string
		tipoMidia string
		arquivo   string
	}{
		{"ephemeral", &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
			ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("some em 7 dias")}}}}, "some em 7 dias", "", ""},
		{"viewOnce", &waE2E.Message{ViewOnceMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{ImageMessage: img}}}, "legenda", "image", ""},
		{"viewOnceV2", &waE2E.Message{ViewOnceMessageV2: &waE2E.FutureProofMessage{Message: &waE2E.Message{ImageMessage: img}}}, "legenda", "image", ""},
		{"viewOnceV2Extension", &waE2E.Message{ViewOnceMessageV2Extension: &waE2E.FutureProofMessage{Message: &waE2E.Message{ImageMessage: img}}}, "legenda", "image", ""},
		{"documentWithCaption", &waE2E.Message{DocumentWithCaptionMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{DocumentMessage: doc}}}, "leia", "document", "contrato.pdf"},
		{"ephemeral com viewOnce dentro", &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
			ViewOnceMessageV2: &waE2E.FutureProofMessage{Message: &waE2E.Message{ImageMessage: img}}}}}, "legenda", "image", ""},
		{"deviceSent", &waE2E.Message{DeviceSentMessage: &waE2E.DeviceSentMessage{DestinationJID: proto.String(chat.String()), Message: texto("do outro aparelho")}}, "do outro aparelho", "", ""},
	}
	for _, c := range casos {
		t.Run(c.nome, func(t *testing.T) {
			evt, _ := eventoDoHistorico(client, chat, webMsg(chat.String(), "D1", false, "", "", c.msg))
			if got := extractTextContent(evt.Message); got != c.texto {
				t.Fatalf("texto = %q, quer %q", got, c.texto)
			}
			tipo, arquivo, url, _, _, _, _ := extractMediaInfo(evt.Message, time.Unix(1700000000, 0))
			if tipo != c.tipoMidia {
				t.Fatalf("mídia = %q, quer %q", tipo, c.tipoMidia)
			}
			if c.arquivo != "" && arquivo != c.arquivo {
				t.Fatalf("arquivo = %q, quer %q", arquivo, c.arquivo)
			}
			if c.tipoMidia != "" && url == "" {
				t.Fatal("url da mídia perdida")
			}
			// E as funções de extração desembrulham sozinhas (caminho sem ParseWebMessage)
			if got := extractTextContent(c.msg); got != c.texto {
				t.Fatalf("extractTextContent direto = %q, quer %q", got, c.texto)
			}
		})
	}
}

// Ponta a ponta: o histórico grava o autor certo, corrige a linha antiga com o grupo como
// remetente, aplica a edição só do autor e guarda as reações, sem criar linha para elas.
func TestHandleHistorySyncGrupo(t *testing.T) {
	client := clienteDeTeste(t)
	s := storeDeTeste(t)
	// Linha antiga, gravada pela ponte velha com o grupo como autor
	gravar(t, s, "M1", grupoTeste, grupoUser, "texto antigo", false)
	// Mensagem de outro autor que alguém tenta editar
	gravar(t, s, "M3", grupoTeste, outroFone, "original do outro", false)

	m1 := webMsg(grupoTeste, "M1", false, "", autorFone+"@s.whatsapp.net", texto("texto antigo"))
	m1.MessageTimestamp = proto.Uint64(1700000300)
	m1.Reactions = []*waWeb.Reaction{
		{Key: &waCommon.MessageKey{RemoteJID: proto.String(grupoTeste), Participant: proto.String(outroFone + "@s.whatsapp.net"), ID: proto.String("R1")},
			Text: proto.String("👍"), SenderTimestampMS: proto.Int64(1700000400000)},
	}
	m2 := webMsg(grupoTeste, "M2", false, "", autorLID+"@lid", &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: texto("temporária")}})
	m2.MessageTimestamp = proto.Uint64(1700000200)
	// Edição de M3 feita por quem não é o autor: ignorada
	edicao := webMsg(grupoTeste, "E1", false, "", autorFone+"@s.whatsapp.net", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("M3")}, EditedMessage: texto("invasão")}})
	edicao.MessageTimestamp = proto.Uint64(1700000100)

	hs := &events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_RECENT.Enum(),
		Conversations: []*waHistorySync.Conversation{{
			ID:       proto.String(grupoTeste),
			Name:     proto.String("Grupo de teste"),
			Messages: []*waHistorySync.HistorySyncMsg{{Message: m1}, {Message: m2}, {Message: edicao}},
		}},
	}}
	handleHistorySync(client, s, hs, waLog.Noop)

	if l, _ := lerLinha(t, s, "M1", grupoTeste); l.sender != autorFone {
		t.Fatalf("M1: remetente = %q, quer %q (corrigido)", l.sender, autorFone)
	}
	if l, ok := lerLinha(t, s, "M2", grupoTeste); !ok || l.sender != autorLIDFon || l.content != "temporária" {
		t.Fatalf("M2 = %+v (gravada %v)", l, ok)
	}
	if l, _ := lerLinha(t, s, "M3", grupoTeste); l.content != "original do outro" || l.editada {
		t.Fatalf("M3 editada por quem não é o autor: %+v", l)
	}
	if _, ok := lerLinha(t, s, "E1", grupoTeste); ok {
		t.Fatal("a edição virou linha nova")
	}
	var emoji string
	if err := s.db.QueryRow("SELECT emoji FROM reactions WHERE message_id = 'M1' AND chat_jid = ? AND sender = ?", grupoTeste, outroFone).Scan(&emoji); err != nil || emoji != "👍" {
		t.Fatalf("reação do histórico: %q, %v", emoji, err)
	}
}

// Ao vivo: reação e edição não fazem a conversa subir na lista nem criam linha.
func TestHandleMessageEspecialNaoSobeConversa(t *testing.T) {
	client := clienteDeTeste(t)
	s := storeDeTeste(t)
	gravar(t, s, "O1", grupoTeste, autorFone, "oi", false)
	var antes time.Time
	s.db.QueryRow("SELECT last_message_time FROM chats WHERE jid = ?", grupoTeste).Scan(&antes)

	grupo, _ := types.ParseJID(grupoTeste)
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: grupo, IsGroup: true,
		Sender: types.NewJID(outroFone, types.DefaultUserServer)}, ID: "R9", Timestamp: time.Unix(5000, 0)}
	reacao := &events.Message{Info: info, Message: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key: &waCommon.MessageKey{ID: proto.String("O1")}, Text: proto.String("❤️")}}}
	handleMessage(client, s, reacao, waLog.Noop)

	info.ID = "E9"
	info.Sender = types.NewJID(autorFone, types.DefaultUserServer)
	edicao := &events.Message{Info: info, RawMessage: client.BuildEdit(grupo, "O1", texto("oi, corrigido"))}
	edicao.UnwrapRaw()
	handleMessage(client, s, edicao, waLog.Noop)

	var depois time.Time
	s.db.QueryRow("SELECT last_message_time FROM chats WHERE jid = ?", grupoTeste).Scan(&depois)
	if !depois.Equal(antes) {
		t.Fatalf("conversa subiu: %v -> %v", antes, depois)
	}
	var n int
	s.db.QueryRow("SELECT COUNT(*) FROM messages").Scan(&n)
	if n != 1 {
		t.Fatalf("%d linhas em messages, quer 1", n)
	}
	if l, _ := lerLinha(t, s, "O1", grupoTeste); l.content != "oi, corrigido" || !l.editada {
		t.Fatalf("edição do autor não aplicada: %+v", l)
	}
	var emoji string
	s.db.QueryRow("SELECT emoji FROM reactions WHERE message_id = 'O1'").Scan(&emoji)
	if emoji != "❤️" {
		t.Fatalf("reação = %q", emoji)
	}
}
