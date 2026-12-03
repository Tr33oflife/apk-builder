package main

// v0.9.34: test buttons for the notification channels,
// and token saves that verify — store, read back,
// compare — instead of reporting nothing either way.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testServer34(t *testing.T) *Server {
	t.Helper()
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &Server{store: store}
}

func postJSON(t *testing.T, h http.HandlerFunc, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h(rec, req)
	out := map[string]any{}
	b, _ := io.ReadAll(rec.Result().Body)
	if len(b) > 0 {
		_ = json.Unmarshal(b, &out)
	}
	return rec.Code, out
}

func TestResultsTokenSaveVerifies(t *testing.T) {
	s := testServer34(t)
	DeleteResultsToken()
	code, _ := postJSON(t, s.handleResultsSetToken, `{"token":"relay-builder-token"}`)
	if code != http.StatusOK {
		t.Fatalf("save answered %d", code)
	}
	if tok, _ := LoadResultsToken(); tok != "relay-builder-token" {
		t.Fatalf("stored token = %q", tok)
	}
	code, _ = postJSON(t, s.handleResultsSetToken, `{"token":"  "}`)
	if code != http.StatusBadRequest {
		t.Fatalf("empty save answered %d, want 400", code)
	}
	DeleteResultsToken()
}

func TestVerifyStoredToken(t *testing.T) {
	if err := verifyStoredToken(func() (string, error) { return "abc", nil }, "abc"); err != nil {
		t.Fatalf("matching read-back must pass: %v", err)
	}
	if err := verifyStoredToken(func() (string, error) { return "", nil }, "abc"); err == nil {
		t.Fatal("an empty read-back must fail the save")
	}
	if err := verifyStoredToken(func() (string, error) { return "abd", nil }, "abc"); err == nil {
		t.Fatal("a different read-back must fail the save")
	}
}

func TestNotifyTestChannels(t *testing.T) {
	s := testServer34(t)
	DeleteResultsToken()

	var ntfyTitle, discordBody string
	cap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "content") {
			discordBody = string(b)
		} else {
			ntfyTitle = r.Header.Get("Title")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer cap.Close()

	s.store.Settings.NotifyNtfyTopic = cap.URL
	s.store.Settings.NotifyDiscordWebhook = cap.URL

	code, out := postJSON(t, s.handleNotifyTest, `{"channel":"ntfy"}`)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("ntfy test: %d %+v", code, out)
	}
	if ntfyTitle != "Test notification — APK Builder" {
		t.Fatalf("ntfy title = %q", ntfyTitle)
	}
	code, out = postJSON(t, s.handleNotifyTest, `{"channel":"discord"}`)
	if code != http.StatusOK || out["ok"] != true || !strings.Contains(discordBody, "Test notification") {
		t.Fatalf("discord test: %d %+v body %q", code, out, discordBody)
	}
	// The relay without a stored token must say so, in
	// the detail, not fail mutely.
	s.store.Settings.ResultsURL = cap.URL
	code, out = postJSON(t, s.handleNotifyTest, `{"channel":"relay"}`)
	if code != http.StatusOK || out["ok"] != false || !strings.Contains(out["detail"].(string), "token") {
		t.Fatalf("relay test without token: %d %+v", code, out)
	}
	// No webhook saved: a plain-words refusal.
	s.store.Settings.NotifyDiscordWebhook = ""
	_, out = postJSON(t, s.handleNotifyTest, `{"channel":"discord"}`)
	if out["ok"] != false || !strings.Contains(out["detail"].(string), "No Discord webhook") {
		t.Fatalf("discord test without webhook: %+v", out)
	}
}
