package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

func parseEnvBool(v string) bool {
	v = strings.TrimSpace(v)
	return v == "1" || strings.EqualFold(v, "true")
}

// bridgeConfig holds runtime bridge settings loaded once from environment
// variables (or constructed explicitly in tests) so handlers and helpers do not
// rely on package-wide mutable globals.
type bridgeConfig struct {
	StoreDir             string
	Port                 int
	Offline              bool
	Token                string
	TokenWarnOnly        bool
	AllowUnauthenticated bool
	AccountName          string
	ExpectedIdentity     string
	MediaStagingDir      string
	Commit               string
}

func loadBridgeConfigFromEnv() bridgeConfig {
	storeDir := "store"
	if v := os.Getenv("WHATSAPP_STORE_DIR"); v != "" {
		storeDir = v
	}
	port := 8080
	if v := os.Getenv("WHATSAPP_PORT"); v != "" {
		if p, err := fmt.Sscanf(v, "%d", &port); p != 1 || err != nil || port < 0 {
			port = 8080
		}
	}
	return bridgeConfig{
		StoreDir:             storeDir,
		Port:                 port,
		Offline:              parseEnvBool(os.Getenv("WHATSAPP_OFFLINE")),
		Token:                strings.TrimSpace(os.Getenv("BRIDGE_TOKEN")),
		TokenWarnOnly:        strings.EqualFold(strings.TrimSpace(os.Getenv("BRIDGE_TOKEN_MODE")), "warn"),
		AllowUnauthenticated: parseEnvBool(os.Getenv("BRIDGE_ALLOW_UNAUTHENTICATED")),
		AccountName:          strings.TrimSpace(os.Getenv("WHATSAPP_ACCOUNT")),
		ExpectedIdentity:     strings.TrimSpace(os.Getenv("WHATSAPP_EXPECTED_JID")),
		MediaStagingDir:      strings.TrimSpace(os.Getenv("WHATSAPP_MEDIA_STAGING_DIR")),
		Commit:               buildCommit,
	}
}

// bridgeTokenHeaders are accepted in order. X-Inbox-Live-Token is kept for
// the Inbox Live alert script, which already sends it.
var bridgeTokenHeaders = []string{"X-Bridge-Token", "X-Inbox-Live-Token"}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "unauthorized"})
}

// requireBridgeToken returns true when the request may proceed. When
// BRIDGE_TOKEN is empty, it fails closed with 401 unless
// BRIDGE_ALLOW_UNAUTHENTICATED is explicitly enabled. When BRIDGE_TOKEN is set,
// a matching header is required (constant-time compare) unless warn mode is
// explicitly selected.
func (cfg bridgeConfig) requireBridgeToken(w http.ResponseWriter, r *http.Request) bool {
	if cfg.Token == "" {
		if cfg.AllowUnauthenticated {
			return true
		}
		fmt.Printf("auth: rejected %s %s (BRIDGE_TOKEN is not configured; fail closed)\n", r.Method, r.URL.Path)
		writeUnauthorized(w)
		return false
	}
	for _, h := range bridgeTokenHeaders {
		got := strings.TrimSpace(r.Header.Get(h))
		if got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(cfg.Token)) == 1 {
			return true
		}
	}
	if cfg.TokenWarnOnly {
		fmt.Printf("auth: WOULD reject %s %s (missing or wrong token; warn mode)\n", r.Method, r.URL.Path)
		return true
	}
	fmt.Printf("auth: rejected %s %s (missing or wrong token)\n", r.Method, r.URL.Path)
	writeUnauthorized(w)
	return false
}

// maskJID hides the phone/group number in a JID for logs: keeps the last
// 3 characters of the user part and the server, e.g. "***123@s.whatsapp.net".
func maskJID(s string) string {
	if s == "" {
		return ""
	}
	user, server := s, ""
	if i := strings.Index(s, "@"); i >= 0 {
		user, server = s[:i], s[i:]
	}
	if len(user) > 3 {
		user = "***" + user[len(user)-3:]
	} else {
		user = "***"
	}
	return user + server
}

var (
	rawJIDLogPattern            = regexp.MustCompile(`[0-9A-Za-z._:+-]+@(?:s\.whatsapp\.net|lid|g\.us)`)
	rawFormattedPhoneLogPattern = regexp.MustCompile(`\+?(?:\(\d{1,4}\)|\d{1,4})(?:[\s()-]+\d{1,5}){2,5}`)
	isoDateLogPattern           = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(?:\s+\d{1,2})?$`)
	rawPhoneLogPattern          = regexp.MustCompile(`\d+`)
)

func digitsOnly(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// redactLogText masks any raw WhatsApp JIDs (@s.whatsapp.net, @lid, @g.us),
// formatted phone numbers with separators (+, spaces, hyphens, parentheses),
// and any contiguous 7-18 digit phone/ID runs (even when adjacent to
// underscores or letters, such as in filenames) while preserving ISO dates and
// already-masked JIDs (***123@...).
func redactLogText(s string) string {
	if s == "" {
		return ""
	}
	out := rawJIDLogPattern.ReplaceAllStringFunc(s, func(match string) string {
		return maskJID(match)
	})
	out = rawFormattedPhoneLogPattern.ReplaceAllStringFunc(out, func(match string) string {
		trimmed := strings.TrimSpace(match)
		if isoDateLogPattern.MatchString(trimmed) {
			return match
		}
		digits := digitsOnly(trimmed)
		if len(digits) >= 7 && len(digits) <= 15 {
			return maskJID(digits)
		}
		return match
	})
	out = rawPhoneLogPattern.ReplaceAllStringFunc(out, func(match string) string {
		if len(match) >= 7 && len(match) <= 18 {
			return maskJID(match)
		}
		return match
	})
	return out
}

// redactErr formats err with raw JIDs and phone digits masked for safe logging.
func redactErr(err error) string {
	if err == nil {
		return ""
	}
	return redactLogText(err.Error())
}

// redactingLogger wraps any waLog.Logger (including Sub loggers) so formatted
// log output from bridge code and whatsmeow internals never emits raw JIDs or
// raw phone digits.
type redactingLogger struct {
	inner waLog.Logger
}

func newRedactingLogger(inner waLog.Logger) waLog.Logger {
	if inner == nil {
		return waLog.Noop
	}
	if _, already := inner.(*redactingLogger); already {
		return inner
	}
	return &redactingLogger{inner: inner}
}

func (l *redactingLogger) Errorf(msg string, args ...interface{}) {
	l.inner.Errorf("%s", redactLogText(fmt.Sprintf(msg, args...)))
}

func (l *redactingLogger) Warnf(msg string, args ...interface{}) {
	l.inner.Warnf("%s", redactLogText(fmt.Sprintf(msg, args...)))
}

func (l *redactingLogger) Infof(msg string, args ...interface{}) {
	l.inner.Infof("%s", redactLogText(fmt.Sprintf(msg, args...)))
}

func (l *redactingLogger) Debugf(msg string, args ...interface{}) {
	l.inner.Debugf("%s", redactLogText(fmt.Sprintf(msg, args...)))
}

func (l *redactingLogger) Sub(module string) waLog.Logger {
	return &redactingLogger{inner: l.inner.Sub(module)}
}

var (
	errChatLocked          = errors.New("chat is locked")
	errMediaPathNotAllowed = errors.New("media_path is outside allowed staging directory")
)

type lidResolver interface {
	ResolvePNForLID(lid types.JID) (types.JID, bool, error)
	LookupLIDForPN(pn types.JID) (types.JID, bool, error)
}

type whatsmeowLIDResolver struct {
	client *whatsmeow.Client
}

func (r whatsmeowLIDResolver) ResolvePNForLID(lid types.JID) (types.JID, bool, error) {
	if r.client == nil || r.client.Store == nil || r.client.Store.LIDs == nil {
		return types.JID{}, false, nil
	}
	pn, err := r.client.Store.LIDs.GetPNForLID(context.Background(), lid)
	if err != nil {
		return types.JID{}, false, err
	}
	if pn.IsEmpty() {
		return types.JID{}, false, nil
	}
	return pn, true, nil
}

func (r whatsmeowLIDResolver) LookupLIDForPN(pn types.JID) (types.JID, bool, error) {
	if r.client == nil || r.client.Store == nil || r.client.Store.LIDs == nil {
		return types.JID{}, false, nil
	}
	lid, err := r.client.Store.LIDs.GetLIDForPN(context.Background(), pn)
	if err != nil {
		return types.JID{}, false, err
	}
	if lid.IsEmpty() {
		return types.JID{}, false, nil
	}
	return lid, true, nil
}

// isChatLocked reports whether rawChatJID, its non-AD form, or its resolved
// PN/@lid alias is marked locked in messages.db. Alias lookup errors fail
// closed by returning an error rather than treating the alias as absent.
func isChatLocked(resolver lidResolver, store *MessageStore, rawChatJID string) (bool, error) {
	if store == nil || store.db == nil {
		return false, errors.New("message store unavailable")
	}
	trimmed := strings.TrimSpace(rawChatJID)
	if trimmed == "" {
		return false, nil
	}

	candidates := make([]string, 0, 4)
	seen := make(map[string]bool, 4)
	addCandidate := func(jid string) {
		if jid != "" && !seen[jid] {
			seen[jid] = true
			candidates = append(candidates, jid)
		}
	}

	addCandidate(trimmed)
	if parsed, err := types.ParseJID(trimmed); err == nil && parsed.User != "" && parsed.Server != "" {
		nonAD := parsed.ToNonAD()
		addCandidate(nonAD.String())
		if resolver != nil {
			if nonAD.Server == types.HiddenUserServer {
				pn, ok, err := resolver.ResolvePNForLID(nonAD)
				if err != nil {
					return false, fmt.Errorf("resolve PN for LID alias: %w", err)
				}
				if ok && !pn.IsEmpty() {
					addCandidate(pn.ToNonAD().String())
				}
			} else if nonAD.Server == types.DefaultUserServer {
				lid, ok, err := resolver.LookupLIDForPN(nonAD)
				if err != nil {
					return false, fmt.Errorf("resolve LID for PN alias: %w", err)
				}
				if ok && !lid.IsEmpty() {
					addCandidate(lid.ToNonAD().String())
				}
			}
		}
	}

	for _, cand := range candidates {
		locked, err := store.IsChatLocked(cand)
		if err != nil {
			return false, err
		}
		if locked {
			return true, nil
		}
	}
	return false, nil
}

func (cfg bridgeConfig) resolveMediaStagingDir() string {
	if cfg.MediaStagingDir != "" {
		return cfg.MediaStagingDir
	}
	dir := cfg.StoreDir
	if dir == "" {
		dir = "store"
	}
	return filepath.Join(dir, "staging")
}

func isPathStrictlyInside(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// validateStagedMediaPath confirms mediaPath is an absolute path with no ".."
// segments that resolves (after symlinks) strictly inside the configured media
// staging directory. Paths outside the staging directory are rejected before
// touching the target on disk.
func (cfg bridgeConfig) validateStagedMediaPath(mediaPath string) (string, string, error) {
	if mediaPath == "" || strings.TrimSpace(mediaPath) == "" || strings.ContainsRune(mediaPath, 0) {
		return "", "", errMediaPathNotAllowed
	}
	if !filepath.IsAbs(mediaPath) {
		return "", "", errMediaPathNotAllowed
	}
	for _, seg := range strings.Split(filepath.ToSlash(mediaPath), "/") {
		if seg == ".." {
			return "", "", errMediaPathNotAllowed
		}
	}

	stagingDir := cfg.resolveMediaStagingDir()
	absRoot, err := filepath.Abs(stagingDir)
	if err != nil {
		return "", "", errMediaPathNotAllowed
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", "", errMediaPathNotAllowed
	}
	rootInfo, err := os.Stat(realRoot)
	if err != nil || !rootInfo.IsDir() {
		return "", "", errMediaPathNotAllowed
	}

	cleanTarget := filepath.Clean(mediaPath)
	if !isPathStrictlyInside(cleanTarget, absRoot) && !isPathStrictlyInside(cleanTarget, realRoot) {
		return "", "", errMediaPathNotAllowed
	}

	realTarget, err := filepath.EvalSymlinks(cleanTarget)
	if err != nil {
		if linfo, lerr := os.Lstat(cleanTarget); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			return "", "", errMediaPathNotAllowed
		}
		return "", "", err
	}
	if !isPathStrictlyInside(realTarget, realRoot) {
		return "", "", errMediaPathNotAllowed
	}

	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", errMediaPathNotAllowed
	}
	return realRoot, rel, nil
}

// readStagedMediaFile validates mediaPath and reads it through os.OpenRoot so
// symlink swaps cannot escape the allowed staging directory.
func (cfg bridgeConfig) readStagedMediaFile(mediaPath string) ([]byte, string, error) {
	realRoot, rel, err := cfg.validateStagedMediaPath(mediaPath)
	if err != nil {
		return nil, "", err
	}

	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return nil, "", errMediaPathNotAllowed
	}
	defer root.Close()

	f, err := root.Open(rel)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	if !fi.Mode().IsRegular() {
		return nil, "", fmt.Errorf("%w: not a regular file", errMediaPathNotAllowed)
	}

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, "", err
	}
	return data, filepath.Base(rel), nil
}

// normalizeIdentity extracts a canonical account identifier (bare phone digits
// for standard user JIDs/numbers, or non-AD JID for other servers) so expected
// and linked identities can be compared without logging or exposing numbers.
func normalizeIdentity(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "@") {
		if jid, err := types.ParseJID(s); err == nil && jid.User != "" && jid.Server != "" {
			nonAD := jid.ToNonAD()
			if nonAD.Server == types.DefaultUserServer {
				return nonAD.User
			}
			return nonAD.String()
		}
	}
	if idx := strings.IndexByte(s, ':'); idx >= 0 {
		s = s[:idx]
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '+', ' ', '-', '(', ')':
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func evaluateIdentityMatch(expectedRaw, linkedRaw string) (configured bool, status string, match *bool) {
	exp := normalizeIdentity(expectedRaw)
	if exp == "" {
		return false, "unconfigured", nil
	}
	linked := normalizeIdentity(linkedRaw)
	if linked == "" {
		return true, "unlinked", nil
	}
	matched := subtle.ConstantTimeCompare([]byte(linked), []byte(exp)) == 1
	if matched {
		return true, "matched", &matched
	}
	return true, "mismatch", &matched
}

func pairingQRPath(dir string) string {
	return filepath.Join(dir, "last-qr.txt")
}

// writePairingQR writes last-qr.txt atomically with 0600 permissions, even if
// an older file with broader permissions already exists.
func writePairingQR(dir, code string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".last-qr-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(code); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	dest := pairingQRPath(dir)
	if err := os.Rename(tmpName, dest); err != nil {
		return err
	}
	cleanupTmp = false
	return os.Chmod(dest, 0600)
}

// removePairingQR deletes last-qr.txt if present.
func removePairingQR(dir string) error {
	err := os.Remove(pairingQRPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// consumePairingQR handles pairing QR events, writing last-qr.txt with 0600
// permissions on each "code" event and removing it on "success" or channel exit.
func consumePairingQR(dir string, qrChan <-chan whatsmeow.QRChannelItem, onCode func(string), onErr func(string, error)) bool {
	return consumePairingQRContext(context.Background(), dir, qrChan, onCode, onErr)
}

// consumePairingQRContext behaves like consumePairingQR and also exits
// immediately (removing last-qr.txt) if ctx is cancelled while waiting.
func consumePairingQRContext(ctx context.Context, dir string, qrChan <-chan whatsmeow.QRChannelItem, onCode func(string), onErr func(string, error)) bool {
	defer func() {
		if err := removePairingQR(dir); err != nil && onErr != nil {
			onErr("remove", err)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return false
		case evt, ok := <-qrChan:
			if !ok {
				return false
			}
			if evt.Event == "code" {
				if onCode != nil {
					onCode(evt.Code)
				}
				if err := writePairingQR(dir, evt.Code); err != nil && onErr != nil {
					onErr("write", err)
				}
			} else if evt.Event == "success" {
				if err := removePairingQR(dir); err != nil && onErr != nil {
					onErr("remove", err)
				}
				return true
			}
		}
	}
}
