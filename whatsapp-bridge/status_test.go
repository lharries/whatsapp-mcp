package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStatusHandlerIncludesCommit(t *testing.T) {
	origCommit := buildCommit
	t.Cleanup(func() { buildCommit = origCommit })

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

			for _, key := range []string{"ok", "connected", "logged_in", "jid", "commit"} {
				if _, exists := body[key]; !exists {
					t.Errorf("response missing key %q: %v", key, body)
				}
			}
			if got, ok := body["commit"].(string); !ok || got != tc.wantCommit {
				t.Errorf("commit = %#v, want %q", body["commit"], tc.wantCommit)
			}
			if got, ok := body["ok"].(bool); !ok || got {
				t.Errorf("ok = %#v, want false for nil client", body["ok"])
			}
		})
	}
}
