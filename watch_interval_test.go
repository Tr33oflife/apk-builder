package main

// Watch poll interval (v0.9.23): the form's dropdown stores
// pollSeconds; the server clamps to 30s–30min; the legacy
// whole-minutes field still works; the default is 2 minutes.

import (
	"testing"
	"time"
)

func TestWatchInterval(t *testing.T) {
	cases := []struct {
		name string
		e    WatchEntry
		want time.Duration
	}{
		{"dropdown 30s", WatchEntry{PollSeconds: 30}, 30 * time.Second},
		{"dropdown 2min", WatchEntry{PollSeconds: 120}, 2 * time.Minute},
		{"dropdown 30min", WatchEntry{PollSeconds: 1800}, 30 * time.Minute},
		{"below floor clamps", WatchEntry{PollSeconds: 5}, 30 * time.Second},
		{"above ceiling clamps", WatchEntry{PollSeconds: 99999}, 30 * time.Minute},
		{"seconds win over legacy minutes", WatchEntry{PollSeconds: 60, PollMinutes: 9}, time.Minute},
		{"legacy minutes honoured", WatchEntry{PollMinutes: 5}, 5 * time.Minute},
		{"default is 2 minutes", WatchEntry{}, 2 * time.Minute},
	}
	for _, c := range cases {
		if got := c.e.interval(); got != c.want {
			t.Errorf("%s: interval() = %v, want %v", c.name, got, c.want)
		}
	}
}
