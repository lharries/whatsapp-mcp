package main

// "Apagar para todos" (16/12/2026, pedido do Fernando): POST /api/revoke com {chat_jid, message_id}.
// Só apaga mensagem que ESTA conta enviou (is_from_me=1 no arquivo): nunca a de outra pessoa, nem
// como admin de grupo. O WhatsApp aceita o apagar até ~2 dias depois do envio; depois disso o
// pedido sai, mas os aparelhos ignoram. Respeita o envio.conf: com "nenhum", nada sai.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

type RevokeRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
}

func handlerRevogar(client *whatsmeow.Client, messageStore *MessageStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		responder := func(status int, ok bool, msg string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]any{"success": ok, "message": msg})
		}
		if modoDeEnvio() == "nenhum" {
			responder(http.StatusForbidden, false, "Envio desligado (somente leitura). Libere em envio.conf.")
			return
		}
		if r.Method != http.MethodPost {
			responder(http.StatusMethodNotAllowed, false, "Method not allowed")
			return
		}
		var req RevokeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChatJID == "" || req.MessageID == "" {
			responder(http.StatusBadRequest, false, "chat_jid e message_id são obrigatórios")
			return
		}
		var deMim bool
		err := messageStore.db.QueryRow("SELECT is_from_me FROM messages WHERE id = ? AND chat_jid = ?", req.MessageID, req.ChatJID).Scan(&deMim)
		if errors.Is(err, sql.ErrNoRows) {
			responder(http.StatusNotFound, false, "Mensagem não encontrada no arquivo da ponte")
			return
		}
		if err != nil {
			responder(http.StatusInternalServerError, false, "Erro ao ler o arquivo: "+err.Error())
			return
		}
		if !deMim {
			responder(http.StatusForbidden, false, "Só dá para apagar mensagem enviada por esta conta")
			return
		}
		chat, err := types.ParseJID(req.ChatJID)
		if err != nil {
			responder(http.StatusBadRequest, false, "chat_jid inválido")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := client.SendMessage(ctx, chat, client.BuildRevoke(chat, types.EmptyJID, types.MessageID(req.MessageID))); err != nil {
			fmt.Printf("Apagar para todos falhou: %s\n", limpo(err.Error()))
			responder(http.StatusBadGateway, false, "O WhatsApp recusou: "+err.Error())
			return
		}
		if err := messageStore.MarcarApagada(req.MessageID, req.ChatJID, time.Now()); err != nil {
			fmt.Printf("Apagada no WhatsApp, mas não marcada no arquivo: %s\n", limpo(err.Error()))
		}
		fmt.Printf("Apagada para todos: %s em %s\n", req.MessageID, req.ChatJID)
		responder(http.StatusOK, true, "Apagada para todos")
	}
}
