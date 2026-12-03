package main

// Guards for the v0.5.0 self-updater: version comparison, the
// release check against a fixture GitHub, the swap script, ZIP
// extraction, and the apply refusal off Windows.

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCompareVersionsForUpdate(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.4.0", "0.5.0", -1},
		{"0.5.0", "0.5.0", 0},
		{"v1.2.0", "1.2.0", 0},
		{"1.10.0", "1.9.9", 1},
		{"0.5", "0.5.0", 0},
		{"2.0.0", "1.99.99", 1},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q,%q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func updateFixtureServer(t *testing.T, manifestVersion string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var base string
	mux.HandleFunc("/repos/Tr33oflife/apk-builder-releases/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"tag_name":"v%s","html_url":"https://example.invalid/release","assets":[
			{"name":"version.json","browser_download_url":"%s/version.json","size":10},
			{"name":"apk-builder.zip","browser_download_url":"%s/apk-builder.zip","size":123}
		]}`, manifestVersion, base, base)
	})
	mux.HandleFunc("/version.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"version":"%s","zipName":"apk-builder.zip","zipSha256":"abc","zipSize":123,"exeSha256":"def"}`, manifestVersion)
	})
	srv := httptest.NewServer(mux)
	base = srv.URL
	t.Cleanup(srv.Close)
	return srv
}

func TestCheckForUpdateStates(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}

	old := updateAPIBase
	defer func() { updateAPIBase = old }()

	updateAPIBase = updateFixtureServer(t, "99.0.0").URL
	info := s.checkForUpdate()
	if info.State != UpdateStateAvailable || info.Latest != "99.0.0" {
		t.Fatalf("state = %q latest = %q, want update-available 99.0.0 (%s)", info.State, info.Latest, info.Detail)
	}
	if info.ZipSha256 != "abc" || info.ExeSha256 != "def" {
		t.Fatalf("manifest hashes not carried: %+v", info)
	}
	// Persisted: a fresh load sees the same state.
	if got := s.loadUpdateInfo(); got.State != UpdateStateAvailable {
		t.Fatalf("persisted state = %q", got.State)
	}

	updateAPIBase = updateFixtureServer(t, "0.0.1").URL
	info = s.checkForUpdate()
	if info.State != UpdateStateUpToDate {
		t.Fatalf("state = %q, want up-to-date", info.State)
	}
}

func TestSwapScriptWaitsReplacesRelaunches(t *testing.T) {
	script := swapScript(4321, `C:\Apps\ApkBuilder.new.exe`, `C:\Apps\ApkBuilder.exe`)
	for _, want := range []string{"4321", "Get-Process", "Move-Item -Force", "Start-Process", "ApkBuilder.new.exe", "ApkBuilder.exe"} {
		if !strings.Contains(script, want) {
			t.Errorf("swap script missing %q:\n%s", want, script)
		}
	}
}

func TestExtractExeFromZipAndHash(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "rel.zip")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("ApkBuilder.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("MZ-fake-exe")); err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Create("INSTALL-WINDOWS.md"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(zipPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "ApkBuilder.new.exe")
	if err := extractExeFromZip(zipPath, dest); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dest)
	if err != nil || string(b) != "MZ-fake-exe" {
		t.Fatalf("extracted exe wrong: %v %q", err, b)
	}
	sum, err := sha256File(dest)
	if err != nil || len(sum) != 64 {
		t.Fatalf("sha256File = %q, %v", sum, err)
	}
}

func TestUpdateApplyRefusedOffWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the refusal under test is the non-Windows one")
	}
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, builds: NewBuildManager(store)}
	rec := httptest.NewRecorder()
	s.handleUpdateApply(rec, httptest.NewRequest("POST", "/api/update/apply", strings.NewReader(`{}`)))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "Windows") {
		t.Fatalf("apply off Windows = %d %s, want 400 mentioning Windows", rec.Code, rec.Body.String())
	}
}
