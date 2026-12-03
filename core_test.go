package main

// Unit tests for the pure logic: pubspec parsing, naming, redaction,
// profile validation, and the store round-trip.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePubspecVersion(t *testing.T) {
	name, build, err := ParsePubspecVersion("name: tavv\nversion: 2.25.0+219\n")
	if err != nil || name != "2.25.0" || build != 219 {
		t.Fatalf("got %q %d %v", name, build, err)
	}
	if _, _, err := ParsePubspecVersion("name: tavv\n"); err == nil {
		t.Fatal("expected an error for a missing version line")
	}
}

func TestVersionCodeAndNaming(t *testing.T) {
	// No profile offsets: the 1219/2219 codes come from Flutter's
	// own split-per-abi convention (ABI code * 1000 + build), the
	// model corrected in v0.1.16 — earlier versions expected the
	// profile to re-supply Flutter's 1000/2000 by hand.
	p := &Profile{
		Name:           "TavV",
		VersionOffsets: map[string]int{},
	}
	if got := p.VersionCodeFor("armeabi-v7a", 219); got != 1219 {
		t.Fatalf("v7a code = %d, want 1219", got)
	}
	if got := p.VersionCodeFor("arm64-v8a", 219); got != 2219 {
		t.Fatalf("arm64 code = %d, want 2219", got)
	}
	if got := p.VersionCodeFor("x86_64", 219); got != 4219 {
		t.Fatalf("x86_64 code = %d, want 4219 (Flutter ABI code 4)", got)
	}
	if got := p.APKFileName("2.25.0", 1219, "armeabi-v7a"); got != "TavV-2.25.0-1219-armeabi-v7a.apk" {
		t.Fatalf("file name = %q", got)
	}
	if got := p.ReleaseTag("2.25.0", 1219); got != "v2.25.0-1219" {
		t.Fatalf("tag = %q", got)
	}
}

func TestRedactorPlantedSecrets(t *testing.T) {
	// Planted fake secrets (ship-gate rule: prove redaction with
	// known values, then assert their absence).
	r := NewRedactor("planted-store-pw-123", "planted-key-pw-456")
	out := r.Clean("storePassword=planted-store-pw-123 keyPassword=planted-key-pw-456 done")
	if strings.Contains(out, "planted-store-pw-123") || strings.Contains(out, "planted-key-pw-456") {
		t.Fatalf("redaction leaked: %q", out)
	}
	if !strings.Contains(out, "***") {
		t.Fatalf("expected redaction markers in %q", out)
	}
	// Single-character and empty secrets must not mangle output.
	r2 := NewRedactor("", "x")
	if got := r2.Clean("exit 0"); got != "exit 0" {
		t.Fatalf("short secrets mangled output: %q", got)
	}
}

func TestProfileValidate(t *testing.T) {
	p := &Profile{}
	if msg := p.Validate(); msg == "" {
		t.Fatal("an empty profile must not validate")
	}
	p = &Profile{
		Name: "X", RepoURL: "https://example.invalid/r.git",
		WorkFolder: "/w", OutputFolder: "/o",
		ABIs: []string{"armeabi-v7a"}, KeystorePath: "/k.jks", KeyAlias: "a",
	}
	if msg := p.Validate(); msg != "" {
		t.Fatalf("complete profile rejected: %s", msg)
	}
	p.ABIs = []string{"sparc"}
	if msg := p.Validate(); msg == "" {
		t.Fatal("an unknown ABI must not validate")
	}
	p.ABIs = []string{"armeabi-v7a"}
	p.PublishRepo = "not-a-repo"
	if msg := p.Validate(); msg == "" {
		t.Fatal("a malformed publish target must not validate")
	}
}

func TestStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Profiles = []Profile{{ID: "p1", Name: "One"}}
	if err := s.SaveProfiles(); err != nil {
		t.Fatal(err)
	}
	s2, err := LoadStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(s2.Profiles) != 1 || s2.Profiles[0].Name != "One" {
		t.Fatalf("round trip lost the profile: %+v", s2.Profiles)
	}
	if _, err := os.Stat(filepath.Join(dir, "profiles.json")); err != nil {
		t.Fatal("profiles.json was not written")
	}
}

func TestNormalizeFingerprint(t *testing.T) {
	got := NormalizeFingerprint("47:16:FA:BC ")
	if got != "4716fabc" {
		t.Fatalf("got %q", got)
	}
}
