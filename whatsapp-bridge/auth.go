package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// bridgeToken is read once from BRIDGE_TOKEN. Empty means auth is off
// (legacy behaviour). The value is never logged.
var bridgeToken = os.Getenv("BRIDGE_TOKEN")

// bridgeTokenWarnOnly (BRIDGE_TOKEN_MODE=warn) lets unauthenticated calls
// through but logs them, so callers can be moved over before enforcing.
// Any other value (or unset) enforces.
var bridgeTokenWarnOnly = os.Getenv("BRIDGE_TOKEN_MODE") == "warn"

// bridgeTokenHeaders are accepted in order. X-Inbox-Live-Token is kept for
// the Inbox Live alert script, which already sends it.
var bridgeTokenHeaders = []string{"X-Bridge-Token", "X-Inbox-Live-Token"}

// requireBridgeToken returns true when the request may proceed. When
// BRIDGE_TOKEN is set, a matching header is required (constant-time compare);
// otherwise it writes 401 and returns false.
func requireBridgeToken(w http.ResponseWriter, r *http.Request) bool {
	if bridgeToken == "" {
		return true
	}
	for _, h := range bridgeTokenHeaders {
		got := strings.TrimSpace(r.Header.Get(h))
		if got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(bridgeToken)) == 1 {
			return true
		}
	}
	if bridgeTokenWarnOnly {
		fmt.Printf("auth: WOULD reject %s %s (missing or wrong token; warn mode)\n", r.Method, r.URL.Path)
		return true
	}
	fmt.Printf("auth: rejected %s %s (missing or wrong token)\n", r.Method, r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": "unauthorized"})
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
