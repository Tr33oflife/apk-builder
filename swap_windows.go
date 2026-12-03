//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// launchSwapper starts the PowerShell swap helper fully
// detached, so it survives this process exiting (which is the
// point: it replaces our exe once we're gone).
func launchSwapper(scriptPath string) error {
	cmd := exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-File", scriptPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: 0x00000008 | 0x00000200, // DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP
	}
	return cmd.Start()
}
