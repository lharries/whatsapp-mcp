package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func allowUnauthenticatedConfig(storeDir string) bridgeConfig {
	return bridgeConfig{
		StoreDir:             storeDir,
		AllowUnauthenticated: true,
	}
}

func TestRequireBridgeToken(t *testing.T) {
	call := func(cfg bridgeConfig, h, v string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/send", nil)
		if h != "" {
			req.Header.Set(h, v)
		}
		if cfg.requireBridgeToken(rec, req) {
			return 200
		}
		return rec.Code
	}

	// Empty token fails closed by default, even when warn mode is selected.
	cfg := bridgeConfig{}
	if got := call(cfg, "", ""); got != 401 {
		t.Fatalf("unset token should fail closed with 401, got %d", got)
	}
	if got := call(cfg, "X-Bridge-Token", ""); got != 401 {
		t.Fatalf("unset token with empty header should fail closed with 401, got %d", got)
	}
	cfg.TokenWarnOnly = true
	if got := call(cfg, "", ""); got != 401 {
		t.Fatalf("unset token with warn mode should still fail closed with 401, got %d", got)
	}

	// Explicit opt-out allows unauthenticated calls only when BRIDGE_TOKEN is empty.
	cfg.TokenWarnOnly = false
	cfg.AllowUnauthenticated = true
	if got := call(cfg, "", ""); got != 200 {
		t.Fatalf("explicit BRIDGE_ALLOW_UNAUTHENTICATED opt-out should allow, got %d", got)
	}

	// Configured token always enforces even if opt-out flag is set.
	cfg.Token = "s3cret-test"
	cases := []struct {
		h, v string
		want int
	}{
		{"", "", 401},
		{"X-Bridge-Token", "wrong", 401},
		{"X-Bridge-Token", "s3cret-test", 200},
		{"X-Inbox-Live-Token", "s3cret-test", 200},
		{"X-Other", "s3cret-test", 401},
	}
	for _, c := range cases {
		if got := call(cfg, c.h, c.v); got != c.want {
			t.Errorf("%s=%q: got %d want %d", c.h, c.v, got, c.want)
		}
	}

	// Warn mode allows unauthenticated calls only when explicitly selected with a configured token.
	cfg.AllowUnauthenticated = false
	cfg.TokenWarnOnly = true
	if got := call(cfg, "", ""); got != 200 {
		t.Fatalf("warn mode with configured token should allow, got %d", got)
	}
}

func TestMaskJID(t *testing.T) {
	if got := maskJID("15550105678@s.whatsapp.net"); got != "***678@s.whatsapp.net" {
		t.Fatalf("got %q", got)
	}
	if got := maskJID("12"); got != "***" {
		t.Fatalf("got %q", got)
	}
}
