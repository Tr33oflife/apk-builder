package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// v0.9.30: the Windows route's PATH must lead with the
// pinned Windows Flutter's bin — project scripts find
// their SDK from the first flutter.bat on PATH.
func TestWinEnvLeadsWithWindowsFlutter(t *testing.T) {
	winBin := filepath.Join("winflutter", "bin")
	tools := Tools{
		Flutter:    filepath.Join("androidflutter", "bin", "flutter.bat"),
		WinFlutter: filepath.Join("winflutter", "bin", "flutter.bat"),
	}
	path := envValue(tools.WinEnv(), "PATH")
	parts := strings.Split(path, string(filepath.ListSeparator))
	if len(parts) == 0 || parts[0] != winBin {
		t.Fatalf("WinEnv PATH lead = %q, want %q (full: %s)", parts[0], winBin, path)
	}
	androidBin := filepath.Join("androidflutter", "bin")
	found := false
	for _, p := range parts {
		if p == androidBin {
			found = true
		}
	}
	if !found {
		t.Fatalf("WinEnv PATH lost the Android Flutter bin (nuget.exe lives there): %s", path)
	}
	// No Windows SDK resolved: WinEnv is Env, untouched.
	if envValue(tools.WinEnv(), "PATH") == "" {
		t.Fatal("WinEnv returned an empty PATH")
	}
}

// v0.9.30: tailText carries a failed tool's own last words.
func TestTailText(t *testing.T) {
	r := &BuildRun{}
	r.log("$ git clone https://example.invalid/repo.git")
	r.log("Cloning into 'repo'...")
	r.log("fatal: could not read from remote repository")
	if got := r.tailText(3, 300); !strings.Contains(got, "fatal: could not read") {
		t.Fatalf("tailText = %q, want the fatal line carried", got)
	}
	if got := r.tailText(1, 300); got != "fatal: could not read from remote repository" {
		t.Fatalf("tailText(1) = %q", got)
	}
	if got := (&BuildRun{}).tailText(3, 300); got != "" {
		t.Fatalf("empty run tailText = %q, want \"\"", got)
	}
}
