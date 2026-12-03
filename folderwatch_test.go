package main

// Folder-watch tests (v0.9.14): delivery of a finished
// build into a watched folder, landing verification of
// what arrives there, and the missing-folder wait state —
// all against the fake build world and temp folders.

import (
	"os"
	"path/filepath"
	"testing"
)

func folderTestWorld(t *testing.T, watchFolder string) (*Server, *folderService, Profile) {
	t.Helper()
	store, profile := setupFakeWorld(t, "flutter test")
	fw := FolderWatch{ID: "fw1", Name: "Drive", Folder: watchFolder, Enabled: true}
	store.FolderWatches = []FolderWatch{fw}
	profile.DeliverFolderID = "fw1"
	profile.Unsigned = true // no password choreography in these tests
	store.Profiles[0] = profile
	srv := &Server{store: store, builds: NewBuildManager(store)}
	fs := newFolderService(srv)
	srv.folders = fs
	return srv, fs, profile
}

func TestFolderDeliveryAndLanding(t *testing.T) {
	drive := t.TempDir()
	srv, fs, profile := folderTestWorld(t, drive)

	rec := runBuild(t, srv.store, profile)
	if rec.Status != BuildSucceeded {
		t.Fatalf("fake build status = %q, want succeeded", rec.Status)
	}
	if len(rec.APKs) == 0 {
		t.Fatal("fake build produced no APKs")
	}

	fs.deliverFinished()
	for _, apk := range rec.APKs {
		if _, err := os.Stat(filepath.Join(drive, apk.File)); err != nil {
			t.Fatalf("delivered APK missing in watched folder: %v", err)
		}
	}
	if _, done := fs.delivered[rec.ID]; !done {
		t.Fatal("record not marked delivered")
	}
	// Second pass is a no-op (no error, still delivered).
	fs.deliverFinished()

	// Landings: first scan records the sighting, second
	// (stable) scan verifies and ledgers it.
	fs.scanLandings()
	if len(fs.landings) != 0 {
		t.Fatalf("landings after first sighting = %d, want 0 (settle gate)", len(fs.landings))
	}
	fs.scanLandings()
	if len(fs.landings) == 0 {
		t.Fatal("no landing recorded after the settle scan")
	}
	l := fs.landings[0]
	if l.Status != "verified" || l.Package != "com.example.fake" || l.SignerSHA256 == "" {
		t.Fatalf("landing = %+v, want verified com.example.fake with a signer", l)
	}
	// Third scan must not duplicate the landing.
	fs.scanLandings()
	if len(fs.landings) != 1 {
		t.Fatalf("landings after third scan = %d, want 1", len(fs.landings))
	}
}

func TestFolderWatchMissingFolderWaits(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "not-mounted")
	srv, fs, profile := folderTestWorld(t, missing)

	rec := runBuild(t, srv.store, profile)
	if rec.Status != BuildSucceeded {
		t.Fatalf("fake build status = %q", rec.Status)
	}
	fs.deliverFinished() // must not mark delivered, must not crash
	if _, done := fs.delivered[rec.ID]; done {
		t.Fatal("record marked delivered although the folder is missing")
	}
	fs.scanLandings()
	if fs.status["fw1"] != "missing" {
		t.Fatalf("watch status = %q, want missing", fs.status["fw1"])
	}
}
