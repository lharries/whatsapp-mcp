package main

// Lista de destinos (PR 400, contrato §3): destinos.conf opcional na raiz do repo, ao lado do
// envio.conf, lido a cada envio. Ausente ou sem entradas = todos liberados (como antes).

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// errDestinoForaDaLista vira 403 no /api/send (texto do contrato).
var errDestinoForaDaLista = errors.New("destino fora de destinos.conf")

// caminhoDosDestinos: ../destinos.conf a partir do executável, como o envio.conf.
func caminhoDosDestinos() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), "..", "destinos.conf"), nil
}

// lerDestinos devolve as entradas normalizadas (telefone só com dígitos, "<lid>@lid" ou o JID
// inteiro de grupo). ativa=false: arquivo ausente ou só com comentário/linha vazia.
// Linha que não se entende continua ativando a lista e não casa com ninguém (falha fechada:
// um erro de digitação não pode liberar todo mundo). Erro de leitura (não "não existe") volta
// como erro, e quem chama recusa o envio.
func lerDestinos(caminho string) (entradas map[string]bool, ativa bool, err error) {
	conteudo, err := os.ReadFile(caminho)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	entradas = map[string]bool{}
	for _, linha := range strings.Split(strings.TrimPrefix(string(conteudo), "\ufeff"), "\n") { // sem o BOM do Bloco de notas
		if i := strings.Index(linha, "#"); i >= 0 {
			linha = linha[:i]
		}
		linha = strings.TrimSpace(linha)
		if linha == "" {
			continue
		}
		ativa = true
		if e := normalizarDestino(linha); e != "" {
			entradas[e] = true
		}
	}
	return entradas, ativa, nil
}

// normalizarDestino: "+55 (11) 99999-8888" -> "5511999998888"; "5511...@s.whatsapp.net" ->
// "5511..."; "123@lid" -> "123@lid"; grupo e outros JIDs ficam inteiros. "" = não entendi.
func normalizarDestino(s string) string {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "@") {
		j, err := types.ParseJID(s)
		if err != nil || j.User == "" {
			return ""
		}
		j = j.ToNonAD()
		switch j.Server {
		case types.DefaultUserServer:
			return soDigitos(j.User)
		case types.HiddenUserServer:
			return j.User + "@lid"
		}
		return j.String()
	}
	for _, r := range s {
		if !strings.ContainsRune("0123456789+-() .", r) {
			return ""
		}
	}
	return soDigitos(s)
}

func soDigitos(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// candidatosDoDestino: as formas pelas quais o destino pode estar na lista. O JID resolvido
// (telefone canônico, LID ou grupo), a outra forma dele (telefone <-> LID, pelo mapa) e o número
// como foi pedido (celular brasileiro com e sem o 9: o WhatsApp devolve só uma das formas).
func candidatosDoDestino(pedido string, destino types.JID, outra types.JID) []string {
	var c []string
	for _, j := range []types.JID{destino, outra} {
		if j.IsEmpty() {
			continue
		}
		if e := normalizarDestino(j.ToNonAD().String()); e != "" {
			c = append(c, e)
		}
	}
	if e := normalizarDestino(pedido); e != "" {
		c = append(c, e)
	}
	return c
}

// destinoLiberado: lista inativa libera todos; ativa, só quem tem alguma forma nela.
func destinoLiberado(entradas map[string]bool, ativa bool, candidatos []string) bool {
	if !ativa {
		return true
	}
	for _, c := range candidatos {
		if entradas[c] {
			return true
		}
	}
	return false
}

// conferirDestino aplica o destinos.conf ao destino já resolvido. Erro = recusar o envio (403).
// Arquivo que existe mas não abre também recusa: na dúvida, não manda.
func conferirDestino(client *whatsmeow.Client, pedido string, destino types.JID) error {
	caminho, err := caminhoDosDestinos()
	if err != nil {
		fmt.Printf("destinos.conf: não achei a pasta da ponte (%v)\n", err)
		return errDestinoForaDaLista
	}
	entradas, ativa, err := lerDestinos(caminho)
	if err != nil {
		fmt.Printf("destinos.conf: não li o arquivo (%v)\n", err)
		return errDestinoForaDaLista
	}
	if !ativa {
		return nil
	}
	outra := types.EmptyJID
	if client != nil && client.Store != nil && client.Store.LIDs != nil {
		outra = outraFormaDoChat(client, destino.ToNonAD())
	}
	if destinoLiberado(entradas, ativa, candidatosDoDestino(pedido, destino, outra)) {
		return nil
	}
	return errDestinoForaDaLista
}
