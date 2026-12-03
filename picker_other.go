//go:build !windows

package main

// Non-Windows stand-ins (build-VM smoke runs only): native dialogs do
// not exist here, and the UI falls back to typing paths.

import (
	"fmt"
	"os/exec"
	"runtime"
)

// PickFolder is unavailable off Windows.
func PickFolder() (string, error) {
	return "", fmt.Errorf("file picking is only available in the Windows build — type the path instead")
}

// PickFile is unavailable off Windows.
func PickFile(filterLabel string, extensions []string) (string, error) {
	return "", fmt.Errorf("file picking is only available in the Windows build — type the path instead")
}

// openFolderNative opens a folder with the platform's file browser.
func openFolderNative(path string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", path).Start()
	}
	return exec.Command("xdg-open", path).Start()
}
