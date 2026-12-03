//go:build windows

package main

// Windows process control for the build runner. Builds start in their
// own process group so a cancel can take down the whole tree (flutter
// -> gradle -> java) instead of orphaning a Gradle daemon that would
// hold the cache lock for the next build (SPEC section 9).

import (
	"os/exec"
	"strconv"
	"syscall"
)

// prepareCommand puts a command in a new process group, and
// — since v0.9.12 — guarantees it can never show a console
// window. Under the old console build, children inherited
// the app's console and were invisible; the v0.9.11 GUI
// build has no console, so Windows allocated a FRESH console
// window for every console child (the watcher's git polls,
// toolchain probes, taskkill) — a stream of flashing cmd
// shells behind the window. CREATE_NO_WINDOW stops the
// allocation outright; HideWindow covers children that
// create their window themselves.
func prepareCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x00000200 | 0x08000000, // CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW
	}
}

// killCommandTree force-kills the command's whole process tree.
func killCommandTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	killPID(cmd.Process.Pid)
}

// killPID force-kills one process and its children (the
// Processes view's kill button, v0.8.0).
func killPID(pid int) {
	if pid <= 0 {
		return
	}
	killer := exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F")
	prepareCommand(killer)
	_ = killer.Run()
}
