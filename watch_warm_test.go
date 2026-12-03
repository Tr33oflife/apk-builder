package main

// Warm pipeline trees (v0.9.22): watched git builds reuse a
// persistent tree — the profile's own work folder when the
// watched repo is the profile's, else a per-watch folder —
// instead of a fresh per-commit clone. A reused watch tree
// left dirty is wiped at dispatch; profile folders never are.

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func warmTestWatcher(t *testing.T) (*Watcher, string) {
	t.Helper()
	base := t.TempDir()
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.StorageBase = base
	return &Watcher{store: store}, base
}

func TestWarmWatchWorkFolder(t *testing.T) {
	w, base := warmTestWatcher(t)
	e := WatchEntry{ID: "watch-abc", Repo: "Tr33oflife/plezy-fork", Branch: "tavv-working"}
	profile := Profile{
		Name:       "TavV",
		RepoURL:    "https://github.com/Tr33oflife/plezy-fork.git",
		WorkFolder: filepath.Join(base, "work", "TavV"),
	}
	// The profile's own repo: build in the profile's warm tree.
	if got := w.warmWatchWorkFolder(e, profile, "https://github.com/Tr33oflife/plezy-fork"); got != profile.WorkFolder {
		t.Fatalf("same-repo bound build = %q, want the profile folder %q", got, profile.WorkFolder)
	}
	// Another repo: a per-watch folder, stable across commits
	// (the ledger id must NOT be in the path — that was the
	// per-entry cold tree).
	want := filepath.Join(base, "watch-builds", "watch-abc")
	if got := w.warmWatchWorkFolder(e, profile, "https://github.com/other/repo"); got != want {
		t.Fatalf("other-repo build = %q, want %q", got, want)
	}
	if got := w.warmWatchWorkFolder(e, profile, "https://github.com/other/repo"); got != want {
		t.Fatalf("per-watch folder not stable: %q vs %q", got, want)
	}
	// A local-mode profile never lends its folder to a watch.
	local := profile
	local.SourceMode = SourceLocal
	if got := w.warmWatchWorkFolder(e, local, "https://github.com/Tr33oflife/plezy-fork"); got != want {
		t.Fatalf("local profile build = %q, want per-watch %q", got, want)
	}
	// A synthesized transient (no donor profile) keys by watch.
	if got := w.warmWatchWorkFolder(e, Profile{}, "https://github.com/x/y"); got != want {
		t.Fatalf("synthesized build = %q, want %q", got, want)
	}
	// A watch without an id still lands in a stable folder.
	if got := w.warmWatchWorkFolder(WatchEntry{}, profile, "https://github.com/other/repo"); got != filepath.Join(base, "watch-builds", "watch") {
		t.Fatalf("id-less watch = %q", got)
	}
}

func TestHealWatchTree(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	w, base := warmTestWatcher(t)
	git := func(dir string, args ...string) {
		t.Helper()
		full := append([]string{"-c", "user.email=t@t.invalid", "-c", "user.name=t"}, args...)
		cmd := exec.Command(gitPath, full...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	mkrepo := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(dir, "add", ".")
		git(dir, "commit", "-m", "one")
	}

	// A clean reused tree is kept — that is the warmth.
	clean := filepath.Join(base, "watch-builds", "w-clean")
	mkrepo(clean)
	w.healWatchTree(clean)
	if !dirExists(filepath.Join(clean, ".git")) {
		t.Fatal("clean watch tree was wiped")
	}
	// A dirty one is wiped so the sync re-clones.
	dirty := filepath.Join(base, "watch-builds", "w-dirty")
	mkrepo(dirty)
	if err := os.WriteFile(filepath.Join(dirty, "f.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.healWatchTree(dirty)
	if dirExists(dirty) {
		t.Fatal("dirty watch tree was not wiped")
	}
	// A profile's own folder is NEVER wiped, however dirty.
	profileTree := filepath.Join(base, "work", "TavV")
	mkrepo(profileTree)
	if err := os.WriteFile(filepath.Join(profileTree, "f.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.healWatchTree(profileTree)
	if !dirExists(filepath.Join(profileTree, ".git")) {
		t.Fatal("profile work folder was wiped — the heal must only touch watch-builds/")
	}
	// A missing tree is a no-op.
	w.healWatchTree(filepath.Join(base, "watch-builds", "w-absent"))
}
