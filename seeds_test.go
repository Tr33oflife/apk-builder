package main

import (
	"path/filepath"
	"testing"
)

// TestSeedHouseRemoteLandsOnceOnExistingProfiles pins the v0.3.3
// seed: the House Remote profile must appear even on an install
// that already has profiles (the TavV seed's empty-list rule
// would never deliver it there), exactly once, as a valid Gradle
// profile pointing at the real repo and branch.
func TestSeedHouseRemoteLandsOnceOnExistingProfiles(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Profiles = []Profile{{ID: "x", Name: "TavV", OutputFolder: "out"}}
	seedHouseRemoteProfile(store)
	seedHouseRemoteProfile(store)
	if len(store.Profiles) != 2 {
		t.Fatalf("profiles = %d, want 2 (existing + House Remote, seeded once)", len(store.Profiles))
	}
	hr := store.Profiles[1]
	if hr.Name != "House Remote" || hr.Type() != "gradle" {
		t.Errorf("seeded profile = %q type %q, want House Remote/gradle", hr.Name, hr.Type())
	}
	if hr.RepoURL != "https://github.com/Tr33oflife/house-remote.git" || hr.DefaultBranch != "main" {
		t.Errorf("seeded source = %q @ %q", hr.RepoURL, hr.DefaultBranch)
	}
	if hr.PublishRepo != "Tr33oflife/house-remote" {
		t.Errorf("seeded publish repo = %q", hr.PublishRepo)
	}
	if msg := hr.Validate(); msg != "" {
		t.Errorf("seeded profile does not validate: %s", msg)
	}
	if !store.Settings.HouseRemoteSeeded {
		t.Error("seed flag not set after seeding")
	}
}

// TestSeedHouseRemoteDeletionSticks: once the seed has run, a
// deleted House Remote profile must not come back on the next
// launch — the persisted flag, not the profile list, gates it.
func TestSeedHouseRemoteDeletionSticks(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedHouseRemoteProfile(store)
	if len(store.Profiles) != 1 {
		t.Fatalf("profiles = %d after seed, want 1", len(store.Profiles))
	}
	store.Profiles = nil // owner deletes the only seeded profile
	seedHouseRemoteProfile(store)
	if len(store.Profiles) != 0 {
		t.Errorf("deleted House Remote profile resurrected: %d profiles", len(store.Profiles))
	}
}

// TestSeedHouseRemoteSkipsExistingRepoProfile: an install that
// already carries a profile for the house-remote repo (added by
// hand) gets the flag set but no duplicate.
func TestSeedHouseRemoteSkipsExistingRepoProfile(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Profiles = []Profile{{ID: "x", Name: "Remote", RepoURL: "https://github.com/Tr33oflife/house-remote.git", OutputFolder: "out"}}
	seedHouseRemoteProfile(store)
	if len(store.Profiles) != 1 {
		t.Errorf("profiles = %d, want 1 (no duplicate)", len(store.Profiles))
	}
	if !store.Settings.HouseRemoteSeeded {
		t.Error("seed flag not set")
	}
}

// v0.9.29: seeded profiles take their folders from the
// configured storage base — they hardcoded the home
// folder before, which put the TavV warm tree on the
// owner's small C: drive despite his D: storage base.

func TestSeedExampleProfileUsesStorageBase(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(t.TempDir(), "storage")
	store.Settings.StorageBase = base
	seedExampleProfile(store)
	if len(store.Profiles) != 1 {
		t.Fatalf("profiles = %d, want the seeded example", len(store.Profiles))
	}
	p := store.Profiles[0]
	if want := filepath.Join(base, "work", "TavV"); p.WorkFolder != want {
		t.Fatalf("WorkFolder = %q, want %q (the storage base)", p.WorkFolder, want)
	}
	if want := filepath.Join(base, "output", "TavV"); p.OutputFolder != want {
		t.Fatalf("OutputFolder = %q, want %q (the storage base)", p.OutputFolder, want)
	}
}

func TestSeedTavVWindowsProfileUsesStorageBase(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(t.TempDir(), "storage")
	store.Settings.StorageBase = base
	seedTavVWindowsProfile(store)
	var win *Profile
	for i := range store.Profiles {
		if store.Profiles[i].Type() == "flutter-win" {
			win = &store.Profiles[i]
		}
	}
	if win == nil {
		t.Fatal("no flutter-win profile seeded")
	}
	if want := filepath.Join(base, "work", "TavVWindows"); win.WorkFolder != want {
		t.Fatalf("WorkFolder = %q, want %q (the storage base)", win.WorkFolder, want)
	}
}
