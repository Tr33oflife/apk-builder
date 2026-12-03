package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func cleanupFixture(t *testing.T) (*Server, string, string) {
	t.Helper()
	root := t.TempDir()
	tree := filepath.Join(root, "tree")
	out := filepath.Join(root, "out")
	for _, d := range []string{filepath.Join(tree, "build"), filepath.Join(tree, ".dart_tool"), out} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tree, "build", "x.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, ".dart_tool", "y.bin"), make([]byte, 50), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "App-1.0.apk"), []byte("apkbytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldLog := filepath.Join(out, "build-2020-01-01-000000.log")
	if err := os.WriteFile(oldLog, []byte("old log"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().AddDate(0, 0, -60)
	if err := os.Chtimes(oldLog, past, past); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "notes.txt"), []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Profiles = []Profile{
		{ID: "a", Name: "App", ProjectType: "flutter", SourceMode: SourceLocal, LocalFolder: tree, OutputFolder: out},
		{ID: "b", Name: "Ghost", ProjectType: "flutter", SourceMode: SourceLocal, LocalFolder: filepath.Join(root, "missing"), OutputFolder: ""},
	}
	return &Server{store: store, builds: NewBuildManager(store)}, out, oldLog
}

func TestCleanupInventory(t *testing.T) {
	s, _, _ := cleanupFixture(t)
	rec := httptest.NewRecorder()
	s.handleCleanup(rec, httptest.NewRequest("GET", "/api/cleanup", nil))
	var data struct {
		Outputs []cleanupOutput `json:"outputs"`
		Folders []cleanupFolder `json:"folders"`
		Stale   []cleanupStale  `json:"stale"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, rec.Body.String())
	}
	if len(data.Outputs) != 1 || data.Outputs[0].Bytes != 150 {
		t.Fatalf("outputs = %+v, want App with 150 bytes of build outputs", data.Outputs)
	}
	if len(data.Folders) != 1 || len(data.Folders[0].Files) != 2 {
		t.Fatalf("folders = %+v, want the apk + the old log (notes.txt excluded)", data.Folders)
	}
	if len(data.Stale) != 1 || data.Stale[0].ID != "b" {
		t.Fatalf("stale = %+v, want the Ghost profile", data.Stale)
	}
}

func TestCleanupDeleteFileGuards(t *testing.T) {
	s, out, _ := cleanupFixture(t)
	post := func(path string) int {
		rec := httptest.NewRecorder()
		body := strings.NewReader(`{"path":` + jsonStr(path) + `}`)
		s.handleCleanupDeleteFile(rec, httptest.NewRequest("POST", "/api/cleanup/delete-file", body))
		return rec.Code
	}
	if code := post(filepath.Join(out, "notes.txt")); code != 400 {
		t.Fatalf("deleting a non-artifact = %d, want 400", code)
	}
	if code := post(filepath.Join(t.TempDir(), "evil.apk")); code != 400 {
		t.Fatalf("deleting outside output folders = %d, want 400", code)
	}
	apk := filepath.Join(out, "App-1.0.apk")
	if code := post(apk); code != 200 {
		t.Fatalf("deleting the apk = %d, want 200", code)
	}
	if _, err := os.Stat(apk); !os.IsNotExist(err) {
		t.Fatal("apk still on disk after delete")
	}
}

func TestCleanupPruneLogs(t *testing.T) {
	s, out, oldLog := cleanupFixture(t)
	rec := httptest.NewRecorder()
	s.handleCleanupPruneLogs(rec, httptest.NewRequest("POST", "/api/cleanup/prune-logs", strings.NewReader(`{"days":30}`)))
	if rec.Code != 200 {
		t.Fatalf("prune = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(oldLog); !os.IsNotExist(err) {
		t.Fatal("60-day-old log survived the 30-day prune")
	}
	if _, err := os.Stat(filepath.Join(out, "App-1.0.apk")); err != nil {
		t.Fatal("prune touched a non-log file")
	}
}

// jsonStr quotes a string as a JSON string literal for test bodies.
func jsonStr(s string) string { return strconv.Quote(s) }
