package main

// v0.9.18: system-notification wiring — the Settings mute
// gate, the manager's grabbed/queued/finish events, and the
// watcher's park event, which fires once on ENTERING the
// parked state and not again while the entry stays parked.

import (
	"strings"
	"testing"
)

func swapNotifySink(t *testing.T) *[]string {
	t.Helper()
	got := &[]string{}
	old := notifySink
	notifySink = func(title, body string) { *got = append(*got, title+"|"+body) }
	t.Cleanup(func() { notifySink = old })
	return got
}

func TestServerNotifyRespectsMute(t *testing.T) {
	got := swapNotifySink(t)
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	srv.notify("One", "body")
	if len(*got) != 1 {
		t.Fatalf("events = %v, want exactly one", *got)
	}
	store.Settings.MuteNotifications = true
	srv.notify("Two", "body")
	if len(*got) != 1 {
		t.Fatalf("muted notification still fired: %v", *got)
	}
}

func TestManagerNotifyQueuedAndFinish(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prof := statusProbeProfile(t)
	store.Profiles = []Profile{prof}
	m := NewBuildManager(store)
	var events []string
	m.notifyFn = func(title, body string) { events = append(events, title) }

	// A background build grabbed while another runs: queued event.
	dummy, _ := newRun(prof, "", BuildRunning)
	m.mu.Lock()
	m.cur = dummy
	m.mu.Unlock()
	if _, err := m.Start(BuildRequest{ProfileID: prof.ID, Origin: "watch"}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || !strings.HasPrefix(events[0], "Build queued") {
		t.Fatalf("events = %v, want one 'Build queued'", events)
	}
	// A wizard build (no origin) queues silently.
	if _, err := m.Start(BuildRequest{ProfileID: prof.ID}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("wizard queue fired a notification: %v", events)
	}
	// Finishes fire for every origin, out of finalize.
	fin, _ := newRun(prof, "", BuildRunning)
	m.finalize(fin, BuildSucceeded, "", "")
	fin2, _ := newRun(prof, "", BuildRunning)
	m.finalize(fin2, BuildFailed, "Codegen", "boom")
	var sawSuccess, sawFail bool
	for _, e := range events {
		sawSuccess = sawSuccess || strings.HasPrefix(e, "Build succeeded")
		sawFail = sawFail || strings.HasPrefix(e, "Build failed")
	}
	if !sawSuccess || !sawFail {
		t.Fatalf("finish notifications missing: %v", events)
	}
}

func TestWatcherNotifyOnParkOnce(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := NewWatcher(store, NewBuildManager(store))
	var events []string
	w.notifyFn = func(title, body string) { events = append(events, title) }
	le := &WatchLedgerEntry{ID: "le-notify", Repo: "o/r", ProfileName: "TavV", State: LedgerDownloaded}
	w.ledgerAdd(le)
	parked := *le
	parked.State = LedgerNeedsPassword
	w.ledgerUpdate(&parked)
	if len(events) != 1 || events[0] != "Build waiting for its password" {
		t.Fatalf("events = %v, want the password-park notification", events)
	}
	w.ledgerUpdate(&parked) // staying parked must not re-fire
	if len(events) != 1 {
		t.Fatalf("park notification re-fired: %v", events)
	}
}

func swapStartSoundSink(t *testing.T) *int {
	t.Helper()
	n := new(int)
	old := startSoundSink
	startSoundSink = func() { *n++ }
	t.Cleanup(func() { startSoundSink = old })
	return n
}

func TestServerStartSoundRespectsMute(t *testing.T) {
	n := swapStartSoundSink(t)
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	srv.startSound()
	if *n != 1 {
		t.Fatalf("sounds = %d, want 1", *n)
	}
	store.Settings.MuteStartSound = true
	srv.startSound()
	if *n != 1 {
		t.Fatalf("muted start sound still played: %d", *n)
	}
}

func TestManagerSoundOnBackgroundGrabOnly(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prof := statusProbeProfile(t)
	store.Profiles = []Profile{prof}
	m := NewBuildManager(store)
	sounds := 0
	m.soundFn = func() { sounds++ }
	dummy, _ := newRun(prof, "", BuildRunning)
	m.mu.Lock()
	m.cur = dummy
	m.mu.Unlock()
	if _, err := m.Start(BuildRequest{ProfileID: prof.ID, Origin: "folder"}); err != nil {
		t.Fatal(err)
	}
	if sounds != 1 {
		t.Fatalf("sounds = %d, want 1 for a folder-drop grab", sounds)
	}
	if _, err := m.Start(BuildRequest{ProfileID: prof.ID}); err != nil {
		t.Fatal(err)
	}
	if sounds != 1 {
		t.Fatalf("wizard queue played the grab sound: %d", sounds)
	}
}

func TestCloseToTrayDefaultOn(t *testing.T) {
	// The exact decision main wires into closeToTrayFn:
	// closing the window goes to the tray unless the owner
	// opted out in Settings.
	decision := func(s Settings) bool { return !s.NoCloseToTray }
	if !decision(Settings{}) {
		t.Fatal("close-to-tray should default ON")
	}
	if decision(Settings{NoCloseToTray: true}) {
		t.Fatal("NoCloseToTray should restore X-quits")
	}
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if store.Settings.NoCloseToTray {
		t.Fatal("a fresh store must not opt out of close-to-tray")
	}
}
