package main

// v0.9.33: a History Retry re-applies the original
// build's publish intent. The watcher always dispatches
// with an override (the manifest's, default publish);
// the retry path used to drop it, so a retried build
// fell back to the profile's AutoPublish toggle —
// unticked on the seeded TavV profile — and silently
// never published (TavV 1309 and 1310).

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestEffectivePublishWanted(t *testing.T) {
	yes, no := true, false
	if !effectivePublishWanted(Profile{AutoPublish: false}, BuildRequest{PublishOverride: &yes}) {
		t.Fatal("override true must win over an unticked profile")
	}
	if effectivePublishWanted(Profile{AutoPublish: true}, BuildRequest{PublishOverride: &no}) {
		t.Fatal("override false must win over a ticked profile (a manifest opt-out)")
	}
	if !effectivePublishWanted(Profile{AutoPublish: true}, BuildRequest{}) {
		t.Fatal("no override falls back to the profile toggle (on)")
	}
	if effectivePublishWanted(Profile{AutoPublish: false}, BuildRequest{}) {
		t.Fatal("no override falls back to the profile toggle (off)")
	}
}

func TestRetryPublishOverride(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name string
		rec  *BuildRecord
		want *bool
	}{
		{"stamped true", &BuildRecord{PublishWanted: &yes, Origin: "watch"}, &yes},
		{"stamped false (manifest opt-out)", &BuildRecord{PublishWanted: &no, Origin: "watch"}, &no},
		{"legacy watch", &BuildRecord{Origin: "watch"}, &yes},
		{"legacy folder", &BuildRecord{Origin: "folder"}, &yes},
		{"legacy queue keeps profile rule", &BuildRecord{Origin: "queue"}, nil},
		{"legacy manual keeps profile rule", &BuildRecord{Origin: ""}, nil},
		{"nil record", nil, nil},
	}
	for _, c := range cases {
		got := retryPublishOverride(c.rec)
		if (got == nil) != (c.want == nil) || (got != nil && c.want != nil && *got != *c.want) {
			t.Fatalf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// The stamp itself, end to end: a watcher-style dispatch
// (override set, profile toggle off) that succeeds must
// leave its intent on the saved record.
func TestBuildStampsPublishIntent(t *testing.T) {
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
	proj := filepath.Join(root, "proj")
	writeChainFixture(t, proj, "1.0.0")
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.GoPath = filepath.Join(bin, "go")
	prof := Profile{
		ID: "stamp-a", Name: "Stamp A", ProjectType: "go",
		SourceMode: SourceLocal, LocalFolder: proj, OutputFolder: filepath.Join(root, "out"),
		// AutoPublish deliberately OFF: the override
		// alone carries the intent.
	}
	store.Profiles = []Profile{prof}
	mgr := NewBuildManager(store)
	yes := true
	run, err := mgr.Start(BuildRequest{ProfileID: prof.ID, PublishOverride: &yes, Origin: "watch"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(180 * time.Second):
		t.Fatal("build timed out")
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		store.mu.Lock()
		var rec *BuildRecord
		for i := range store.History {
			if store.History[i].ID == run.ID {
				rec = &store.History[i]
			}
		}
		store.mu.Unlock()
		if rec != nil {
			if rec.PublishWanted == nil || !*rec.PublishWanted {
				t.Fatalf("record publishWanted = %v, want stamped true", rec.PublishWanted)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the finished build left no history record")
		}
		time.Sleep(200 * time.Millisecond)
	}
}
