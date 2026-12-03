package main

// Watch editing (v0.9.24): saving a watch with an existing
// id updates it in place and — the part that makes a rate
// change safe — preserves the poll state (baseline SHA,
// baselined flag, last poll), so the next poll compares
// against the same head instead of re-baselining and
// silently swallowing a push.

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSaveWatchEditPreservesBaseline(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	post := func(body string) WatchEntry {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/watches", strings.NewReader(body))
		srv.handleSaveWatch(rec, req)
		if rec.Code != 200 {
			t.Fatalf("save watch: status %d, body %s", rec.Code, rec.Body.String())
		}
		var e WatchEntry
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
			t.Fatalf("decode saved watch: %v", err)
		}
		return e
	}

	created := post(`{"repo":"owner/repo","mode":"manifest","branch":"main","enabled":true,"pollSeconds":300}`)
	if created.ID == "" {
		t.Fatal("create returned no id")
	}
	// Simulate a watch that has been polling: baselined on a head.
	store.mu.Lock()
	for i := range store.Watches {
		if store.Watches[i].ID == created.ID {
			store.Watches[i].Baselined = true
			store.Watches[i].LastSeenSHA = "abc123"
			store.Watches[i].LastPoll = "2026-11-18T21:00:00Z"
		}
	}
	store.mu.Unlock()

	edited := post(`{"id":"` + created.ID + `","repo":"owner/repo","mode":"manifest","branch":"main","enabled":true,"pollSeconds":30}`)
	if edited.PollSeconds != 30 {
		t.Fatalf("edited pollSeconds = %d, want 30", edited.PollSeconds)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.Watches) != 1 {
		t.Fatalf("edit created a second watch: %d entries", len(store.Watches))
	}
	got := store.Watches[0]
	if !got.Baselined || got.LastSeenSHA != "abc123" || got.LastPoll == "" {
		t.Fatalf("poll state lost across the edit: baselined=%v sha=%q lastPoll=%q", got.Baselined, got.LastSeenSHA, got.LastPoll)
	}
	if got.PollSeconds != 30 {
		t.Fatalf("stored pollSeconds = %d, want 30", got.PollSeconds)
	}
}
