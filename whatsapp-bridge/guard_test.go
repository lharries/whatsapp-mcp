package main

import (
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestIsLocalAPIRequest(t *testing.T) {
	ok := httptest.NewRequest("POST", "/api/send", nil)
	ok.Header.Set("Content-Type", "application/json")
	if !isLocalAPIRequest(ok) { t.Fatal("MCP client request rejected") }

	web := httptest.NewRequest("POST", "/api/send", nil)
	web.Header.Set("Content-Type", "text/plain")
	if isLocalAPIRequest(web) { t.Fatal("text/plain accepted") }

	web2 := httptest.NewRequest("POST", "/api/send", nil)
	web2.Header.Set("Content-Type", "application/json")
	web2.Header.Set("Origin", "https://evil.example")
	if isLocalAPIRequest(web2) { t.Fatal("cross-origin accepted") }
}

func TestFilenameBase(t *testing.T) {
	if got := filepath.Base("../../../Library/LaunchAgents/x.plist"); got != "x.plist" { t.Fatal(got) }
}
