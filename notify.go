package main

// System notifications and the build-grab sound
// (v0.9.18/v0.9.19): the platform halves live in
// notify_windows.go (a tray balloon on a hidden
// message-only window; MessageBeep for the sound) and
// notify_other.go (no-ops). This file is the wiring the
// rest of the app talks to: Server.notify and
// Server.startSound apply the Settings mutes, and the
// sinks are vars so tests can capture them.
//
// RECONSTRUCTED 2026-11-19 during the v0.9.31 build:
// this file was overwritten by a same-named new file
// (the outbound notifications, now outbound.go) and has
// been rebuilt from its test contract (notify_test.go),
// its call sites, and the SPEC's design notes. The
// behaviour is pinned by those tests.

var notifySink = platformNotify

var startSoundSink = platformStartSound

// notify posts a system notification unless the owner
// muted them in Settings.
func (s *Server) notify(title, body string) {
	s.store.mu.Lock()
	muted := s.store.Settings.MuteNotifications
	s.store.mu.Unlock()
	if muted {
		return
	}
	notifySink(title, body)
}

// startSound plays the build-grabbed sound unless the
// owner muted it in Settings.
func (s *Server) startSound() {
	s.store.mu.Lock()
	muted := s.store.Settings.MuteStartSound
	s.store.mu.Unlock()
	if muted {
		return
	}
	startSoundSink()
}

// originPhrase names who grabbed a build, for the
// notification bodies ("Grabbed by the …"). Mirrors the
// UI's ORIGIN_PHRASE labels.
func originPhrase(origin string) string {
	switch origin {
	case "watch":
		return "git watch"
	case "folder":
		return "folder drop"
	case "queue":
		return "remote queue"
	}
	return "started here"
}

// Close-to-tray hooks (v0.9.20): main wires the Settings
// decision and the shutdown path in at startup; the
// Windows window shell consults them at X time and on a
// tray Quit. Nil until wired (tests, headless runs).
var closeToTrayFn func() bool
var quitRequestFn func()
