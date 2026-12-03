package main

// Self-update (v0.5.0), modelled on the owner's other apps
// (House Remote's updater, Download Hub's update checks): the
// app checks the latest release of Tr33oflife/apk-builder-
// releases (a public, releases-only repo — no token needed),
// compares versions, and — only when the user presses Update —
// downloads the release ZIP, verifies it against the sha256 in
// the release's version.json, extracts the new exe, verifies
// THAT against version.json too, and hands the swap to a small
// PowerShell helper that waits for this process to exit,
// replaces the exe in place, and relaunches it. Nothing is
// ever downloaded or swapped silently, and a failed
// verification leaves the installed exe untouched.

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Update states served to the UI.
const (
	UpdateStateUpToDate  = "up-to-date"
	UpdateStateAvailable = "update-available"
	UpdateStateFailed    = "check-failed"
	UpdateStateUnchecked = "not-checked"
)

// updateRepo identifies the releases home. Public, so checks
// and downloads need no token on any user's PC.
const (
	updateRepoOwner = "Tr33oflife"
	updateRepoName  = "apk-builder-releases"
)

// updateAPIBase is a var so tests can point checks at fixtures.
var updateAPIBase = "https://api.github.com"

// updateInfo is the persisted + served update-check record.
type updateInfo struct {
	Current      string    `json:"current"`
	Latest       string    `json:"latest,omitempty"`
	State        string    `json:"state"`
	Detail       string    `json:"detail,omitempty"`
	ReleaseURL   string    `json:"releaseUrl,omitempty"`
	CheckedAt    time.Time `json:"checkedAt"`
	ZipSha256    string    `json:"-"`
	ZipSize      int64     `json:"-"`
	ExeSha256    string    `json:"-"`
	ZipAssetURL  string    `json:"-"`
	ZipAssetName string    `json:"-"`
}

// versionManifest is the version.json published beside each
// release ZIP: the trust anchor for downloads.
type versionManifest struct {
	Version   string `json:"version"`
	ZipName   string `json:"zipName"`
	ZipSha256 string `json:"zipSha256"`
	ZipSize   int64  `json:"zipSize"`
	ExeSha256 string `json:"exeSha256"`
}

func (s *Server) updateCheckPath() string {
	return filepath.Join(s.store.dir, "update-check.json")
}

// loadUpdateInfo reads the persisted record (unchecked when
// absent — a check will simply run).
func (s *Server) loadUpdateInfo() updateInfo {
	info := updateInfo{Current: AppVersion, State: UpdateStateUnchecked}
	b, err := os.ReadFile(s.updateCheckPath())
	if err != nil {
		return info
	}
	var stored updateInfo
	if json.Unmarshal(b, &stored) == nil && stored.State != "" {
		stored.Current = AppVersion
		// A verdict recorded by an older binary can outlive
		// the upgrade it was waiting for (v1.0.2): the record
		// said "0.9.43 is available", the owner installed
		// 1.0.1, and the banner offered the downgrade —
		// because the persisted state is trusted verbatim
		// and only Current is refreshed. A stored "available"
		// that is not actually newer than the running build
		// is not an update; clamp it wherever it is read.
		if stored.State == UpdateStateAvailable && stored.Latest != "" &&
			compareVersions(stored.Latest, AppVersion) <= 0 {
			stored.State = UpdateStateUpToDate
			stored.Detail = "You run the latest version (" + AppVersion + ")."
		}
		return stored
	}
	return info
}

func (s *Server) saveUpdateInfo(info updateInfo) {
	b, err := json.Marshal(info)
	if err != nil {
		return
	}
	_ = os.WriteFile(s.updateCheckPath(), b, 0o600)
}

// fetchUpdateText GETs a small text resource with the app's
// user agent and a hard size cap.
func fetchUpdateText(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "apkbuilder/"+AppVersion+" update-check")
	req.Header.Set("Accept", "application/vnd.github+json")
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s from GitHub", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

// checkForUpdate performs one check now and persists the
// outcome. Safe to call from a goroutine.
func (s *Server) checkForUpdate() updateInfo {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	info := updateInfo{Current: AppVersion, State: UpdateStateFailed, CheckedAt: time.Now()}
	fail := func(err error) updateInfo {
		info.Detail = "Could not check for updates: " + err.Error()
		s.saveUpdateInfo(info)
		return info
	}
	raw, err := fetchUpdateText(ctx, updateAPIBase+"/repos/"+updateRepoOwner+"/"+updateRepoName+"/releases/latest")
	if err != nil {
		return fail(err)
	}
	var rel struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
		Assets  []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
			Size               int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(raw, &rel); err != nil || rel.TagName == "" {
		return fail(fmt.Errorf("the GitHub reply carried no release"))
	}
	var manifestURL, zipURL, zipName string
	var zipSize int64
	for _, a := range rel.Assets {
		switch {
		case a.Name == "version.json":
			manifestURL = a.BrowserDownloadURL
		case strings.HasSuffix(a.Name, ".zip"):
			zipURL, zipName, zipSize = a.BrowserDownloadURL, a.Name, a.Size
		}
	}
	if manifestURL == "" || zipURL == "" {
		return fail(fmt.Errorf("the latest release is missing its version.json or ZIP"))
	}
	mraw, err := fetchUpdateText(ctx, manifestURL)
	if err != nil {
		return fail(err)
	}
	var man versionManifest
	if err := json.Unmarshal(mraw, &man); err != nil || man.Version == "" {
		return fail(fmt.Errorf("the release's version.json could not be read"))
	}
	info.Latest = man.Version
	info.ReleaseURL = rel.HTMLURL
	info.ZipSha256 = strings.ToLower(man.ZipSha256)
	info.ZipSize = man.ZipSize
	if info.ZipSize == 0 {
		info.ZipSize = zipSize
	}
	info.ExeSha256 = strings.ToLower(man.ExeSha256)
	info.ZipAssetURL = zipURL
	info.ZipAssetName = zipName
	switch cmp := compareVersions(AppVersion, man.Version); {
	case cmp < 0:
		info.State = UpdateStateAvailable
		info.Detail = "APK Builder " + man.Version + " is available (you run " + AppVersion + ")."
	default:
		info.State = UpdateStateUpToDate
		info.Detail = "You run the latest version (" + AppVersion + ")."
	}
	s.saveUpdateInfo(info)
	return info
}

// maybeCheckForUpdate runs the startup check when the last one
// is older than 24h (Download Hub's throttle semantics) — or
// when the persisted record was written by a different version
// of the app, since its verdict belongs to that binary's world
// (v1.0.2; the clamp in loadUpdateInfo covers the display, this
// covers the refresh).
func (s *Server) maybeCheckForUpdate() {
	info := s.loadUpdateInfo()
	stale := info.CheckedAt.IsZero() || time.Since(info.CheckedAt) > 24*time.Hour
	if !stale {
		if b, err := os.ReadFile(s.updateCheckPath()); err == nil {
			var raw struct {
				Current string `json:"current"`
			}
			if json.Unmarshal(b, &raw) == nil && raw.Current != "" && raw.Current != AppVersion {
				stale = true
			}
		}
	}
	if stale {
		s.checkForUpdate()
	}
}

// handleUpdateCheck serves the current state; ?force=1 (or a
// POST from Check now) runs a fresh check synchronously.
func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("force") == "1" {
		writeJSON(w, http.StatusOK, s.checkForUpdate())
		return
	}
	writeJSON(w, http.StatusOK, s.loadUpdateInfo())
}

// handleUpdateApply downloads, verifies and stages the update,
// then swaps via the platform helper and exits so the helper
// can replace the exe and relaunch it.
func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if cur := s.builds.Current(); cur != nil && cur.Status == BuildRunning {
		writeErr(w, http.StatusConflict, "A build is running — updates apply when it finishes.")
		return
	}
	if runtime.GOOS != "windows" {
		writeErr(w, http.StatusBadRequest, "Self-update runs on the installed Windows build.")
		return
	}
	info := s.checkForUpdate()
	if info.State != UpdateStateAvailable {
		writeErr(w, http.StatusConflict, "No update is available — you run "+AppVersion+" and the latest release is "+info.Latest+".")
		return
	}
	if err := s.stageUpdate(info); err != nil {
		writeErr(w, http.StatusInternalServerError, "Update failed before anything was changed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Update staged — APK Builder will restart itself now."})
	go func() {
		time.Sleep(800 * time.Millisecond)
		os.Exit(0)
	}()
}

// stageUpdate performs the download + double verification +
// extract + swapper launch. Any error leaves the installed exe
// untouched.
func (s *Server) stageUpdate(info updateInfo) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exeDir := filepath.Dir(exe)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	zipPath := filepath.Join(exeDir, "ApkBuilder-update.zip")
	if err := downloadToFile(ctx, info.ZipAssetURL, zipPath); err != nil {
		return fmt.Errorf("downloading the update: %w", err)
	}
	defer os.Remove(zipPath)
	if info.ZipSize > 0 {
		if st, err := os.Stat(zipPath); err != nil || st.Size() != info.ZipSize {
			return fmt.Errorf("the downloaded ZIP has the wrong size — refusing it")
		}
	}
	if info.ZipSha256 != "" {
		sum, err := sha256File(zipPath)
		if err != nil {
			return err
		}
		if sum != info.ZipSha256 {
			return fmt.Errorf("the downloaded ZIP failed its checksum — refusing it")
		}
	}
	newExe := filepath.Join(exeDir, "ApkBuilder.new.exe")
	if err := extractExeFromZip(zipPath, newExe); err != nil {
		return err
	}
	if info.ExeSha256 != "" {
		sum, err := sha256File(newExe)
		if err != nil {
			return err
		}
		if sum != info.ExeSha256 {
			_ = os.Remove(newExe)
			return fmt.Errorf("the new program failed its checksum — refusing it")
		}
	}
	// Update safety (v1.0.0): keep the outgoing exe as
	// ApkBuilder.prev.exe and mark the update pending.
	// The swap script's watchdog restores the prev exe if
	// the new one never reports healthy (see swapScript);
	// a healthy start confirms via confirmUpdateHealthy.
	prevExe := filepath.Join(exeDir, "ApkBuilder.prev.exe")
	if cerr := copyFile(exe, prevExe); cerr != nil {
		return fmt.Errorf("keeping the current version for rollback: %w", cerr)
	}
	pending := map[string]string{"from": AppVersion, "to": info.Latest, "at": time.Now().Format(time.RFC3339)}
	if pdata, merr := json.Marshal(pending); merr == nil {
		_ = os.MkdirAll(DataDir(), 0o755)
		_ = os.WriteFile(filepath.Join(DataDir(), "update-pending.json"), pdata, 0o644)
	}
	script := swapScript(os.Getpid(), newExe, exe)
	scriptPath := filepath.Join(os.TempDir(), "apkbuilder-swap.ps1")
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		return err
	}
	return launchSwapper(scriptPath)
}

// downloadToFile streams a URL to a file.
func downloadToFile(ctx context.Context, rawURL, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "apkbuilder/"+AppVersion+" update-apply")
	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, io.LimitReader(resp.Body, 512<<20))
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

// sha256File returns a file's lowercase hex SHA-256.
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extractExeFromZip pulls ApkBuilder.exe out of the release ZIP.
func extractExeFromZip(zipPath, dest string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name != "ApkBuilder.exe" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		defer rc.Close()
		out, err := os.Create(dest)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, rc)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	return fmt.Errorf("the update ZIP does not contain ApkBuilder.exe")
}

// swapScript is the PowerShell helper body: wait for our PID to
// exit, replace the exe, relaunch. Pure function — testable.
func swapScript(pid int, src, dst string) string {
	q := func(p string) string { return "'" + strings.ReplaceAll(p, "'", "''") + "'" }
	prev := filepath.Join(filepath.Dir(dst), "ApkBuilder.prev.exe")
	flag := filepath.Join(DataDir(), "update-healthy.flag")
	return "$ErrorActionPreference = 'SilentlyContinue'\n" +
		"$targetPid = " + strconv.Itoa(pid) + "\n" +
		"while (Get-Process -Id $targetPid) { Start-Sleep -Milliseconds 300 }\n" +
		"Move-Item -Force " + q(src) + " " + q(dst) + "\n" +
		"$swapTime = Get-Date\n" +
		"Start-Process " + q(dst) + "\n" +
		// Watchdog (v1.0.0): the new build writes the
		// health flag once its server is up. If two
		// minutes pass without it, the update is treated
		// as failed: stop the new exe, put the previous
		// one back, relaunch it.
		"if (Test-Path " + q(prev) + ") {\n" +
		"  $healthy = $false\n" +
		"  while ((Get-Date) -lt $swapTime.AddSeconds(120)) {\n" +
		"    if ((Test-Path " + q(flag) + ") -and (Get-Item " + q(flag) + ").LastWriteTime -gt $swapTime) { $healthy = $true; break }\n" +
		"    Start-Sleep -Seconds 3\n" +
		"  }\n" +
		"  if (-not $healthy) {\n" +
		"    Get-Process | Where-Object { $_.Path -eq " + q(dst) + " } | Stop-Process -Force\n" +
		"    Start-Sleep -Seconds 1\n" +
		"    Move-Item -Force " + q(prev) + " " + q(dst) + "\n" +
		"    Remove-Item " + q(filepath.Join(DataDir(), "update-pending.json")) + "\n" +
		"    Start-Process " + q(dst) + "\n" +
		"  }\n" +
		"}\n"
}

// confirmUpdateHealthy is called once the HTTP server is
// listening: a pending update is confirmed (the health
// flag the swap script's watchdog waits for) and the
// pending marker cleared. The prev exe stays on disk as
// the rollback for the NEXT update to overwrite.
func confirmUpdateHealthy() {
	pendingPath := filepath.Join(DataDir(), "update-pending.json")
	if _, err := os.Stat(pendingPath); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(DataDir(), "update-healthy.flag"), []byte(time.Now().Format(time.RFC3339)), 0o644)
	_ = os.Remove(pendingPath)
}

// compareVersions compares dotted version strings segment by
// segment (numeric where both sides are numeric): -1, 0, +1.
// Leading "v" is ignored.
func compareVersions(a, b string) int {
	pa, pb := versionPartsOf(a), versionPartsOf(b)
	for i := 0; i < len(pa) || i < len(pb); i++ {
		// A missing segment counts as 0, so 0.5 == 0.5.0.
		sa, sb := "0", "0"
		if i < len(pa) {
			sa = pa[i]
		}
		if i < len(pb) {
			sb = pb[i]
		}
		na, ea := strconv.Atoi(sa)
		nb, eb := strconv.Atoi(sb)
		switch {
		case ea == nil && eb == nil:
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
		case sa != sb:
			if sa < sb {
				return -1
			}
			return 1
		}
	}
	return 0
}

// versionPartsOf splits a version into comparable segments.
func versionPartsOf(v string) []string {
	v = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), "v"))
	var parts []string
	var cur strings.Builder
	for _, r := range v {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			parts = append(parts, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		parts = append(parts, cur.String())
	}
	return parts
}
