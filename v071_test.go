package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// v0.7.1 hotfix guards, from the owner's two screenshots of
// 2026-11-10:
//  1. Step 1 project cards: the Build and Delete buttons shared
//     the card's flex row with the text block and starved it to
//     a few pixels (name clipped to "Tav", repo URL wrapped one
//     character per line). The buttons now sit on their own row
//     under a full-width text block.
//  2. The health check reported "Flutter was not found on PATH"
//     on a PC whose Flutter lives outside the searched places.
//     Resolution now also scans the app's own managed downloads
//     and the copy no longer claims PATH was the only place
//     looked.

func TestProjectCardLayoutV071(t *testing.T) {
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	cssBytes, err := os.ReadFile("ui/style.css")
	if err != nil {
		t.Fatal(err)
	}
	js, css := string(jsBytes), string(cssBytes)
	if !strings.Contains(js, `"project-actions"`) {
		t.Error("renderProjectCards must wrap Build/Delete in a .project-actions row")
	}
	actionsAt := strings.Index(js, `"project-actions"`)
	appendAt := strings.Index(js[actionsAt:], "appendChild(actions)")
	if appendAt < 0 {
		t.Error("the card must append the actions row as its own block")
	}
	if !strings.Contains(css, ".project-actions {") {
		t.Error("style.css must lay out .project-actions")
	}
	// The card itself is a column now: text block full width,
	// actions beneath — never a shared row again.
	cardRule := css[strings.Index(css, ".project-card {"):]
	cardRule = cardRule[:strings.Index(cardRule, "}")]
	if !strings.Contains(cardRule, "flex-direction: column") {
		t.Error(".project-card must be flex-direction: column, got: " + cardRule)
	}
	if !strings.Contains(css, ".pc-name { white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }") {
		t.Error(".pc-name must ellipsize instead of clipping mid-word")
	}
}

// The managed-downloads fallback: a Flutter SDK the app itself
// downloaded is found even with an empty Settings and nothing
// on PATH — the pointer can be lost, the SDK must not be.
func TestManagedToolsFallbackV071(t *testing.T) {
	data := t.TempDir()
	t.Setenv("APKBUILDER_DATA_DIR", data)
	binDir := filepath.Join(data, "tools", "flutter-3.47.9", "flutter", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	launcher := "flutter"
	if err := os.WriteFile(filepath.Join(binDir, launcher), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := managedFlutter(); got != filepath.Join(binDir, launcher) {
		t.Errorf("managedFlutter = %q, want the managed launcher", got)
	}
	tools := resolveTools(Settings{})
	if tools.Flutter != filepath.Join(binDir, launcher) {
		t.Errorf("resolveTools with empty settings found Flutter = %q, want the managed copy", tools.Flutter)
	}
	// Same for a managed Go.
	goBin := filepath.Join(data, "tools", "go-1.24.4", "go", "bin")
	if err := os.MkdirAll(goBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goBin, exeName("go")), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := managedGo(); got != filepath.Join(goBin, exeName("go")) {
		t.Errorf("managedGo = %q", got)
	}
}

// The health copy must not blame PATH alone anymore.
func TestHealthFlutterCopyV071(t *testing.T) {
	src, err := os.ReadFile("health.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "Flutter was not found on PATH.") {
		t.Error("health.go still carries the misleading 'not found on PATH' detail")
	}
	if !strings.Contains(string(src), "usual install locations") {
		t.Error("health.go flutter detail must name what was actually searched")
	}
}
