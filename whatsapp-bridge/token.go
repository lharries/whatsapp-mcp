package main

// Token da API local (ideia do PR 403, contrato §1): toda rota /api/* exige
// "Authorization: Bearer <token>". O token nunca vai para o log.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// caminhoDoToken: relativo à pasta de trabalho, como o resto da store/ (whatsapp-bridge/store/api_token).
const caminhoDoToken = "store/api_token"

// tokenDaAPI: WHATSAPP_BRIDGE_TOKEN (env) > arquivo > gera 32 bytes aleatórios, grava em hex no
// arquivo (gravação atômica) e usa. Arquivo vazio conta como ausente. origem diz de onde veio,
// para o log (nunca o valor).
func tokenDaAPI(env, caminho string) (token, origem string, err error) {
	if t := strings.TrimSpace(env); t != "" {
		return t, "variável WHATSAPP_BRIDGE_TOKEN", nil
	}
	conteudo, err := os.ReadFile(caminho)
	if err == nil {
		if t := strings.TrimSpace(string(conteudo)); t != "" {
			return t, caminho, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", fmt.Errorf("não li %s: %v", caminho, err)
	}
	bruto := make([]byte, 32)
	if _, err := rand.Read(bruto); err != nil {
		return "", "", err
	}
	token = hex.EncodeToString(bruto)
	pasta := filepath.Dir(caminho)
	if err := os.MkdirAll(pasta, 0755); err != nil {
		return "", "", err
	}
	if err := gravarAtomico(pasta, caminho, []byte(token+"\n")); err != nil {
		return "", "", fmt.Errorf("não gravei %s: %v", caminho, err)
	}
	return token, caminho + " (gerado agora)", nil
}

// tokenConfere: "Authorization: Bearer <token>", comparado em tempo constante.
func tokenConfere(r *http.Request, token string) bool {
	if token == "" {
		return false
	}
	cabecalho := r.Header.Get("Authorization")
	esquema, valor, ok := strings.Cut(cabecalho, " ")
	if !ok || !strings.EqualFold(esquema, "Bearer") {
		return false
	}
	valor = strings.TrimSpace(valor)
	return subtle.ConstantTimeCompare([]byte(valor), []byte(token)) == 1
}

// telefoneParaParear valida WA_PAIR_PHONE: só dígitos, com o código do país (aceita "+", espaço,
// "-", "(", ")" e "." como enfeite). Vazio = parear pelo QR, como sempre.
func telefoneParaParear(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case strings.ContainsRune("+-(). ", r):
		default:
			return "", errors.New("WA_PAIR_PHONE inválido: use só os dígitos do número, com o código do país (ex.: 5511999998888)")
		}
	}
	t := b.String()
	if len(t) < 8 || len(t) > 15 || strings.HasPrefix(t, "0") {
		return "", errors.New("WA_PAIR_PHONE inválido: use só os dígitos do número, com o código do país (ex.: 5511999998888)")
	}
	return t, nil
}
