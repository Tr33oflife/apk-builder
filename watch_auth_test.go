package main

// Watcher git-auth tests (v0.9.15): the poll transport must
// use the app's GitHub token, must never be able to hang on
// an interactive credential prompt, and must never leak
// the token into surfaced output.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuthedCloneURL(t *testing.T) {
	w := &Watcher{tokenFn: func() string { return "tok-123" }}
	if got := w.authedCloneURL("https://github.com/Tr33oflife/plezy-fork.git"); got != "https://x-access-token:tok-123@github.com/Tr33oflife/plezy-fork.git" {
		t.Fatalf("github URL not tokenized: %s", got)
	}
	if got := w.authedCloneURL("https://example.com/repo.git"); got != "https://example.com/repo.git" {
		t.Fatalf("non-github URL changed: %s", got)
	}
	bare := &Watcher{}
	if got := bare.authedCloneURL("https://github.com/a/b.git"); got != "https://github.com/a/b.git" {
		t.Fatalf("tokenless URL changed: %s", got)
	}
}

func TestGitCaptureScrubsTokenAndNeverPrompts(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "git")
	body := "#!/bin/sh\n" +
		"echo \"GIT_TERMINAL_PROMPT=$GIT_TERMINAL_PROMPT\"\n" +
		"echo \"fatal: could not read from https://x-access-token:tok-123@github.com/a/b.git\" >&2\n" +
		"exit 128\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := LoadStore(filepath.Join(root, "data"))
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.GitPath = script
	w := &Watcher{store: store, tokenFn: func() string { return "tok-123" }}

	out, err := w.gitCapture("", "ls-remote", "https://github.com/a/b.git")
	if err == nil {
		t.Fatal("stub git exit 128 should surface an error")
	}
	if !strings.Contains(out, "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("watcher git env does not disable terminal prompts:\n%s", out)
	}
	if strings.Contains(out, "tok-123") {
		t.Fatalf("token leaked into captured output:\n%s", out)
	}
	if !strings.Contains(out, "x-access-token:***@github.com") {
		t.Fatalf("expected the scrubbed URL in output:\n%s", out)
	}
}
