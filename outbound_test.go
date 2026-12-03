package main

// v0.9.31: outbound build notifications — ntfy, Discord
// webhook, and the results relay. The dispatch is tested
// against a local HTTP server standing in for all three.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type capturedPost struct {
	path  string
	title string
	auth  string
	body  string
}

func captureServer(t *testing.T) (*httptest.Server, func() []capturedPost) {
	t.Helper()
	var mu sync.Mutex
	var got []capturedPost
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, capturedPost{path: r.URL.Path, title: r.Header.Get("Title"), auth: r.Header.Get("Authorization"), body: string(b)})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []capturedPost {
		mu.Lock()
		defer mu.Unlock()
		return append([]capturedPost(nil), got...)
	}
}

func outboundTestServer(t *testing.T, srv *httptest.Server) *Server {
	t.Helper()
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.NotifyNtfyTopic = srv.URL + "/topic"
	store.Settings.NotifyDiscordWebhook = srv.URL + "/hook"
	store.Settings.ResultsEnabled = true
	store.Settings.ResultsURL = srv.URL
	if err := StoreResultsToken("builder-token-1"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = DeleteResultsToken() })
	return &Server{store: store}
}

func TestDispatchOutboundFailedBuild(t *testing.T) {
	srv, posts := captureServer(t)
	s := outboundTestServer(t, srv)
	ev := outboundEvent{Kind: BuildFailed, Profile: "TavV", Version: "2.26.0", FailedStep: "Source", Error: "the work folder has local changes", Log: "line one\nline two", At: "2026-11-19T08:00:00-08:00"}
	s.dispatchOutbound(ev)
	got := posts()
	if len(got) != 3 {
		t.Fatalf("posts = %d, want 3 (ntfy, discord, relay): %+v", len(got), got)
	}
	byPath := map[string]capturedPost{}
	for _, p := range got {
		byPath[p.path] = p
	}
	ntfy := byPath["/topic"]
	if ntfy.title != "Build failed — TavV" || !strings.Contains(ntfy.body, "Failed at Source") {
		t.Fatalf("ntfy post wrong: %+v", ntfy)
	}
	discord := byPath["/hook"]
	var dmsg map[string]string
	if err := json.Unmarshal([]byte(discord.body), &dmsg); err != nil || !strings.Contains(dmsg["content"], "Build failed — TavV") {
		t.Fatalf("discord post wrong: %+v (err %v)", discord, err)
	}
	relay := byPath["/results"]
	if relay.auth != "Bearer builder-token-1" {
		t.Fatalf("relay auth = %q", relay.auth)
	}
	var rev outboundEvent
	if err := json.Unmarshal([]byte(relay.body), &rev); err != nil || rev.Kind != BuildFailed || rev.Log != "line one\nline two" {
		t.Fatalf("relay payload wrong: %+v (err %v)", rev, err)
	}
}

func TestDispatchOutboundStartedSkipsRelay(t *testing.T) {
	srv, posts := captureServer(t)
	s := outboundTestServer(t, srv)
	s.dispatchOutbound(outboundEvent{Kind: "started", Profile: "TavV", Origin: "watch", At: "2026-11-19T08:00:00-08:00"})
	got := posts()
	if len(got) != 2 {
		t.Fatalf("posts = %d, want 2 (ntfy + discord only): %+v", len(got), got)
	}
	for _, p := range got {
		if p.path == "/results" {
			t.Fatal("a started event must not reach the results relay")
		}
	}
}

func TestDispatchOutboundMutedSkipsHumanChannelsOnly(t *testing.T) {
	srv, posts := captureServer(t)
	s := outboundTestServer(t, srv)
	s.store.Settings.NotifyMuted = true
	s.dispatchOutbound(outboundEvent{Kind: BuildSucceeded, Profile: "TavV", At: "2026-11-19T08:00:00-08:00"})
	got := posts()
	if len(got) != 1 || got[0].path != "/results" {
		t.Fatalf("muted posts = %+v, want only the relay", got)
	}
}

func TestNtfyEndpointForms(t *testing.T) {
	if got := ntfyEndpoint("mytopic"); got != "https://ntfy.sh/mytopic" {
		t.Fatalf("bare topic: %q", got)
	}
	if got := ntfyEndpoint("https://ntfy.example.com/t"); got != "https://ntfy.example.com/t" {
		t.Fatalf("full URL: %q", got)
	}
	if got := ntfyEndpoint("  "); got != "" {
		t.Fatalf("empty: %q", got)
	}
	if got := resultsEndpoint("https://r.example.dev/"); got != "https://r.example.dev/results" {
		t.Fatalf("results base: %q", got)
	}
	if got := resultsEndpoint("https://r.example.dev/results"); got != "https://r.example.dev/results" {
		t.Fatalf("results suffixed: %q", got)
	}
}
