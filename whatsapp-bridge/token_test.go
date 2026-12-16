package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestTokenDaAPI(t *testing.T) {
	pasta := t.TempDir()
	caminho := filepath.Join(pasta, "store", "api_token")

	// Sem env e sem arquivo: gera 64 hex e grava
	gerado, _, err := tokenDaAPI("", caminho)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(gerado) {
		t.Fatalf("token gerado fora do formato: %d caracteres", len(gerado))
	}
	// De novo: lê o mesmo do arquivo
	lido, origem, err := tokenDaAPI("", caminho)
	if err != nil || lido != gerado || origem != caminho {
		t.Fatalf("2ª leitura: igual=%v origem=%q err=%v", lido == gerado, origem, err)
	}
	// Env ganha do arquivo
	if t2, _, _ := tokenDaAPI("  do-env  ", caminho); t2 != "do-env" {
		t.Fatalf("env: %q", t2)
	}
	// Arquivo vazio conta como ausente
	if err := os.WriteFile(caminho, []byte("\n"), 0600); err != nil {
		t.Fatal(err)
	}
	novo, _, err := tokenDaAPI("", caminho)
	if err != nil || novo == "" || novo == gerado {
		t.Fatalf("arquivo vazio: novo=%q err=%v", novo, err)
	}
	if conteudo, _ := os.ReadFile(caminho); strings.TrimSpace(string(conteudo)) != novo {
		t.Fatal("token novo não foi gravado")
	}
}

func TestSoChamadaLocalComToken(t *testing.T) {
	const porta, token = 8741, "segredo-de-teste"
	chamou := false
	h := soChamadaLocal(porta, token, func(w http.ResponseWriter, r *http.Request) {
		chamou = true
		w.WriteHeader(http.StatusOK)
	})
	pedido := func(auth, host, corpo string) int {
		chamou = false
		r := httptest.NewRequest(http.MethodPost, "/api/send", strings.NewReader(corpo))
		r.Host = host
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code
	}
	certo := "127.0.0.1:8741"
	casos := []struct {
		nome, auth, host, corpo string
		quer                    int
	}{
		{"sem token", "", certo, "{}", http.StatusUnauthorized},
		{"token errado", "Bearer outro", certo, "{}", http.StatusUnauthorized},
		{"token sem Bearer", token, certo, "{}", http.StatusUnauthorized},
		{"token prefixo do certo", "Bearer segredo", certo, "{}", http.StatusUnauthorized},
		{"token certo", "Bearer " + token, certo, "{}", http.StatusOK},
		{"bearer minúsculo", "bearer " + token, "localhost:8741", "{}", http.StatusOK},
		{"host de fora, mesmo com token", "Bearer " + token, "evil.com:8741", "{}", http.StatusForbidden},
		{"corpo acima de 64 KiB", "Bearer " + token, certo, `{"m":"` + strings.Repeat("a", limiteDoCorpo) + `"}`, http.StatusRequestEntityTooLarge},
	}
	for _, c := range casos {
		t.Run(c.nome, func(t *testing.T) {
			if got := pedido(c.auth, c.host, c.corpo); got != c.quer {
				t.Fatalf("status %d, quer %d", got, c.quer)
			}
			if chamou != (c.quer == http.StatusOK) {
				t.Fatalf("handler chamado = %v", chamou)
			}
		})
	}
	// Token vazio na ponte nunca libera
	vazio := soChamadaLocal(porta, "", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	r := httptest.NewRequest(http.MethodPost, "/api/send", strings.NewReader("{}"))
	r.Host = certo
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer ")
	w := httptest.NewRecorder()
	vazio(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("token vazio: %d", w.Code)
	}
}

func TestTelefoneParaParear(t *testing.T) {
	casos := map[string]string{
		"":                    "",
		"5511999998888":       "5511999998888",
		"+55 (11) 99999-8888": "5511999998888",
	}
	for entrada, quer := range casos {
		if got, err := telefoneParaParear(entrada); err != nil || got != quer {
			t.Fatalf("%q: %q, %v", entrada, got, err)
		}
	}
	for _, ruim := range []string{"abc", "011999998888", "123", "5511999998888@s.whatsapp.net", "1234567890123456"} {
		if _, err := telefoneParaParear(ruim); err == nil {
			t.Fatalf("%q aceito", ruim)
		}
	}
}
