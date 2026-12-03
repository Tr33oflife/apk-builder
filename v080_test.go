package main

// v0.8.0 guards: the Processes view — the child-process
// registry, the tool-process scan parsers, and the force-kill
// that ends a wedged build run from outside its goroutine.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProcRegistryV080(t *testing.T) {
	r := &procRegistry{m: map[int]*procInfo{}}
	r.add(4242, "build", "run1", "flutter build apk")
	r.add(-1, "build", "run1", "ignored") // bad pids never register
	if !r.has(4242) {
		t.Fatal("registered pid not found")
	}
	list := r.list()
	if len(list) != 1 || list[0].PID != 4242 || list[0].Kind != "build" || list[0].BuildID != "run1" {
		t.Fatalf("list = %+v", list)
	}
	if !r.pidSet()[4242] {
		t.Fatal("pidSet missing the registered pid")
	}
	r.remove(4242)
	if r.has(4242) || len(r.list()) != 0 {
		t.Fatal("removed pid still tracked")
	}
}

// Labels for captured commands must never carry credentials:
// URL userinfo and password-shaped arguments are scrubbed.
func TestProcLabelScrubV080(t *testing.T) {
	label := procLabel("/usr/bin/git", []string{"ls-remote", "https://user:secret@github.com/x/y.git"})
	if strings.Contains(label, "secret") || strings.Contains(label, "user:") {
		t.Fatalf("label leaked URL credentials: %q", label)
	}
	label = procLabel("gradle", []string{"-Pstore.password=hunter2", "assembleRelease"})
	if strings.Contains(label, "hunter2") {
		t.Fatalf("label leaked a password argument: %q", label)
	}
	if !strings.HasPrefix(label, "gradle ") {
		t.Fatalf("label = %q", label)
	}
}

func TestScanParsersV080(t *testing.T) {
	csvData := "\"java.exe\",\"1234\",\"Console\",\"1\",\"512,340 K\"\r\n" +
		"\"explorer.exe\",\"999\",\"Console\",\"1\",\"100,000 K\"\r\n" +
		"\"dart.exe\",\"555\",\"Console\",\"1\",\"64,000 K\"\r\n"
	raw := parseTasklistCSV(csvData)
	if len(raw) != 3 {
		t.Fatalf("parseTasklistCSV got %d rows, want 3", len(raw))
	}
	filtered := filterToolProcs(raw, map[int]bool{555: true}) // 555 is registry-shown already
	if len(filtered) != 1 || filtered[0].PID != 1234 {
		t.Fatalf("filtered = %+v, want only the java row", filtered)
	}
	if filtered[0].MemBytes != 512340*1024 {
		t.Fatalf("mem = %d, want %d", filtered[0].MemBytes, 512340*1024)
	}

	psData := "  777 java 204800\n  888 bash 1024\n  999 adb 51200\n"
	raw = parsePSList(psData)
	if len(raw) != 3 {
		t.Fatalf("parsePSList got %d rows, want 3", len(raw))
	}
	filtered = filterToolProcs(raw, nil)
	if len(filtered) != 2 || filtered[0].Name != "java" || filtered[1].Name != "adb" {
		t.Fatalf("filtered = %+v, want java then adb (memory order)", filtered)
	}
}

// The zombie escape hatch: a run whose goroutine never
// finishes (its done channel never closes) is finalized by
// KillRun — one failed history record naming the Processes
// page — and the goroutine's late unwind (a second finalize
// + runFinished) changes nothing. Since v0.8.1 the killed run
// stays Current with its failed status (so the build screen
// can show the outcome); "slot freed" now means no build is
// running and the next Start replaces it immediately.
func TestKillRunForceFinalizesWedgedRunV080(t *testing.T) {
	old := killRunGrace
	killRunGrace = 20 * time.Millisecond
	defer func() { killRunGrace = old }()

	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewBuildManager(store)
	profile := Profile{ID: "p1", Name: "Wedged"}
	run, _ := newRun(profile, "main", BuildRunning)
	run.Record = &BuildRecord{ID: run.ID, ProfileID: profile.ID, ProfileName: profile.Name, Branch: "main", StartedAt: run.StartedAt.Format(time.RFC3339)}
	run.setStep(6, "running") // wedged mid-Build
	mgr.cur = run

	if !mgr.KillRun(run.ID) {
		t.Fatal("KillRun refused the wedged run")
	}
	if mgr.cur != run || mgr.cur.Status != BuildFailed {
		t.Fatalf("current after kill = %+v, want the killed run parked with status failed (v0.8.1)", mgr.cur)
	}
	if mgr.KillRun(run.ID) {
		t.Fatal("KillRun accepted an already-finished run")
	}
	if len(store.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(store.History))
	}
	rec := store.History[0]
	if rec.Status != BuildFailed || !strings.Contains(rec.Error, "Processes page") {
		t.Fatalf("record = %+v, want a Processes-page kill", rec)
	}
	if run.Steps[6].Status != "failed" {
		t.Fatalf("wedged step status = %q, want failed", run.Steps[6].Status)
	}

	// The wedged goroutine unwinds late: no second record, no
	// resurrection.
	mgr.finalize(run, BuildSucceeded, "", "")
	mgr.runFinished(run)
	if len(store.History) != 1 {
		t.Fatalf("late unwind wrote history again: %d entries", len(store.History))
	}
	if mgr.cur != run || mgr.cur.Status != BuildFailed {
		t.Fatal("late unwind disturbed the parked finished run")
	}
}

// A queued run is removed by KillRun without touching history.
func TestKillRunRemovesQueuedV080(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewBuildManager(store)
	profile := Profile{ID: "p1", Name: "Queued"}
	run, ctx := newRun(profile, "main", BuildQueued)
	mgr.queue = append(mgr.queue, &queuedBuild{run: run, profile: profile, ctx: ctx})
	if !mgr.KillRun(run.ID) {
		t.Fatal("KillRun refused the queued run")
	}
	if len(mgr.queue) != 0 {
		t.Fatal("queued run still in the queue")
	}
	if len(store.History) != 0 {
		t.Fatal("a removed queued run must never enter history")
	}
	if mgr.KillRun("no-such-id") {
		t.Fatal("KillRun accepted an unknown id")
	}
}

// The room's wiring: routes, nav entry, screen, and the
// three lists exist where the owner can reach them.
func TestProcessesRoomWiringV080(t *testing.T) {
	mainSrc, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"GET /api/processes"`, `"POST /api/processes/kill"`, `"POST /api/build/kill"`} {
		if !strings.Contains(string(mainSrc), want) {
			t.Errorf("main.go does not register %s", want)
		}
	}
	html, err := os.ReadFile(filepath.Join("ui", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`data-nav="processes"`, `id="screen-processes"`, `id="proc-builds"`, `id="proc-children"`, `id="proc-system"`} {
		if !strings.Contains(string(html), want) {
			t.Errorf("index.html is missing %s", want)
		}
	}
	js, err := os.ReadFile(filepath.Join("ui", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`api("/api/processes")`, `apiPost("/api/build/kill"`, `apiPost("/api/processes/kill"`, "startProcessesPolling"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("app.js is missing %s", want)
		}
	}
}
