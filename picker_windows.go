//go:build windows

package main

// Native file/folder pickers. The exe runs in the owner's
// interactive session, so it can show real Windows dialogs (via
// PowerShell + WinForms) — the web UI asks the server, the server
// shows the dialog, the chosen path comes back.
//
// v0.1.10 picker rules, learned from the owner's "the Browse
// buttons don't work" report:
//   - The dialog is parented to a hidden TOPMOST owner form, so it
//     opens in FRONT of the browser, centred — an ownerless modal
//     from a background process routinely opens behind other
//     windows and the button looks dead.
//   - No -WindowStyle Hidden on the PowerShell host (same class of
//     z-order/session weirdness); a brief console window is an
//     acceptable price for a dialog that is actually visible.
//   - A hard timeout kills the picker process tree, so a lost
//     dialog can never hang the button forever.

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// pickerOwner is the PowerShell preamble that creates the hidden
// topmost owner form every dialog is parented to.
const pickerOwner = `Add-Type -AssemblyName System.Windows.Forms; ` +
	`Add-Type -AssemblyName System.Drawing; ` +
	`$owner = New-Object System.Windows.Forms.Form; ` +
	`$owner.TopMost = $true; ` +
	`$owner.ShowInTaskbar = $false; ` +
	`$owner.StartPosition = [System.Windows.Forms.FormStartPosition]::CenterScreen; ` +
	`$owner.Size = New-Object System.Drawing.Size(1, 1); ` +
	`$owner.Opacity = 0; ` +
	`$owner.Show(); $owner.Activate(); `

// PickFolder shows a folder picker and returns the chosen path, or ""
// when the owner cancels.
func PickFolder() (string, error) {
	script := pickerOwner +
		`$d = New-Object System.Windows.Forms.FolderBrowserDialog; ` +
		`$d.Description = 'Choose a folder'; ` +
		`if ($d.ShowDialog($owner) -eq [System.Windows.Forms.DialogResult]::OK) { [Console]::Out.Write($d.SelectedPath) }; ` +
		`$owner.Close()`
	return runPicker(script)
}

// PickFile shows a file picker. filterLabel names the kind of file;
// extensions are bare suffixes (jks, keystore, properties...).
func PickFile(filterLabel string, extensions []string) (string, error) {
	filter := "All files (*.*)|*.*"
	if len(extensions) > 0 {
		var patterns []string
		for _, ext := range extensions {
			patterns = append(patterns, "*."+ext)
		}
		filter = fmt.Sprintf("%s (%s)|%s", filterLabel, strings.Join(patterns, ";"), strings.Join(patterns, ";"))
	}
	script := pickerOwner +
		`$d = New-Object System.Windows.Forms.OpenFileDialog; ` +
		`$d.Filter = '` + strings.ReplaceAll(filter, "'", "''") + `'; ` +
		`if ($d.ShowDialog($owner) -eq [System.Windows.Forms.DialogResult]::OK) { [Console]::Out.Write($d.FileName) }; ` +
		`$owner.Close()`
	return runPicker(script)
}

// runPicker runs one dialog script with a timeout; on timeout the
// whole PowerShell process tree is killed and a named error returns.
func runPicker(script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-STA", "-Command", script)
	prepareCommand(cmd) // v0.9.12: no console flash behind the dialog
	prepareCommand(cmd)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("the file picker could not be shown: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return "", fmt.Errorf("the file picker could not be shown: %w", err)
		}
	case <-ctx.Done():
		killCommandTree(cmd)
		<-done
		return "", fmt.Errorf("the file picker timed out — if a dialog window is still open somewhere, close it and try again")
	}
	return strings.TrimSpace(out.String()), nil
}

// openFolderNative opens a folder in Explorer.
func openFolderNative(path string) error {
	return exec.Command("explorer.exe", path).Start()
}
