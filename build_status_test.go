package main

// v0.9.17: build visibility — runs carry their origin and
// profile name into the status snapshot, the queue lists each
// waiting build's origin, and GET /api/build reports parked
// counts (watch ledger + remote queue) alongside the run.

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func statusProbeProfile(t *testing.T) Profile {
	t.Helper()
	return Profile{
		ID: NewID(), Name: "StatusProbe", ProjectType: "gradle",
		SourceMode: SourceLocal, LocalFolder: t.TempDir(), OutputFolder: t.TempDir(),
		Unsigned: true,
	}
}

func TestRunSnapshotCarriesOriginAndName(t *testing.T) {
	prof := statusProbeProfile(t)
	run, _ := newRun(prof, "main", BuildRunning)
	run.origin = "folder"
	snap := run.Snapshot()
	if snap["profileName"] != "StatusProbe" {
		t.Errorf("snapshot profileName = %v, want StatusProbe", snap["profileName"])
	}
	if snap["origin"] != "folder" {
		t.Errorf("snapshot origin = %v, want folder", snap["origin"])
	}
	plain, _ := newRun(prof, "main", BuildRunning)
	if got := plain.Snapshot()["origin"]; got != "manual" {
		t.Errorf("wizard run origin = %v, want manual", got)
	}
}

func TestStartThreadsOriginImmediateAndQueued(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prof := statusProbeProfile(t)
	store.Profiles = []Profile{prof}

	// Queued path: a running build occupies the manager.
	m := NewBuildManager(store)
	dummy, _ := newRun(prof, "", BuildRunning)
	m.mu.Lock()
	m.cur = dummy
	m.mu.Unlock()
	run, err := m.Start(BuildRequest{ProfileID: prof.ID, Origin: "watch"})
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != BuildQueued {
		t.Fatalf("run status = %q, want queued", run.Status)
	}
	if run.origin != "watch" {
		t.Errorf("queued run origin = %q, want watch", run.origin)
	}
	q := m.Queue()
	if len(q) != 1 || q[0].Origin != "watch" || q[0].ProfileName != "StatusProbe" {
		t.Errorf("queue = %+v, want one StatusProbe entry with origin watch", q)
	}
	m.CancelQueued(run.ID)

	// Immediate path.
	m2 := NewBuildManager(store)
	run2, err := m2.Start(BuildRequest{ProfileID: prof.ID, Origin: "folder"})
	if err != nil {
		t.Fatal(err)
	}
	if run2.origin != "folder" {
		t.Errorf("immediate run origin = %q, want folder", run2.origin)
	}
	if got := run2.Snapshot()["origin"]; got != "folder" {
		t.Errorf("immediate snapshot origin = %v, want folder", got)
	}
	m2.Cancel()
}

func TestBuildStatusReportsParkedCounts(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Ledger = []WatchLedgerEntry{
		{ID: "a", State: LedgerNeedsPassword},
		{ID: "b", State: LedgerNeedsProfile},
		{ID: "c", State: LedgerSucceeded},
	}
	q := &queueService{reported: map[string]bool{}, parked: []parkedQueueJob{{Job: queueJob{ID: "j1"}}}}
	srv := &Server{store: store, builds: NewBuildManager(store), watcher: &Watcher{}, queue: q}
	rec := httptest.NewRecorder()
	srv.handleBuildStatus(rec, httptest.NewRequest("GET", "/api/build", nil))
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (body %s)", err, rec.Body.String())
	}
	if resp["status"] != "idle" {
		t.Errorf("status = %v, want idle", resp["status"])
	}
	parked, ok := resp["parked"].(map[string]any)
	if !ok {
		t.Fatalf("parked missing from response: %v", resp)
	}
	if parked["watch"] != float64(2) {
		t.Errorf("parked.watch = %v, want 2", parked["watch"])
	}
	if parked["queue"] != float64(1) {
		t.Errorf("parked.queue = %v, want 1", parked["queue"])
	}
}

func TestQueueEntryCarriesCommitAndVersion(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prof := statusProbeProfile(t)
	prof.Name = "House Remote"
	store.Profiles = []Profile{prof}
	m := NewBuildManager(store)
	run, _ := newRun(prof, "main", BuildQueued)
	run.origin = "watch"
	m.mu.Lock()
	m.queue = append(m.queue, &queuedBuild{run: run, profile: prof, branch: "main", req: BuildRequest{
		ProfileID: prof.ID, Origin: "watch", Branch: "main",
		CommitSHA: "6d59c7cd08359d849ba9945f2f2a682d51cb5720", VersionName: "1.4.0", VersionCode: 14,
	}})
	m.mu.Unlock()
	q := m.Queue()
	if len(q) != 1 {
		t.Fatalf("queue len = %d, want 1", len(q))
	}
	e := q[0]
	if e.ProfileName != "House Remote" || e.Origin != "watch" ||
		e.Commit != "6d59c7cd08359d849ba9945f2f2a682d51cb5720" || e.Branch != "main" ||
		e.VersionName != "1.4.0" || e.VersionCode != 14 {
		t.Errorf("queue entry = %+v, want the full House Remote 1.4.0 @ 6d59c7c entry", e)
	}
}

// TestRunSnapshotCarriesVersion (v0.9.44): the run's
// display version lands in the snapshot the build title
// renders from, and stays empty until a stage learns it.
func TestRunSnapshotCarriesVersion(t *testing.T) {
	prof := statusProbeProfile(t)
	run, _ := newRun(prof, "main", BuildRunning)
	if got := run.Snapshot()["versionName"]; got != "" {
		t.Errorf("fresh run versionName = %v, want empty", got)
	}
	run.setVersion("2.26.0", 1324)
	snap := run.Snapshot()
	if snap["versionName"] != "2.26.0" || snap["versionCode"] != 1324 {
		t.Errorf("snapshot version = %v (%v), want 2.26.0 (1324)", snap["versionName"], snap["versionCode"])
	}
	run.setVersion("", 0) // empty updates never erase
	if got := run.Snapshot()["versionName"]; got != "2.26.0" {
		t.Errorf("versionName after empty set = %v, want 2.26.0 kept", got)
	}
}
