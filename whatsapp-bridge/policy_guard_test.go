package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func checkHTTPRouteRegistrations(fset *token.FileSet, file *ast.File) []string {
	var errs []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		muxRegCount := 0
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle" {
				return true
			}
			pos := fset.Position(call.Pos())
			if fn.Name.Name != "newRESTMuxWithContext" {
				errs = append(errs, fmt.Sprintf("HTTP route registration %s.%s outside restRoutesWithContext at %s:%d (in %s)",
					exprString(sel.X), sel.Sel.Name, pos.Filename, pos.Line, fn.Name.Name))
				return true
			}
			muxRegCount++
			if muxRegCount > 1 {
				errs = append(errs, fmt.Sprintf("extra HTTP route registration %s.%s inside newRESTMuxWithContext at %s:%d (must register only via restRoutesWithContext loop)",
					exprString(sel.X), sel.Sel.Name, pos.Filename, pos.Line))
				return true
			}
			if sel.Sel.Name != "HandleFunc" || len(call.Args) != 2 {
				errs = append(errs, fmt.Sprintf("unexpected registration shape in newRESTMuxWithContext at %s:%d", pos.Filename, pos.Line))
				return true
			}
			patSel, okPat := call.Args[0].(*ast.SelectorExpr)
			hdlSel, okHdl := call.Args[1].(*ast.SelectorExpr)
			if !okPat || !okHdl || patSel.Sel.Name != "pattern" || hdlSel.Sel.Name != "handler" {
				errs = append(errs, fmt.Sprintf("direct non-registry route registration in newRESTMuxWithContext at %s:%d (expected rt.pattern, rt.handler)",
					pos.Filename, pos.Line))
			}
			return true
		})
	}
	return errs
}

func TestHTTPRouteRegistrationGuardRejectsDirectMuxCall(t *testing.T) {
	src := `package main
import "net/http"
func newRESTMuxWithContext() *http.ServeMux {
	mux := http.NewServeMux()
	for _, rt := range routes {
		mux.HandleFunc(rt.pattern, rt.handler)
	}
	mux.HandleFunc("/api/undeclared", nil)
	return mux
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "synthetic.go", src, 0)
	if err != nil {
		t.Fatalf("parse synthetic: %v", err)
	}
	violations := checkHTTPRouteRegistrations(fset, file)
	if len(violations) == 0 {
		t.Fatal("expected checkHTTPRouteRegistrations to reject direct mux.HandleFunc beside registry loop")
	}
}

// TestHTTPRoutesDeclareAndEnforceLockedChatPolicy enforces two invariants:
//  1. Every HTTP route in whatsapp-bridge is registered exclusively through
//     restRoutesWithContext (no stray or extra Handle/HandleFunc calls) and
//     declares an explicit lockedChatPolicy plus non-empty policyReason.
//  2. Only explicitly allowlisted exception routes may skip locked-chat
//     blocking, and every "block" route is probed at runtime against a locked
//     chat through the real REST mux.
func TestHTTPRoutesDeclareAndEnforceLockedChatPolicy(t *testing.T) {
	// 1. AST check: only the single registry loop call in newRESTMuxWithContext may register routes.
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, v := range checkHTTPRouteRegistrations(fset, file) {
			t.Error(v)
		}
	}

	// 2. Policy declaration & allowlist check on restRoutesWithContext.
	dir := t.TempDir()
	cfg := allowUnauthenticatedConfig(dir)
	store, err := NewMessageStore(dir)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	lockedJID := "15550100981@s.whatsapp.net"
	ts := time.Unix(1700050000, 0).UTC()
	if err := store.StoreChat(lockedJID, "Locked Policy Probe", ts); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	if err := store.SetChatLocked(lockedJID, true); err != nil {
		t.Fatalf("SetChatLocked: %v", err)
	}
	if err := store.StoreMessage(
		"msg-policy-locked", lockedJID, "15550100981", "locked secret", ts, false,
		"document", "secret.txt", "https://mmg.whatsapp.net/v/t62/synth.enc?ccb=11-4",
		[]byte{1}, []byte{2}, []byte{3}, 12,
	); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
	lockedCacheDir := filepath.Join(dir, lockedJID)
	if err := os.MkdirAll(lockedCacheDir, 0755); err != nil {
		t.Fatalf("mkdir locked cache: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lockedCacheDir, "secret.txt"), []byte("secret"), 0644); err != nil {
		t.Fatalf("write locked cache: %v", err)
	}

	routes := restRoutesWithContext(context.Background(), nil, store, cfg, newCaptionWaiters())
	if len(routes) == 0 {
		t.Fatal("restRoutesWithContext returned no routes")
	}

	allowedExceptions := map[string]bool{
		"/api/send":   true,
		"/api/status": true,
	}

	blockProbes := map[string]func(t *testing.T, mux *http.ServeMux){
		"/api/download": func(t *testing.T, mux *http.ServeMux) {
			t.Helper()
			body, _ := json.Marshal(DownloadMediaRequest{
				MessageID: "msg-policy-locked",
				ChatJID:   lockedJID,
			})
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/download", bytes.NewReader(body)))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("/api/download locked chat status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
			}
			var resp DownloadMediaResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode /api/download: %v", err)
			}
			if resp.Success || resp.Message != "chat is locked" {
				t.Fatalf("/api/download locked response = %+v, want refused", resp)
			}
		},
		"/api/refetch-caption": func(t *testing.T, mux *http.ServeMux) {
			t.Helper()
			reqBody := `{"messages":[{"chat_jid":"` + lockedJID + `","message_id":"msg-policy-locked"}]}`
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/refetch-caption", strings.NewReader(reqBody)))
			if rec.Code != http.StatusOK {
				t.Fatalf("/api/refetch-caption locked chat status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
			}
			var resp struct {
				Results []struct {
					Source string `json:"source"`
					Error  string `json:"error"`
				} `json:"results"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode /api/refetch-caption: %v", err)
			}
			if len(resp.Results) != 1 || resp.Results[0].Source != "refused_locked" || resp.Results[0].Error != "chat is locked" {
				t.Fatalf("/api/refetch-caption locked response = %+v, want refused_locked", resp)
			}
		},
		"/api/backfill-vcard": func(t *testing.T, mux *http.ServeMux) {
			t.Helper()
			reqBody := `{"targets":[{"chat_jid":"` + lockedJID + `","message_id":"msg-policy-locked"}]}`
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/backfill-vcard", strings.NewReader(reqBody)))
			if rec.Code != http.StatusOK {
				t.Fatalf("/api/backfill-vcard locked chat status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
			}
			var resp BackfillVCardResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode /api/backfill-vcard: %v", err)
			}
			if len(resp.Results) != 1 || resp.Results[0].Status != "refused_locked" || resp.Results[0].Error != "chat is locked" {
				t.Fatalf("/api/backfill-vcard locked response = %+v, want refused_locked", resp)
			}
		},
	}

	mux := newRESTMuxWithContext(context.Background(), nil, store, cfg, newCaptionWaiters())
	seen := map[string]bool{}
	seenExceptions := map[string]bool{}
	seenBlockProbes := map[string]bool{}

	for _, rt := range routes {
		if strings.TrimSpace(rt.pattern) == "" {
			t.Errorf("route has empty pattern")
			continue
		}
		if seen[rt.pattern] {
			t.Errorf("duplicate route pattern %q", rt.pattern)
		}
		seen[rt.pattern] = true
		if rt.handler == nil {
			t.Errorf("route %q has nil handler", rt.pattern)
		}
		if strings.TrimSpace(rt.policyReason) == "" {
			t.Errorf("route %q must declare a non-empty policyReason", rt.pattern)
		}

		switch rt.lockedChatPolicy {
		case lockedChatPolicyBlock:
			probe, ok := blockProbes[rt.pattern]
			if !ok {
				t.Errorf("route %q declares lockedChatPolicyBlock but has no runtime locked-chat probe in TestHTTPRoutesDeclareAndEnforceLockedChatPolicy", rt.pattern)
				continue
			}
			seenBlockProbes[rt.pattern] = true
			t.Run("block_probe_"+strings.TrimPrefix(rt.pattern, "/"), func(t *testing.T) {
				probe(t, mux)
			})
		case lockedChatPolicyException:
			if !allowedExceptions[rt.pattern] {
				t.Errorf("route %q declares lockedChatPolicyException but is not in allowedExceptions allowlist", rt.pattern)
			}
			seenExceptions[rt.pattern] = true
		default:
			t.Errorf("route %q has invalid lockedChatPolicy %q", rt.pattern, rt.lockedChatPolicy)
		}
	}

	for exc := range allowedExceptions {
		if !seenExceptions[exc] {
			t.Errorf("stale exception allowlist entry %q not registered in restRoutesWithContext", exc)
		}
	}
	for pattern := range blockProbes {
		if !seenBlockProbes[pattern] {
			t.Errorf("stale block probe entry %q not registered in restRoutesWithContext", pattern)
		}
	}
}

func exprString(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprString(e.X) + "." + e.Sel.Name
	default:
		return "<expr>"
	}
}

func resolveServerExpr(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			if unq, err := strconv.Unquote(e.Value); err == nil {
				return unq
			}
		}
	case *ast.SelectorExpr:
		switch exprString(e) {
		case "types.DefaultUserServer":
			return "s.whatsapp.net"
		case "types.GroupServer":
			return "g.us"
		case "types.HiddenUserServer":
			return "lid"
		}
	}
	return ""
}

func extractStructuredGoJIDs(file *ast.File) []string {
	var jids []string
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CompositeLit:
			if exprString(node.Type) != "types.JID" {
				return true
			}
			var user, server string
			for _, elt := range node.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key := exprString(kv.Key)
				if key == "User" {
					if lit, ok := kv.Value.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if unq, err := strconv.Unquote(lit.Value); err == nil {
							user = unq
						}
					}
				} else if key == "Server" {
					server = resolveServerExpr(kv.Value)
				}
			}
			if user != "" && (server == "s.whatsapp.net" || server == "g.us" || server == "lid") {
				jids = append(jids, user+"@"+server)
			}
		case *ast.CallExpr:
			if exprString(node.Fun) != "types.NewJID" || len(node.Args) != 2 {
				return true
			}
			lit, ok := node.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			user, err := strconv.Unquote(lit.Value)
			if err != nil || user == "" {
				return true
			}
			server := resolveServerExpr(node.Args[1])
			if server == "s.whatsapp.net" || server == "g.us" || server == "lid" {
				jids = append(jids, user+"@"+server)
			}
		}
		return true
	})
	return jids
}

func extractConcatenatedGoJIDs(file *ast.File) []string {
	// Collect simple string variable/constant bindings so expressions like
	// otherPhone + ":12@s.whatsapp.net" resolve to complete JIDs.
	strBindings := map[string]string{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			if len(node.Lhs) == len(node.Rhs) {
				for i := range node.Lhs {
					ident, okL := node.Lhs[i].(*ast.Ident)
					lit, okR := node.Rhs[i].(*ast.BasicLit)
					if okL && okR && lit.Kind == token.STRING {
						if unq, err := strconv.Unquote(lit.Value); err == nil {
							strBindings[ident.Name] = unq
						}
					}
				}
			}
		case *ast.ValueSpec:
			if len(node.Names) == len(node.Values) {
				for i := range node.Names {
					lit, okR := node.Values[i].(*ast.BasicLit)
					if okR && lit.Kind == token.STRING {
						if unq, err := strconv.Unquote(lit.Value); err == nil {
							strBindings[node.Names[i].Name] = unq
						}
					}
				}
			}
		}
		return true
	})

	var evalStr func(expr ast.Expr) (string, bool)
	evalStr = func(expr ast.Expr) (string, bool) {
		switch e := expr.(type) {
		case *ast.BasicLit:
			if e.Kind == token.STRING {
				if unq, err := strconv.Unquote(e.Value); err == nil {
					return unq, true
				}
			}
		case *ast.Ident:
			v, ok := strBindings[e.Name]
			return v, ok
		case *ast.BinaryExpr:
			if e.Op == token.ADD {
				l, okL := evalStr(e.X)
				r, okR := evalStr(e.Y)
				if okL && okR {
					return l + r, true
				}
			}
		}
		return "", false
	}

	jidLiteralRe := regexp.MustCompile(`(?:\*\*\*)?[0-9A-Za-z._:-]+@(?:s\.whatsapp\.net|lid|g\.us)`)
	var jids []string
	ast.Inspect(file, func(n ast.Node) bool {
		bin, ok := n.(*ast.BinaryExpr)
		if !ok || bin.Op != token.ADD {
			return true
		}
		val, ok := evalStr(bin)
		if !ok {
			return true
		}
		jids = append(jids, jidLiteralRe.FindAllString(val, -1)...)
		return true
	})
	return jids
}

func validateSyntheticJIDCandidates(name string, candidates []string, defaultGroupJIDs map[string]bool) []string {
	validSyntheticPN := regexp.MustCompile(`^155501\d{5}(?::(?:\d+|notanumber))?@s\.whatsapp\.net$`)
	validSyntheticGroup := regexp.MustCompile(`^12036300000000\d{4}@g\.us$`)
	validSyntheticLID := regexp.MustCompile(`^(?:other|777000\d{6}|888000\d{6}|9\d{2}000\d{6}|9\d0000000\d{3}|99990000000\d{3}|1+|2+|9+)@lid$`)
	deviceFragmentRe := regexp.MustCompile(`^:\d+@s\.whatsapp\.net$`)

	var violations []string
	for _, jid := range candidates {
		if strings.HasPrefix(jid, "***") || deviceFragmentRe.MatchString(jid) {
			continue
		}
		if defaultGroupJIDs[jid] {
			violations = append(violations, fmt.Sprintf("%s contains JID %q that collides with DEFAULT_PADEL_MATCH_GROUPS", name, jid))
		}
		switch {
		case strings.HasSuffix(jid, "@s.whatsapp.net"):
			if !validSyntheticPN.MatchString(jid) {
				violations = append(violations, fmt.Sprintf("%s contains non-synthetic PN JID %q (must match 155501<5 digits> on s.whatsapp.net)", name, jid))
			}
		case strings.HasSuffix(jid, "@g.us"):
			if !validSyntheticGroup.MatchString(jid) {
				violations = append(violations, fmt.Sprintf("%s contains non-synthetic group JID %q (must match 12036300000000<4 digits> on g.us)", name, jid))
			}
		case strings.HasSuffix(jid, "@lid"):
			if !validSyntheticLID.MatchString(jid) {
				violations = append(violations, fmt.Sprintf("%s contains non-synthetic LID JID %q (must use reserved synthetic LID pattern)", name, jid))
			}
		}
	}
	return violations
}

func TestSyntheticJIDGuardRejectsNonSyntheticConcatenation(t *testing.T) {
	badPhone := strings.Repeat("0", 11)
	src := fmt.Sprintf("package main\nfunc f() string {\n\totherPhone := %q\n\treturn otherPhone + \":12@s.whatsapp.net\"\n}", badPhone)
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "synthetic_concat_test.go", src, 0)
	if err != nil {
		t.Fatalf("parse synthetic: %v", err)
	}
	concats := extractConcatenatedGoJIDs(file)
	if len(concats) == 0 {
		t.Fatal("expected extractConcatenatedGoJIDs to extract concatenated JID")
	}
	violations := validateSyntheticJIDCandidates("synthetic_concat_test.go", concats, map[string]bool{})
	if len(violations) == 0 {
		t.Fatalf("expected non-synthetic concatenated JID %v to be rejected", concats)
	}
}

// TestSyntheticJIDsDoNotCollideWithRealOrDefaultJIDs enforces that every JID
// literal, structured Go JID (types.JID / types.NewJID), and concatenated JID
// (phoneVar + ":12@s.whatsapp.net") in whatsapp-bridge/*_test.go belongs to
// the reserved synthetic test namespace and never collides with production
// default JIDs in padel.py.
func TestSyntheticJIDsDoNotCollideWithRealOrDefaultJIDs(t *testing.T) {
	defaultGroupJIDs := map[string]bool{}
	padelPath := filepath.Join("..", "whatsapp-mcp-server", "padel.py")
	padelBytes, err := os.ReadFile(padelPath)
	if err != nil {
		t.Fatalf("read %s: %v", padelPath, err)
	}
	groupRe := regexp.MustCompile(`[0-9A-Za-z._:-]+@g\.us`)
	for _, g := range groupRe.FindAllString(string(padelBytes), -1) {
		defaultGroupJIDs[g] = true
	}
	if len(defaultGroupJIDs) == 0 {
		t.Fatal("failed to extract DEFAULT_PADEL_MATCH_GROUPS from padel.py")
	}

	jidLiteralRe := regexp.MustCompile(`(?:\*\*\*)?[0-9A-Za-z._:-]+@(?:s\.whatsapp\.net|lid|g\.us)`)

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	checked := 0
	structuredChecked := 0
	concatChecked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		file, err := parser.ParseFile(fset, name, raw, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		candidates := jidLiteralRe.FindAllString(string(raw), -1)
		structured := extractStructuredGoJIDs(file)
		concats := extractConcatenatedGoJIDs(file)
		structuredChecked += len(structured)
		concatChecked += len(concats)
		candidates = append(candidates, structured...)
		candidates = append(candidates, concats...)
		checked += len(candidates)

		for _, v := range validateSyntheticJIDCandidates(name, candidates, defaultGroupJIDs) {
			t.Error(v)
		}
	}
	if checked == 0 || structuredChecked == 0 || concatChecked == 0 {
		t.Fatalf("expected literal, structured, and concatenated JIDs checked, got total=%d structured=%d concat=%d",
			checked, structuredChecked, concatChecked)
	}
}
