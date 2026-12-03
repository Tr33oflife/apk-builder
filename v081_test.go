package main

// v0.8.1 — the build screen froze on its last running frame
// (Verify "running") while History already showed the build
// SUCCEEDED. Root cause: runFinished cleared the current run
// the instant a build ended, so the status endpoint answered
// "idle" and the polling UI early-returned on it — the final
// snapshot existed only for the sub-millisecond gap between
// the outcome being set and the run being dropped. The fix
// keeps the finished run as Current until the next build (or
// a queued build) replaces it, and the UI gained a safety net
// plus a finished-row rendering in the Processes list.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func finishedRunFixture(t *testing.T) (*Store, Profile, *BuildManager, *BuildRun) {
	t.Helper()
	store, p := gradleProfileFixture(t)
	m := NewBuildManager(store)
	run := &BuildRun{
		ID:        "done1",
		ProfileID: p.ID,
		Status:    BuildSucceeded,
		StartedAt: time.Now().Add(-2 * time.Minute),
		subs:      map[chan string]struct{}{},
		done:      make(chan struct{}),
		profile:   p,
		Record: &BuildRecord{
			ID:          "done1",
			ProfileID:   p.ID,
			ProfileName: p.Name,
			Status:      BuildSucceeded,
			DurationMs:  119000,
		},
	}
	m.cur = run
	return store, p, m, run
}

func TestFinishedRunStaysCurrentV081(t *testing.T) {
	_, p, m, run := finishedRunFixture(t)
	m.runFinished(run)
	if got := m.Current(); got != run {
		t.Fatalf("Current() after finish = %v, want the finished run kept (the status endpoint must be able to report the outcome)", got)
	}
	if snap := run.Snapshot(); snap["status"] != BuildSucceeded {
		t.Fatalf("snapshot status = %v, want %q", snap["status"], BuildSucceeded)
	}
	// The Processes list shows the finished run with the
	// record's frozen duration, not a still-climbing clock.
	infos := m.RunsStatus()
	if len(infos) != 1 || infos[0].Status != BuildSucceeded {
		t.Fatalf("RunsStatus = %+v, want the one finished run", infos)
	}
	if infos[0].ElapsedMs != 119000 {
		t.Fatalf("finished run ElapsedMs = %d, want the record's 119000", infos[0].ElapsedMs)
	}
	// The next build replaces the parked finished run.
	r2, err := m.Start(BuildRequest{ProfileID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.cancel()
	if got := m.Current(); got != r2 {
		t.Fatalf("Current() after a new Start = %v, want the new run", got)
	}
}

func TestBuildStatusReportsFinishedRunV081(t *testing.T) {
	store, _, m, run := finishedRunFixture(t)
	m.runFinished(run)
	s := &Server{store: store, builds: m}
	req := httptest.NewRequest(http.MethodGet, "/api/build?since=0", nil)
	rec := httptest.NewRecorder()
	s.handleBuildStatus(rec, req)
	body := rec.Body.String()
	if strings.Contains(body, `"status":"idle"`) {
		t.Fatalf("status endpoint answered idle for a finished run: %s", body)
	}
	if !strings.Contains(body, `"status":"succeeded"`) {
		t.Fatalf("status endpoint body = %s, want the finished run's snapshot", body)
	}
}

func TestFinishVisibilityWiringV081(t *testing.T) {
	raw, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(raw)
	for _, want := range []string{
		"run vanished without a final snapshot",    // idle safety net
		"resultShownFor",                           // show the result once per run
		"stays listed until the next build starts", // Processes finished rows
		"took \" + (fmtDur(b.elapsedMs)",           // finished row wording
	} {
		if !strings.Contains(js, want) {
			t.Errorf("ui/app.js is missing %q (v0.8.1 finish visibility)", want)
		}
	}
}
