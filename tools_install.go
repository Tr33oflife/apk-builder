package main

// Managed toolchain downloads (v0.1.2). When the PC has no Flutter
// (or no Java 21), the app can fetch the official SDK itself into
// its own data folder and point Settings at it — no PATH surgery, no
// installer wizards. Downloads come only from the vendors' official
// hosts; the Flutter zip is SHA-256 verified against the official
// releases index before extraction.
//
// Flutter 3.47.9's Windows zip is ~1.9 GB; Temurin JDK 21 ~200 MB.
// Both are one-time downloads kept under <data>/tools/.

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Download sources (variables so tests can point at a stand-in).
var (
	FlutterReleasesJSON = "https://storage.googleapis.com/flutter_infra_release/releases/releases_windows.json"
	FlutterDownloadBase = "https://storage.googleapis.com/flutter_infra_release/releases/"
	JavaDownloadURL     = "https://api.adoptium.net/v3/binary/latest/21/ga/windows/x64/jdk/hotspot/normal/eclipse"
)

// DefaultFlutterVersion is offered when no profile pins a version.
const DefaultFlutterVersion = "3.47.9"

// The Go toolchain pin for the Go build route (v0.3.0): the
// official go.dev distribution, hash-verified before extraction
// exactly like Flutter's. GoZipSHA256 is the publisher's SHA-256
// for go1.24.4.windows-amd64.zip (go.dev/dl listing).
const GoVersion = "1.24.4"

var GoDownloadURL = "https://go.dev/dl/go" + GoVersion + ".windows-amd64.zip"

const GoDownloadSHA256 = "b751a1136cb9d8a2e7ebb22c538c4f02c09b98138c7c8bfb78a54a4566c013b1"

// The VS 2022 Build Tools bootstrapper for the Windows route
// (v0.9.0): Microsoft's own aka.ms link, installed elevated to
// VSInstallPath with the C++ workload — the kit's exact recipe.
var VSBuildToolsURL = "https://aka.ms/vs/17/release/vs_BuildTools.exe"

const VSInstallPath = `D:\VSBuildTools`

// installState is the progress of the (single) managed download.
type installState struct {
	mu         sync.Mutex
	Running    bool   `json:"running"`
	Tool       string `json:"tool"`
	Stage      string `json:"stage"`
	Downloaded int64  `json:"downloadedBytes"`
	Total      int64  `json:"totalBytes"`
	Error      string `json:"error,omitempty"`
	Done       bool   `json:"done"`
}

func (st *installState) set(stage string) {
	st.mu.Lock()
	st.Stage = stage
	st.mu.Unlock()
}

func (st *installState) progress(downloaded, total int64) {
	st.mu.Lock()
	st.Downloaded, st.Total = downloaded, total
	st.mu.Unlock()
}

// installStatus is the JSON view of an installState (no mutex).
type installStatus struct {
	Running    bool   `json:"running"`
	Tool       string `json:"tool"`
	Stage      string `json:"stage"`
	Downloaded int64  `json:"downloadedBytes"`
	Total      int64  `json:"totalBytes"`
	Error      string `json:"error,omitempty"`
	Done       bool   `json:"done"`
}

func (st *installState) snapshot() installStatus {
	st.mu.Lock()
	defer st.mu.Unlock()
	return installStatus{
		Running: st.Running, Tool: st.Tool, Stage: st.Stage,
		Downloaded: st.Downloaded, Total: st.Total,
		Error: st.Error, Done: st.Done,
	}
}

// startInstall kicks off a managed download unless one is running.
func (s *Server) startInstall(tool, version string) error {
	st := s.install
	st.mu.Lock()
	if st.Running {
		st.mu.Unlock()
		return fmt.Errorf("a download is already running (%s)", st.Tool)
	}
	st.Running, st.Done, st.Error = true, false, ""
	st.Tool, st.Stage = tool, "starting"
	st.Downloaded, st.Total = 0, 0
	st.mu.Unlock()
	go s.runInstall(tool, version)
	return nil
}

// runInstall performs the download + extract + settings update.
func (s *Server) runInstall(tool, version string) {
	st := s.install
	finish := func(err error) {
		st.mu.Lock()
		st.Running = false
		if err != nil {
			st.Error = err.Error()
		} else {
			st.Done = true
			st.Stage = "done"
		}
		st.mu.Unlock()
	}

	toolsDir := filepath.Join(DataDir(), "tools")
	if err := os.MkdirAll(toolsDir, 0o755); err != nil {
		finish(err)
		return
	}

	switch tool {
	case "flutter":
		if version == "" {
			version = DefaultFlutterVersion
		}
		// Repair path: a previous attempt may have downloaded and
		// extracted fine but failed a later step — if a usable SDK
		// is already on disk, point Settings at it instead of
		// downloading ~1.9 GB again.
		dest := filepath.Join(toolsDir, "flutter-"+version)
		if bin := flutterBinaryIn(filepath.Join(dest, "flutter", "bin")); bin != "" {
			st.set("already downloaded — using the copy on disk")
			s.store.mu.Lock()
			s.store.Settings.FlutterPath = bin
			s.store.mu.Unlock()
			if err := s.store.SaveSettings(); err != nil {
				finish(err)
				return
			}
			finish(nil)
			return
		}
		archivePath, wantSHA, err := flutterArchiveFor(version)
		if err != nil {
			finish(err)
			return
		}
		tmpZip, err := s.downloadToTemp(FlutterDownloadBase+archivePath, "flutter-*.zip")
		if err != nil {
			finish(err)
			return
		}
		defer os.Remove(tmpZip)
		if wantSHA != "" {
			st.set("verifying download")
			got, err := sha256OfFile(tmpZip)
			if err != nil {
				finish(err)
				return
			}
			if !strings.EqualFold(got, wantSHA) {
				finish(fmt.Errorf("the downloaded Flutter zip failed its SHA-256 check (expected %s…, got %s…) — not installing it", wantSHA[:12], got[:12]))
				return
			}
		}
		st.set("extracting")
		if err := extractZip(tmpZip, dest); err != nil {
			finish(err)
			return
		}
		bin := flutterBinaryIn(filepath.Join(dest, "flutter", "bin"))
		if bin == "" {
			finish(fmt.Errorf("the extracted SDK has no flutter launcher in %s", filepath.Join(dest, "flutter", "bin")))
			return
		}
		s.store.mu.Lock()
		s.store.Settings.FlutterPath = bin
		s.store.mu.Unlock()
		if err := s.store.SaveSettings(); err != nil {
			finish(err)
			return
		}
		finish(nil)

	case "java":
		if home := findJavaHome(filepath.Join(toolsDir, "jdk-21")); home != "" {
			st.set("already downloaded — using the copy on disk")
			s.store.mu.Lock()
			s.store.Settings.JavaHome = home
			s.store.mu.Unlock()
			if err := s.store.SaveSettings(); err != nil {
				finish(err)
				return
			}
			finish(nil)
			return
		}
		tmpZip, err := s.downloadToTemp(JavaDownloadURL, "jdk-*.zip")
		if err != nil {
			finish(err)
			return
		}
		defer os.Remove(tmpZip)
		dest := filepath.Join(toolsDir, "jdk-21")
		st.set("extracting")
		if err := extractZip(tmpZip, dest); err != nil {
			finish(err)
			return
		}
		home := findJavaHome(dest)
		if home == "" {
			finish(fmt.Errorf("no JDK home (a folder holding bin/java) found in the download"))
			return
		}
		s.store.mu.Lock()
		s.store.Settings.JavaHome = home
		s.store.mu.Unlock()
		if err := s.store.SaveSettings(); err != nil {
			finish(err)
			return
		}
		finish(nil)

	case "go":
		dest := filepath.Join(toolsDir, "go-"+GoVersion)
		bin := filepath.Join(dest, "go", "bin", exeName("go"))
		if fileExists(bin) {
			st.set("already downloaded — using the copy on disk")
			s.store.mu.Lock()
			s.store.Settings.GoPath = bin
			s.store.mu.Unlock()
			if err := s.store.SaveSettings(); err != nil {
				finish(err)
				return
			}
			finish(nil)
			return
		}
		tmpZip, err := s.downloadToTemp(GoDownloadURL, "go-*.zip")
		if err != nil {
			finish(err)
			return
		}
		defer os.Remove(tmpZip)
		st.set("verifying download")
		got, err := sha256OfFile(tmpZip)
		if err != nil {
			finish(err)
			return
		}
		if !strings.EqualFold(got, GoDownloadSHA256) {
			finish(fmt.Errorf("the downloaded Go zip failed its SHA-256 check (expected %s…, got %s…) — not installing it", GoDownloadSHA256[:12], got[:12]))
			return
		}
		st.set("extracting")
		if err := extractZip(tmpZip, dest); err != nil {
			finish(err)
			return
		}
		if !fileExists(bin) {
			finish(fmt.Errorf("the extracted Go distribution has no go executable at %s", bin))
			return
		}
		s.store.mu.Lock()
		s.store.Settings.GoPath = bin
		s.store.mu.Unlock()
		if err := s.store.SaveSettings(); err != nil {
			finish(err)
			return
		}
		finish(nil)

	case "flutter-win":
		// The Windows route's SDK is pinned to WinFlutterVersion
		// — the patched DComp engine exists for that version
		// only. Asking for any other version is refused rather
		// than installing an SDK the engine would reject.
		if version != "" && version != WinFlutterVersion {
			finish(fmt.Errorf("the Windows build SDK is pinned to Flutter %s (the patched engine exists only for it) — %s cannot be installed for this route", WinFlutterVersion, version))
			return
		}
		version = WinFlutterVersion
		dest := filepath.Join(toolsDir, "flutter-win-"+version)
		if bin := flutterBinaryIn(filepath.Join(dest, "flutter", "bin")); bin != "" {
			st.set("already downloaded — using the copy on disk")
			s.store.mu.Lock()
			s.store.Settings.WinFlutterPath = bin
			s.store.mu.Unlock()
			if err := s.store.SaveSettings(); err != nil {
				finish(err)
				return
			}
			finish(nil)
			return
		}
		archivePath, wantSHA, err := flutterArchiveFor(version)
		if err != nil {
			finish(err)
			return
		}
		tmpZip, err := s.downloadToTemp(FlutterDownloadBase+archivePath, "flutter-win-*.zip")
		if err != nil {
			finish(err)
			return
		}
		defer os.Remove(tmpZip)
		if wantSHA != "" {
			st.set("verifying download")
			got, err := sha256OfFile(tmpZip)
			if err != nil {
				finish(err)
				return
			}
			if !strings.EqualFold(got, wantSHA) {
				finish(fmt.Errorf("the downloaded Flutter zip failed its SHA-256 check (expected %s…, got %s…) — not installing it", wantSHA[:12], got[:12]))
				return
			}
		}
		st.set("extracting")
		if err := extractZip(tmpZip, dest); err != nil {
			finish(err)
			return
		}
		bin := flutterBinaryIn(filepath.Join(dest, "flutter", "bin"))
		if bin == "" {
			finish(fmt.Errorf("the extracted SDK has no flutter launcher in %s", filepath.Join(dest, "flutter", "bin")))
			return
		}
		s.store.mu.Lock()
		s.store.Settings.WinFlutterPath = bin
		s.store.mu.Unlock()
		if err := s.store.SaveSettings(); err != nil {
			finish(err)
			return
		}
		finish(nil)

	case "vs":
		// VS 2022 Build Tools for the Windows route: a one-time,
		// ELEVATED install (the app itself never elevates — the
		// owner accepts the UAC prompt). The kit's exact recipe:
		// C++ workload to D:\VSBuildTools, quiet, no restart;
		// exit 0 and 3010 (restart recommended) both count.
		if runtime.GOOS != "windows" {
			finish(fmt.Errorf("VS Build Tools can only be installed on Windows"))
			return
		}
		env := resolveTools(s.store.Settings).Env()
		if path, ok := vcToolsLookup(env); ok {
			st.set("already installed at " + path)
			finish(nil)
			return
		}
		tmpExe, err := s.downloadToTemp(VSBuildToolsURL, "vs_BuildTools*.exe")
		if err != nil {
			finish(err)
			return
		}
		defer os.Remove(tmpExe)
		if strings.Contains(tmpExe, "'") {
			finish(fmt.Errorf("the download landed at an unexpected path (%s) — cannot build the install command", tmpExe))
			return
		}
		st.set("installing — accept the Windows UAC prompt (several GB, this takes a while)")
		script := "$p = Start-Process -FilePath '" + tmpExe + "' -ArgumentList '--installPath " + VSInstallPath + " --add Microsoft.VisualStudio.Workload.VCTools --includeRecommended --quiet --norestart --wait' -Verb RunAs -Wait -PassThru; if ($null -eq $p) { exit 1 }; exit $p.ExitCode"
		_, runErr := runCaptureTimeout(context.Background(), env, 45*time.Minute, "powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", script)
		if runErr != nil {
			var exitErr *exec.ExitError
			if errors.As(runErr, &exitErr) && exitErr.ExitCode() == 3010 {
				// Success, restart recommended — the tools work
				// without one for this route's purposes.
				finish(nil)
				return
			}
			finish(fmt.Errorf("the Build Tools installer did not complete (%v) — if you declined the UAC prompt, run this again and accept it", runErr))
			return
		}
		finish(nil)

	default:
		finish(fmt.Errorf("unknown tool %q", tool))
	}
}

// flutterBinaryIn returns the Flutter launcher inside a bin folder,
// or "" when none is there. On Windows the SDK ships flutter.bat
// (there is no flutter.exe); elsewhere the plain script is primary.
func flutterBinaryIn(binDir string) string {
	names := []string{"flutter", "flutter.bat", "flutter.exe"}
	if runtime.GOOS == "windows" {
		names = []string{"flutter.bat", "flutter.exe", "flutter"}
	}
	for _, n := range names {
		if p := filepath.Join(binDir, n); fileExists(p) {
			return p
		}
	}
	return ""
}

// flutterArchiveFor looks up a version's stable Windows archive path
// and SHA-256 in the official releases index.
func flutterArchiveFor(version string) (archivePath, sha256Hex string, err error) {
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Get(FlutterReleasesJSON)
	if err != nil {
		return "", "", fmt.Errorf("fetching the Flutter releases index: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("fetching the Flutter releases index: HTTP %d", resp.StatusCode)
	}
	var index struct {
		Releases []struct {
			Version string `json:"version"`
			Channel string `json:"channel"`
			Archive string `json:"archive"`
			Sha256  string `json:"sha256"`
		} `json:"releases"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&index); err != nil {
		return "", "", fmt.Errorf("reading the Flutter releases index: %w", err)
	}
	for _, r := range index.Releases {
		if r.Version == version && r.Channel == "stable" && strings.HasSuffix(r.Archive, ".zip") {
			return r.Archive, r.Sha256, nil
		}
	}
	return "", "", fmt.Errorf("Flutter %s was not found in the stable releases index", version)
}

// progressWriter counts bytes as the download lands.
type progressWriter struct {
	w   io.Writer
	st  *installState
	got int64
	max int64
}

func (pw *progressWriter) Write(p []byte) (int, error) {
	n, err := pw.w.Write(p)
	pw.got += int64(n)
	pw.st.progress(pw.got, pw.max)
	return n, err
}

// downloadToTemp streams a URL into a temp file, reporting progress.
func (s *Server) downloadToTemp(url, pattern string) (string, error) {
	s.install.set("downloading")
	client := &http.Client{} // no timeout: the Flutter zip is ~1.9 GB
	resp, err := client.Get(url)
	if err != nil {
		return "", fmt.Errorf("downloading: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading: the server answered HTTP %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	defer tmp.Close()
	pw := &progressWriter{w: tmp, st: s.install, max: resp.ContentLength}
	if _, err := io.Copy(pw, resp.Body); err != nil {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("downloading: %w", err)
	}
	return tmp.Name(), nil
}

// sha256OfFile hashes a file for download verification.
func sha256OfFile(path string) (string, error) {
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

// extractZip unzips a file into dest with traversal guards.
func extractZip(zipPath, dest string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("opening the downloaded zip: %w", err)
	}
	defer zr.Close()
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	for _, f := range zr.File {
		target, err := safeJoin(dest, f.Name)
		if err != nil {
			return fmt.Errorf("the zip contains an unsafe path: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			_ = os.MkdirAll(target, 0o755)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, rc)
		out.Close()
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	return nil
}

// findJavaHome locates the JDK home inside an extracted JDK zip:
// dest itself or a single wrapper folder holding bin/java.
func findJavaHome(dest string) string {
	if fileExists(filepath.Join(dest, "bin", exeName("java"))) {
		return dest
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() && fileExists(filepath.Join(dest, e.Name(), "bin", exeName("java"))) {
			return filepath.Join(dest, e.Name())
		}
	}
	return ""
}

// handleToolInstallStart begins a managed download.
func (s *Server) handleToolInstallStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Tool    string `json:"tool"`
		Version string `json:"version"`
	}
	if err := decodeBody(r, &body); err != nil || (body.Tool != "flutter" && body.Tool != "java" && body.Tool != "go" && body.Tool != "flutter-win" && body.Tool != "vs") {
		writeErr(w, http.StatusBadRequest, "Tool must be flutter, flutter-win, java, go, or vs.")
		return
	}
	if err := s.startInstall(body.Tool, body.Version); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"started": true})
}

// handleToolInstallStatus reports download progress.
func (s *Server) handleToolInstallStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.install.snapshot())
}
