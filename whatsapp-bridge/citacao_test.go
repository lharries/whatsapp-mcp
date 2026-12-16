package main

import (
	"errors"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestContextoDaCitacao(t *testing.T) {
	eu := types.NewJID(euTelefone, types.DefaultUserServer)
	casos := []struct {
		nome      string
		c         citada
		quemQuer  string
		textoQuer string
	}{
		{"de outro, telefone", citada{id: "Q1", remetente: autorFone, conteudo: "oi"}, autorFone + "@s.whatsapp.net", "oi"},
		{"minha", citada{id: "Q2", remetente: euTelefone, conteudo: "eu disse", minha: true}, euTelefone + "@s.whatsapp.net", "eu disse"},
		{"LID gravado com sufixo", citada{id: "Q3", remetente: semMapaLID + "@lid", conteudo: "x"}, semMapaLID + "@lid", "x"},
		{"LID gravado sem sufixo", citada{id: "Q4", remetente: "1234567890123456", conteudo: "x"}, "1234567890123456@lid", "x"},
		{"mídia sem legenda", citada{id: "Q5", remetente: autorFone, tipoMidia: "image"}, autorFone + "@s.whatsapp.net", "[image]"},
	}
	for _, c := range casos {
		t.Run(c.nome, func(t *testing.T) {
			ctx := contextoDaCitacao(c.c, eu)
			if ctx.GetStanzaID() != c.c.id || ctx.GetParticipant() != c.quemQuer || ctx.GetQuotedMessage().GetConversation() != c.textoQuer {
				t.Fatalf("ContextInfo = id %q, participante %q, texto %q", ctx.GetStanzaID(), ctx.GetParticipant(), ctx.GetQuotedMessage().GetConversation())
			}
		})
	}
}

func TestCitarEm(t *testing.T) {
	ctx := &waE2E.ContextInfo{StanzaID: proto.String("Q")}
	m := &waE2E.Message{Conversation: proto.String("resposta")}
	citarEm(m, ctx)
	if m.Conversation != nil || m.GetExtendedTextMessage().GetText() != "resposta" || m.GetExtendedTextMessage().GetContextInfo().GetStanzaID() != "Q" {
		t.Fatalf("texto citando: %v", m)
	}
	if extractTextContent(m) != "resposta" {
		t.Fatal("o texto enviado não seria gravado")
	}
	img := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("legenda")}}
	citarEm(img, ctx)
	if img.GetImageMessage().GetContextInfo().GetStanzaID() != "Q" {
		t.Fatal("legenda de imagem sem citação")
	}
	doc := &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{}}
	citarEm(doc, ctx)
	if doc.GetDocumentMessage().GetContextInfo().GetStanzaID() != "Q" {
		t.Fatal("documento sem citação")
	}
	semCitacao := &waE2E.Message{Conversation: proto.String("x")}
	citarEm(semCitacao, nil)
	if semCitacao.GetConversation() != "x" || semCitacao.ExtendedTextMessage != nil {
		t.Fatal("sem citação a mensagem mudou")
	}
}

func TestAcharCitada(t *testing.T) {
	s := storeDeTeste(t)
	fone := autorFone + "@s.whatsapp.net"
	lid := autorLID + "@lid"
	gravar(t, s, "C1", fone, autorFone, "no telefone", false)
	gravar(t, s, "C2", lid, autorLID+"@lid", "no lid", false)
	gravar(t, s, "C3", grupoTeste, outroFone, "no grupo", false)
	gravar(t, s, "DUP", fone, autorFone, "a", false)
	gravar(t, s, "DUP", grupoTeste, outroFone, "b", false)

	casos := []struct {
		nome, id string
		chats    []string
		quer     string // conteúdo; "" = não encontrada
	}{
		{"na conversa", "C1", []string{fone}, "no telefone"},
		{"na outra forma da conversa", "C2", []string{fone, lid}, "no lid"},
		{"de outra conversa não vale", "C3", []string{fone}, ""},
		{"id repetido acha na conversa", "DUP", []string{grupoTeste}, "b"},
		{"id repetido fora da conversa = ambíguo", "DUP", []string{"outra@s.whatsapp.net"}, ""},
		{"não existe", "NADA", []string{fone}, ""},
		{"id vazio", "", []string{fone}, ""},
	}
	for _, c := range casos {
		t.Run(c.nome, func(t *testing.T) {
			got, err := s.acharCitada(c.id, c.chats)
			if c.quer == "" {
				if !errors.Is(err, errCitadaNaoEncontrada) {
					t.Fatalf("quer não encontrada, veio %+v, %v", got, err)
				}
				return
			}
			if err != nil || got.conteudo != c.quer {
				t.Fatalf("veio %+v, %v", got, err)
			}
		})
	}
}
