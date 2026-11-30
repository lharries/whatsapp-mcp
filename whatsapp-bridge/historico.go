package main

// Histórico que o celular manda ao parear (events.HistorySync): autor certo em grupo (PR 397) e
// mensagem desembrulhada (PR 350), pelo mesmo ParseWebMessage que o whatsmeow usa.

import (
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// eventoDoHistorico transforma a mensagem do histórico num events.Message como o ao vivo:
// desembrulhada e com o remetente certo. Em grupo o autor vem de WebMessageInfo.Participant e,
// sem ele, de Key.Participant (antes só o 2º era lido, e o grupo virava o autor).
// chat = a conversa como é gravada (individual por LID já trocada pelo telefone, se conhecido).
// Devolve também o remetente no formato gravado (o mesmo do handleMessage).
func eventoDoHistorico(client *whatsmeow.Client, chat types.JID, webMsg *waWeb.WebMessageInfo) (*events.Message, string) {
	evt, err := client.ParseWebMessage(chat, webMsg)
	if err != nil {
		// Sem autor nenhum (grupo sem participant) ou sem sessão: monta à mão, como antes
		evt = &events.Message{RawMessage: webMsg.GetMessage(), SourceWebMsg: webMsg}
		evt.Info.Chat = chat
		evt.Info.IsGroup = chat.Server == types.GroupServer
		evt.Info.IsFromMe = webMsg.GetKey().GetFromMe()
		evt.Info.Timestamp = time.Unix(int64(webMsg.GetMessageTimestamp()), 0)
	}
	// O ParseWebMessage troca a edição pelo texto novo com o id da original. Volta à forma ao
	// vivo (ProtocolMessage com o id do próprio evento), para a edição passar pela conferência
	// de autor em vez de virar um upsert comum.
	evt.Info.ID = webMsg.GetKey().GetID()
	evt.UnwrapRaw()
	return evt, remetenteDoHistorico(client, evt, chat)
}

// remetenteDoHistorico: minha = o meu número (como o histórico sempre gravou); de outro = o
// telefone quando o mapa LID→telefone é conhecido, senão "<lid>@lid" (remetenteGravado).
// Sem autor nenhum, a própria conversa (em grupo é o erro antigo, que o upsert deixa corrigir).
func remetenteDoHistorico(client *whatsmeow.Client, evt *events.Message, chat types.JID) string {
	if evt.Info.IsFromMe {
		if client != nil && client.Store != nil && client.Store.ID != nil {
			return client.Store.ID.User
		}
		return ""
	}
	if evt.Info.Sender.IsEmpty() {
		return remetenteGravado(chat)
	}
	return remetenteGravado(resolvePN(client, evt.Info.Sender.ToNonAD(), evt.Info.SenderAlt))
}

// reacoesDoHistorico grava as reações que o histórico traz dentro da própria mensagem
// (WebMessageInfo.Reactions). Reação sem autor conhecido (grupo sem participant) é pulada.
func reacoesDoHistorico(client *whatsmeow.Client, store *MessageStore, chat types.JID, chatJID string, webMsg *waWeb.WebMessageInfo) {
	alvo := webMsg.GetKey().GetID()
	if alvo == "" {
		return
	}
	for _, r := range webMsg.GetReactions() {
		var quem string
		switch {
		case r.GetKey().GetFromMe():
			if client.Store.ID == nil {
				continue
			}
			quem = client.Store.ID.User
		case r.GetKey().GetParticipant() != "":
			p, err := types.ParseJID(r.GetKey().GetParticipant())
			if err != nil {
				continue
			}
			quem = remetenteGravado(resolvePN(client, p.ToNonAD(), types.EmptyJID))
		case chat.Server != types.GroupServer:
			quem = remetenteGravado(chat) // conversa individual: o outro lado
		default:
			continue
		}
		quando := time.Unix(int64(webMsg.GetMessageTimestamp()), 0)
		if ms := r.GetSenderTimestampMS(); ms > 0 {
			quando = time.UnixMilli(ms)
		}
		if err := store.GravarReacao(alvo, chatJID, quem, r.GetText(), quando); err != nil {
			fmt.Printf("Failed to store history reaction: %v\n", err)
		}
	}
}
