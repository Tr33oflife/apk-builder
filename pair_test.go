package main

// v0.9.37: paired builds. When the toggle is on, a
// pinned primary's also-build leg starts at the same
// time (the manager's pair slot) instead of chaining
// after success — and the leg publishes only if the
// primary succeeded.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func pairTestStore(t *testing.T, paired bool) *Store {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the cross-compile stub is a unix shell script")
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not available")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\nif [ \"$1\" = \"build\" ]; then\n  GOOS=windows GOARCH=amd64 exec \"" + realGo + "\" \"$@\"\nfi\nexec \"" + realGo + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.GoPath = filepath.Join(bin, "go")
	store.Settings.ParallelChainBuilds = paired
	return store
}

func pairProfiles(t *testing.T, store *Store, root string, primaryBroken bool) {
	t.Helper()
	projA := filepath.Join(root, "a")
	projB := filepath.Join(root, "b")
	writeChainFixture(t, projA, "1.0.0")
	writeChainFixture(t, projB, "2.0.0")
	if primaryBroken {
		if err := os.WriteFile(filepath.Join(projA, "main.go"), []byte("package main\n\nfunc main() { this does not compile }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store.Profiles = []Profile{
		{ID: "pair-a", Name: "Pair A", ProjectType: "go", SourceMode: SourceLocal, LocalFolder: projA, OutputFolder: filepath.Join(root, "out-a"), AlsoBuildID: "pair-b", PublishRepo: "owner/apps", AutoPublish: true},
		{ID: "pair-b", Name: "Pair B", ProjectType: "go", SourceMode: SourceLocal, LocalFolder: projB, OutputFolder: filepath.Join(root, "out-b"), PublishRepo: "owner/apps", AutoPublish: true},
	}
}

func waitHistoryN(t *testing.T, store *Store, n int) []BuildRecord {
	t.Helper()
	deadline := time.Now().Add(180 * time.Second)
	for {
		store.mu.Lock()
		if len(store.History) >= n {
			out := append([]BuildRecord{}, store.History...)
			store.mu.Unlock()
			return out
		}
		got := len(store.History)
		store.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("history has %d records, want %d", got, n)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func pairOf(mgr *BuildManager) *BuildRun {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	return mgr.pair
}

func TestParallelPairStartsTogether(t *testing.T) {
	store := pairTestStore(t, true)
	pairProfiles(t, store, t.TempDir(), false)
	mgr := NewBuildManager(store)

	run, err := mgr.Start(BuildRequest{ProfileID: "pair-a", CommitSHA: "abc1234"})
	if err != nil {
		t.Fatal(err)
	}
	// The dispatch decision is synchronous inside Start:
	// the leg already occupies the pair slot.
	leg := pairOf(mgr)
	if leg == nil || leg.ProfileID != "pair-b" {
		t.Fatalf("pair leg did not start with the primary: %+v", leg)
	}
	if !run.pairStarted {
		t.Fatal("primary not marked pairStarted")
	}
	recs := waitHistoryN(t, store, 2)
	byProfile := map[string]BuildRecord{}
	for _, r := range recs {
		byProfile[r.ProfileID] = r
	}
	if byProfile["pair-a"].Status != BuildSucceeded || byProfile["pair-b"].Status != BuildSucceeded {
		t.Fatalf("pair records wrong: %+v", byProfile)
	}
	// No serial double-chain afterwards.
	time.Sleep(2 * time.Second)
	store.mu.Lock()
	n := len(store.History)
	store.mu.Unlock()
	if n != 2 {
		t.Fatalf("history has %d records, want exactly 2", n)
	}
}

func TestParallelPairHoldsPublishWhenPrimaryFails(t *testing.T) {
	var releasePosts atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/releases") {
			releasePosts.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"html_url":"https://example.invalid/release/1","upload_url":"https://example.invalid/upload{?name,label}"}`))
	}))
	defer fake.Close()
	old := GitHubAPIBase
	GitHubAPIBase = fake.URL
	defer func() { GitHubAPIBase = old }()

	store := pairTestStore(t, true)
	pairProfiles(t, store, t.TempDir(), true)
	mgr := NewBuildManager(store)
	mgr.tokenFn = func() string { return "tok" }

	if _, err := mgr.Start(BuildRequest{ProfileID: "pair-a", CommitSHA: "abc1234"}); err != nil {
		t.Fatal(err)
	}
	recs := waitHistoryN(t, store, 2)
	byProfile := map[string]BuildRecord{}
	for _, r := range recs {
		byProfile[r.ProfileID] = r
	}
	if byProfile["pair-a"].Status != BuildFailed {
		t.Fatalf("primary should have failed: %+v", byProfile["pair-a"])
	}
	leg := byProfile["pair-b"]
	if leg.Status != BuildSucceeded {
		t.Fatalf("leg should have succeeded: %+v", leg)
	}
	if leg.Published != "" {
		t.Fatalf("leg published despite the primary failing: %s", leg.Published)
	}
	held := false
	for _, n := range leg.ChainNotes {
		if strings.Contains(n, "held back") {
			held = true
		}
	}
	if !held {
		t.Fatalf("leg record does not explain the hold: %v", leg.ChainNotes)
	}
	if got := releasePosts.Load(); got != 0 {
		t.Fatalf("the leg created %d releases, want 0", got)
	}
}

func TestParallelPairOffOrUnpinnedKeepsSerialChain(t *testing.T) {
	// Toggle OFF, pinned: no pair; the serial chain fires.
	store := pairTestStore(t, false)
	pairProfiles(t, store, t.TempDir(), false)
	mgr := NewBuildManager(store)
	if _, err := mgr.Start(BuildRequest{ProfileID: "pair-a", CommitSHA: "abc1234"}); err != nil {
		t.Fatal(err)
	}
	if pairOf(mgr) != nil {
		t.Fatal("pair started with the toggle off")
	}
	waitHistoryN(t, store, 2)

	// Toggle ON, unpinned (a manual build): no pair either.
	store2 := pairTestStore(t, true)
	pairProfiles(t, store2, t.TempDir(), false)
	mgr2 := NewBuildManager(store2)
	if _, err := mgr2.Start(BuildRequest{ProfileID: "pair-a"}); err != nil {
		t.Fatal(err)
	}
	if pairOf(mgr2) != nil {
		t.Fatal("pair started for an unpinned build")
	}
	waitHistoryN(t, store2, 2)
}
