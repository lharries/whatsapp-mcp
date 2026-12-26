package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequireBridgeToken(t *testing.T) {
	defer func(old string, warn bool) { bridgeToken, bridgeTokenWarnOnly = old, warn }(bridgeToken, bridgeTokenWarnOnly)
	bridgeTokenWarnOnly = false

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

	bridgeToken = ""
	if got := call("", ""); got != 200 {
		t.Fatalf("unset token should allow, got %d", got)
	}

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

	bridgeTokenWarnOnly = true
	if got := call("", ""); got != 200 {
		t.Fatalf("warn mode should allow, got %d", got)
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
