package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func allowUnauthenticatedForTest(t *testing.T) {
	t.Helper()
	origToken := bridgeToken
	origWarn := bridgeTokenWarnOnly
	origAllow := bridgeAllowUnauthenticated
	bridgeToken = ""
	bridgeTokenWarnOnly = false
	bridgeAllowUnauthenticated = true
	t.Cleanup(func() {
		bridgeToken = origToken
		bridgeTokenWarnOnly = origWarn
		bridgeAllowUnauthenticated = origAllow
	})
}

func TestRequireBridgeToken(t *testing.T) {
	origToken := bridgeToken
	origWarn := bridgeTokenWarnOnly
	origAllow := bridgeAllowUnauthenticated
	t.Cleanup(func() {
		bridgeToken = origToken
		bridgeTokenWarnOnly = origWarn
		bridgeAllowUnauthenticated = origAllow
	})

	call := func(h, v string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/send", nil)
		if h != "" {
			req.Header.Set(h, v)
		}
		if requireBridgeToken(rec, req) {
			return 200
		}
		return rec.Code
	}

	// Empty token fails closed by default, even when warn mode is selected.
	bridgeToken = ""
	bridgeTokenWarnOnly = false
	bridgeAllowUnauthenticated = false
	if got := call("", ""); got != 401 {
		t.Fatalf("unset token should fail closed with 401, got %d", got)
	}
	if got := call("X-Bridge-Token", ""); got != 401 {
		t.Fatalf("unset token with empty header should fail closed with 401, got %d", got)
	}
	bridgeTokenWarnOnly = true
	if got := call("", ""); got != 401 {
		t.Fatalf("unset token with warn mode should still fail closed with 401, got %d", got)
	}

	// Explicit opt-out allows unauthenticated calls only when BRIDGE_TOKEN is empty.
	bridgeTokenWarnOnly = false
	bridgeAllowUnauthenticated = true
	if got := call("", ""); got != 200 {
		t.Fatalf("explicit BRIDGE_ALLOW_UNAUTHENTICATED opt-out should allow, got %d", got)
	}

	// Configured token always enforces even if opt-out flag is set.
	bridgeToken = "s3cret-test"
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
		if got := call(c.h, c.v); got != c.want {
			t.Errorf("%s=%q: got %d want %d", c.h, c.v, got, c.want)
		}
	}

	// Warn mode allows unauthenticated calls only when explicitly selected with a configured token.
	bridgeAllowUnauthenticated = false
	bridgeTokenWarnOnly = true
	if got := call("", ""); got != 200 {
		t.Fatalf("warn mode with configured token should allow, got %d", got)
	}
}

func TestMaskJID(t *testing.T) {
	if got := maskJID("6512345678@s.whatsapp.net"); got != "***678@s.whatsapp.net" {
		t.Fatalf("got %q", got)
	}
	if got := maskJID("12"); got != "***" {
		t.Fatalf("got %q", got)
	}
}
