package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiagnosticsHasNoSecrets(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	rec := httptest.NewRecorder()
	s.handleDiagnostics(rec, httptest.NewRequest("GET", "/api/diagnostics", nil))
	body := rec.Body.String()
	for _, want := range []string{"APK Builder diagnostics", "App version:", "Helper xz:"} {
		if !strings.Contains(body, want) {
			t.Fatalf("diagnostics missing %q:\n%s", want, body)
		}
	}
	for _, banned := range []string{"storePassword", "keyPassword"} {
		if strings.Contains(body, banned) {
			t.Fatalf("diagnostics leaked %q", banned)
		}
	}
}

func TestDirSizeAndCacheRoots(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.bin"), make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "b.bin"), make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := dirSize(dir); got != 3072 {
		t.Fatalf("dirSize = %d, want 3072", got)
	}
	if len(cacheRoots()) != 2 {
		t.Fatal("expected pub + gradle cache roots")
	}
}

func TestCleanOutputsAndSourcesManager(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(home, "proj")
	if err := os.MkdirAll(filepath.Join(tree, "build", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "build", "x", "a.bin"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tree, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	store.Profiles = []Profile{{ID: "p1", Name: "P", SourceMode: SourceLocal, LocalFolder: tree}}
	s := &Server{store: store, builds: NewBuildManager(store)}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/profiles/p1/clean-outputs", nil)
	req.SetPathValue("id", "p1")
	s.handleCleanOutputs(rec, req)
	if rec.Code != 200 {
		t.Fatalf("clean-outputs status = %d: %s", rec.Code, rec.Body.String())
	}
	if dirExists(filepath.Join(tree, "build")) {
		t.Fatal("build/ survived clean-outputs")
	}
	if !dirExists(filepath.Join(tree, "lib")) {
		t.Fatal("clean-outputs touched the sources")
	}

	// Staged sources: list + delete under the work-base sources root.
	staged, err := stagingDirAt(defaultSourcesRoot(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "pubspec.yaml"), []byte("name: demo"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec2 := httptest.NewRecorder()
	s.handleListSources(rec2, httptest.NewRequest("GET", "/api/sources", nil))
	if !strings.Contains(rec2.Body.String(), filepath.Base(staged)) {
		t.Fatalf("sources list missing the staged tree: %s", rec2.Body.String())
	}
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest("DELETE", "/api/sources/"+filepath.Base(staged), nil)
	req3.SetPathValue("name", filepath.Base(staged))
	s.handleDeleteSource(rec3, req3)
	if rec3.Code != 200 || dirExists(staged) {
		t.Fatalf("delete source: status %d, exists %v", rec3.Code, dirExists(staged))
	}
	// Traversal is refused.
	rec4 := httptest.NewRecorder()
	req4 := httptest.NewRequest("DELETE", "/api/sources/..", nil)
	req4.SetPathValue("name", "..")
	s.handleDeleteSource(rec4, req4)
	if rec4.Code == 200 {
		t.Fatal("traversal name accepted")
	}
}
