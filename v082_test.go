package main

// v0.8.2 — Processes room restyle: card rows with a status
// edge and pill, the facts as stat chips, a red-flagged zombie
// state (running build gone quiet), and summary badges on the
// section headers. Presentation only — the endpoints, dataset
// keys (killRun / procQcancel / killPid) and polling are the
// v0.8.0 contract unchanged.

import (
	"os"
	"strings"
	"testing"
)

func TestProcessesRestyleWiringV082(t *testing.T) {
	htmlRaw, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlRaw)
	for _, want := range []string{`id="proc-builds-count"`, `id="proc-children-count"`, `id="proc-system-count"`} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html is missing %s (v0.8.2 count badge)", want)
		}
	}
	jsRaw, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(jsRaw)
	for _, want := range []string{
		"proc-builds-count", "proc-children-count", "proc-system-count",
		"no output for ", // the zombie chip wording
		"pchips", "proc-title",
		`pillCls: "running"`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js is missing %q (v0.8.2 restyle)", want)
		}
	}
	cssRaw, err := os.ReadFile("ui/style.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(cssRaw)
	for _, want := range []string{".pchip", ".pchip.stale", ".proc-row.zombie", ".proc-count", "@keyframes procPulse", ".proc-row.st-succeeded"} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css is missing %q (v0.8.2 restyle)", want)
		}
	}
}
