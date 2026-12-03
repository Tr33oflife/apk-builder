package main

// v0.9.5 — GitHub login (device flow). The flow is driven
// against fake github.com + api.github.com servers: pending →
// approved must land the token in the credential store and the
// account login in the flow state; a missing client id must
// explain the one-time OAuth App registration instead of
// failing mysteriously.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func resetGhFlow(t *testing.T) {
	t.Helper()
	ghFlow.mu.Lock()
	if ghFlow.cancel != nil {
		ghFlow.cancel()
	}
	ghFlow.state = "idle"
	ghFlow.userCode = ""
	ghFlow.login = ""
	ghFlow.errText = ""
	ghFlow.cancel = nil
	ghFlow.mu.Unlock()
	_ = DeleteGitHubToken()
	t.Cleanup(func() {
		ghFlow.mu.Lock()
		if ghFlow.cancel != nil {
			ghFlow.cancel()
		}
		ghFlow.state = "idle"
		ghFlow.mu.Unlock()
		_ = DeleteGitHubToken()
	})
}

func fakeGitHubWeb(t *testing.T, tokenAnswer func(call int32) string) *httptest.Server {
	t.Helper()
	var calls atomic.Int32
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/device/code":
			if err := r.ParseForm(); err != nil || r.Form.Get("client_id") == "" || r.Form.Get("scope") != "repo" {
				t.Errorf("device/code form = %v", r.Form)
			}
			w.Write([]byte(`{"device_code":"dc-1","user_code":"ABCD-EFGH","verification_uri":"https://example.invalid/device","interval":1,"expires_in":900}`))
		case "/login/oauth/access_token":
			w.Write([]byte(tokenAnswer(calls.Add(1))))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func waitFlowState(t *testing.T, s *Server, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec := httptest.NewRecorder()
		s.handleGitHubConnectStatus(rec, httptest.NewRequest("GET", "/api/github/connect/status", nil))
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err == nil && out["state"] == want {
			return out
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec := httptest.NewRecorder()
	s.handleGitHubConnectStatus(rec, httptest.NewRequest("GET", "/api/github/connect/status", nil))
	t.Fatalf("flow never reached %q; last status body: %s", want, rec.Body.String())
	return nil
}

func TestDeviceFlowLoginLandsToken(t *testing.T) {
	resetGhFlow(t)
	oldWeb, oldAPI, oldSec := GitHubWebBase, GitHubAPIBase, deviceSecond
	defer func() { GitHubWebBase, GitHubAPIBase, deviceSecond = oldWeb, oldAPI, oldSec }()
	deviceSecond = time.Millisecond

	web := fakeGitHubWeb(t, func(call int32) string {
		if call < 2 {
			return `{"error":"authorization_pending"}`
		}
		return `{"access_token":"tok-123","token_type":"bearer","scope":"repo"}`
	})
	defer web.Close()
	GitHubWebBase = web.URL

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			w.Write([]byte(`{"login":"Tr33oflife"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer api.Close()
	GitHubAPIBase = api.URL

	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.GitHubClientID = "client-abc"
	s := &Server{store: store}

	rec := httptest.NewRecorder()
	s.handleGitHubConnectStart(rec, httptest.NewRequest("POST", "/api/github/connect/start", nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start = %d: %s", rec.Code, rec.Body.String())
	}
	var start map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &start); err != nil || start["userCode"] != "ABCD-EFGH" {
		t.Fatalf("start body = %s", rec.Body.String())
	}
	out := waitFlowState(t, s, "done")
	if out["login"] != "Tr33oflife" {
		t.Errorf("done login = %v", out["login"])
	}
	if tok, _ := LoadGitHubToken(); tok != "tok-123" {
		t.Errorf("stored token = %q, want tok-123", tok)
	}
	if rt := s.resolveToken(); rt != "tok-123" {
		t.Errorf("resolveToken = %q", rt)
	}
}

func TestDeviceFlowDenied(t *testing.T) {
	resetGhFlow(t)
	oldWeb, oldSec := GitHubWebBase, deviceSecond
	defer func() { GitHubWebBase, deviceSecond = oldWeb, oldSec }()
	deviceSecond = time.Millisecond
	web := fakeGitHubWeb(t, func(int32) string { return `{"error":"access_denied"}` })
	defer web.Close()
	GitHubWebBase = web.URL

	store, _ := LoadStore(t.TempDir())
	store.Settings.GitHubClientID = "client-abc"
	s := &Server{store: store}
	rec := httptest.NewRecorder()
	s.handleGitHubConnectStart(rec, httptest.NewRequest("POST", "/api/github/connect/start", nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start = %d", rec.Code)
	}
	out := waitFlowState(t, s, "denied")
	if !strings.Contains(out["error"].(string), "declined") {
		t.Errorf("denied error = %v", out["error"])
	}
	if tok, _ := LoadGitHubToken(); tok != "" {
		t.Errorf("a denied login stored a token: %q", tok)
	}
}

// recordingWeb is a device/code endpoint that captures the
// client id it was called with.
func recordingWeb(t *testing.T, got *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		*got = r.Form.Get("client_id")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"device_code":"dc-1","user_code":"WXYZ-1234","verification_uri":"https://example.invalid/device","interval":5,"expires_in":900}`))
	}))
}

// TestConnectStartUsesBakedClientID: with nothing in Settings,
// Connect must use the baked-in id — this is the "no homework"
// behaviour the owner ordered (the app was registered once, by
// the agent, on his account).
func TestConnectStartUsesBakedClientID(t *testing.T) {
	resetGhFlow(t)
	if shippedGitHubClientID == "" {
		t.Fatal("the release build must carry the baked-in client id")
	}
	oldWeb := GitHubWebBase
	defer func() { GitHubWebBase = oldWeb }()
	var got string
	web := recordingWeb(t, &got)
	defer web.Close()
	GitHubWebBase = web.URL

	store, _ := LoadStore(t.TempDir())
	s := &Server{store: store}
	rec := httptest.NewRecorder()
	s.handleGitHubConnectStart(rec, httptest.NewRequest("POST", "/api/github/connect/start", nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start with baked id = %d: %s", rec.Code, rec.Body.String())
	}
	if got != shippedGitHubClientID {
		t.Errorf("device/code called with client_id %q, want the baked-in %q", got, shippedGitHubClientID)
	}
}

// TestConnectStartSettingsOverrideWins: a Settings client id
// (a different OAuth App of the owner's) beats the baked-in one.
func TestConnectStartSettingsOverrideWins(t *testing.T) {
	resetGhFlow(t)
	oldWeb := GitHubWebBase
	defer func() { GitHubWebBase = oldWeb }()
	var got string
	web := recordingWeb(t, &got)
	defer web.Close()
	GitHubWebBase = web.URL

	store, _ := LoadStore(t.TempDir())
	store.Settings.GitHubClientID = "override-1"
	s := &Server{store: store}
	rec := httptest.NewRecorder()
	s.handleGitHubConnectStart(rec, httptest.NewRequest("POST", "/api/github/connect/start", nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start with override = %d: %s", rec.Code, rec.Body.String())
	}
	if got != "override-1" {
		t.Errorf("device/code called with client_id %q, want the Settings override", got)
	}
}

func TestGitHubLoginUIWiringV095(t *testing.T) {
	html, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	js, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="gh-login"`, `id="gh-login-wait"`, `id="gh-login-code"`, `id="gh-login-cancel"`, `id="s-gh-client"`} {
		if !strings.Contains(string(html), want) {
			t.Errorf("index.html missing %s", want)
		}
	}
	for _, want := range []string{"/api/github/connect/start", "/api/github/connect/status", "/api/github/connect/cancel", "githubClientId"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("app.js missing %s", want)
		}
	}
}
