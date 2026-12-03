package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStorageBaseDefaultsAndOverride pins the v0.3.5 storage rule:
// empty means the legacy home-based root; a configured base is
// cleaned and drives sources/work/output defaults.
func TestStorageBaseDefaultsAndOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store := &Store{}
	if got := store.StorageBase(); got != filepath.Join(home, "ApkBuilder") {
		t.Fatalf("default storage base = %q", got)
	}
	custom := filepath.Join(home, "D-drive", "APKBuilder") + string(os.PathSeparator)
	store.Settings.StorageBase = custom
	if got := store.StorageBase(); got != filepath.Clean(custom) {
		t.Fatalf("configured storage base = %q, want %q", got, filepath.Clean(custom))
	}
	if got := store.SourcesRoot(); got != filepath.Join(filepath.Clean(custom), "sources") {
		t.Fatalf("sources root = %q", got)
	}
}

// TestDefaultsUseConfiguredStorage proves the wizard's new work /
// output prefills follow the configured storage base.
func TestDefaultsUseConfiguredStorage(t *testing.T) {
	base := filepath.Join(t.TempDir(), "APKBuilder")
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.StorageBase = base
	s := &Server{store: store}
	rec := httptest.NewRecorder()
	s.handleDefaults(rec, httptest.NewRequest("GET", "/api/defaults", nil))
	body := rec.Body.String()
	for _, want := range []string{filepath.Join(base, "work"), filepath.Join(base, "output"), filepath.Join(base, "sources")} {
		if !strings.Contains(body, want) {
			t.Fatalf("defaults body missing %q: %s", want, body)
		}
	}
}

// TestMoveSourcesRebasesProfiles exercises the explicit move: a
// staged tree is copied to the configured root, the old copy is
// removed, and only a profile pointing under the old sources root
// is rewritten.
func TestMoveSourcesRebasesProfiles(t *testing.T) {
	oldBase := t.TempDir()
	newBase := t.TempDir()
	oldRoot := filepath.Join(oldBase, "sources")
	newRoot := filepath.Join(newBase, "sources")
	warm := filepath.Join(oldRoot, "demo-warm")
	if err := os.MkdirAll(filepath.Join(warm, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(warm, "pubspec.yaml"), []byte("name: demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(warm, "lib", "a.dart"), []byte("class A {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.StorageBase = newBase
	store.Profiles = []Profile{
		{ID: "p1", Name: "Demo", SourceMode: "local", LocalFolder: warm, OutputFolder: filepath.Join(oldBase, "output")},
		{ID: "p2", Name: "Elsewhere", SourceMode: "local", LocalFolder: filepath.Join(oldBase, "somewhere-else"), OutputFolder: "out"},
	}
	s := &Server{store: store, builds: NewBuildManager(store)}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/storage/move-sources", strings.NewReader(`{"from":"`+filepath.ToSlash(oldRoot)+`"}`))
	s.handleMoveSources(rec, req)
	if rec.Code != 200 {
		t.Fatalf("move status = %d: %s", rec.Code, rec.Body.String())
	}
	if dirExists(oldRoot) && dirExists(warm) {
		t.Fatal("old warm tree survived the move")
	}
	movedWarm := filepath.Join(newRoot, "demo-warm")
	if b, err := os.ReadFile(filepath.Join(movedWarm, "lib", "a.dart")); err != nil || string(b) != "class A {}" {
		t.Fatalf("moved tree unreadable: %v %q", err, string(b))
	}
	if store.Profiles[0].LocalFolder != movedWarm {
		t.Fatalf("profile folder = %q, want %q", store.Profiles[0].LocalFolder, movedWarm)
	}
	if store.Profiles[1].LocalFolder != filepath.Join(oldBase, "somewhere-else") {
		t.Fatalf("unrelated profile was rewritten: %q", store.Profiles[1].LocalFolder)
	}
}

// TestMoveWorkfoldersRebasesProfiles exercises the v0.3.8 bulk
// work-folder move: a clone under the old work root is copied,
// removed, and repointed; a not-yet-cloned profile is repointed
// only; a profile pointing elsewhere is untouched and counted
// as skipped.
func TestMoveWorkfoldersRebasesProfiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	oldWork := filepath.Join(home, "ApkBuilder", "work")
	clone := filepath.Join(oldWork, "TavV")
	if err := os.MkdirAll(filepath.Join(clone, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, "pubspec.yaml"), []byte("name: plezy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	newBase := filepath.Join(t.TempDir(), "APKBuilder")
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.StorageBase = newBase
	store.Profiles = []Profile{
		{ID: "p1", Name: "TavV", WorkFolder: clone, OutputFolder: "out"},
		{ID: "p2", Name: "NotCloned", WorkFolder: filepath.Join(oldWork, "Future"), OutputFolder: "out"},
		{ID: "p3", Name: "Elsewhere", WorkFolder: filepath.Join(t.TempDir(), "elsewhere"), OutputFolder: "out"},
	}
	s := &Server{store: store, builds: NewBuildManager(store)}
	rec := httptest.NewRecorder()
	s.handleMoveWorkfolders(rec, httptest.NewRequest("POST", "/api/storage/move-workfolders", strings.NewReader(`{}`)))
	if rec.Code != 200 {
		t.Fatalf("move status = %d: %s", rec.Code, rec.Body.String())
	}
	newClone := filepath.Join(newBase, "work", "TavV")
	if b, err := os.ReadFile(filepath.Join(newClone, "pubspec.yaml")); err != nil || string(b) != "name: plezy\n" {
		t.Fatalf("moved clone unreadable: %v", err)
	}
	if dirExists(clone) {
		t.Fatal("old clone survived the move")
	}
	if store.Profiles[0].WorkFolder != newClone {
		t.Fatalf("p1 work = %q, want %q", store.Profiles[0].WorkFolder, newClone)
	}
	if want := filepath.Join(newBase, "work", "Future"); store.Profiles[1].WorkFolder != want {
		t.Fatalf("p2 work = %q, want repoint-only %q", store.Profiles[1].WorkFolder, want)
	}
	if !strings.Contains(rec.Body.String(), `"skipped":1`) {
		t.Fatalf("response does not count the skipped profile: %s", rec.Body.String())
	}
}

// TestSettingsFormCarriesStorageBase pins the UI wiring: without
// this, a Settings save would silently drop the configured base.
func TestSettingsFormCarriesStorageBase(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, js := string(htmlBytes), string(jsBytes)
	if !strings.Contains(html, `id="s-storage"`) || !strings.Contains(html, `id="s-move-sources"`) || !strings.Contains(html, `id="s-move-work"`) {
		t.Error("settings markup missing the storage folder field or a move button")
	}
	for _, want := range []string{`$("s-storage").value = st.storageBase`, `storageBase: $("s-storage").value.trim()`, `apiPost("/api/storage/move-sources"`, `apiPost("/api/storage/move-workfolders"`} {
		if !strings.Contains(js, want) {
			t.Errorf("settings JS missing %q", want)
		}
	}
}

// TestStorageBasePreservedAcrossSettingsSave ensures a UI settings
// payload carrying storageBase survives the handler's seed-flag
// preservation path and remains readable from the store.
func TestStorageBaseRoundTripsSettings(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	base := filepath.Join(t.TempDir(), "APKBuilder")
	body := `{"storageBase":"` + filepath.ToSlash(base) + `","houseRemoteSeeded":false}`
	rec := httptest.NewRecorder()
	s.handlePutSettings(rec, httptest.NewRequest("PUT", "/api/settings", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("settings status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := store.StorageBase(); got != filepath.Clean(base) {
		t.Fatalf("storage base after save = %q, want %q", got, filepath.Clean(base))
	}
}
