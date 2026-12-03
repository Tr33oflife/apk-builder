package main

// Regression guard for the v0.9.11 window-shell defect
// (fixed v0.9.12): under the GUI subsystem build, any child
// spawned without CREATE_NO_WINDOW / HideWindow gets a fresh
// console window from Windows — the stream of background cmd
// shells the owner saw. The flags live in prepareCommand;
// this test reads the shipped source so they cannot silently
// drop out again. (Same source-reading pattern as the
// dialog-order guard; the behaviour itself is Windows-only
// and gets its live proof on the owner's PC.)

import (
	"os"
	"strings"
	"testing"
)

func TestWindowsSpawnsAreWindowless(t *testing.T) {
	b, err := os.ReadFile("proc_windows.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for _, want := range []string{"0x08000000", "HideWindow"} {
		if !strings.Contains(src, want) {
			t.Errorf("proc_windows.go lost %q — Windows children will flash consoles again", want)
		}
	}
	b, err = os.ReadFile("build.go")
	if err != nil {
		t.Fatal(err)
	}
	// captureCommand must prepare its command (the watcher's
	// git polls run through it).
	i := strings.Index(string(b), "func captureCommand")
	if i < 0 {
		t.Fatal("captureCommand not found")
	}
	body := string(b)[i:]
	if j := strings.Index(body, "\n}\n"); j > 0 {
		body = body[:j]
	}
	if !strings.Contains(body, "prepareCommand(cmd)") {
		t.Errorf("captureCommand no longer calls prepareCommand — watcher polls will flash consoles")
	}
}
