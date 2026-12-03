package main

// v0.7.5 regression guards: the frozen-build fixes.
//
// The owner's 1255 build (2026-11-10) finished on disk while the
// screen sat on a step "running" forever, and copies of the app
// piled up in Task Manager because closing the tab never stopped
// the server. The two timing tests below are the reproductions
// that proved the mechanism before the fix: a command whose work
// is done but whose output pipe is held open by a background
// grandchild (the Gradle/adb/Kotlin daemons do exactly this)
// must not wedge its caller.

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A build-step command prints its lines and exits at once; a
// background grandchild keeps the stdout pipe open for 15s.
// runCommand must return with the command (a few seconds at
// most), not with the pipe.
func TestRunCommandReturnsDespitePipeGrandchild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "wedge.sh")
	body := "#!/bin/sh\necho line-one\n(sleep 15 &)\necho line-two\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	run, _ := newRun(Profile{Name: "v075"}, "", BuildRunning)
	start := time.Now()
	err := runCommand(context.Background(), run, NewRedactor(), os.Environ(), dir, script)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("runCommand: %v", err)
	}
	if elapsed > 8*time.Second {
		t.Fatalf("runCommand took %v for a command that exited immediately — a grandchild holding the output pipe still wedges the step", elapsed)
	}
	log := run.FullLog()
	if !strings.Contains(log, "line-one") || !strings.Contains(log, "line-two") {
		t.Fatalf("log is missing the command's lines:\n%s", log)
	}
}

// A captured command exits at once; a grandchild in its OWN
// session (setsid — the analogue of a detached Windows daemon)
// holds the output for 15s, beyond the tree kill's reach. The
// old buffer-based capture blocked until that grandchild exited
// (its Wait waited on the copy goroutines' EOF), blowing
// straight through the timeout. The file-based capture returns
// with the command itself: success, its output, and promptly.
func TestRunCaptureTimeoutReturnsDespiteEscapedGrandchild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	if _, err := os.Stat("/usr/bin/setsid"); err != nil {
		t.Skip("setsid not available")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "wedge2.sh")
	body := "#!/bin/sh\necho hello\nsetsid sleep 15 &\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, err := runCaptureTimeout(context.Background(), os.Environ(), 2*time.Second, script)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("runCaptureTimeout: %v", err)
	}
	if elapsed > 8*time.Second {
		t.Fatalf("runCaptureTimeout took %v for a command that exited immediately — an escaped grandchild still wedges the capture", elapsed)
	}
	if !strings.Contains(out, "hello") {
		t.Fatalf("output = %q, want the line the command printed", out)
	}
}

// The single-instance probe: an APK Builder update-check answer
// identifies the running copy and its version; anything else on
// the port is not us.
func TestProbeExistingInstanceV075(t *testing.T) {
	portOf := func(srv *httptest.Server) int {
		_, ps, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		p, err := strconv.Atoi(ps)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	ours := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"current":"9.9.9","state":"up-to-date","checkedAt":"2026-11-10T00:00:00Z"}`))
	}))
	defer ours.Close()
	if v, ok := probeExistingInstance(portOf(ours)); !ok || v != "9.9.9" {
		t.Fatalf("probe(ours) = %q, %v — want 9.9.9, true", v, ok)
	}

	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"hello":"world"}`))
	}))
	defer foreign.Close()
	if v, ok := probeExistingInstance(portOf(foreign)); ok {
		t.Fatalf("probe(foreign) = %q, true — want not-us", v)
	}

	// A port with nothing listening is not us either.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().(*net.TCPAddr).Port
	l.Close()
	if _, ok := probeExistingInstance(dead); ok {
		t.Fatal("probe(dead port) = true — want false")
	}
}

// The Quit affordance and the build-screen narrations exist
// where the owner can reach them: the route, the sidebar
// button, the click wiring, and the verify-step log line.
func TestQuitAndNarrationV075(t *testing.T) {
	mainSrc, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mainSrc), `"POST /api/quit"`) {
		t.Fatal("main.go does not register POST /api/quit")
	}
	buildSrc, err := os.ReadFile("build.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(buildSrc), "Verifying %s — reading its hash, identity and signer") {
		t.Fatal("build.go lost the verify-step narration line")
	}
	html, err := os.ReadFile(filepath.Join("ui", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(html), `id="quit-app"`) {
		t.Fatal("index.html has no Quit button")
	}
	js, err := os.ReadFile(filepath.Join("ui", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`apiPost("/api/quit"`, "buildPollInFlight", "apiPoll"} {
		if !strings.Contains(string(js), want) {
			t.Fatalf("app.js is missing %q", want)
		}
	}
}
