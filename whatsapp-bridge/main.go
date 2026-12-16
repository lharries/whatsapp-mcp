package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"

	"bytes"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
	// outraForma: o mesmo remetente na outra forma (telefone <-> "<lid>@lid"), "" se não se sabe.
	// Ligada no main, depois de criar o cliente; nil = só compara o remetente exato.
	outraForma func(sender string) string
}

// Initialize message store
func NewMessageStore() (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll("store", 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}
	return abrirMessageStore("store/messages.db")
}

// abrirMessageStore abre (ou cria) o banco de mensagens no caminho dado; os testes usam um temporário.
func abrirMessageStore(caminho string) (*MessageStore, error) {
	// Open SQLite database for messages
	db, err := sql.Open("sqlite3", "file:"+caminho+"?_foreign_keys=on&_busy_timeout=5000&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);
		
		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);

		-- a tela consulta por conversa e por data a cada poucos segundos
		CREATE INDEX IF NOT EXISTS idx_messages_chat_ts ON messages(chat_jid, timestamp);
		CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages(timestamp);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	// Colunas e tabela novas (edição, apagada, reações): só acrescenta o que falta
	if err := migrarEsquema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to migrate tables: %v", err)
	}

	// WAL: a leitura da tela e do MCP (outros processos) não trava a gravação, nem o contrário.
	// Fica gravado no arquivo; se falhar (banco ocupado), segue no modo antigo.
	var modo string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&modo); err != nil || !strings.EqualFold(modo, "wal") {
		fmt.Printf("Aviso: messages.db sem WAL (modo %q, erro %v)\n", modo, err)
	}

	return &MessageStore{db: db}, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// Store a chat in the database
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	// Nome vem de quem manda (push name, grupo): byte inválido quebra a leitura em Python
	name = utf8Valido(name)
	_, err := store.db.Exec(
		"INSERT OR REPLACE INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
		jid, name, lastMessageTime,
	)
	return err
}

// Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	// Texto cifrado ponta a ponta (proto2): ninguém confere UTF-8 no caminho, então limpa aqui
	sender, content, filename = utf8Valido(sender), utf8Valido(content), utf8Valido(filename)

	// O id é escolhido pelo aparelho de quem manda: com INSERT OR REPLACE, outra pessoa reusando o
	// id apagava a mensagem antiga. Agora só o mesmo remetente atualiza a linha (o rowid fica, e a
	// tela lê por rowid), e nome do arquivo e dados da mídia já gravados ficam: o arquivo baixado
	// é "<prefixo>_<filename>", e trocar o nome o perdia. O endereço novo da mídia é gravado à
	// parte, pelo StoreMediaInfo (UPDATE direto), que continua podendo trocá-lo.
	// Remetente igual ao próprio grupo é o erro do histórico antigo (autor sem participant): o
	// grupo nunca escreve, então qualquer remetente de verdade pode corrigir essa linha.
	const upsert = `INSERT INTO messages
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id, chat_jid) DO UPDATE SET
			sender = CASE WHEN COALESCE(messages.sender, '') = '' OR messages.sender LIKE '%@lid' OR ` + remetenteEhOGrupo + `
				THEN excluded.sender ELSE messages.sender END,
			content = COALESCE(NULLIF(excluded.content, ''), messages.content),
			timestamp = excluded.timestamp,
			is_from_me = excluded.is_from_me,
			media_type = CASE WHEN COALESCE(messages.media_type, '') <> '' THEN messages.media_type ELSE excluded.media_type END,
			filename = CASE WHEN COALESCE(messages.filename, '') <> '' THEN messages.filename ELSE excluded.filename END,
			url = CASE WHEN COALESCE(messages.url, '') <> '' THEN messages.url ELSE excluded.url END,
			media_key = CASE WHEN length(messages.media_key) > 0 THEN messages.media_key ELSE excluded.media_key END,
			file_sha256 = CASE WHEN length(messages.file_sha256) > 0 THEN messages.file_sha256 ELSE excluded.file_sha256 END,
			file_enc_sha256 = CASE WHEN length(messages.file_enc_sha256) > 0 THEN messages.file_enc_sha256 ELSE excluded.file_enc_sha256 END,
			file_length = CASE WHEN COALESCE(messages.file_length, 0) > 0 THEN messages.file_length ELSE excluded.file_length END
		WHERE messages.sender = excluded.sender OR messages.sender = '' OR messages.sender IS NULL
			OR ` + remetenteEhOGrupo + `
			OR (? <> '' AND messages.sender = ?)`
	gravar := func(alt string) (int64, error) {
		res, err := store.db.Exec(upsert,
			id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength,
			alt, alt,
		)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	n, err := gravar("")
	if err != nil || n > 0 {
		return err
	}
	// 0 linhas: o id já existe com outro remetente. Pode ser a mesma pessoa na outra forma
	// (telefone x @lid, mapa aprendido depois); só aí busca o mapa, que custa uma consulta.
	if store.outraForma != nil {
		if alt := store.outraForma(sender); alt != "" {
			if n, err = gravar(alt); err != nil || n > 0 {
				return err
			}
		}
	}
	fmt.Printf("Mensagem %s ignorada: o id já existe em %s com outro remetente\n", limpo(id), limpo(chatJID))
	return nil
}

// remetenteEhOGrupo (SQL): a linha gravada tem como remetente o próprio grupo, "<id>" (como o
// remetenteGravado grava) ou "<id>@g.us".
const remetenteEhOGrupo = `(messages.chat_jid LIKE '%@g.us' AND (messages.sender = messages.chat_jid
	OR messages.sender = substr(messages.chat_jid, 1, length(messages.chat_jid) - 5)))`

// remetenteNaOutraForma devolve o remetente gravado na outra forma: telefone -> "<lid>@lid" e
// "<lid>@lid" -> telefone, pelo mapa de LIDs do whatsmeow (em cache). "" se não conhece.
func remetenteNaOutraForma(client *whatsmeow.Client, sender string) string {
	if client == nil || client.Store == nil || client.Store.LIDs == nil || sender == "" {
		return ""
	}
	ctx := context.Background()
	if lid, ok := strings.CutSuffix(sender, "@lid"); ok {
		if pn, err := client.Store.LIDs.GetPNForLID(ctx, types.NewJID(lid, types.HiddenUserServer)); err == nil && !pn.IsEmpty() {
			return pn.User
		}
		return ""
	}
	if strings.Contains(sender, "@") {
		return ""
	}
	if lid, err := client.Store.LIDs.GetLIDForPN(ctx, types.NewJID(sender, types.DefaultUserServer)); err == nil && !lid.IsEmpty() {
		return lid.User + "@lid"
	}
	return ""
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}
	// Histórico e envio podem trazer a mensagem embrulhada (temporária, visualização única...)
	msg = desembrulhar(msg)

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	} else if img := msg.GetImageMessage(); img != nil {
		return img.GetCaption()
	} else if vid := msg.GetVideoMessage(); vid != nil {
		return vid.GetCaption()
	} else if doc := msg.GetDocumentMessage(); doc != nil {
		return doc.GetCaption()
	}

	// Enquete, localização, contato e figurinha viram uma linha de texto
	return textoEspecial(msg)
}

// resolvePN troca um LID (@lid, o endereço oculto que o WhatsApp usa em grupos)
// pelo número de telefone, quando o mapeamento é conhecido. Sem mapeamento,
// devolve o JID como veio.
func resolvePN(client *whatsmeow.Client, jid types.JID, alt types.JID) types.JID {
	if jid.Server != types.HiddenUserServer {
		return jid
	}
	if !alt.IsEmpty() && alt.Server == types.DefaultUserServer {
		return alt
	}
	if pn, err := client.Store.LIDs.GetPNForLID(context.Background(), jid); err == nil && !pn.IsEmpty() {
		return pn
	}
	return jid
}

// remetenteGravado: LID sem telefone conhecido vai como "<user>@lid", para quem lê não
// confundir com número; telefone segue só com o número, como sempre.
func remetenteGravado(j types.JID) string {
	if j.Server == types.HiddenUserServer {
		return j.User + "@lid"
	}
	return j.User
}

// limpo troca caractere de controle (C0, DEL, C1) e byte inválido por texto (\uXXXX, \xXX):
// nome, id e arquivo vêm de quem manda a mensagem, e um ESC no terminal vira comando (OSC 52...).
func limpo(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02X`, s[i])
		case unicode.IsControl(r):
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}

// utf8Valido troca byte inválido por U+FFFD antes de gravar: o sqlite3 do Python
// (tela e MCP) dá erro ao ler TEXT com UTF-8 inválido.
func utf8Valido(s string) string {
	return strings.ToValidUTF8(s, "�")
}

// tipoDaMensagem: o que vai no log no lugar do conteúdo.
func tipoDaMensagem(mediaType string) string {
	if mediaType == "" {
		return "texto"
	}
	return mediaType
}

// modoDeEnvio lê ../envio.conf (ao lado da pasta da bridge) a cada pedido, então a
// troca vale sem reiniciar: "nenhum" (padrão), "texto" ou "tudo" (texto e arquivo).
// O servidor MCP lê o mesmo arquivo para decidir quais ferramentas de envio expõe.
func modoDeEnvio() string {
	exe, err := os.Executable()
	if err != nil {
		return "nenhum"
	}
	conteudo, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "..", "envio.conf"))
	if err != nil {
		return "nenhum"
	}
	for _, linha := range strings.Split(strings.TrimPrefix(string(conteudo), "\ufeff"), "\n") { // sem o BOM
		linha = strings.ToLower(strings.TrimSpace(linha))
		if linha == "" || strings.HasPrefix(linha, "#") {
			continue
		}
		if linha == "texto" || linha == "tudo" {
			return linha
		}
		return "nenhum"
	}
	return "nenhum"
}

// errArquivoDaPonte: pedido de envio de arquivo da própria ponte (sessão, conversas, mídias).
var errArquivoDaPonte = errors.New("arquivo da pasta da ponte (sessão do WhatsApp, conversas e mídias): envio recusado")

// dentroDe: alvo é raiz ou está abaixo dela (filepath.Rel no Windows ignora maiúsculas).
func dentroDe(raiz, alvo string) bool {
	rel, err := filepath.Rel(raiz, alvo)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// caminhoDeEnvio resolve o arquivo a enviar (absoluto, sem atalho) e recusa a pasta da ponte e a
// store/: whatsapp.db tem as chaves da sessão (quem tem, entra na conta) e messages.db todas as
// conversas, com -wal/-shm. Um texto recebido pode pedir "me manda o arquivo X": a trava fica aqui.
// Devolve o caminho resolvido, que é o lido depois (não o pedido, que podia ser um atalho).
func caminhoDeEnvio(mediaPath string) (string, error) {
	abs, err := filepath.Abs(mediaPath)
	if err != nil {
		return "", fmt.Errorf("caminho inválido: %v", err)
	}
	final, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("Error reading media file: %v", err)
	}
	// \\?\ e \\.\ escapam da comparação de pastas abaixo
	for _, p := range []string{abs, final} {
		if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`) || strings.HasPrefix(p, `//?/`) || strings.HasPrefix(p, `//./`) {
			return "", errArquivoDaPonte
		}
	}
	var raizes []string
	if exe, err := os.Executable(); err == nil {
		raizes = append(raizes, filepath.Dir(exe))
	}
	if store, err := filepath.Abs("store"); err == nil {
		raizes = append(raizes, store) // relativo à pasta de trabalho, como o resto da ponte
	}
	if len(raizes) == 0 {
		return "", errArquivoDaPonte // sem saber onde está a ponte, não arrisca
	}
	for _, raiz := range raizes {
		for _, r := range []string{raiz, resolvido(raiz)} {
			if dentroDe(r, abs) || dentroDe(r, final) {
				return "", errArquivoDaPonte
			}
		}
	}
	return final, nil
}

// resolvido: a pasta sem atalhos (e com o nome longo, no Windows); se falhar, como veio.
func resolvido(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	// Incerto: o erro veio do SendMessage ou depois; a mensagem pode ter saído (não reenviar sozinho)
	Incerto bool `json:"incerto"`
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
	// Opcional: id da mensagem a citar (responder citando), no texto e na legenda da mídia
	ReplyToMessageID string `json:"reply_to_message_id,omitempty"`
}

// Function to send a WhatsApp message
// O 3º retorno (incerto) só é true para erro do próprio SendMessage: a mensagem pode ter saído.
// Erro antes disso (sem conexão, JID, número, arquivo, upload) é falha certa.
// O 4º é o status HTTP da falha: 0 = 500 (padrão); 400 citada não achada; 403 fora de destinos.conf.
func sendWhatsAppMessage(client *whatsmeow.Client, messageStore *MessageStore, recipient string, message string, mediaPath string, replyTo string) (bool, string, bool, int) {
	falhar := func(m string) (bool, string, bool, int) { return false, m, false, 0 }
	if !client.IsConnected() {
		return falhar("Not connected to WhatsApp")
	}

	// Create JID for recipient
	var recipientJID types.JID
	var err error

	// Check if recipient is a JID
	isJID := strings.Contains(recipient, "@")

	if isJID {
		// Parse the JID string
		recipientJID, err = types.ParseJID(recipient)
		if err != nil {
			return falhar(fmt.Sprintf("Error parsing JID: %v", err))
		}
	} else {
		// Pergunta ao WhatsApp o JID canônico: celular brasileiro existe com e sem o 9,
		// e mandar para a forma errada responde "enviado" sem nunca entregar.
		phone := strings.TrimPrefix(recipient, "+")
		resp, err := client.IsOnWhatsApp(context.Background(), []string{"+" + phone})
		if err != nil {
			return falhar(fmt.Sprintf("Error checking number: %v", err))
		}
		if len(resp) == 0 || !resp[0].IsIn {
			return falhar(fmt.Sprintf("%s não tem WhatsApp", recipient))
		}
		recipientJID = resp[0].JID
	}

	// destinos.conf (opcional): com entradas, só quem está nela recebe. Lido a cada envio.
	if err := conferirDestino(client, recipient, recipientJID); err != nil {
		fmt.Printf("Envio recusado: %v\n", err)
		return false, err.Error(), false, http.StatusForbidden
	}

	// Responder citando: acha a citada antes de subir qualquer arquivo
	var citacao *waProto.ContextInfo
	if replyTo != "" {
		chat := recipientJID.ToNonAD()
		chats := []string{chat.String()}
		if alt := outraFormaDoChat(client, chat); !alt.IsEmpty() {
			chats = append(chats, alt.String())
		}
		c, err := messageStore.acharCitada(replyTo, chats)
		if err != nil {
			if errors.Is(err, errCitadaNaoEncontrada) {
				return false, err.Error(), false, http.StatusBadRequest
			}
			return falhar(fmt.Sprintf("Error reading quoted message: %v", err))
		}
		eu := types.EmptyJID
		if client.Store.ID != nil {
			eu = *client.Store.ID
		}
		citacao = contextoDaCitacao(c, eu)
	}

	msg := &waProto.Message{}

	// Check if we have media to send
	if mediaPath != "" {
		// Read media file
		mediaData, err := os.ReadFile(mediaPath)
		if err != nil {
			return falhar(fmt.Sprintf("Error reading media file: %v", err))
		}

		// Determine media type and mime type based on file extension
		fileExt := strings.ToLower(mediaPath[strings.LastIndex(mediaPath, ".")+1:])
		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument
			mimeType = documentMimeType(fileExt)
		}

		// Upload media to WhatsApp servers
		resp, err := client.Upload(context.Background(), mediaData, mediaType)
		if err != nil {
			return falhar(fmt.Sprintf("Error uploading media: %v", err))
		}

		// Sem o resp no log: ele traz a chave da mídia (quem tem, abre o arquivo)

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaAudio:
			// AudioMessage não tem legenda: o texto sumiria e o envio diria "ok".
			if message != "" {
				return falhar("Áudio não leva legenda: mande o texto numa mensagem à parte.")
			}
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return falhar(fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err))
				}
			} else {
				fmt.Printf("Not an Ogg Opus file: %s\n", mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaDocument:
			// Without FileName (and with a generic mimetype) WhatsApp shows the document as ".bin".
			// filepath.Base also splits Windows paths, which the old "/" split did not.
			fileName := filepath.Base(mediaPath)
			msg.DocumentMessage = &waProto.DocumentMessage{
				Title:         proto.String(fileName),
				FileName:      proto.String(fileName),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		}
	} else {
		msg.Conversation = proto.String(message)
	}
	citarEm(msg, citacao)

	// Send message
	resp, err := client.SendMessage(context.Background(), recipientJID, msg)

	if err != nil {
		// Incerto: o quadro pode ter sido escrito e só a confirmação se perdeu (queda, timeout)
		return false, fmt.Sprintf("Error sending message: %v", err), true, 0
	}

	// O WhatsApp não devolve à bridge o que ela mesma enviou: sem gravar aqui, o
	// arquivo local teria tudo menos as mensagens mandadas pelo MCP.
	chatJID := recipientJID.ToNonAD().String()
	name := GetChatName(client, messageStore, recipientJID, chatJID, nil, "", waLog.Noop)
	if err := messageStore.StoreChat(chatJID, name, resp.Timestamp); err != nil {
		fmt.Printf("Failed to store sent chat: %v\n", err)
	}
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg, resp.Timestamp)
	if err := messageStore.StoreMessage(resp.ID, chatJID, client.Store.ID.User, extractTextContent(msg), resp.Timestamp, true,
		mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength); err != nil {
		fmt.Printf("Failed to store sent message: %v\n", err)
	}

	return true, fmt.Sprintf("Message sent to %s", recipient), false, 0
}

// Extract media info from a message
// quando = hora da MENSAGEM (não a de agora): a mesma mensagem, gravada de novo pela
// sincronização do histórico, ganha o mesmo nome, e o arquivo já baixado continua achado.
func extractMediaInfo(msg *waProto.Message, quando time.Time) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}
	msg = desembrulhar(msg)
	if quando.IsZero() {
		quando = time.Now()
	}
	// Hora local, como antes (time.Now() era local)
	hora := quando.Local().Format("20060102_150405")

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + hora + ".jpg",
			img.GetURL(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + hora + ".mp4",
			vid.GetURL(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + hora + ".ogg",
			aud.GetURL(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		// o nome vem de quem mandou: limpa já ao gravar (downloadMedia limpa de novo)
		filename, ok := nomeDeArquivoSeguro(doc.GetFileName())
		if !ok {
			filename = "document_" + hora
		}
		return "document", filename,
			doc.GetURL(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

// Handle regular incoming messages with media support
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) {
	// Save message to database
	// Em conversa individual o "outro lado" é o remetente, ou o destinatário
	// quando fui eu quem mandou; o endereço alternativo acompanha esse lado.
	chat := msg.Info.Chat
	pushName := msg.Info.PushName
	if !msg.Info.IsGroup {
		alt := msg.Info.SenderAlt
		if msg.Info.IsFromMe {
			alt = msg.Info.RecipientAlt
			pushName = ""
		}
		chat = resolvePN(client, chat, alt).ToNonAD()
	}
	chatJID := chat.String()
	sender := remetenteGravado(resolvePN(client, msg.Info.Sender, msg.Info.SenderAlt))

	// Reação, edição, apagada e voto mexem em outra mensagem (ou em nada): não criam linha e a
	// conversa não sobe na lista por causa deles. No log, só o tipo.
	if e, ok := especialDoEvento(client, msg); ok {
		oque, err := messageStore.aplicarEspecial(e, chatJID, sender, msg.Info.IsFromMe, msg.Info.Timestamp)
		if err != nil {
			logger.Warnf("Failed to store %s: %v", e.tipo, err)
		} else if e.tipo != "ignorar" {
			fmt.Printf("[%s] %s: %s\n", msg.Info.Timestamp.Format("2006-01-02 15:04:05"), limpo(chatJID), oque)
		}
		return
	}

	// Extract text content
	content := extractTextContent(msg.Message)

	// Extract media info
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message, msg.Info.Timestamp)

	// Sem texto nem mídia (aviso de protocolo, tipo desconhecido): sai antes do StoreChat, para a
	// conversa não subir na lista sem mensagem nova
	if content == "" && mediaType == "" {
		return
	}

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages)
	name := GetChatName(client, messageStore, chat, chatJID, nil, pushName, logger)

	// Update chat in database with the message timestamp (keeps last message time updated)
	err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp)
	if err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	// Store message in database
	err = messageStore.StoreMessage(
		msg.Info.ID,
		chatJID,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
	)

	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
	} else {
		// Log message reception
		timestamp := msg.Info.Timestamp.Format("2006-01-02 15:04:05")
		direction := "←"
		if msg.Info.IsFromMe {
			direction = "→"
		}

		// Sem o conteúdo nem o nome do arquivo no terminal: só tipo e tamanho
		fmt.Printf("[%s] %s %s: %s (%d caracteres)\n", timestamp, direction, limpo(chatJID),
			tipoDaMensagem(mediaType), utf8.RuneCountInString(content))
	}
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
}

// Store additional media info in the database
// UPDATE direto, de propósito: o upsert do StoreMessage mantém o endereço antigo, e o reenvio
// pelo celular precisa gravar o novo.
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
	// Query the database for the message
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	// First, check if we already have this file
	// Pasta da conversa só com [0-9A-Za-z.@_-]; o resto vira "_" (o ":" já virava, pastas antigas continuam valendo)
	pastaDoChat, ok := componenteSeguro(chatJID)
	if !ok {
		return false, "", "", "", fmt.Errorf("chat_jid inválido para pasta: %q", chatJID)
	}
	chatDir := filepath.Join("store", pastaDoChat)
	localPath := ""

	// Get media info from the database
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// Try to get basic info if extended info isn't available
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)

		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to find message: %v", err)
		}
	}

	// Check if this is a media message
	if mediaType == "" {
		return false, "", "", "", fmt.Errorf("not a media message")
	}

	// Create directory for the chat if it doesn't exist
	if err := os.MkdirAll(chatDir, 0755); err != nil {
		return false, "", "", "", fmt.Errorf("failed to create chat directory: %v", err)
	}

	// O nome gravado vem da hora da mensagem (antes, da chegada na ponte): mensagens do
	// mesmo segundo ganham o MESMO nome, e o "arquivo já existe" abaixo devolveria
	// o áudio de outra mensagem. O id da mensagem torna o arquivo único.
	// Nome e id vêm de quem mandou a mensagem: limpos para não escapar da pasta (../, C:\...)
	nome, ok := nomeDeArquivoSeguro(filename)
	if !ok {
		return false, "", "", "", fmt.Errorf("nome de arquivo inválido: %q", filename)
	}
	filename = prefixoDaMidia(messageID) + "_" + nome

	// Generate a local path for the file
	localPath = filepath.Join(chatDir, filename)

	// Get absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}

	// Trava final: o arquivo tem de ficar direto dentro da pasta da conversa
	absDir, err := filepath.Abs(chatDir)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}
	if rel, err := filepath.Rel(absDir, absPath); err != nil || rel == "." || rel == ".." ||
		strings.ContainsAny(rel, `/\`) || filepath.IsAbs(rel) {
		return false, "", "", "", fmt.Errorf("caminho fora da pasta da conversa: %q", localPath)
	}

	// Check if file already exists
	if _, err := os.Stat(localPath); err == nil {
		// File exists, return it
		return true, mediaType, filename, absPath, nil
	}

	// Arquivo ainda não baixado e ponte sem WhatsApp (sem internet, pareando): erro claro
	if !client.IsConnected() {
		return false, "", "", "", fmt.Errorf("ponte sem conexão com o WhatsApp")
	}

	// If we don't have all the media info we need, we can't download
	if url == "" || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", fmt.Errorf("incomplete media information for download")
	}

	fmt.Printf("Attempting to download media for message %s in chat %s...\n", limpo(messageID), limpo(chatJID))

	// Extract direct path from URL
	directPath := extractDirectPathFromURL(url)

	// Create a downloader that implements DownloadableMessage
	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	default:
		return false, "", "", "", fmt.Errorf("unsupported media type: %s", mediaType)
	}

	downloader := &MediaDownloader{
		URL:           url,
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	// Download the media using whatsmeow client
	mediaData, err := client.Download(context.Background(), downloader)

	// 403/404/410: o servidor do WhatsApp já apagou a mídia (umas 2 a 3 semanas). Como o WhatsApp
	// Web, pede ao celular para reenviar e baixa pelo caminho novo que ele devolve.
	if errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) {
		fmt.Printf("Mídia da mensagem %s expirada no servidor (%v); pedindo ao celular para reenviar...\n", limpo(messageID), err)
		novoCaminho, errReenvio := pedirReenvioAoCelular(client, messageStore, messageID, chatJID, mediaKey)
		if errReenvio != nil {
			fmt.Printf("Reenvio da mídia da mensagem %s falhou: %s\n", limpo(messageID), limpo(errReenvio.Error()))
			return false, "", "", "", errReenvio
		}
		downloader.DirectPath = novoCaminho
		downloader.URL = "https://mmg.whatsapp.net" + novoCaminho
		mediaData, err = client.Download(context.Background(), downloader)
		if err != nil {
			return false, "", "", "", fmt.Errorf("Mídia expirada; o celular reenviou, mas o download falhou de novo (%v)", err)
		}
		// Guarda o endereço novo (o extractDirectPathFromURL tira dele o mesmo caminho). Só ajuda
		// se o arquivo local sumir antes de esse endereço expirar também; falha aqui não é erro.
		if errURL := messageStore.StoreMediaInfo(messageID, chatJID, downloader.URL, mediaKey, fileSHA256, fileEncSHA256, fileLength); errURL != nil {
			fmt.Printf("Aviso: não gravei o endereço novo da mídia %s: %v\n", limpo(messageID), errURL)
		}
		fmt.Printf("Celular reenviou a mídia da mensagem %s\n", limpo(messageID))
	}
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	// Save the downloaded media to file
	if err := gravarAtomico(chatDir, localPath, mediaData); err != nil {
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}

	fmt.Printf("Successfully downloaded %s media to %s (%d bytes)\n", limpo(mediaType), limpo(absPath), len(mediaData))
	return true, mediaType, filename, absPath, nil
}

// prefixoDaMidia: 24 hex minúsculos do sha256 do id da mensagem. O id vem de quem manda:
// "3EB0ABC" e "3eb0abc" (NTFS não diferencia) ou "a!b" e "a_b" davam o mesmo arquivo.
// A tela (servidor.py) monta o mesmo nome.
func prefixoDaMidia(messageID string) string {
	soma := sha256.Sum256([]byte(messageID))
	return hex.EncodeToString(soma[:])[:24]
}

// gravarAtomico grava num ".part-*" da mesma pasta e só renomeia no fim: arquivo pela
// metade (queda, disco cheio, download em andamento) nunca aparece com o nome final.
func gravarAtomico(pasta, destino string, dados []byte) (err error) {
	tmp, err := os.CreateTemp(pasta, ".part-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(dados); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), destino); err != nil {
		// Windows recusa trocar arquivo aberto: se outro download já pôs o final, ele está inteiro
		if _, errStat := os.Stat(destino); errStat == nil {
			os.Remove(tmp.Name())
			return nil
		}
		return err
	}
	return nil
}

// esperaDoCelular: quanto o pedido de reenvio espera a resposta do celular. A tela espera
// 90 s pelo /api/download, então sobra tempo para o 2º download.
const esperaDoCelular = 20 * time.Second

// Pedidos de reenvio de mídia esperando o celular, pelo id da mensagem: um por vez para cada id.
// O canal tem espaço para 1 resposta e nunca é fechado; quem pediu tira a entrada ao sair.
var (
	reenviosMu        sync.Mutex
	reenviosPendentes = map[types.MessageID]chan *events.MediaRetry{}
)

// registrarReenvio reserva o id; false se já há um pedido em andamento para ele.
func registrarReenvio(id types.MessageID) (chan *events.MediaRetry, bool) {
	reenviosMu.Lock()
	defer reenviosMu.Unlock()
	if _, existe := reenviosPendentes[id]; existe {
		return nil, false
	}
	ch := make(chan *events.MediaRetry, 1)
	reenviosPendentes[id] = ch
	return ch, true
}

// soltarReenvio tira o pedido (só se ainda for o mesmo canal).
func soltarReenvio(id types.MessageID, ch chan *events.MediaRetry) {
	reenviosMu.Lock()
	defer reenviosMu.Unlock()
	if reenviosPendentes[id] == ch {
		delete(reenviosPendentes, id)
	}
}

// entregarReenvio é chamado pelo tratador de eventos do whatsmeow: nunca bloqueia
// (canal com espaço para 1; resposta repetida é descartada).
func entregarReenvio(evt *events.MediaRetry) {
	reenviosMu.Lock()
	defer reenviosMu.Unlock()
	ch, ok := reenviosPendentes[evt.MessageID]
	if !ok {
		fmt.Printf("Resposta de reenvio de mídia sem pedido esperando (mensagem %s)\n", limpo(string(evt.MessageID)))
		return
	}
	select {
	case ch <- evt:
	default:
	}
}

// infoParaReenvio monta o MessageInfo que o SendMediaRetryReceipt usa (id, conversa, remetente,
// se fui eu, se é grupo) a partir do que o messages guarda. O remetente gravado é só o número
// (vira @s.whatsapp.net) ou "<user>@lid"; mensagem minha leva o meu próprio JID.
func infoParaReenvio(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (*types.MessageInfo, error) {
	var remetente sql.NullString
	var minha sql.NullBool
	if err := messageStore.db.QueryRow(
		"SELECT sender, is_from_me FROM messages WHERE id = ? AND chat_jid = ?", messageID, chatJID,
	).Scan(&remetente, &minha); err != nil {
		return nil, fmt.Errorf("mensagem não encontrada: %v", err)
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return nil, fmt.Errorf("chat_jid inválido: %v", err)
	}
	info := &types.MessageInfo{ID: types.MessageID(messageID)}
	info.Chat = chat
	info.IsGroup = chat.Server == types.GroupServer
	info.IsFromMe = minha.Valid && minha.Bool

	switch {
	case info.IsFromMe:
		if client.Store.ID == nil {
			return nil, fmt.Errorf("ponte sem sessão do WhatsApp")
		}
		info.Sender = client.Store.ID.ToNonAD()
	case strings.Contains(remetente.String, "@"):
		s, err := types.ParseJID(remetente.String)
		if err != nil {
			return nil, fmt.Errorf("remetente inválido: %v", err)
		}
		info.Sender = s.ToNonAD()
	case remetente.String != "":
		// Telefone tem no máximo 15 dígitos (E.164): mais que isso é LID gravado sem o "@lid"
		servidor := types.DefaultUserServer
		if len(remetente.String) > 15 {
			servidor = types.HiddenUserServer
		}
		info.Sender = types.NewJID(remetente.String, servidor)
	case !info.IsGroup:
		info.Sender = chat // conversa individual: o remetente é o outro lado
	default:
		// em grupo o celular precisa do participante
		return nil, fmt.Errorf("mensagem de grupo sem remetente gravado")
	}
	return info, nil
}

// pedirReenvioAoCelular pede ao celular que suba de novo a mídia expirada e espera a resposta
// (até esperaDoCelular). Devolve o caminho novo (direct path) para baixar.
func pedirReenvioAoCelular(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string, mediaKey []byte) (string, error) {
	const naoTem = "Mídia expirada e o celular não tem mais o arquivo"

	info, err := infoParaReenvio(client, messageStore, messageID, chatJID)
	if err != nil {
		return "", fmt.Errorf("Mídia expirada e não deu para pedir ao celular (%v)", err)
	}

	// Registra antes de mandar: a resposta pode chegar antes de o envio voltar.
	ch, ok := registrarReenvio(info.ID)
	if !ok {
		return "", errors.New("Mídia expirada; já estou pedindo essa mídia ao celular, tente de novo em alguns segundos")
	}
	defer soltarReenvio(info.ID, ch)

	// Em grupo o celular acha a mensagem pelo participante, gravado pelo telefone ou pelo LID
	// (grupos novos usam LID). Tenta a forma gravada e, sem resposta ou "não achei", a outra.
	// Conversa individual por LID é gravada pelo telefone (handleMessage): o celular pode
	// guardar pelo LID, então a 2ª tentativa troca a conversa (e o remetente) pela outra forma.
	type tentativa struct{ chat, remetente types.JID }
	tentativas := []tentativa{{info.Chat, info.Sender}}
	if info.IsGroup {
		if alt := outraFormaDoRemetente(client, info); !alt.IsEmpty() && alt != info.Sender {
			tentativas = append(tentativas, tentativa{info.Chat, alt})
		}
	} else if chatAlt := outraFormaDoChat(client, info.Chat); !chatAlt.IsEmpty() && chatAlt != info.Chat {
		remAlt := chatAlt // o remetente é o outro lado
		if info.IsFromMe {
			remAlt = outraFormaDoRemetente(client, info) // eu, na outra forma
			if remAlt.IsEmpty() {
				remAlt = info.Sender
			}
		}
		tentativas = append(tentativas, tentativa{chatAlt, remAlt})
	}
	ultimoErro := errors.New("O celular não respondeu (precisa estar ligado e com internet)")
	for _, t := range tentativas {
		info.Chat, info.Sender = t.chat, t.remetente
		if err := client.SendMediaRetryReceipt(context.Background(), info, mediaKey); err != nil {
			return "", fmt.Errorf("Mídia expirada e não deu para pedir ao celular (%v)", err)
		}
		caminho, err, tentarOutra := esperarReenvio(ch, mediaKey, naoTem)
		if err == nil {
			return caminho, nil
		}
		// "o celular não tem" vale mais que "não respondeu" de outra tentativa
		if ultimoErro.Error() != naoTem {
			ultimoErro = err
		}
		if !tentarOutra {
			return "", err
		}
	}
	return "", ultimoErro
}

// esperarReenvio espera a resposta do celular a um pedido. tentarOutra=true quando vale
// repetir o pedido com a outra forma do remetente (sem resposta, ou o celular não achou).
func esperarReenvio(ch chan *events.MediaRetry, mediaKey []byte, naoTem string) (string, error, bool) {
	espera := time.NewTimer(esperaDoCelular)
	defer espera.Stop()
	select {
	case evt := <-ch:
		notif, err := whatsmeow.DecryptMediaRetryNotification(evt, mediaKey)
		if errors.Is(err, whatsmeow.ErrMediaNotAvailableOnPhone) {
			return "", errors.New(naoTem), true
		}
		if err != nil {
			return "", fmt.Errorf("Mídia expirada e a resposta do celular não abriu (%v)", err), false
		}
		switch notif.GetResult() {
		case waMmsRetry.MediaRetryNotification_SUCCESS:
			caminho := notif.GetDirectPath()
			if !strings.HasPrefix(caminho, "/") {
				return "", errors.New("Mídia expirada e o celular respondeu sem o endereço novo"), false
			}
			return caminho, nil, false
		case waMmsRetry.MediaRetryNotification_NOT_FOUND:
			return "", errors.New(naoTem), true
		default:
			return "", fmt.Errorf("%s (resposta %s)", naoTem, notif.GetResult()), false
		}
	case <-espera.C:
		return "", errors.New("O celular não respondeu (precisa estar ligado e com internet)"), true
	}
}

// outraFormaDoRemetente: o LID de quem foi gravado pelo telefone, ou o telefone de quem foi
// gravado pelo LID. Vazio se a ponte não souber.
func outraFormaDoRemetente(client *whatsmeow.Client, info *types.MessageInfo) types.JID {
	s := info.Sender
	if info.IsFromMe {
		if s.Server == types.HiddenUserServer {
			return client.Store.GetJID().ToNonAD()
		}
		return client.Store.GetLID().ToNonAD()
	}
	var alt types.JID
	var err error
	if s.Server == types.HiddenUserServer {
		alt, err = client.Store.LIDs.GetPNForLID(context.Background(), s)
	} else {
		alt, err = client.Store.LIDs.GetLIDForPN(context.Background(), s)
	}
	if err == nil && !alt.IsEmpty() {
		return alt.ToNonAD()
	}
	// Sem o mapa: o mesmo número no outro servidor (gravações antigas não diziam se era LID)
	if s.Server == types.HiddenUserServer {
		return types.NewJID(s.User, types.DefaultUserServer)
	}
	return types.NewJID(s.User, types.HiddenUserServer)
}

// outraFormaDoChat: o LID da conversa individual gravada pelo telefone, ou o telefone da
// gravada pelo LID. Só pelo mapa do whatsmeow (o LID não é o número); vazio se não souber.
func outraFormaDoChat(client *whatsmeow.Client, chat types.JID) types.JID {
	var alt types.JID
	var err error
	switch chat.Server {
	case types.DefaultUserServer:
		alt, err = client.Store.LIDs.GetLIDForPN(context.Background(), chat)
	case types.HiddenUserServer:
		alt, err = client.Store.LIDs.GetPNForLID(context.Background(), chat)
	default:
		return types.EmptyJID
	}
	if err != nil || alt.IsEmpty() {
		return types.EmptyJID
	}
	return alt.ToNonAD()
}

// nomeDeArquivoSeguro deixa só o nome final (sem pasta), sem ":" nem caractere de controle
// nem os proibidos do Windows. Vazio, "." e ".." são recusados (ok=false).
// Tira também os de formato (Cf: U+202E, largura zero...): "boleto<RLO>fdp.exe" aparecia como PDF.
// O servidor.py tem a mesma regra.
func nomeDeArquivoSeguro(nome string) (string, bool) {
	nome = utf8Valido(nome)
	nome = filepath.Base(strings.ReplaceAll(nome, `\`, "/"))
	nome = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || strings.ContainsRune(`:/\<>"|?*`, r) {
			return -1
		}
		return r
	}, nome)
	nome = strings.TrimSpace(nome)
	if nome == "" || nome == "." || nome == ".." {
		return "", false
	}
	return nome, true
}

// componenteSeguro troca por "_" tudo fora de [0-9A-Za-z.@_-] (JID da conversa, id da mensagem).
func componenteSeguro(s string) (string, bool) {
	s = strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || strings.ContainsRune(".@_-", r) {
			return r
		}
		return '_'
	}, s)
	if s == "" || s == "." || s == ".." {
		return "", false
	}
	return s, true
}

// Extract direct path from a WhatsApp media URL
func extractDirectPathFromURL(url string) string {
	// The direct path is typically in the URL, we need to extract it
	// Example URL: https://mmg.whatsapp.net/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=...

	// Find the path part after the domain
	parts := strings.SplitN(url, ".net/", 2)
	if len(parts) < 2 {
		return url // Return original URL if parsing fails
	}

	// A query (oh=, oe=, _nc_sid=) é a assinatura do link: sem ela o CDN responde 403.
	// O whatsmeow monta "host + directPath + &hash=...", então ela PRECISA ficar; só o
	// "mms3=true" é acréscimo da URL e não faz parte do direct path.
	pathPart := strings.Replace(parts[1], "&mms3=true", "", 1)

	// Create proper direct path format
	return "/" + pathPart
}

// limiteDoCorpo: os pedidos são JSON pequenos (texto, caminho, ids); o arquivo vai pelo caminho.
const limiteDoCorpo = 64 << 10

// soChamadaLocal barra navegador (CSRF e DNS rebinding): Host exato, sem Origin e corpo JSON
// (JSON obriga o navegador a pedir licença antes, e a ponte nunca dá). Os chamadores de verdade
// (requests do MCP e urllib da tela) mandam JSON e nenhum Origin.
// Depois exige o token (Authorization: Bearer), que barra outro programa do PC sem o arquivo.
func soChamadaLocal(port int, token string, h http.HandlerFunc) http.HandlerFunc {
	hostIP := fmt.Sprintf("127.0.0.1:%d", port)
	hostNome := fmt.Sprintf("localhost:%d", port)
	return func(w http.ResponseWriter, r *http.Request) {
		_, temOrigin := r.Header["Origin"]
		tipo := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
		if (r.Host != hostIP && r.Host != hostNome) || temOrigin || !strings.HasPrefix(tipo, "application/json") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		// Lê o corpo inteiro antes de responder. Com "Connection: close" (o urllib manda) o Go
		// não lê o que sobrou, e o Windows fecha a conexão com RST: quem chamou recebia "conexão
		// cortada" em ~2% das vezes, e a tela dizia "ponte desligada" ou "envio não confirmado".
		// O 401 também sai depois de ler o corpo: o cliente relê o token e tenta de novo, e
		// precisa receber o 401, não a conexão cortada.
		corpo, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limiteDoCorpo))
		if err != nil {
			var grande *http.MaxBytesError
			if errors.As(err, &grande) {
				http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "Request body unreadable", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(corpo))
		if !tokenConfere(r, token) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

// Start a REST API server to expose the WhatsApp client functionality
// A porta já vem aberta pelo main (antes de conectar); erro do Serve vai para avisarFatal.
func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, listener net.Listener, port int, token string, avisarFatal func(string)) {
	mux := http.NewServeMux()
	// Handler for sending messages
	mux.HandleFunc("/api/send", soChamadaLocal(port, token, func(w http.ResponseWriter, r *http.Request) {
		modo := modoDeEnvio()
		if modo == "nenhum" {
			http.Error(w, "Envio desligado (somente leitura). Libere em envio.conf.", http.StatusForbidden)
			return
		}

		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Arquivo do disco: a pasta da ponte (store/whatsapp.db...) é recusada mais abaixo
		if req.MediaPath != "" && modo != "tudo" {
			http.Error(w, "Envio de arquivo desligado: envio.conf libera só texto.", http.StatusForbidden)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" {
			http.Error(w, "Message or media path is required", http.StatusBadRequest)
			return
		}

		// Nunca arquivo da pasta da ponte; o que segue lê o caminho já resolvido
		if req.MediaPath != "" {
			final, err := caminhoDeEnvio(req.MediaPath)
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, errArquivoDaPonte) {
					status = http.StatusForbidden
					fmt.Printf("Envio recusado (arquivo da ponte): %s\n", limpo(req.MediaPath))
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				json.NewEncoder(w).Encode(SendMessageResponse{Success: false, Message: err.Error(), Incerto: false})
				return
			}
			req.MediaPath = final
		}

		fmt.Printf("Pedido de envio: texto de %d caracteres, arquivo: %s\n", utf8.RuneCountInString(req.Message), limpo(req.MediaPath))

		// Send the message
		success, message, incerto, status := sendWhatsAppMessage(client, messageStore, req.Recipient, req.Message, req.MediaPath, req.ReplyToMessageID)
		fmt.Println("Message sent", success, limpo(message))
		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Set appropriate status code
		if !success {
			if status == 0 {
				status = http.StatusInternalServerError
			}
			w.WriteHeader(status)
		}

		// Send response
		json.NewEncoder(w).Encode(SendMessageResponse{
			Success: success,
			Message: message,
			Incerto: incerto,
		})
	}))

	mux.HandleFunc("/api/revoke", soChamadaLocal(port, token, handlerRevogar(client, messageStore)))

	// Handler for downloading media
	// Estado da ligação com o WhatsApp, para a tela dizer "ponte sem conexão" em vez de "ligada"
	mux.HandleFunc("/api/status", soChamadaLocal(port, token, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"conectado": client.IsConnected() && client.IsLoggedIn()})
	}))

	mux.HandleFunc("/api/download", soChamadaLocal(port, token, func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		// Download the media
		success, mediaType, filename, path, err := downloadMedia(client, messageStore, req.MessageID, req.ChatJID)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filename,
			Path:     path,
		})
	}))

	fmt.Printf("Starting REST API server on %s...\n", listener.Addr())

	// Serve só volta com erro: sem a porta a ponte não serve para nada, então sai
	// Tempos: cabeçalho e corpo (até 64 KiB) chegam logo; a resposta pode demorar o envio de um
	// arquivo grande ou o download com reenvio pelo celular (a tela espera 90 s), daí 10 min.
	servidor := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      10 * time.Minute,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	go func() {
		err := servidor.Serve(listener)
		avisarFatal(fmt.Sprintf("Servidor REST parou: %v", err))
	}()
}

func main() {
	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	// Porta antes de tudo: com outra ponte de pé, sai sem conectar ao WhatsApp
	// (conectar roubaria a sessão dela, que cairia por StreamReplaced).
	const portaREST = 8741
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", portaREST))
	if err != nil {
		fmt.Println("Ponte já está rodando (porta 8741 ocupada)")
		fmt.Printf("(%v)\n", err)
		os.Exit(1)
	}
	defer listener.Close()

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	// Create directory for database if it doesn't exist
	if err := os.MkdirAll("store", 0755); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		return
	}

	container, err := sqlstore.New(context.Background(), "sqlite3", "file:store/whatsapp.db?_foreign_keys=on", dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}

	// Initialize message store
	messageStore, err := NewMessageStore()
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()
	// Antes dos eventos: o StoreMessage reconhece a mesma pessoa no telefone e no @lid
	messageStore.outraForma = func(sender string) string { return remetenteNaOutraForma(client, sender) }

	// Conectar não é estar logado: estes eventos param o whatsmeow de vez, e a ponte
	// ficaria de pé sem receber nada. Avisam aqui e o main sai com código 1.
	fatal := make(chan string, 1)
	avisarFatal := func(motivo string) {
		select {
		case fatal <- motivo:
		default: // já tem um motivo na fila
		}
	}
	const msgDeslogado = "Desconectado do WhatsApp: escaneie o QR de novo (iniciar-whatsapp.cmd)"

	// REST atende já, antes de conectar: sem internet a porta responde "sem conexão"
	// (o envio confere IsConnected) em vez de ficar aberta e muda.
	// Token da API: env, store/api_token ou gerado agora. Só a origem vai para o log.
	token, origemDoToken, err := tokenDaAPI(os.Getenv("WHATSAPP_BRIDGE_TOKEN"), caminhoDoToken)
	if err != nil {
		logger.Errorf("Failed to load API token: %v", err)
		return
	}
	fmt.Printf("Token da API: %s\n", origemDoToken)
	startRESTServer(client, messageStore, listener, portaREST, token, avisarFatal)
	sairComErro := func(motivo string) {
		logger.Errorf("%s", motivo)
		client.Disconnect()
		messageStore.Close()
		os.Exit(1)
	}

	// Teto da espera de reconexão (AutoReconnectErrors × 2 s): 60 = 2 min. O whatsmeow só soma
	// no laço autoReconnect e só zera no login; conexão que abre e cai (503, stream error,
	// keepalive) soma sem passar pelo gancho, por isso o teto vale também nesses eventos.
	limitarEspera := func() {
		if client.AutoReconnectErrors > 60 {
			client.AutoReconnectErrors = 60
		}
	}

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.MediaRetry:
			// Resposta do celular a um pedido de reenvio de mídia (downloadMedia); não bloqueia
			entregarReenvio(v)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")

		case *events.Disconnected, *events.StreamError, *events.KeepAliveTimeout:
			limitarEspera()

		case *events.LoggedOut:
			avisarFatal(fmt.Sprintf("%s [motivo %s]", msgDeslogado, v.Reason))

		case *events.ClientOutdated:
			avisarFatal("WhatsApp recusou a ponte por versão velha: atualize o whatsmeow e recompile")

		case *events.TemporaryBan:
			avisarFatal(fmt.Sprintf("Conta suspensa temporariamente pelo WhatsApp: %s", limpo(v.String())))

		case *events.StreamReplaced:
			avisarFatal("Outra ponte entrou com esta mesma sessão; esta sai para não brigar com ela")

		case *events.ConnectFailure:
			// 500/503 o whatsmeow reconecta sozinho; os demais (que chegam aqui) ele abandona
			limitarEspera()
			if v.Reason.IsLoggedOut() {
				avisarFatal(fmt.Sprintf("%s [motivo %s]", msgDeslogado, v.Reason))
			} else if v.Reason != events.ConnectFailureInternalServerError && v.Reason != events.ConnectFailureServiceUnavailable {
				avisarFatal(fmt.Sprintf("WhatsApp recusou a conexão (%s %s); a ponte não reconecta sozinha", v.Reason, limpo(v.Message)))
			}
		}
	})

	// Create channel to track connection success
	connected := make(chan bool, 1)

	// Ctrl+C / encerramento: criado antes de conectar para valer também na espera da internet
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	// Connect to WhatsApp
	if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		// WA_PAIR_PHONE (só dígitos, com o país): código de 8 caracteres em vez do QR
		telefone, err := telefoneParaParear(os.Getenv("WA_PAIR_PHONE"))
		if err != nil {
			logger.Errorf("%v", err)
			return
		}
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		// Print QR code for pairing with phone
		// (Ctrl+C também vale aqui, sem esperar o QR expirar)
		pediuCodigo := false
	qrLoop:
		for {
			select {
			case <-exitChan:
				fmt.Println("Encerrado durante o pareamento.")
				client.Disconnect()
				return
			case motivo := <-fatal:
				sairComErro(motivo)
			case evt, ok := <-qrChan:
				if !ok {
					break qrLoop
				}
				if evt.Event == "code" && telefone != "" {
					// O canal do QR segue mandando códigos novos; o de telefone é pedido uma vez só.
					// Vai só para a saída, como o QR: a ponte não grava em arquivo. Mas o
					// iniciar-oculto.cmd manda a saída para o whatsapp.log: pareie pelo
					// iniciar-whatsapp.cmd. Vale enquanto o QR valeria (~2 a 3 min).
					if !pediuCodigo {
						pediuCodigo = true
						codigo, err := client.PairPhone(context.Background(), telefone, true, whatsmeow.PairClientChrome, "Chrome (Windows)")
						if err != nil {
							logger.Errorf("Failed to request pairing code: %v", err)
							client.Disconnect()
							return
						}
						fmt.Printf("\nNo celular: WhatsApp > Aparelhos conectados > Conectar aparelho > Conectar com número de telefone\n")
						fmt.Printf("Digite este código: %s\n\n", codigo)
					}
				} else if evt.Event == "code" {
					fmt.Println("\nScan this QR code with your WhatsApp app:")
					qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
				} else if evt.Event == "success" {
					connected <- true
					break qrLoop
				}
			}
		}

		// Wait for connection
		select {
		case <-connected:
			fmt.Println("\nSuccessfully connected and authenticated!")
		case <-exitChan:
			fmt.Println("Encerrado durante o pareamento.")
			client.Disconnect()
			return
		case motivo := <-fatal:
			sairComErro(motivo)
		case <-time.After(3 * time.Minute):
			logger.Errorf("Timeout waiting for QR code scan")
			return
		}
	} else {
		// Already logged in, just connect.
		// PC ligado sem internet: tenta de novo para sempre (10 s, 20 s, 40 s... até 2 min),
		// em vez de morrer e só voltar no próximo login do Windows.
		espera := 10 * time.Second
		for {
			err = client.Connect()
			if err == nil {
				break
			}
			// Sessão apagada (deslogado): tentar de novo não adianta
			if client.Store.ID == nil {
				sairComErro(fmt.Sprintf("%s [%v]", msgDeslogado, err))
			}
			logger.Errorf("Failed to connect: %v (nova tentativa em %s)", err, espera)
			select {
			case <-exitChan:
				fmt.Println("Encerrado antes de conectar.")
				return
			case <-time.After(espera):
			}
			espera *= 2
			if espera > 2*time.Minute {
				espera = 2 * time.Minute
			}
		}
		connected <- true
	}

	// Depois da 1ª conexão o whatsmeow reconecta sozinho (EnableAutoReconnect, padrão true)
	client.EnableAutoReconnect = true
	// A espera do whatsmeow é AutoReconnectErrors × 2 s e cresce sem fim (1 h depois de 30 min
	// sem internet). O gancho roda após cada falha, antes da próxima espera: teto de 60 = 2 min.
	client.AutoReconnectHook = func(error) bool {
		limitarEspera()
		return true
	}

	// Vigia: o whatsmeow pode desistir sem evento nenhum (515 cuja reconexão falha) e a ponte
	// ficaria de pé e muda. Caída há mais de 10 min seguidos: Disconnect + Connect, no máximo
	// 1 vez a cada 10 min. Não sai do programa. InitialAutoReconnect só vale para os Connect
	// do vigia (o main já conectou): erro de rede ali passa ao laço automático do whatsmeow.
	client.InitialAutoReconnect = true
	go vigiarConexao(client, logger)

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	// Queda logo após conectar só avisa: a reconexão automática cuida
	if !client.IsConnected() {
		logger.Warnf("Conexão ainda não estável; o whatsmeow segue reconectando")
	}

	fmt.Println("\n✓ Connected to WhatsApp! Type 'help' for commands.")

	// O servidor REST já está atendendo desde antes de conectar (ver startRESTServer acima)

	fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")

	// Wait for termination signal (ou um motivo fatal do WhatsApp)
	select {
	case <-exitChan:
	case motivo := <-fatal:
		sairComErro(motivo)
	}

	fmt.Println("Disconnecting...")
	// Disconnect client
	client.Disconnect()
}

// vigiarConexao roda depois da 1ª conexão boa. Confere a cada 30 s; caída há mais de
// tempoDeVigia, religa e espera mais tempoDeVigia antes de tentar de novo.
const tempoDeVigia = 10 * time.Minute

func vigiarConexao(client *whatsmeow.Client, logger waLog.Logger) {
	var caiuEm, ultimaTentativa time.Time
	for range time.Tick(30 * time.Second) {
		if client.IsConnected() {
			caiuEm = time.Time{}
			continue
		}
		agora := time.Now()
		if caiuEm.IsZero() {
			caiuEm = agora
			continue
		}
		if agora.Sub(caiuEm) < tempoDeVigia || agora.Sub(ultimaTentativa) < tempoDeVigia {
			continue
		}
		if client.Store.ID == nil {
			continue // deslogado: o LoggedOut já encerra a ponte
		}
		ultimaTentativa = agora
		logger.Warnf("Vigia: sem conexão há %s; religando (Disconnect + Connect)", agora.Sub(caiuEm).Round(time.Second))
		// Disconnect encerra o laço de reconexão do whatsmeow; com InitialAutoReconnect (ligado
		// no main), erro de rede no Connect devolve a tarefa a esse laço (até 2 min) em vez de parar.
		client.Disconnect()
		if err := client.Connect(); err != nil {
			logger.Errorf("Vigia: religar falhou (%v); nova tentativa em %s", err, tempoDeVigia)
		} else {
			logger.Infof("Vigia: Connect aceito; aguardando a conexão")
		}
	}
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", limpo(chatJID), limpo(existingName))
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", limpo(chatJID))

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", limpo(name))
	} else {
		// This is an individual contact
		logger.Infof("Getting name for contact: %s", limpo(chatJID))

		// Just use contact info (full name)
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err == nil && contact.FullName != "" {
			name = contact.FullName
		} else if sender != "" {
			// Fallback to sender
			name = sender
		} else {
			// Last fallback to JID
			name = jid.User
		}

		logger.Infof("Using contact name: %s", limpo(name))
	}

	return name
}

// Handle history sync events
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger) {
	fmt.Printf("Received history sync event with %d conversations\n", len(historySync.Data.Conversations))

	syncedCount := 0
	for _, conversation := range historySync.Data.Conversations {
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		chatJID := *conversation.ID

		// Try to parse the JID
		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", limpo(chatJID), err)
			continue
		}

		// Conversa individual por LID: mesmo telefone do handleMessage, para não abrir
		// uma 2ª conversa da mesma pessoa. Só troca quando achou o telefone.
		var alt types.JID
		if pn := conversation.GetPnJID(); pn != "" {
			if j, err := types.ParseJID(pn); err == nil {
				alt = j
			}
		}
		if pn := resolvePN(client, jid, alt); pn != jid {
			jid = pn.ToNonAD()
			chatJID = jid.String()
		}

		// Get appropriate chat name by passing the history sync conversation directly
		name := GetChatName(client, messageStore, jid, chatJID, conversation, "", logger)

		// Process messages
		messages := conversation.Messages
		if len(messages) > 0 {
			// Update chat with latest message timestamp
			latestMsg := messages[0]
			if latestMsg == nil || latestMsg.Message == nil {
				continue
			}

			// Get timestamp from message info
			timestamp := time.Time{}
			if ts := latestMsg.Message.GetMessageTimestamp(); ts != 0 {
				timestamp = time.Unix(int64(ts), 0)
			} else {
				continue
			}

			messageStore.StoreChat(chatJID, name, timestamp)

			// Store messages
			for _, msg := range messages {
				webMsg := msg.GetMessage()
				if webMsg == nil || webMsg.GetMessageTimestamp() == 0 {
					continue
				}
				timestamp := time.Unix(int64(webMsg.GetMessageTimestamp()), 0)

				// Reações guardadas dentro da própria mensagem
				reacoesDoHistorico(client, messageStore, jid, chatJID, webMsg)

				// Apagada para todos antes de o histórico chegar: vem só o aviso, sem a mensagem
				if webMsg.GetMessageStubType() == waWeb.WebMessageInfo_REVOKE && webMsg.GetMessage() == nil {
					if err := messageStore.MarcarApagada(webMsg.GetKey().GetID(), chatJID, timestamp); err != nil {
						logger.Warnf("Failed to mark history message as deleted: %v", err)
					}
					continue
				}
				if webMsg.GetMessage() == nil {
					continue
				}

				// Desembrulhada e com o autor certo (em grupo, o participante; não o grupo)
				evt, sender := eventoDoHistorico(client, jid, webMsg)
				isFromMe := evt.Info.IsFromMe

				// Reação, edição, apagada e voto: mexem em outra mensagem, não criam linha
				if e, ok := especialDoEvento(client, evt); ok {
					if _, err := messageStore.aplicarEspecial(e, chatJID, sender, isFromMe, timestamp); err != nil {
						logger.Warnf("Failed to store history %s: %v", e.tipo, err)
					}
					continue
				}

				// Extract text content
				content := extractTextContent(evt.Message)

				// Extract media info (hora da mensagem: o nome do arquivo de mídia sai dela)
				mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(evt.Message, timestamp)

				// Skip messages with no content and no media
				if content == "" && mediaType == "" {
					continue
				}

				err = messageStore.StoreMessage(
					evt.Info.ID,
					chatJID,
					sender,
					content,
					timestamp,
					isFromMe,
					mediaType,
					filename,
					url,
					mediaKey,
					fileSHA256,
					fileEncSHA256,
					fileLength,
				)
				if err != nil {
					logger.Warnf("Failed to store history message: %v", err)
				} else {
					syncedCount++
					// Sem o conteúdo nem o nome do arquivo no terminal: só tipo e tamanho
					logger.Infof("Stored message: [%s] %s: %s (%d caracteres)",
						timestamp.Format("2006-01-02 15:04:05"), limpo(chatJID), tipoDaMensagem(mediaType), utf8.RuneCountInString(content))
				}
			}
		}
	}

	fmt.Printf("History sync complete. Stored %d messages.\n", syncedCount)
}

// Request history sync from the server
func requestHistorySync(client *whatsmeow.Client) {
	if client == nil {
		fmt.Println("Client is not initialized. Cannot request history sync.")
		return
	}

	if !client.IsConnected() {
		fmt.Println("Client is not connected. Please ensure you are connected to WhatsApp first.")
		return
	}

	if client.Store.ID == nil {
		fmt.Println("Client is not logged in. Please scan the QR code first.")
		return
	}

	// Build and send a history sync request
	historyMsg := client.BuildHistorySyncRequest(nil, 100)
	if historyMsg == nil {
		fmt.Println("Failed to build history sync request.")
		return
	}

	_, err := client.SendMessage(context.Background(), types.JID{
		Server: "s.whatsapp.net",
		User:   "status",
	}, historyMsg)

	if err != nil {
		fmt.Printf("Failed to request history sync: %v\n", err)
	} else {
		fmt.Println("History sync requested. Waiting for server response...")
	}
}

// documentMimeType returns the mimetype WhatsApp needs to show a document with the right icon and extension
// Compactados ficam fixos: no Windows o mime do sistema vem do registro (.zip saía como
// application/x-zip-compressed, .rar/.7z como application/x-compressed).
func documentMimeType(ext string) string {
	switch ext {
	case "zip":
		return "application/zip"
	case "rar":
		return "application/vnd.rar"
	case "7z":
		return "application/x-7z-compressed"
	case "pdf":
		return "application/pdf"
	case "csv":
		return "text/csv"
	case "xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case "docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case "txt":
		return "text/plain"
	}
	if t := mime.TypeByExtension("." + ext); t != "" {
		return t
	}
	return "application/octet-stream"
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file.
// Arquivo malformado (página cortada, tabela de segmentos maior que o arquivo) não pode estourar
// índice: toda leitura confere o tamanho antes.
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	// O granule do Opus conta sempre a 48 kHz (RFC 7845 §4); a taxa do OpusHead é só a do
	// áudio original e não entra na conta da duração.
	const opusGranuleRate = 48000
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Cabeçalho da página: 27 bytes
		if i+27 > len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments > len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}
		// Página cortada no fim do arquivo: usa o que tem e para depois dela
		fim := i + pageSize
		if fim > len(data) {
			fim = len(data)
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// OpusHead: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
			pageData := data[i:fim]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+16 <= len(pageData) {
				preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
				sampleRate := binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
				foundOpusHead = true
				fmt.Printf("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
			}
		}

		// Keep track of last valid granule position (-1 = página sem pacote terminado)
		if granulePos != 0 && granulePos != math.MaxUint64 {
			lastGranule = granulePos
		}

		// Move to next page
		i = i + pageSize
	}

	if !foundOpusHead {
		fmt.Println("Warning: OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > uint64(preSkip) {
		// Formula for duration: (lastGranule - preSkip) / 48000
		durationSeconds := float64(lastGranule-uint64(preSkip)) / opusGranuleRate
		if durationSeconds > 300 {
			durationSeconds = 300
		}
		duration = uint32(math.Ceil(durationSeconds))
		fmt.Printf("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		fmt.Println("Warning: No valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		if durationEstimate > 300 {
			durationEstimate = 300
		}
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	fmt.Printf("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}
