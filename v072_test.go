package main

import (
	"context"
	"os"
	"strings"
	"testing"
)

// v0.7.2 guards, from the owner's question of 2026-11-10:
// "what happened to the ability to give a build the keystore
// file / key properties file in step 2?" Step 2 never had file
// inputs — the files were given on Step 1's drop zones or in
// Profiles — but the project-card route jumps straight to
// Step 2, stranding the user on a screen that says "go back
// and drop one" with nowhere to drop. Step 2's Signing box now
// carries its own keystore/keyfile slots, wired into the same
// wizard state Build already saves onto the profile. The
// health copy for a profile with NO keystore set (the seeded
// example ships that way) no longer prints "was not found at "
// followed by an empty path.

func TestStep2KeySlotsV072(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, js := string(htmlBytes), string(jsBytes)
	for _, id := range []string{
		`s2-drop-keystore`, `s2-drop-keyfile`,
		`s2-keystore-file-input`, `s2-keyfile-file-input`,
		`s2-drop-keystore-status`, `s2-drop-keyfile-status`,
	} {
		if !strings.Contains(html, `id="`+id+`"`) {
			t.Errorf("index.html is missing the Step 2 key slot #%s", id)
		}
	}
	// The slots must sit INSIDE the Signing fieldset (between
	// the summary line and the password block's end).
	fsAt := strings.Index(html, `id="s2-signing-summary"`)
	slotAt := strings.Index(html, `id="s2-drop-keystore"`)
	pwAt := strings.Index(html, `id="s2-passwords"`)
	if !(fsAt >= 0 && slotAt > fsAt && pwAt > slotAt) {
		t.Error("Step 2 key slots must live in the Signing fieldset, after the summary and before the passwords")
	}
	// Wiring: both slots bound, with the summary/ready refresh.
	if !strings.Contains(js, `wireKeySlot("s2-drop-keystore", "s2-keystore-file-input", "keystore", "s2-drop-keystore-status", s2After)`) {
		t.Error("Step 2 keystore slot is not wired")
	}
	if !strings.Contains(js, `wireKeySlot("s2-drop-keyfile", "s2-keyfile-file-input", "keyfile", "s2-drop-keyfile-status", s2After)`) {
		t.Error("Step 2 keyfile slot is not wired")
	}
	if !strings.Contains(js, "function refreshS2Signing()") {
		t.Error("the signing summary must be a refreshable function, not inline goStep2 code")
	}
	// The dead-end copy is gone.
	if strings.Contains(js, "Go back and drop one") {
		t.Error("Step 2 still tells the user to go back and drop a key — the slots are right there now")
	}
	if !strings.Contains(js, "Drop one right here below") {
		t.Error("Step 2 empty-signing copy must point at the in-place slots")
	}
}

func TestHealthEmptyKeystoreCopyV072(t *testing.T) {
	// A profile with no keystore and no keyfile fails the
	// signing check with the "not set yet" wording, not a
	// dangling "was not found at ".
	p := Profile{Name: "T", RepoURL: "https://github.com/x/y.git", DefaultBranch: "main"}
	checks := RunHealth(context.Background(), Settings{}, &p).Checks
	for _, c := range checks {
		if c.ID == "keystore" {
			if c.Status != CheckFail {
				t.Fatalf("keystore check status = %s, want fail", c.Status)
			}
			if c.Detail != "No keystore is set on this profile yet." {
				t.Errorf("keystore detail = %q", c.Detail)
			}
			return
		}
	}
	t.Fatal("no keystore check produced for an unsigned flutter profile")
}
