package main

// Install-to-TV (v0.1.17): after a build verifies, push the APK
// straight to the TV with the Android SDK's adb — connect, then
// `install -r` (replace in place, keeping the app's data). The
// TV's own refusal text is surfaced verbatim when it says no, the
// same honesty rule the rest of the app follows: a bare "failed"
// helps nobody.

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// adbSerial normalises a TV address to an adb serial: a bare host
// or IP gets the standard network-debugging port.
func adbSerial(address string) string {
	address = strings.TrimSpace(address)
	if strings.Contains(address, ":") {
		return address
	}
	return address + ":5555"
}

// InstallAPKToTV connects to the TV at address and installs the
// APK at apkPath over any existing copy.
func InstallAPKToTV(ctx context.Context, tools Tools, address, apkPath string) (string, error) {
	if tools.ADB == "" {
		return "", fmt.Errorf("adb was not found in the Android SDK's platform-tools — check the SDK path in Settings")
	}
	serial := adbSerial(address)
	out, err := runCaptureTimeout(ctx, tools.Env(), 45*time.Second, tools.ADB, "connect", serial)
	if err != nil && !strings.Contains(out, "connected") {
		detail := strings.TrimSpace(out)
		if detail == "" {
			detail = err.Error()
		}
		return "", fmt.Errorf("could not connect to %s: %s", serial, detail)
	}
	out, err = runCaptureTimeout(ctx, tools.Env(), 5*time.Minute, tools.ADB, "-s", serial, "install", "-r", apkPath)
	trimmed := strings.TrimSpace(out)
	if err == nil && strings.Contains(trimmed, "Success") {
		return fmt.Sprintf("Installed %s on the TV at %s.", filepath.Base(apkPath), serial), nil
	}
	if trimmed == "" && err != nil {
		trimmed = err.Error()
	}
	return "", fmt.Errorf("the TV refused the install: %s", trimmed)
}

// handleInstallTV installs one APK from a succeeded build record
// onto the TV at the given address.
func (s *Server) handleInstallTV(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RecordID string `json:"recordId"`
		Address  string `json:"address"`
		ABI      string `json:"abi"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That install request could not be read.")
		return
	}
	if strings.TrimSpace(body.Address) == "" {
		writeErr(w, http.StatusBadRequest, "Enter the TV's address first.")
		return
	}
	s.store.mu.Lock()
	var rec *BuildRecord
	for i := range s.store.History {
		if s.store.History[i].ID == body.RecordID {
			cp := s.store.History[i]
			rec = &cp
			break
		}
	}
	s.store.mu.Unlock()
	if rec == nil {
		writeErr(w, http.StatusNotFound, "That build record is gone.")
		return
	}
	if rec.Status != BuildSucceeded {
		writeErr(w, http.StatusBadRequest, "Only a succeeded, verified build can be installed.")
		return
	}
	var apk *APKInfo
	for i := range rec.APKs {
		if body.ABI == "" || rec.APKs[i].ABI == body.ABI {
			cp := rec.APKs[i]
			apk = &cp
			if body.ABI != "" {
				break
			}
		}
	}
	if apk == nil || apk.Path == "" {
		writeErr(w, http.StatusBadRequest, "That build has no APK for the chosen ABI.")
		return
	}
	msg, err := InstallAPKToTV(r.Context(), resolveTools(s.store.Settings), body.Address, apk.Path)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "file": apk.File})
}
