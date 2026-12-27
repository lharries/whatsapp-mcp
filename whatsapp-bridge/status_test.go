package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeStatusSource struct {
	connected bool
	loggedIn  bool
	linkedJID string
}

func (f fakeStatusSource) IsConnected() bool { return f.connected }
func (f fakeStatusSource) IsLoggedIn() bool  { return f.loggedIn }
func (f fakeStatusSource) LinkedJID() string { return f.linkedJID }

func TestStatusHandlerIncludesCommit(t *testing.T) {
	origCommit := buildCommit
	origAccount := accountName
	origExpected := expectedIdentity
	accountName = ""
	expectedIdentity = ""
	t.Cleanup(func() {
		buildCommit = origCommit
		accountName = origAccount
		expectedIdentity = origExpected
	})

	cases := []struct {
		name       string
		commitVal  string
		wantCommit string
	}{
		{name: "default", commitVal: "dev", wantCommit: "dev"},
		{name: "clean sha", commitVal: "6fd26a1", wantCommit: "6fd26a1"},
		{name: "dirty sha", commitVal: "6fd26a1-dirty", wantCommit: "6fd26a1-dirty"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buildCommit = tc.commitVal
			req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
			rec := httptest.NewRecorder()

			newStatusHandler(nil).ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status code = %d, want %d", rec.Code, http.StatusOK)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Fatalf("Content-Type = %q, want %q", ct, "application/json")
			}

			var body map[string]interface{}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}

			for _, key := range []string{"ok", "connected", "logged_in", "commit", "identity_configured", "identity_status", "identity_match"} {
				if _, exists := body[key]; !exists {
					t.Errorf("response missing key %q: %v", key, body)
				}
			}
			if _, exists := body["jid"]; exists {
				t.Errorf("response must not expose jid: %v", body)
			}
			if got, ok := body["commit"].(string); !ok || got != tc.wantCommit {
				t.Errorf("commit = %#v, want %q", body["commit"], tc.wantCommit)
			}
			if got, ok := body["ok"].(bool); !ok || got {
				t.Errorf("ok = %#v, want false for nil client", body["ok"])
			}
			if got := body["identity_status"]; got != "unconfigured" {
				t.Errorf("identity_status = %#v, want %q", got, "unconfigured")
			}
		})
	}
}

func TestStatusHandlerRedactsPhoneAndChecksExpectedIdentity(t *testing.T) {
	origAccount := accountName
	origExpected := expectedIdentity
	t.Cleanup(func() {
		accountName = origAccount
		expectedIdentity = origExpected
	})

	linkedPhone := "15550100101"
	otherPhone := "15550100202"

	cases := []struct {
		name           string
		account        string
		expected       string
		src            fakeStatusSource
		wantOK         bool
		wantConfigured bool
		wantStatus     string
		wantMatch      interface{}
	}{
		{
			name:           "logged in without expected identity still hides phone",
			account:        "",
			expected:       "",
			src:            fakeStatusSource{connected: true, loggedIn: true, linkedJID: linkedPhone + ":12@s.whatsapp.net"},
			wantOK:         true,
			wantConfigured: false,
			wantStatus:     "unconfigured",
			wantMatch:      nil,
		},
		{
			name:           "matched expected JID",
			account:        "sg-synth",
			expected:       linkedPhone + "@s.whatsapp.net",
			src:            fakeStatusSource{connected: true, loggedIn: true, linkedJID: linkedPhone + ":12@s.whatsapp.net"},
			wantOK:         true,
			wantConfigured: true,
			wantStatus:     "matched",
			wantMatch:      true,
		},
		{
			name:           "matched formatted phone number",
			account:        "sg-synth",
			expected:       "+1 555-010-0101",
			src:            fakeStatusSource{connected: true, loggedIn: true, linkedJID: linkedPhone + ":4@s.whatsapp.net"},
			wantOK:         true,
			wantConfigured: true,
			wantStatus:     "matched",
			wantMatch:      true,
		},
		{
			name:           "crossed account mismatch marks ok false without leaking phone",
			account:        "sg-synth",
			expected:       linkedPhone + "@s.whatsapp.net",
			src:            fakeStatusSource{connected: true, loggedIn: true, linkedJID: otherPhone + ":5@s.whatsapp.net"},
			wantOK:         false,
			wantConfigured: true,
			wantStatus:     "mismatch",
			wantMatch:      false,
		},
		{
			name:           "unlinked with expected configured reports unlinked",
			account:        "sg-synth",
			expected:       linkedPhone + "@s.whatsapp.net",
			src:            fakeStatusSource{connected: false, loggedIn: false, linkedJID: ""},
			wantOK:         false,
			wantConfigured: true,
			wantStatus:     "unlinked",
			wantMatch:      nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			accountName = tc.account
			expectedIdentity = tc.expected

			req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
			rec := httptest.NewRecorder()
			newStatusHandlerWithSource(tc.src).ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status code = %d, want 200", rec.Code)
			}
			raw := rec.Body.String()
			for _, secret := range []string{linkedPhone, otherPhone, `"jid"`} {
				if strings.Contains(raw, secret) {
					t.Fatalf("status body leaked %q: %s", secret, raw)
				}
			}

			var body map[string]interface{}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if body["ok"] != tc.wantOK {
				t.Errorf("ok = %#v, want %v", body["ok"], tc.wantOK)
			}
			if body["connected"] != tc.src.connected || body["logged_in"] != tc.src.loggedIn {
				t.Errorf("connected/logged_in = (%v, %v), want (%v, %v)", body["connected"], body["logged_in"], tc.src.connected, tc.src.loggedIn)
			}
			if body["identity_configured"] != tc.wantConfigured {
				t.Errorf("identity_configured = %#v, want %v", body["identity_configured"], tc.wantConfigured)
			}
			if body["identity_status"] != tc.wantStatus {
				t.Errorf("identity_status = %#v, want %q", body["identity_status"], tc.wantStatus)
			}
			if body["identity_match"] != tc.wantMatch {
				t.Errorf("identity_match = %#v, want %#v", body["identity_match"], tc.wantMatch)
			}
			if tc.account != "" && body["account"] != tc.account {
				t.Errorf("account = %#v, want %q", body["account"], tc.account)
			}
		})
	}
}
