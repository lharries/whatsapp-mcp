package main

// Responder citando (PR 277, contrato §2): /api/send com reply_to_message_id monta o ContextInfo
// da mensagem citada, achada no messages.db.

import (
	"database/sql"
	"errors"
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// errCitadaNaoEncontrada vira 400 no /api/send (texto do contrato).
var errCitadaNaoEncontrada = errors.New("mensagem citada não encontrada")

// citada: o que a ponte guarda da mensagem citada.
type citada struct {
	id, chatJID, remetente, conteudo, tipoMidia string
	minha                                       bool
}

// acharCitada procura o id SÓ nas conversas dadas, na ordem (o destinatário em telefone e em LID).
// Nunca busca só pelo id: citar uma mensagem de outra conversa mandaria o texto dela a quem não
// estava lá (um modelo induzido por mensagem recebida conseguiria vazar uma conversa para outra).
func (store *MessageStore) acharCitada(id string, chats []string) (citada, error) {
	if id == "" {
		return citada{}, errCitadaNaoEncontrada
	}
	ler := func(rows *sql.Rows) ([]citada, error) {
		defer rows.Close()
		var achadas []citada
		for rows.Next() {
			var c citada
			var remetente, conteudo, tipo sql.NullString
			var minha sql.NullBool
			if err := rows.Scan(&c.id, &c.chatJID, &remetente, &conteudo, &tipo, &minha); err != nil {
				return nil, err
			}
			c.remetente, c.conteudo, c.tipoMidia, c.minha = remetente.String, conteudo.String, tipo.String, minha.Valid && minha.Bool
			achadas = append(achadas, c)
		}
		return achadas, rows.Err()
	}
	const colunas = "SELECT id, chat_jid, sender, content, media_type, is_from_me FROM messages"
	for _, chat := range chats {
		if chat == "" {
			continue
		}
		rows, err := store.db.Query(colunas+" WHERE id = ? AND chat_jid = ? LIMIT 1", id, chat)
		if err != nil {
			return citada{}, err
		}
		achadas, err := ler(rows)
		if err != nil {
			return citada{}, err
		}
		if len(achadas) == 1 {
			return achadas[0], nil
		}
	}
	return citada{}, errCitadaNaoEncontrada
}

// jidDoRemetente: o remetente gravado como JID. Telefone ("5511...") vira @s.whatsapp.net,
// "<lid>@lid" fica, e mais de 15 dígitos sem "@" é LID gravado sem o sufixo (como no reenvio).
func jidDoRemetente(remetente string) types.JID {
	if remetente == "" {
		return types.EmptyJID
	}
	if strings.Contains(remetente, "@") {
		j, err := types.ParseJID(remetente)
		if err != nil {
			return types.EmptyJID
		}
		return j.ToNonAD()
	}
	if len(remetente) > 15 {
		return types.NewJID(remetente, types.HiddenUserServer)
	}
	return types.NewJID(remetente, types.DefaultUserServer)
}

// contextoDaCitacao monta o ContextInfo: id da citada, quem escreveu (eu, se é minha) e o texto
// dela (mídia sem legenda vai como "[tipo]", para o balão citado não sair vazio).
func contextoDaCitacao(c citada, eu types.JID) *waE2E.ContextInfo {
	participante := jidDoRemetente(c.remetente)
	if c.minha && !eu.IsEmpty() {
		participante = eu.ToNonAD()
	}
	texto := c.conteudo
	if texto == "" && c.tipoMidia != "" {
		texto = "[" + c.tipoMidia + "]"
	}
	ctx := &waE2E.ContextInfo{
		StanzaID:      proto.String(c.id),
		QuotedMessage: &waE2E.Message{Conversation: proto.String(texto)},
	}
	if !participante.IsEmpty() {
		ctx.Participant = proto.String(participante.String())
	}
	return ctx
}

// citarEm põe o ContextInfo na mensagem a enviar: texto vira ExtendedTextMessage (Conversation
// não tem ContextInfo); mídia leva na própria mensagem (legenda incluída).
func citarEm(msg *waE2E.Message, ctx *waE2E.ContextInfo) {
	if ctx == nil || msg == nil {
		return
	}
	switch {
	case msg.ImageMessage != nil:
		msg.ImageMessage.ContextInfo = ctx
	case msg.VideoMessage != nil:
		msg.VideoMessage.ContextInfo = ctx
	case msg.AudioMessage != nil:
		msg.AudioMessage.ContextInfo = ctx
	case msg.DocumentMessage != nil:
		msg.DocumentMessage.ContextInfo = ctx
	case msg.ExtendedTextMessage != nil:
		msg.ExtendedTextMessage.ContextInfo = ctx
	case msg.Conversation != nil:
		msg.ExtendedTextMessage = &waE2E.ExtendedTextMessage{Text: msg.Conversation, ContextInfo: ctx}
		msg.Conversation = nil
	}
}
