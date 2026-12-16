package main

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// O upsert deixa trocar o remetente quando o gravado é o próprio grupo (erro do histórico
// antigo), e continua não deixando outra pessoa sobrescrever uma mensagem de verdade.
func TestUpsertCorrigeRemetenteDeGrupo(t *testing.T) {
	s := storeDeTeste(t)
	gravar(t, s, "G1", grupoTeste, grupoUser, "oi", false)
	gravar(t, s, "G1", grupoTeste, autorFone, "oi", false)
	if l, _ := lerLinha(t, s, "G1", grupoTeste); l.sender != autorFone {
		t.Fatalf("grupo como autor não foi corrigido: %q", l.sender)
	}
	// Forma "<id>@g.us" também conta como o grupo
	gravar(t, s, "G2", grupoTeste, grupoTeste, "oi", false)
	gravar(t, s, "G2", grupoTeste, autorFone, "oi", false)
	if l, _ := lerLinha(t, s, "G2", grupoTeste); l.sender != autorFone {
		t.Fatalf("grupo@g.us como autor não foi corrigido: %q", l.sender)
	}
	// Autor de verdade não é trocado por outro, nem pelo grupo de novo
	gravar(t, s, "G1", grupoTeste, outroFone, "trocado", false)
	gravar(t, s, "G1", grupoTeste, grupoUser, "trocado", false)
	if l, _ := lerLinha(t, s, "G1", grupoTeste); l.sender != autorFone || l.content != "oi" {
		t.Fatalf("mensagem de verdade sobrescrita: %+v", l)
	}
	// Em conversa individual, o "grupo" não existe: id do chat como remetente segue a regra antiga
	individual := outroFone + "@s.whatsapp.net"
	gravar(t, s, "I1", individual, outroFone, "oi", false)
	gravar(t, s, "I1", individual, autorFone, "outro", false)
	if l, _ := lerLinha(t, s, "I1", individual); l.sender != outroFone || l.content != "oi" {
		t.Fatalf("individual sobrescrita: %+v", l)
	}
}

// A migração acrescenta colunas e tabela num banco da ponte antiga e pode rodar de novo.
func TestMigrarEsquema(t *testing.T) {
	caminho := filepath.Join(t.TempDir(), "antigo.db")
	db, err := sql.Open("sqlite3", "file:"+caminho)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
		CREATE TABLE messages (id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP, is_from_me BOOLEAN,
			media_type TEXT, filename TEXT, url TEXT, media_key BLOB, file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
			PRIMARY KEY (id, chat_jid));
		INSERT INTO chats VALUES ('c', 'C', '2026-01-01');
		INSERT INTO messages (id, chat_jid, sender, content) VALUES ('m', 'c', 's', 'guardado');`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		s, err := abrirMessageStore(caminho)
		if err != nil {
			t.Fatalf("abertura %d: %v", i+1, err)
		}
		l, ok := lerLinha(t, s, "m", "c")
		var n int
		errR := s.db.QueryRow("SELECT COUNT(*) FROM reactions").Scan(&n)
		s.Close()
		if !ok || l.content != "guardado" || l.editada || l.apagada || errR != nil {
			t.Fatalf("abertura %d: linha %+v (%v), reactions %v", i+1, l, ok, errR)
		}
	}
}

// Edição só pelo autor: minha por mim; de outro pelo mesmo remetente (também na outra forma).
func TestEdicaoSoPeloAutor(t *testing.T) {
	s := storeDeTeste(t)
	s.outraForma = func(sender string) string {
		if sender == autorLID+"@lid" {
			return autorLIDFon
		}
		return ""
	}
	gravar(t, s, "E1", grupoTeste, autorFone, "original", false)
	gravar(t, s, "E2", grupoTeste, euTelefone, "minha", true)
	gravar(t, s, "E3", grupoTeste, autorLIDFon, "do lid", false)
	quando := time.Unix(2000, 0)

	casos := []struct {
		nome, id, editor string
		souEu            bool
		muda             bool
	}{
		{"outro editando a de alguém", "E1", outroFone, false, false},
		{"eu editando a de outro", "E1", euTelefone, true, false},
		{"o autor", "E1", autorFone, false, true},
		{"outro editando a minha", "E2", outroFone, false, false},
		{"alguém com o meu número mas não is_from_me", "E2", euTelefone, false, false},
		{"eu editando a minha", "E2", euTelefone, true, true},
		{"autor pelo LID, gravado pelo telefone", "E3", autorLID + "@lid", false, true},
		{"original que não existe", "E9", autorFone, false, false},
	}
	for _, c := range casos {
		t.Run(c.nome, func(t *testing.T) {
			antes, _ := lerLinha(t, s, c.id, grupoTeste)
			ok, err := s.AplicarEdicao(c.id, grupoTeste, c.editor, c.souEu, "novo "+c.nome, quando)
			if err != nil {
				t.Fatal(err)
			}
			depois, _ := lerLinha(t, s, c.id, grupoTeste)
			if ok != c.muda || (c.muda && (depois.content != "novo "+c.nome || !depois.editada)) || (!c.muda && depois != antes) {
				t.Fatalf("ok=%v, antes %+v, depois %+v", ok, antes, depois)
			}
		})
	}
	// Texto vazio nunca apaga o conteúdo
	if ok, _ := s.AplicarEdicao("E1", grupoTeste, autorFone, false, "", quando); ok {
		t.Fatal("edição vazia aplicada")
	}
}

// Reação: entra, troca, sai com emoji vazio; a mais velha não desfaz a mais nova.
func TestReacao(t *testing.T) {
	s := storeDeTeste(t)
	emojiDe := func(sender string) string {
		var e string
		if err := s.db.QueryRow("SELECT emoji FROM reactions WHERE message_id = 'X' AND chat_jid = ? AND sender = ?", grupoTeste, sender).Scan(&e); err != nil {
			return "(nenhuma)"
		}
		return e
	}
	t1, t2, t3 := time.Unix(100, 0), time.Unix(200, 0), time.Unix(300, 0)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.GravarReacao("X", grupoTeste, autorFone, "👍", t1))
	must(s.GravarReacao("X", grupoTeste, outroFone, "😂", t1))
	if emojiDe(autorFone) != "👍" || emojiDe(outroFone) != "😂" {
		t.Fatal("reações não gravadas")
	}
	must(s.GravarReacao("X", grupoTeste, autorFone, "❤️", t2))
	if emojiDe(autorFone) != "❤️" {
		t.Fatal("reação não trocada")
	}
	must(s.GravarReacao("X", grupoTeste, autorFone, "👍", t1)) // velha, chegando depois
	if emojiDe(autorFone) != "❤️" {
		t.Fatal("reação velha desfez a nova")
	}
	must(s.GravarReacao("X", grupoTeste, autorFone, "", t3))
	if emojiDe(autorFone) != "(nenhuma)" || emojiDe(outroFone) != "😂" {
		t.Fatal("remoção errada")
	}
	must(s.GravarReacao("Y", grupoTeste, autorFone, "", t3)) // tirar o que não existe não dá erro
}

func TestApagada(t *testing.T) {
	s := storeDeTeste(t)
	gravar(t, s, "D1", grupoTeste, autorFone, "vou apagar", false)
	e, ok := classificarEspecial(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("D1")}}})
	if !ok || e.tipo != "apagada" || e.alvo != "D1" {
		t.Fatalf("classificação: %+v %v", e, ok)
	}
	if _, err := s.aplicarEspecial(e, grupoTeste, autorFone, false, time.Unix(3000, 0)); err != nil {
		t.Fatal(err)
	}
	l, _ := lerLinha(t, s, "D1", grupoTeste)
	if !l.apagada || l.content != "vou apagar" {
		t.Fatalf("apagada: %+v", l)
	}
}

func TestApagadaSoPeloAutor(t *testing.T) {
	s := storeDeTeste(t)
	gravar(t, s, "D2", grupoTeste, autorFone, "do autor", false)
	gravar(t, s, "D3", grupoTeste, euTelefone, "minha", true)
	e := func(id string) especial { return especial{tipo: "apagada", alvo: id} }
	quando := time.Unix(3000, 0)
	// outro membro do grupo "apagando" a mensagem do autor e a minha: nada muda
	for _, id := range []string{"D2", "D3"} {
		if _, err := s.aplicarEspecial(e(id), grupoTeste, outroFone, false, quando); err != nil {
			t.Fatal(err)
		}
		if l, _ := lerLinha(t, s, id, grupoTeste); l.apagada {
			t.Fatalf("%s marcada como apagada por quem não é o autor", id)
		}
	}
	if _, err := s.aplicarEspecial(e("D3"), grupoTeste, euTelefone, true, quando); err != nil {
		t.Fatal(err)
	}
	if l, _ := lerLinha(t, s, "D3", grupoTeste); !l.apagada {
		t.Fatal("eu apagando a minha devia marcar")
	}
}

func TestClassificarEspecial(t *testing.T) {
	grupo, _ := types.ParseJID(grupoTeste)
	// A edição como sai do whatsmeow (editedMessage > protocolMessage), depois do desembrulho
	edit := desembrulhar((&clienteNulo{}).buildEdit(grupo, "ORIG", texto("novo")))
	e, ok := classificarEspecial(edit)
	if !ok || e.tipo != "edicao" || e.alvo != "ORIG" || e.novo != "novo" {
		t.Fatalf("edição: %+v %v", e, ok)
	}
	// Edição de legenda de mídia
	e, ok = classificarEspecial(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key: &waCommon.MessageKey{ID: proto.String("IMG")}, EditedMessage: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("legenda nova")}}}})
	if !ok || e.novo != "legenda nova" {
		t.Fatalf("edição de legenda: %+v", e)
	}
	e, ok = classificarEspecial(&waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: &waCommon.MessageKey{ID: proto.String("R")}, Text: proto.String(""), SenderTimestampMS: proto.Int64(5000)}})
	if !ok || e.tipo != "reacao" || e.emoji != "" || !e.quando.Equal(time.UnixMilli(5000)) {
		t.Fatalf("reação tirada: %+v", e)
	}
	if e, ok = classificarEspecial(&waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{}}); !ok || e.tipo != "ignorar" {
		t.Fatalf("voto: %+v", e)
	}
	// Aviso de protocolo que não é edição nem apagada: não é especial (cai no "sem conteúdo")
	if _, ok = classificarEspecial(&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: waE2E.ProtocolMessage_EPHEMERAL_SETTING.Enum()}}); ok {
		t.Fatal("aviso de protocolo tratado como especial")
	}
	if _, ok = classificarEspecial(texto("oi")); ok {
		t.Fatal("texto comum tratado como especial")
	}
}

// clienteNulo só para montar a edição como o whatsmeow monta (BuildEdit não usa o cliente).
type clienteNulo struct{}

func (clienteNulo) buildEdit(chat types.JID, id string, novo *waE2E.Message) *waE2E.Message {
	return &waE2E.Message{EditedMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Key:           &waCommon.MessageKey{FromMe: proto.Bool(true), ID: proto.String(id), RemoteJID: proto.String(chat.String())},
		Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		EditedMessage: novo,
	}}}}
}

func TestTextoEspecial(t *testing.T) {
	casos := []struct {
		nome string
		msg  *waE2E.Message
		quer string
	}{
		{"enquete", &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{Name: proto.String("Almoço?"),
			Options: []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("Pizza")}, {OptionName: proto.String("Sushi")}}}},
			"📊 Enquete: Almoço? — Pizza / Sushi"},
		{"enquete V4 embrulhada", &waE2E.Message{PollCreationMessageV4: &waE2E.FutureProofMessage{Message: &waE2E.Message{
			PollCreationMessage: &waE2E.PollCreationMessage{Name: proto.String("Sim?"), Options: []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("Sim")}}}}}},
			"📊 Enquete: Sim? — Sim"},
		{"localização", &waE2E.Message{LocationMessage: &waE2E.LocationMessage{Name: proto.String("Padaria"), Address: proto.String("Rua A, 1"),
			DegreesLatitude: proto.Float64(-22.9), DegreesLongitude: proto.Float64(-43.2)}}, "📍 Localização: Padaria, Rua A, 1 (-22.900000, -43.200000)"},
		{"localização sem nome", &waE2E.Message{LocationMessage: &waE2E.LocationMessage{DegreesLatitude: proto.Float64(1), DegreesLongitude: proto.Float64(2)}},
			"📍 Localização: (1.000000, 2.000000)"},
		{"contato", &waE2E.Message{ContactMessage: &waE2E.ContactMessage{DisplayName: proto.String("Maria"),
			Vcard: proto.String("BEGIN:VCARD\nFN:Maria\nTEL;type=CELL;waid=5521999990000:+55 21 99999-0000\nEND:VCARD")}}, "👤 Contato: Maria (5521999990000)"},
		{"contato sem waid", &waE2E.Message{ContactMessage: &waE2E.ContactMessage{DisplayName: proto.String("João"),
			Vcard: proto.String("BEGIN:VCARD\nTEL;type=CELL:+55 21 3333-4444\nEND:VCARD")}}, "👤 Contato: João (+55 21 3333-4444)"},
		{"figurinha", &waE2E.Message{StickerMessage: &waE2E.StickerMessage{}}, "[figurinha]"},
	}
	for _, c := range casos {
		t.Run(c.nome, func(t *testing.T) {
			if got := extractTextContent(c.msg); got != c.quer {
				t.Fatalf("got %q, quer %q", got, c.quer)
			}
		})
	}
}
