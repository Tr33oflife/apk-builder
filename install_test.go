package main

// Managed-download tests: the install machinery runs against a
// stand-in server carrying a miniature "Flutter SDK" zip, with the
// SHA-256 check exercised both ways.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func waitInstall(t *testing.T, srv *Server) installStatus {
	t.Helper()
	for i := 0; i < 100; i++ {
		st := srv.install.snapshot()
		if !st.Running {
			return st
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("install did not finish")
	return installStatus{}
}

func flutterStandIn(t *testing.T, shaOverride string) (*httptest.Server, string) {
	t.Helper()
	zipData := zipBytes(t, map[string]string{
		"flutter/bin/flutter":     "#!/bin/sh\necho fake flutter\n",
		"flutter/bin/flutter.bat": "@echo off\r\n",
		"flutter/README.md":       "fake sdk",
	})
	sum := sha256.Sum256(zipData)
	sha := hex.EncodeToString(sum[:])
	if shaOverride != "" {
		sha = shaOverride
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/releases.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"releases":[{"version":"9.9.9","channel":"stable","archive":"stable/windows/flutter_windows_9.9.9-stable.zip","sha256":%q}]}`, sha)
	})
	mux.HandleFunc("/stable/windows/flutter_windows_9.9.9-stable.zip", func(w http.ResponseWriter, r *http.Request) {
		w.Write(zipData)
	})
	return httptest.NewServer(mux), sha
}

func TestManagedInstallFlutter(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("APKBUILDER_DATA_DIR", dataDir)
	ts, _ := flutterStandIn(t, "")
	defer ts.Close()
	oldJSON, oldBase := FlutterReleasesJSON, FlutterDownloadBase
	FlutterReleasesJSON = ts.URL + "/releases.json"
	FlutterDownloadBase = ts.URL + "/"
	defer func() { FlutterReleasesJSON, FlutterDownloadBase = oldJSON, oldBase }()

	store, err := LoadStore(filepath.Join(dataDir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store, install: &installState{}}
	if err := srv.startInstall("flutter", "9.9.9"); err != nil {
		t.Fatal(err)
	}
	st := waitInstall(t, srv)
	if !st.Done || st.Error != "" {
		t.Fatalf("install failed: %+v", st)
	}
	wantBin := flutterBinaryIn(filepath.Join(dataDir, "tools", "flutter-9.9.9", "flutter", "bin"))
	if !fileExists(wantBin) {
		t.Fatalf("flutter binary missing at %s", wantBin)
	}
	if store.Settings.FlutterPath != wantBin {
		t.Fatalf("settings not updated: %q", store.Settings.FlutterPath)
	}
}

func TestManagedInstallFlutterRejectsBadHash(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("APKBUILDER_DATA_DIR", dataDir)
	ts, _ := flutterStandIn(t, strings.Repeat("0", 64))
	defer ts.Close()
	oldJSON, oldBase := FlutterReleasesJSON, FlutterDownloadBase
	FlutterReleasesJSON = ts.URL + "/releases.json"
	FlutterDownloadBase = ts.URL + "/"
	defer func() { FlutterReleasesJSON, FlutterDownloadBase = oldJSON, oldBase }()

	store, err := LoadStore(filepath.Join(dataDir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store, install: &installState{}}
	if err := srv.startInstall("flutter", "9.9.9"); err != nil {
		t.Fatal(err)
	}
	st := waitInstall(t, srv)
	if st.Done || !strings.Contains(st.Error, "SHA-256") {
		t.Fatalf("bad-hash download was not rejected: %+v", st)
	}
	if store.Settings.FlutterPath != "" {
		t.Fatal("settings were updated despite the bad hash")
	}
	_ = os.Getenv // keep os import if unused elsewhere
}

func TestManagedInstallJava(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("APKBUILDER_DATA_DIR", dataDir)
	zipData := zipBytes(t, map[string]string{
		"jdk-21.0.5/bin/java":     "#!/bin/sh\n",
		"jdk-21.0.5/bin/java.exe": "MZ",
		"jdk-21.0.5/release":      "JAVA_VERSION=\"21.0.5\"",
	})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(zipData)
	}))
	defer ts.Close()
	old := JavaDownloadURL
	JavaDownloadURL = ts.URL
	defer func() { JavaDownloadURL = old }()

	store, err := LoadStore(filepath.Join(dataDir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store, install: &installState{}}
	if err := srv.startInstall("java", ""); err != nil {
		t.Fatal(err)
	}
	st := waitInstall(t, srv)
	if !st.Done || st.Error != "" {
		t.Fatalf("install failed: %+v", st)
	}
	if !strings.HasSuffix(store.Settings.JavaHome, "jdk-21.0.5") {
		t.Fatalf("JavaHome wrong: %q", store.Settings.JavaHome)
	}
}

// TestManagedInstallFlutterBatOnly mirrors the real Windows SDK
// shape: the launcher is flutter.bat and there is NO flutter.exe —
// the v0.1.2 check demanded flutter.exe and failed a good install.
func TestManagedInstallFlutterBatOnly(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("APKBUILDER_DATA_DIR", dataDir)
	// Only the .bat exists in the real Windows SDK — no plain script.
	zipData := zipBytes(t, map[string]string{
		"flutter/bin/flutter.bat": "@echo off\r\n",
	})
	sum := sha256.Sum256(zipData)
	mux := http.NewServeMux()
	mux.HandleFunc("/releases.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"releases":[{"version":"9.9.9","channel":"stable","archive":"a.zip","sha256":%q}]}`, hex.EncodeToString(sum[:]))
	})
	mux.HandleFunc("/a.zip", func(w http.ResponseWriter, r *http.Request) { w.Write(zipData) })
	ts := httptest.NewServer(mux)
	defer ts.Close()
	oldJSON, oldBase := FlutterReleasesJSON, FlutterDownloadBase
	FlutterReleasesJSON = ts.URL + "/releases.json"
	FlutterDownloadBase = ts.URL + "/"
	defer func() { FlutterReleasesJSON, FlutterDownloadBase = oldJSON, oldBase }()

	store, err := LoadStore(filepath.Join(dataDir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store, install: &installState{}}
	if err := srv.startInstall("flutter", "9.9.9"); err != nil {
		t.Fatal(err)
	}
	st := waitInstall(t, srv)
	if !st.Done {
		t.Fatalf("bat-only SDK was rejected: %+v", st)
	}
	if !strings.HasSuffix(store.Settings.FlutterPath, "flutter.bat") {
		t.Fatalf("settings should point at flutter.bat, got %q", store.Settings.FlutterPath)
	}
}

// TestManagedInstallFlutterRepair: a complete extraction already on
// disk (from an attempt that failed afterwards) is adopted without
// any network at all.
func TestManagedInstallFlutterRepair(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("APKBUILDER_DATA_DIR", dataDir)
	binDir := filepath.Join(dataDir, "tools", "flutter-9.9.9", "flutter", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "flutter.bat"), []byte("@echo off"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldJSON := FlutterReleasesJSON
	FlutterReleasesJSON = "http://127.0.0.1:1/dead.json" // unreachable on purpose
	defer func() { FlutterReleasesJSON = oldJSON }()

	store, err := LoadStore(filepath.Join(dataDir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store, install: &installState{}}
	if err := srv.startInstall("flutter", "9.9.9"); err != nil {
		t.Fatal(err)
	}
	st := waitInstall(t, srv)
	if !st.Done {
		t.Fatalf("repair path failed: %+v", st)
	}
	if !strings.HasSuffix(store.Settings.FlutterPath, "flutter.bat") {
		t.Fatalf("settings wrong after repair: %q", store.Settings.FlutterPath)
	}
}
