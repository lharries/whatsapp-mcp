package main

import (
	"os"
	"path/filepath"
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestDestinos(t *testing.T) {
	pasta := t.TempDir()
	escrever := func(conteudo string) string {
		c := filepath.Join(pasta, "destinos.conf")
		if err := os.WriteFile(c, []byte(conteudo), 0600); err != nil {
			t.Fatal(err)
		}
		return c
	}
	fone := types.NewJID(autorFone, types.DefaultUserServer)
	lid := types.NewJID(autorLID, types.HiddenUserServer)
	grupo, _ := types.ParseJID(grupoTeste)
	outro := types.NewJID(outroFone, types.DefaultUserServer)

	casos := []struct {
		nome     string
		conteudo *string // nil = arquivo ausente
		pedido   string
		destino  types.JID
		alt      types.JID
		libera   bool
	}{
		{"ausente libera todos", nil, outroFone, outro, types.EmptyJID, true},
		{"vazio libera todos", ptr(""), outroFone, outro, types.EmptyJID, true},
		{"só comentários libera todos", ptr("# ninguém ainda\n\n   # nada\n"), outroFone, outro, types.EmptyJID, true},
		{"número na lista", ptr("# família\n" + autorFone + "\n"), autorFone, fone, types.EmptyJID, true},
		{"número com enfeite e comentário na linha", ptr("+55 (11) 98888-7777  # Ana\r\n"), autorFone, fone, types.EmptyJID, true},
		{"fora da lista", ptr(autorFone + "\n"), outroFone, outro, types.EmptyJID, false},
		{"pedido por LID, lista por telefone (mapa)", ptr(autorFone + "\n"), lid.String(), lid, fone, true},
		{"pedido por LID sem mapa", ptr(autorFone + "\n"), lid.String(), lid, types.EmptyJID, false},
		{"lista por LID, pedido por telefone (mapa)", ptr(autorLID + "@lid\n"), autorFone, fone, lid, true},
		{"JID de telefone na lista", ptr(autorFone + "@s.whatsapp.net\n"), autorFone, fone, types.EmptyJID, true},
		{"grupo na lista", ptr(grupoTeste + "\n"), grupoTeste, grupo, types.EmptyJID, true},
		{"grupo fora da lista", ptr(autorFone + "\n"), grupoTeste, grupo, types.EmptyJID, false},
		{"celular com 9 pedido, canônico sem 9", ptr("5511988887777\n"), "5511988887777", types.NewJID("551188887777", types.DefaultUserServer), types.EmptyJID, true},
		{"linha inválida ativa a lista e não casa", ptr("fulano\n"), outroFone, outro, types.EmptyJID, false},
		{"BOM + só comentário libera todos", ptr("\uFEFF# ninguém ainda\n"), outroFone, outro, types.EmptyJID, true},
		{"BOM antes do número", ptr("\uFEFF" + autorFone + "\n"), autorFone, fone, types.EmptyJID, true},
	}
	for _, c := range casos {
		t.Run(c.nome, func(t *testing.T) {
			caminho := filepath.Join(pasta, "destinos.conf")
			os.Remove(caminho)
			if c.conteudo != nil {
				caminho = escrever(*c.conteudo)
			}
			entradas, ativa, err := lerDestinos(caminho)
			if err != nil {
				t.Fatal(err)
			}
			if got := destinoLiberado(entradas, ativa, candidatosDoDestino(c.pedido, c.destino, c.alt)); got != c.libera {
				t.Fatalf("liberado = %v, quer %v (entradas %v, ativa %v)", got, c.libera, entradas, ativa)
			}
		})
	}
}

func ptr(s string) *string { return &s }
