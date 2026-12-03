package main

// v1.0.2 — the stale update verdict: a persisted "available"
// record written by an older binary must never offer a
// downgrade to a newer running build (the owner's 1.0.1
// banner offered 0.9.43), and the design pass that actually
// implements mockup v2.

import (
	"os"
	"testing"
	"time"
)

func TestStaleUpdateVerdictIsClamped(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	stale := `{"current":"0.9.43","latest":"0.9.43","state":"` + UpdateStateAvailable + `","detail":"APK Builder 0.9.43 is available (you run 0.9.43).","checkedAt":"` +
		time.Now().Format(time.RFC3339) + `"}`
	if err := os.WriteFile(srv.updateCheckPath(), []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	info := srv.loadUpdateInfo()
	if info.State == UpdateStateAvailable {
		t.Fatalf("a stored 'available' for %s must not survive under running %s", info.Latest, AppVersion)
	}
	if info.State != UpdateStateUpToDate {
		t.Fatalf("state = %q, want up-to-date", info.State)
	}
}

func TestGenuinelyNewerStoredVerdictSurvives(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	fresh := `{"current":"` + AppVersion + `","latest":"99.0.0","state":"` + UpdateStateAvailable + `","checkedAt":"` +
		time.Now().Format(time.RFC3339) + `"}`
	if err := os.WriteFile(srv.updateCheckPath(), []byte(fresh), 0o644); err != nil {
		t.Fatal(err)
	}
	info := srv.loadUpdateInfo()
	if info.State != UpdateStateAvailable || info.Latest != "99.0.0" {
		t.Fatalf("a real update must still show: state=%q latest=%q", info.State, info.Latest)
	}
}

func TestUpdateRecordFromAnotherVersionRechecks(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	// A fresh (not 24h-old) record written by an older binary:
	// maybeCheckForUpdate must treat it as stale. It calls the
	// real check, which fails without network in the test env
	// and persists a failed state — the observable point is
	// that it did NOT keep trusting the old record.
	old := `{"current":"0.9.43","latest":"0.9.43","state":"` + UpdateStateAvailable + `","checkedAt":"` +
		time.Now().Format(time.RFC3339) + `"}`
	if err := os.WriteFile(srv.updateCheckPath(), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.maybeCheckForUpdate()
	info := srv.loadUpdateInfo()
	if info.State == UpdateStateAvailable && info.Latest == "0.9.43" {
		t.Fatal("the old binary's verdict survived a version change untouched")
	}
}
