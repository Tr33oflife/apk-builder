package main

// History retry (v0.9.28): a build request may pin a
// commit and name an origin through the API, the run's
// snapshot exposes the pin, and the finished record
// stamps both — so a Retry click rebuilds the same
// commit the same way.

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestRetryPinStampsRecord(t *testing.T) {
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
	proj := filepath.Join(root, "proj")
	writeChainFixture(t, proj, "1.0.0")
	store.Profiles = []Profile{{
		ID: "go1", Name: "Retry Tool", ProjectType: "go",
		SourceMode: SourceLocal, LocalFolder: proj, OutputFolder: filepath.Join(root, "out"),
	}}
	srv := &Server{store: store, builds: NewBuildManager(store)}

	body := bytes.NewBufferString(`{"profileId":"go1","commitSha":"deadbeefcafe","origin":"watch"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/build", body)
	rec := httptest.NewRecorder()
	srv.handleStartBuild(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start build: HTTP %d — %s", rec.Code, rec.Body.String())
	}
	cur := srv.builds.Current()
	if cur == nil {
		t.Fatal("no current run after start")
	}
	if got := cur.Snapshot()["commitSha"]; got != "deadbeefcafe" {
		t.Fatalf("snapshot commitSha = %v, want the pin", got)
	}
	deadline := time.Now().Add(180 * time.Second)
	for {
		store.mu.Lock()
		n := len(store.History)
		store.mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("build never recorded")
		}
		time.Sleep(500 * time.Millisecond)
	}
	store.mu.Lock()
	got := store.History[0]
	store.mu.Unlock()
	if got.Status != BuildSucceeded {
		t.Fatalf("record status = %q (%s)", got.Status, got.Error)
	}
	if got.CommitSHA != "deadbeefcafe" || got.Origin != "watch" {
		t.Fatalf("record stamps = sha %q origin %q, want the retry pin and origin", got.CommitSHA, got.Origin)
	}
}
