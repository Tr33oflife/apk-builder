//go:build !windows

package main

// Non-Windows builds (the build VM's smoke target) have no
// window shell: runAppWindow reports unavailable and main
// falls back to the browser / server-only behaviour.

func runAppWindow(url string, onClosed func()) bool { return false }

func focusExistingWindow() bool { return false }

func fatalDialog(msg string) {}
