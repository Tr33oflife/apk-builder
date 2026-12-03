package main

// Regression test for the v0.1.5 "Running checks…" hang: a probe
// whose child keeps the output pipe (and, on a real machine,
// Flutter's startup lock) must be tree-killed at timeout, not left
// running while the caller blocks on the pipe.

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestRunCaptureTimeoutKillsTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "hang.sh")
	// The child sleeps in the background holding stdout open; the
	// parent waits for it. Killing only the parent would leave the
	// pipe (and the caller) stuck until the sleep ends.
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 10 &\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := runCaptureTimeout(context.Background(), os.Environ(), 1*time.Second, script)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("capture took %v — the process tree was not killed", elapsed)
	}
}

func TestRunCaptureReturnsOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	out, err := runCapture(context.Background(), os.Environ(), "echo", "hello-capture")
	if err != nil {
		t.Fatal(err)
	}
	if out != "hello-capture\n" {
		t.Fatalf("output = %q", out)
	}
}
