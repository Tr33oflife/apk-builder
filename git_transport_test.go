package main

// Git transport (v0.9.21): the build's source sync must
// authenticate as the app's connected GitHub account and no
// spawned process may ever wait on a credential prompt — the
// owner's report was a background build stuck forever on the
// Git Credential Manager account-picker window.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuthedGitURL(t *testing.T) {
	if got := authedGitURL("tok123", "https://github.com/Tr33oflife/plezy-fork"); got != "https://x-access-token:tok123@github.com/Tr33oflife/plezy-fork" {
		t.Fatalf("github URL not tokenized: %q", got)
	}
	if got := authedGitURL("", "https://github.com/Tr33oflife/plezy-fork"); got != "https://github.com/Tr33oflife/plezy-fork" {
		t.Fatalf("empty token must pass through: %q", got)
	}
	if got := authedGitURL("tok123", "https://gitlab.com/a/b"); got != "https://gitlab.com/a/b" {
		t.Fatalf("non-GitHub URL must pass through: %q", got)
	}
	if got := authedGitURL("tok123", "/local/path/repo.git"); got != "/local/path/repo.git" {
		t.Fatalf("local path must pass through: %q", got)
	}
}

func TestToolsEnvNeverPromptsForCredentials(t *testing.T) {
	env := Tools{}.Env()
	joined := "\n" + strings.Join(env, "\n") + "\n"
	if !strings.Contains(joined, "\nGIT_TERMINAL_PROMPT=0\n") {
		t.Fatal("GIT_TERMINAL_PROMPT=0 missing from the command env")
	}
	if !strings.Contains(joined, "\nGCM_INTERACTIVE=never\n") {
		t.Fatal("GCM_INTERACTIVE=never missing from the command env")
	}
}

// TestSyncSourceCloneThenFastForward runs the real git
// transport end to end against a local bare remote: the
// first sync clones, the second must fetch and fast-forward
// through the explicit-URL refspec + local merge path that
// replaced fetch+pull.
func TestSyncSourceCloneThenFastForward(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	tmp := t.TempDir()
	seed := filepath.Join(tmp, "seed")
	remote := filepath.Join(tmp, "remote.git")
	wf := filepath.Join(tmp, "work")
	git := func(dir string, args ...string) {
		t.Helper()
		full := append([]string{"-c", "user.email=t@t.invalid", "-c", "user.name=t"}, args...)
		cmd := exec.Command(gitPath, full...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	git(seed, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "v.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(seed, "add", ".")
	git(seed, "commit", "-m", "one")
	git(tmp, "clone", "--bare", seed, remote)

	tools := Tools{Git: gitPath}
	profile := Profile{RepoURL: remote, WorkFolder: wf}
	ctx := context.Background()
	if err := syncSource(ctx, &BuildRun{}, NewRedactor(), tools, profile, "main", "", "", ""); err != nil {
		t.Fatalf("clone sync: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(wf, "v.txt"))
	if err != nil || string(b) != "one\n" {
		t.Fatalf("after clone: %q, %v", b, err)
	}

	if err := os.WriteFile(filepath.Join(seed, "v.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(seed, "add", ".")
	git(seed, "commit", "-m", "two")
	git(seed, "push", remote, "main")
	if err := syncSource(ctx, &BuildRun{}, NewRedactor(), tools, profile, "main", "", "", ""); err != nil {
		t.Fatalf("fast-forward sync: %v", err)
	}
	b, _ = os.ReadFile(filepath.Join(wf, "v.txt"))
	if string(b) != "two\n" {
		t.Fatalf("after fast-forward sync: %q", b)
	}

	// A diverged work folder must still be refused, not
	// merged: the dirty-tree guard is untouched by the
	// transport change.
	if err := os.WriteFile(filepath.Join(wf, "v.txt"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syncSource(ctx, &BuildRun{}, NewRedactor(), tools, profile, "main", "", "", ""); err == nil {
		t.Fatal("dirty work folder should stop the sync")
	}
}

func TestSyncSourceDirtyTreeNamesFilesAndHealsResidue(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	tmp := t.TempDir()
	seed := filepath.Join(tmp, "seed")
	remote := filepath.Join(tmp, "remote.git")
	wf := filepath.Join(tmp, "work")
	git := func(dir string, args ...string) {
		t.Helper()
		full := append([]string{"-c", "user.email=t@t.invalid", "-c", "user.name=t"}, args...)
		cmd := exec.Command(gitPath, full...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(filepath.Join(seed, "android", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	git(seed, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "v.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "android", "app", "build.gradle"), []byte("// fixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(seed, "add", ".")
	git(seed, "commit", "-m", "one")
	git(tmp, "clone", "--bare", seed, remote)

	tools := Tools{Git: gitPath}
	profile := Profile{RepoURL: remote, WorkFolder: wf}
	ctx := context.Background()
	sync := func() error {
		return syncSource(ctx, &BuildRun{}, NewRedactor(), tools, profile, "main", "", "", "")
	}
	if err := sync(); err != nil {
		t.Fatalf("clone sync: %v", err)
	}

	// (a) Lone signing-staging residue: healed, build proceeds.
	residue := filepath.Join(wf, "android", "app", "upload-keystore.jks")
	if err := os.WriteFile(residue, []byte("leftover"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := sync(); err != nil {
		t.Fatalf("residue sync should self-heal, got: %v", err)
	}
	if _, err := os.Stat(residue); !os.IsNotExist(err) {
		t.Fatalf("residue file still present after heal: %v", err)
	}

	// (b) A tracked modification is named in the refusal
	// and left exactly as found.
	if err := os.WriteFile(filepath.Join(wf, "v.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = sync()
	if err == nil || !strings.Contains(err.Error(), "v.txt") {
		t.Fatalf("refusal should name v.txt, got: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(wf, "v.txt")); string(b) != "edited\n" {
		t.Fatalf("the guard touched a tracked file: %q", b)
	}
	git(wf, "checkout", "--", "v.txt")

	// (c) An unrelated untracked file is named, not removed.
	other := filepath.Join(wf, "notes.txt")
	if err := os.WriteFile(other, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = sync()
	if err == nil || !strings.Contains(err.Error(), "notes.txt") {
		t.Fatalf("refusal should name notes.txt, got: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("the guard removed an unrelated file: %v", err)
	}
}
