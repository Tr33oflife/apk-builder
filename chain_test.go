package main

// Also-build chains (v0.9.25): when a build succeeds, the
// profile it names in AlsoBuildID is built right after it,
// from the same commit — and a chained build never chains
// further, even if its profile points back.

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func writeChainFixture(t *testing.T, dir, version string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":  "module example.com/chaintool\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() {}\n",
		"VERSION": version + "\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAlsoBuildChainFiresOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the cross-compile stub is a unix shell script")
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not available")
	}
	root := t.TempDir()
	// The Go route targets Windows; on this Linux VM the
	// build needs the same cross-compile stub goroute_test
	// uses, so the produced .exe verifies.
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

	projA := filepath.Join(root, "a")
	projB := filepath.Join(root, "b")
	writeChainFixture(t, projA, "1.0.0")
	writeChainFixture(t, projB, "2.0.0")
	primary := Profile{
		ID: "chain-a", Name: "Chain A", ProjectType: "go",
		SourceMode: SourceLocal, LocalFolder: projA, OutputFolder: filepath.Join(root, "out-a"),
		AlsoBuildID: "chain-b",
	}
	target := Profile{
		ID: "chain-b", Name: "Chain B", ProjectType: "go",
		SourceMode: SourceLocal, LocalFolder: projB, OutputFolder: filepath.Join(root, "out-b"),
		AlsoBuildID: "chain-a", // points back — a chained run must not chain again
	}
	store.Profiles = []Profile{primary, target}
	mgr := NewBuildManager(store)

	run, err := mgr.Start(BuildRequest{ProfileID: primary.ID})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(180 * time.Second):
		t.Fatal("primary build timed out")
	}
	if run.Record == nil || run.Record.Status != BuildSucceeded {
		t.Fatalf("primary build did not succeed: %+v", run.Record)
	}
	// The chain was dispatched inside finalize; wait for
	// its record to land in History.
	deadline := time.Now().Add(180 * time.Second)
	for {
		store.mu.Lock()
		n := len(store.History)
		store.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("chained build never landed (history has %d records)", n)
		}
		time.Sleep(500 * time.Millisecond)
	}
	// Give a wrongful second chain a chance to appear.
	time.Sleep(3 * time.Second)
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.History) != 2 {
		t.Fatalf("history has %d records, want exactly 2 (the chain must not chain)", len(store.History))
	}
	byProfile := map[string]BuildRecord{}
	for _, rec := range store.History {
		byProfile[rec.ProfileID] = rec
	}
	if rec, ok := byProfile["chain-b"]; !ok || rec.Status != BuildSucceeded {
		t.Fatalf("chained record wrong: %+v (present %v)", rec, ok)
	}
	if _, err := os.Stat(filepath.Join(root, "out-b", "ChainB.exe")); err != nil {
		t.Fatalf("chained build's exe not in its output folder: %v", err)
	}
}
