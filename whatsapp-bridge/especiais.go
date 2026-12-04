package main

// Mensagens que não são texto nem mídia comum: reação, edição, apagada (revoke), voto de enquete,
// e as que viram uma linha de texto (enquete, localização, contato, figurinha).
// Esquema (contrato com o lado Python): messages.edited_at, messages.deleted_at e a tabela
// reactions. O Python funciona sem eles (a ponte antiga não os cria).

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
)

// migrarEsquema acrescenta o que a ponte nova grava, sem mexer no que já existe: ALTER só se a
// coluna não existe e CREATE TABLE IF NOT EXISTS. Rodar de novo não muda nada.
func migrarEsquema(db *sql.DB) error {
	colunas := map[string]bool{}
	rows, err := db.Query("PRAGMA table_info(messages)")
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid, notnull, pk int
		var nome, tipo string
		var padrao sql.NullString
		if err := rows.Scan(&cid, &nome, &tipo, &notnull, &padrao, &pk); err != nil {
			rows.Close()
			return err
		}
		colunas[strings.ToLower(nome)] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range []string{"edited_at", "deleted_at"} {
		if !colunas[c] {
			if _, err := db.Exec("ALTER TABLE messages ADD COLUMN " + c + " TIMESTAMP NULL"); err != nil {
				return fmt.Errorf("coluna %s: %v", c, err)
			}
		}
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS reactions (
		message_id TEXT,
		chat_jid TEXT,
		sender TEXT,
		emoji TEXT,
		timestamp TIMESTAMP,
		PRIMARY KEY (message_id, chat_jid, sender)
	)`)
	return err
}

// desembrulhar tira os envelopes (deviceSent, ephemeral, viewOnce v1/v2/ext, documentWithCaption,
// editedMessage...) pela mesma regra do whatsmeow ao vivo (UnwrapRaw). Ao vivo e no histórico pelo
// ParseWebMessage a mensagem já chega assim; isto cobre o resto (histórico sem remetente, envio).
func desembrulhar(msg *waE2E.Message) *waE2E.Message {
	if msg == nil {
		return nil
	}
	return (&events.Message{RawMessage: msg}).UnwrapRaw().Message
}

// especial: o que uma reação, edição, apagada ou voto faz. Nenhuma cria linha em messages.
type especial struct {
	tipo   string // "reacao", "edicao", "apagada", "ignorar" (voto de enquete e afins)
	alvo   string // id da mensagem a que se refere
	emoji  string // reação; "" = reação tirada
	novo   string // edição: o texto novo (texto ou legenda)
	quando time.Time
}

// classificarEspecial reconhece reação, edição, apagada e voto já desembrulhados (forma ao vivo).
// A edição cifrada (secretEncryptedMessage) e a reação cifrada de comunidade precisam do cliente
// para abrir: ver especialDoEvento.
func classificarEspecial(msg *waE2E.Message) (especial, bool) {
	if msg == nil {
		return especial{}, false
	}
	if r := msg.GetReactionMessage(); r != nil {
		e := especial{tipo: "reacao", alvo: r.GetKey().GetID(), emoji: r.GetText()}
		if ms := r.GetSenderTimestampMS(); ms > 0 {
			e.quando = time.UnixMilli(ms)
		}
		return e, true
	}
	if p := msg.GetProtocolMessage(); p != nil {
		switch p.GetType() {
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			e := especial{tipo: "edicao", alvo: p.GetKey().GetID(), novo: extractTextContent(p.GetEditedMessage())}
			if ms := p.GetTimestampMS(); ms > 0 {
				e.quando = time.UnixMilli(ms)
			}
			return e, true
		case waE2E.ProtocolMessage_REVOKE:
			return especial{tipo: "apagada", alvo: p.GetKey().GetID()}, true
		}
		// Outros avisos de protocolo (tempo de mensagens temporárias, chaves, histórico) não são
		// mensagem de ninguém: cai no "sem conteúdo" de quem chamou, sem fazer a conversa subir.
		return especial{}, false
	}
	if msg.GetPollUpdateMessage() != nil || msg.GetEncEventResponseMessage() != nil {
		return especial{tipo: "ignorar"}, true
	}
	return especial{}, false
}

// especialDoEvento: classificarEspecial mais as formas cifradas, que só o cliente abre (edição
// em secretEncryptedMessage, medida ao vivo nos PRs 345/354; reação cifrada de comunidade).
// Falha ao abrir = "ignorar" (não grava a carcaça cifrada como mensagem).
func especialDoEvento(client *whatsmeow.Client, evt *events.Message) (especial, bool) {
	if e, ok := classificarEspecial(evt.Message); ok {
		return e, true
	}
	ctx := context.Background()
	if sec := evt.Message.GetSecretEncryptedMessage(); sec != nil {
		if sec.GetSecretEncType() != waE2E.SecretEncryptedMessage_MESSAGE_EDIT {
			return especial{tipo: "ignorar"}, true
		}
		interna, err := client.DecryptSecretEncryptedMessage(ctx, evt)
		if err != nil {
			fmt.Printf("Edição cifrada %s não abriu: %v\n", limpo(evt.Info.ID), err)
			return especial{tipo: "ignorar"}, true
		}
		if e, ok := classificarEspecial(desembrulhar(interna)); ok && e.tipo == "edicao" {
			return e, true
		}
		return especial{tipo: "edicao", alvo: sec.GetTargetMessageKey().GetID(), novo: extractTextContent(interna)}, true
	}
	if evt.Message.GetEncReactionMessage() != nil {
		r, err := client.DecryptReaction(ctx, evt)
		if err != nil {
			return especial{tipo: "ignorar"}, true
		}
		e := especial{tipo: "reacao", alvo: evt.Message.GetEncReactionMessage().GetTargetMessageKey().GetID(), emoji: r.GetText()}
		if ms := r.GetSenderTimestampMS(); ms > 0 {
			e.quando = time.UnixMilli(ms)
		}
		return e, true
	}
	return especial{}, false
}

// aplicarEspecial grava o efeito no banco. sender e eu (is_from_me) de quem reagiu/editou/apagou,
// no mesmo formato do remetente das mensagens. quando = hora do evento (se o próprio não trouxer).
// Devolve uma palavra para o log (nunca o conteúdo).
func (store *MessageStore) aplicarEspecial(e especial, chatJID, sender string, eu bool, quando time.Time) (string, error) {
	if e.quando.IsZero() {
		e.quando = quando
	}
	if e.alvo == "" {
		return "sem alvo", nil
	}
	switch e.tipo {
	case "reacao":
		return "reação", store.GravarReacao(e.alvo, chatJID, sender, e.emoji, e.quando)
	case "edicao":
		ok, err := store.AplicarEdicao(e.alvo, chatJID, sender, eu, e.novo, e.quando)
		if err == nil && !ok {
			return "edição ignorada (original não achada, de outro autor ou sem texto)", nil
		}
		return "edição", err
	case "apagada":
		ok, err := store.MarcarApagadaPeloAutor(e.alvo, chatJID, sender, eu, e.quando)
		if err == nil && !ok {
			return "apagada ignorada (original não achada ou de outro autor)", nil
		}
		return "apagada", err
	}
	return "ignorada", nil
}

// GravarReacao: uma reação por pessoa por mensagem; emoji vazio = tirou a reação (apaga a linha).
// Reação mais velha que a gravada (histórico chegando depois) não desfaz a mais nova.
func (store *MessageStore) GravarReacao(messageID, chatJID, sender, emoji string, quando time.Time) error {
	emoji, sender = utf8Valido(emoji), utf8Valido(sender)
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var antiga sql.NullTime
	err = tx.QueryRow("SELECT timestamp FROM reactions WHERE message_id = ? AND chat_jid = ? AND sender = ?",
		messageID, chatJID, sender).Scan(&antiga)
	switch {
	case err == sql.ErrNoRows:
		if emoji == "" {
			return nil
		}
	case err != nil:
		return err
	default:
		if antiga.Valid && !quando.IsZero() && quando.Before(antiga.Time) {
			return nil // a gravada é mais nova
		}
	}
	if emoji == "" {
		_, err = tx.Exec("DELETE FROM reactions WHERE message_id = ? AND chat_jid = ? AND sender = ?", messageID, chatJID, sender)
	} else {
		_, err = tx.Exec(`INSERT INTO reactions (message_id, chat_jid, sender, emoji, timestamp) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(message_id, chat_jid, sender) DO UPDATE SET emoji = excluded.emoji, timestamp = excluded.timestamp`,
			messageID, chatJID, sender, emoji, quando)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// AplicarEdicao troca o texto da original e marca edited_at, SÓ se quem editou é o autor:
// mensagem minha editada por mim, ou de outro editada pelo mesmo remetente (também na outra
// forma, telefone x @lid). Não cria linha nem mexe na hora da mensagem. false = nada mudou.
func (store *MessageStore) AplicarEdicao(messageID, chatJID, editor string, editorSouEu bool, novo string, quando time.Time) (bool, error) {
	if novo == "" {
		return false, nil
	}
	novo = utf8Valido(novo)
	if quando.IsZero() {
		quando = time.Now()
	}
	alt := ""
	if !editorSouEu && store.outraForma != nil {
		alt = store.outraForma(editor)
	}
	res, err := store.db.Exec(`UPDATE messages SET content = ?, edited_at = ?
		WHERE id = ? AND chat_jid = ? AND (
			(COALESCE(is_from_me, 0) = 1 AND ? = 1)
			OR (COALESCE(is_from_me, 0) = 0 AND ? = 0 AND (sender = ? OR (? <> '' AND sender = ?)))
		)`,
		novo, quando, messageID, chatJID, editorSouEu, editorSouEu, editor, alt, alt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// MarcarApagadaPeloAutor: o "apagar para todos" que chega ao vivo só marca a original se quem
// apagou é o autor (mesma regra da edição). Sem isso, qualquer membro de grupo que soubesse o id
// marcaria a mensagem de outro como apagada. Custo: o apagar de admin de grupo não é marcado.
func (store *MessageStore) MarcarApagadaPeloAutor(messageID, chatJID, quem string, quemSouEu bool, quando time.Time) (bool, error) {
	if quando.IsZero() {
		quando = time.Now()
	}
	alt := ""
	if !quemSouEu && store.outraForma != nil {
		alt = store.outraForma(quem)
	}
	res, err := store.db.Exec(`UPDATE messages SET deleted_at = ?
		WHERE id = ? AND chat_jid = ? AND deleted_at IS NULL AND (
			(COALESCE(is_from_me, 0) = 1 AND ? = 1)
			OR (COALESCE(is_from_me, 0) = 0 AND ? = 0 AND (sender = ? OR (? <> '' AND sender = ?)))
		)`,
		quando, messageID, chatJID, quemSouEu, quemSouEu, quem, alt, alt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// MarcarApagada põe deleted_at na original (apagada para todos) e mantém o conteúdo. Só para o
// aviso que o próprio servidor manda no histórico (a mensagem já vem como "apagada"), sem autor.
func (store *MessageStore) MarcarApagada(messageID, chatJID string, quando time.Time) error {
	if quando.IsZero() {
		quando = time.Now()
	}
	_, err := store.db.Exec("UPDATE messages SET deleted_at = ? WHERE id = ? AND chat_jid = ? AND deleted_at IS NULL",
		quando, messageID, chatJID)
	return err
}

// enqueteDe acha a enquete em qualquer das versões (V1 a V6; a V4 vem embrulhada).
func enqueteDe(msg *waE2E.Message) *waE2E.PollCreationMessage {
	for _, p := range []*waE2E.PollCreationMessage{
		msg.GetPollCreationMessage(), msg.GetPollCreationMessageV2(), msg.GetPollCreationMessageV3(),
		msg.GetPollCreationMessageV4().GetMessage().GetPollCreationMessage(),
		msg.GetPollCreationMessageV5(), msg.GetPollCreationMessageV6(),
	} {
		if p != nil {
			return p
		}
	}
	return nil
}

var telefoneDoVcard = regexp.MustCompile(`(?i)waid=(\d+)`)

// telefoneDoContato: o waid do vCard; sem ele, o 1º TEL com os dígitos.
func telefoneDoContato(vcard string) string {
	if m := telefoneDoVcard.FindStringSubmatch(vcard); m != nil {
		return m[1]
	}
	for _, linha := range strings.Split(vcard, "\n") {
		linha = strings.TrimSpace(linha)
		if !strings.HasPrefix(strings.ToUpper(linha), "TEL") {
			continue
		}
		if i := strings.LastIndex(linha, ":"); i >= 0 {
			if t := strings.TrimSpace(linha[i+1:]); t != "" {
				return t
			}
		}
	}
	return ""
}

func descreverContato(c *waE2E.ContactMessage) string {
	nome := c.GetDisplayName()
	if tel := telefoneDoContato(c.GetVcard()); tel != "" {
		if nome == "" {
			return tel
		}
		return fmt.Sprintf("%s (%s)", nome, tel)
	}
	return nome
}

// textoEspecial: enquete, localização, contato e figurinha viram texto (contrato §4).
func textoEspecial(msg *waE2E.Message) string {
	if p := enqueteDe(msg); p != nil {
		var opcoes []string
		for _, o := range p.GetOptions() {
			if n := o.GetOptionName(); n != "" {
				opcoes = append(opcoes, n)
			}
		}
		if len(opcoes) == 0 {
			return "📊 Enquete: " + p.GetName()
		}
		return "📊 Enquete: " + p.GetName() + " — " + strings.Join(opcoes, " / ")
	}
	if l := msg.GetLocationMessage(); l != nil {
		return "📍 Localização: " + descreverLugar(l.GetName(), l.GetAddress(), l.GetDegreesLatitude(), l.GetDegreesLongitude())
	}
	if l := msg.GetLiveLocationMessage(); l != nil {
		return "📍 Localização: " + descreverLugar(l.GetCaption(), "", l.GetDegreesLatitude(), l.GetDegreesLongitude())
	}
	if c := msg.GetContactMessage(); c != nil {
		return "👤 Contato: " + descreverContato(c)
	}
	if ca := msg.GetContactsArrayMessage(); ca != nil {
		var nomes []string
		for _, c := range ca.GetContacts() {
			if d := descreverContato(c); d != "" {
				nomes = append(nomes, d)
			}
		}
		if len(nomes) == 0 && ca.GetDisplayName() != "" {
			nomes = append(nomes, ca.GetDisplayName())
		}
		return "👤 Contato: " + strings.Join(nomes, ", ")
	}
	if msg.GetStickerMessage() != nil {
		return "[figurinha]"
	}
	return ""
}

// descreverLugar: "nome, endereço (lat, long)", sem as partes vazias.
func descreverLugar(nome, endereco string, lat, long float64) string {
	var partes []string
	for _, p := range []string{nome, endereco} {
		if p = strings.TrimSpace(p); p != "" {
			partes = append(partes, p)
		}
	}
	coords := fmt.Sprintf("(%.6f, %.6f)", lat, long)
	if len(partes) == 0 {
		return coords
	}
	return strings.Join(partes, ", ") + " " + coords
}
