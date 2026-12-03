//go:build !windows

package main

// Non-Windows process control (build-VM smoke runs only; the shipped
// app is the Windows build). Mirrors proc_windows.go using process
// groups.

import (
	"os/exec"
	"syscall"
)

// prepareCommand puts a command in its own process group.
func prepareCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killCommandTree kills the command's process group.
func killCommandTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	killPID(cmd.Process.Pid)
}

// killPID kills one process and, when it leads a process
// group, the whole group (the Processes view's kill button,
// v0.8.0; build-VM parity for the Windows taskkill route).
func killPID(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
