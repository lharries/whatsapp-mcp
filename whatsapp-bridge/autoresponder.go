package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const defaultPromptTemplate = `Você está respondendo no WhatsApp como se fosse eu.
Chat JID: {{CHAT_JID}} | Remetente: {{SENDER}} | Mensagem gatilho: {{MESSAGE_ID}} | Motivo: {{REASON}}

Regras:
1. Chame get_message_context e list_messages (últimas 12 mensagens) nesse chat para entender o assunto e imitar meu jeito de escrever (curto, informal, português do Brasil, sem parecer assistente de IA).
2. Nunca revele que é um bot nem invente compromissos, valores, prazos ou senhas.
3. Se a pergunta exigir decisão minha (agenda, dinheiro, trabalho crítico), responda de forma natural que já vejo e confirmo em seguida.
4. Envie uma única resposta usando send_message para {{CHAT_JID}}.
{{KNOWLEDGE_CONTEXT}}`

var defaultCollectiveMentions = []string{"@todos", "@all", "@everyone"}

// ChatOverride permite sobrescrever prompt e conhecimento para um chat/grupo específico.
type ChatOverride struct {
	PromptFile     string   `json:"prompt_file,omitempty"`
	PromptTemplate string   `json:"prompt_template,omitempty"`
	ContextFiles   []string `json:"context_files,omitempty"`
	KnowledgeDirs  []string `json:"knowledge_dirs,omitempty"`
}

// AutoResponderConfig define as configurações de agente, conhecimento, prompt e segurança.
type AutoResponderConfig struct {
	Enabled              bool                    `json:"enabled"`
	Agent                string                  `json:"agent"`
	AgentBin             string                  `json:"agent_bin"`
	AgentArgs            []string                `json:"agent_args,omitempty"`
	AgyBin               string                  `json:"agy_bin,omitempty"` // Mantido para compatibilidade retroativa
	Model                string                  `json:"model,omitempty"`
	TimeoutSeconds       int                     `json:"timeout_seconds"`
	Workdir              string                  `json:"workdir"`
	PromptFile           string                  `json:"prompt_file,omitempty"`
	PromptTemplate       string                  `json:"prompt_template,omitempty"`
	ContextFiles         []string                `json:"context_files,omitempty"`
	KnowledgeDirs        []string                `json:"knowledge_dirs,omitempty"`
	MaxContextFileBytes  int                     `json:"max_context_file_bytes,omitempty"`
	AllowedChats         []string                `json:"allowed_chats"`
	CollectiveMentions   []string                `json:"collective_mentions,omitempty"`
	DebounceSeconds      int                     `json:"debounce_seconds"`
	GroupCooldownSeconds int                     `json:"group_cooldown_seconds"`
	TypingSeconds        float64                 `json:"typing_seconds,omitempty"`
	ChatOverrides        map[string]ChatOverride `json:"chat_overrides,omitempty"`
}

type pendingTrigger struct {
	timer      *time.Timer
	lastMsgID  string
	lastSender string
	reasons    map[string]struct{}
	isGroup    bool
}

// AutoResponder filtra mensagens recebidas e aciona a CLI configurada com debounce e cooldown.
type AutoResponder struct {
	client            *whatsmeow.Client
	logger            waLog.Logger
	cfg               AutoResponderConfig
	configDir         string
	allowedSet        map[string]struct{}
	collectiveRegexes []*regexp.Regexp
	mu                sync.Mutex
	pending           map[string]*pendingTrigger
	lastGroupReply    map[string]time.Time
	inFlight          map[string]bool
}

// NewAutoResponder carrega a configuração do arquivo JSON e inicializa o controlador.
func NewAutoResponder(client *whatsmeow.Client, logger waLog.Logger) *AutoResponder {
	cfgPath := os.Getenv("AUTORESPONDER_CONFIG")
	if cfgPath == "" {
		cfgPath = "autoresponder.json"
	}

	absCfgPath, err := filepath.Abs(cfgPath)
	if err != nil {
		absCfgPath = cfgPath
	}

	data, err := os.ReadFile(absCfgPath)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warnf("AutoResponder: erro ao ler %s: %v", absCfgPath, err)
		} else {
			logger.Infof("AutoResponder: %s não encontrado; recurso desativado", absCfgPath)
		}
		return nil
	}

	var cfg AutoResponderConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		logger.Warnf("AutoResponder: JSON inválido em %s: %v", absCfgPath, err)
		return nil
	}

	if !cfg.Enabled {
		logger.Infof("AutoResponder: desativado na configuração")
		return nil
	}

	applyConfigDefaults(&cfg)

	allowedSet := make(map[string]struct{}, len(cfg.AllowedChats))
	for _, jid := range cfg.AllowedChats {
		trimmed := strings.TrimSpace(jid)
		if trimmed != "" {
			allowedSet[trimmed] = struct{}{}
		}
	}

	if len(allowedSet) == 0 {
		logger.Warnf("AutoResponder: allowlist vazia; nenhuma resposta automática será disparada")
	} else {
		logger.Infof("AutoResponder: ativo (agente=%s, chats=%d, debounce=%ds, cooldown=%ds)",
			cfg.Agent, len(allowedSet), cfg.DebounceSeconds, cfg.GroupCooldownSeconds)
	}

	return &AutoResponder{
		client:            client,
		logger:            logger,
		cfg:               cfg,
		configDir:         filepath.Dir(absCfgPath),
		allowedSet:        allowedSet,
		collectiveRegexes: compileCollectiveMentionRegexes(cfg.CollectiveMentions),
		pending:           make(map[string]*pendingTrigger),
		lastGroupReply:    make(map[string]time.Time),
		inFlight:          make(map[string]bool),
	}
}

func applyConfigDefaults(cfg *AutoResponderConfig) {
	if cfg.Agent == "" {
		if len(cfg.AgentArgs) > 0 {
			cfg.Agent = "custom"
		} else {
			cfg.Agent = "agy"
		}
	}
	if cfg.DebounceSeconds <= 0 {
		cfg.DebounceSeconds = 5
	}
	if cfg.GroupCooldownSeconds <= 0 {
		cfg.GroupCooldownSeconds = 60
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = 90
	}
	if cfg.MaxContextFileBytes <= 0 {
		cfg.MaxContextFileBytes = 16384
	}
	if cfg.Workdir == "" {
		cfg.Workdir = ".."
	}
	if len(cfg.CollectiveMentions) == 0 {
		cfg.CollectiveMentions = defaultCollectiveMentions
	}
}

func compileCollectiveMentionRegexes(tokens []string) []*regexp.Regexp {
	regexes := make([]*regexp.Regexp, 0, len(tokens))
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		pattern := fmt.Sprintf(`(?i)(^|\s)%s(\b|$)`, regexp.QuoteMeta(tok))
		if re, err := regexp.Compile(pattern); err == nil {
			regexes = append(regexes, re)
		}
	}
	return regexes
}

// HandleIncoming avalia uma nova mensagem e agenda o disparo caso atenda às regras.
func (r *AutoResponder) HandleIncoming(msg *events.Message) {
	if r == nil || !r.cfg.Enabled || msg == nil || msg.Message == nil {
		return
	}

	// Nunca responde às próprias mensagens para evitar loop infinito
	if msg.Info.IsFromMe {
		return
	}

	// Ignora mensagens antigas de sincronização/reconexão
	if time.Since(msg.Info.Timestamp) > 2*time.Minute {
		return
	}

	chatJID := msg.Info.Chat.ToNonAD().String()
	isGroup := msg.Info.Chat.Server == types.GroupServer

	// Ignora status, newsletters e broadcasts
	if !isGroup && msg.Info.Chat.Server != types.DefaultUserServer && msg.Info.Chat.Server != types.HiddenUserServer {
		return
	}

	// Verifica allowlist (incluindo resolução de LID para número em DMs)
	canonicalChatJID, allowed := r.resolveAllowedChat(msg, chatJID)
	if !allowed {
		return
	}

	content := extractTextContent(msg.Message)
	if strings.TrimSpace(content) == "" {
		return
	}

	reason := r.matchTrigger(msg, isGroup, content)
	if reason == "" {
		return
	}

	sender := msg.Info.Sender.User
	if sender == "" {
		sender = msg.Info.Sender.String()
	}

	r.scheduleTrigger(canonicalChatJID, msg.Info.ID, sender, reason, isGroup)
}

func (r *AutoResponder) resolveAllowedChat(msg *events.Message, chatJID string) (string, bool) {
	if _, ok := r.allowedSet[chatJID]; ok {
		return chatJID, true
	}

	// Se a DM chegou via @lid, tenta mapear para o JID @s.whatsapp.net da allowlist
	if msg.Info.Chat.Server == types.HiddenUserServer {
		if !msg.Info.SenderAlt.IsEmpty() {
			alt := msg.Info.SenderAlt.ToNonAD().String()
			if _, ok := r.allowedSet[alt]; ok {
				return alt, true
			}
		}
		if r.client != nil && r.client.Store != nil && r.client.Store.LIDs != nil {
			if pn, err := r.client.Store.LIDs.GetPNForLID(context.Background(), msg.Info.Chat); err == nil && !pn.IsEmpty() {
				pnStr := pn.ToNonAD().String()
				if _, ok := r.allowedSet[pnStr]; ok {
					return pnStr, true
				}
			}
		}
	}

	return "", false
}

func (r *AutoResponder) matchTrigger(msg *events.Message, isGroup bool, content string) string {
	if !isGroup {
		return "DM recebida"
	}

	_, quotedParticipant, mentionedJIDs := extractContextInfo(msg.Message)

	if quotedParticipant != "" && r.isSelfJIDString(quotedParticipant) {
		return "Citação direta em grupo"
	}

	for _, mentioned := range mentionedJIDs {
		if r.isSelfJIDString(mentioned) {
			return "Menção direta em grupo"
		}
	}

	for _, re := range r.collectiveRegexes {
		if re.MatchString(content) {
			return "Menção coletiva em grupo"
		}
	}

	return ""
}

func (r *AutoResponder) isSelfJIDString(raw string) bool {
	if r.client == nil || r.client.Store == nil {
		return false
	}
	parsed, err := types.ParseJID(raw)
	if err != nil {
		return false
	}
	if r.client.Store.ID != nil && sameWhatsAppUser(parsed, *r.client.Store.ID) {
		return true
	}
	if !r.client.Store.LID.IsEmpty() && sameWhatsAppUser(parsed, r.client.Store.LID) {
		return true
	}
	return false
}

func sameWhatsAppUser(a, b types.JID) bool {
	return a.User != "" && a.User == b.User && a.Server == b.Server
}

func (r *AutoResponder) scheduleTrigger(chatJID, msgID, sender, reason string, isGroup bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if isGroup {
		if last, ok := r.lastGroupReply[chatJID]; ok {
			cooldown := time.Duration(r.cfg.GroupCooldownSeconds) * time.Second
			if time.Since(last) < cooldown {
				r.logger.Infof("AutoResponder: grupo %s em cooldown (%v restantes)", chatJID, cooldown-time.Since(last))
				return
			}
		}
	}

	p, exists := r.pending[chatJID]
	if exists {
		p.timer.Stop()
		p.lastMsgID = msgID
		p.lastSender = sender
		p.reasons[reason] = struct{}{}
	} else {
		p = &pendingTrigger{
			lastMsgID:  msgID,
			lastSender: sender,
			reasons:    map[string]struct{}{reason: {}},
			isGroup:    isGroup,
		}
		r.pending[chatJID] = p
	}

	delay := time.Duration(r.cfg.DebounceSeconds) * time.Second
	p.timer = time.AfterFunc(delay, func() {
		r.flushTrigger(chatJID)
	})
}

func (r *AutoResponder) flushTrigger(chatJID string) {
	r.mu.Lock()
	p, exists := r.pending[chatJID]
	if !exists {
		r.mu.Unlock()
		return
	}
	delete(r.pending, chatJID)

	if r.inFlight[chatJID] {
		r.mu.Unlock()
		r.logger.Infof("AutoResponder: execução já em andamento para %s; ignorando duplicata", chatJID)
		return
	}

	if p.isGroup {
		if last, ok := r.lastGroupReply[chatJID]; ok {
			cooldown := time.Duration(r.cfg.GroupCooldownSeconds) * time.Second
			if time.Since(last) < cooldown {
				r.mu.Unlock()
				return
			}
		}
	}

	r.inFlight[chatJID] = true
	lastMsgID := p.lastMsgID
	lastSender := p.lastSender
	isGroup := p.isGroup
	reasons := make([]string, 0, len(p.reasons))
	for k := range p.reasons {
		reasons = append(reasons, k)
	}
	r.mu.Unlock()

	go r.invokeAgent(chatJID, lastMsgID, lastSender, strings.Join(reasons, "; "), isGroup)
}

func (r *AutoResponder) resolvePath(raw string) string {
	if raw == "" || filepath.IsAbs(raw) {
		return raw
	}
	if strings.HasPrefix(raw, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, raw[2:])
		}
	}
	base := r.configDir
	if base == "" {
		base = "."
	}
	return filepath.Clean(filepath.Join(base, raw))
}

func (r *AutoResponder) resolveChatPromptAndContext(chatJID string) (promptTpl string, contextFiles []string, knowledgeDirs []string) {
	contextFiles = append([]string(nil), r.cfg.ContextFiles...)
	knowledgeDirs = append([]string(nil), r.cfg.KnowledgeDirs...)

	promptFile := r.cfg.PromptFile
	promptTpl = r.cfg.PromptTemplate

	if ov, ok := r.cfg.ChatOverrides[chatJID]; ok {
		if ov.PromptFile != "" {
			promptFile = ov.PromptFile
			promptTpl = ""
		} else if ov.PromptTemplate != "" {
			promptTpl = ov.PromptTemplate
			promptFile = ""
		}
		if len(ov.ContextFiles) > 0 {
			contextFiles = append(contextFiles, ov.ContextFiles...)
		}
		if len(ov.KnowledgeDirs) > 0 {
			knowledgeDirs = append(knowledgeDirs, ov.KnowledgeDirs...)
		}
	}

	if promptFile != "" {
		resolved := r.resolvePath(promptFile)
		if data, err := os.ReadFile(resolved); err == nil {
			promptTpl = string(data)
		} else {
			r.logger.Warnf("AutoResponder: não foi possível ler prompt_file %s: %v; usando fallback", resolved, err)
		}
	}

	if strings.TrimSpace(promptTpl) == "" {
		promptTpl = defaultPromptTemplate
	}

	return promptTpl, contextFiles, resolveUniquePaths(r.resolvePath, knowledgeDirs)
}

func resolveUniquePaths(resolver func(string) string, paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		resolved := resolver(p)
		if _, ok := seen[resolved]; ok {
			continue
		}
		seen[resolved] = struct{}{}
		out = append(out, resolved)
	}
	return out
}

func (r *AutoResponder) buildKnowledgeContext(contextFiles []string, knowledgeDirs []string) string {
	var sb strings.Builder

	resolvedFiles := resolveUniquePaths(r.resolvePath, contextFiles)
	for _, path := range resolvedFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			r.logger.Warnf("AutoResponder: não foi possível ler context_file %s: %v", path, err)
			continue
		}
		text := string(data)
		if len(text) > r.cfg.MaxContextFileBytes {
			text = text[:r.cfg.MaxContextFileBytes] + "\n[... conteúdo truncado pelo limite de segurança ...]"
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if sb.Len() == 0 {
			sb.WriteString("\nBase de conhecimento e diretrizes:\n")
		}
		sb.WriteString(fmt.Sprintf("\n--- %s ---\n%s\n", filepath.Base(path), text))
	}

	if len(knowledgeDirs) > 0 {
		if sb.Len() == 0 {
			sb.WriteString("\nBase de conhecimento e diretrizes:\n")
		}
		sb.WriteString("\nDiretórios disponíveis para consulta sob demanda (use apenas o que for pertinente à conversa):\n")
		for _, dir := range knowledgeDirs {
			sb.WriteString(fmt.Sprintf("- %s\n", dir))
		}
	}

	return sb.String()
}

func (r *AutoResponder) renderPrompt(chatJID, messageID, sender, reason string, isGroup bool) (string, []string) {
	tpl, contextFiles, knowledgeDirs := r.resolveChatPromptAndContext(chatJID)
	knowledgeCtx := r.buildKnowledgeContext(contextFiles, knowledgeDirs)

	hasKnowledgePlaceholder := strings.Contains(tpl, "{{KNOWLEDGE_CONTEXT}}")
	replacer := strings.NewReplacer(
		"{{CHAT_JID}}", chatJID,
		"{{MESSAGE_ID}}", messageID,
		"{{SENDER}}", sender,
		"{{REASON}}", reason,
		"{{IS_GROUP}}", strconv.FormatBool(isGroup),
		"{{KNOWLEDGE_CONTEXT}}", knowledgeCtx,
	)

	rendered := replacer.Replace(tpl)
	if !hasKnowledgePlaceholder && strings.TrimSpace(knowledgeCtx) != "" {
		rendered = strings.TrimRight(rendered, "\n") + "\n" + knowledgeCtx
	}
	return rendered, knowledgeDirs
}

// buildAgentCommand monta o binário e os argumentos conforme o preset ou configuração customizada.
func buildAgentCommand(cfg AutoResponderConfig, prompt string, knowledgeDirs []string) (string, []string, error) {
	agent := strings.ToLower(strings.TrimSpace(cfg.Agent))
	if agent == "" {
		if len(cfg.AgentArgs) > 0 {
			agent = "custom"
		} else {
			agent = "agy"
		}
	}

	bin := strings.TrimSpace(cfg.AgentBin)
	if bin == "" && agent == "agy" {
		bin = strings.TrimSpace(cfg.AgyBin)
	}

	// Modo customizado quando agent_args explícitos são fornecidos
	if len(cfg.AgentArgs) > 0 || agent == "custom" {
		if bin == "" {
			return "", nil, fmt.Errorf("agent_bin é obrigatório quando agent=custom ou agent_args está definido")
		}
		if len(cfg.AgentArgs) == 0 {
			return bin, []string{prompt}, nil
		}
		args := make([]string, 0, len(cfg.AgentArgs)+1)
		hasPromptPlaceholder := false
		for _, a := range cfg.AgentArgs {
			if strings.Contains(a, "{{PROMPT}}") {
				hasPromptPlaceholder = true
			}
			a = strings.ReplaceAll(a, "{{PROMPT}}", prompt)
			a = strings.ReplaceAll(a, "{{MODEL}}", cfg.Model)
			args = append(args, a)
		}
		if !hasPromptPlaceholder {
			args = append(args, prompt)
		}
		return bin, args, nil
	}

	switch agent {
	case "agy":
		if bin == "" {
			bin = "agy"
		}
		args := []string{"-p", prompt, "--dangerously-skip-permissions"}
		if cfg.Model != "" {
			args = append(args, "--model", cfg.Model)
		}
		for _, dir := range knowledgeDirs {
			args = append(args, "--add-dir", dir)
		}
		return bin, args, nil

	case "claude":
		if bin == "" {
			bin = "claude"
		}
		args := []string{"-p", prompt, "--dangerously-skip-permissions"}
		if cfg.Model != "" {
			args = append(args, "--model", cfg.Model)
		}
		for _, dir := range knowledgeDirs {
			args = append(args, "--add-dir", dir)
		}
		return bin, args, nil

	case "codex":
		if bin == "" {
			bin = "codex"
		}
		args := []string{"exec", "--full-auto"}
		if cfg.Model != "" {
			args = append(args, "--model", cfg.Model)
		}
		for _, dir := range knowledgeDirs {
			args = append(args, "--add-dir", dir)
		}
		args = append(args, prompt)
		return bin, args, nil

	case "opencode":
		if bin == "" {
			bin = "opencode"
		}
		args := []string{"run"}
		if cfg.Model != "" {
			args = append(args, "--model", cfg.Model)
		}
		args = append(args, prompt)
		return bin, args, nil

	default:
		return "", nil, fmt.Errorf("agente %q não reconhecido (use agy, claude, codex, opencode ou custom)", cfg.Agent)
	}
}

func (r *AutoResponder) invokeAgent(chatJID, messageID, sender, reason string, isGroup bool) {
	defer func() {
		r.mu.Lock()
		delete(r.inFlight, chatJID)
		r.mu.Unlock()
	}()

	prompt, knowledgeDirs := r.renderPrompt(chatJID, messageID, sender, reason, isGroup)
	bin, args, err := buildAgentCommand(r.cfg, prompt, knowledgeDirs)
	if err != nil {
		r.logger.Warnf("AutoResponder: configuração inválida do agente: %v", err)
		return
	}

	timeout := time.Duration(r.cfg.TimeoutSeconds) * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = r.resolvePath(r.cfg.Workdir)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	r.logger.Infof("AutoResponder: disparando %s para %s (motivo: %s)", r.cfg.Agent, chatJID, reason)
	if err := cmd.Run(); err != nil {
		r.logger.Warnf("AutoResponder: falha ao executar %s para %s: %v | stderr: %s",
			bin, chatJID, err, strings.TrimSpace(stderr.String()))
		return
	}

	if isGroup {
		r.mu.Lock()
		r.lastGroupReply[chatJID] = time.Now()
		r.mu.Unlock()
	}

	r.logger.Infof("AutoResponder: resposta concluída para %s", chatJID)
}

// TypingDelayFor retorna o tempo de presença "digitando..." caso o chat esteja com resposta automática em andamento.
func (r *AutoResponder) TypingDelayFor(recipient string) time.Duration {
	if r == nil || r.cfg.TypingSeconds <= 0 {
		return 0
	}

	recipient = strings.TrimSpace(recipient)
	if recipient == "" {
		return 0
	}

	canonical := recipient
	if !strings.Contains(recipient, "@") {
		canonical = recipient + "@" + types.DefaultUserServer
	} else if parsed, err := types.ParseJID(recipient); err == nil {
		canonical = parsed.ToNonAD().String()
	}

	r.mu.Lock()
	active := r.inFlight[canonical]
	r.mu.Unlock()

	if !active {
		return 0
	}

	seconds := r.cfg.TypingSeconds
	if seconds > 10 {
		seconds = 10
	}
	return time.Duration(seconds * float64(time.Second))
}
