package main

// v0.6.0 — the release-loop pack: build queue, post-build chain,
// version peek/set, backup/restore, disk endpoint.

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gradleProfileFixture(t *testing.T) (*Store, Profile) {
	t.Helper()
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := Profile{
		ID: "g1", Name: "Gradle App", ProjectType: "gradle",
		SourceMode: SourceLocal, LocalFolder: t.TempDir(), OutputFolder: t.TempDir(),
	}
	store.Profiles = []Profile{p}
	return store, p
}

func TestQueueHoldsBuildsBehindRunningOne(t *testing.T) {
	store, p := gradleProfileFixture(t)
	m := NewBuildManager(store)
	running := &BuildRun{ID: "busy", Status: BuildRunning, StartedAt: time.Now(), subs: map[chan string]struct{}{}, done: make(chan struct{})}
	m.cur = running

	r1, err := m.Start(BuildRequest{ProfileID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	if r1.Status != BuildQueued {
		t.Fatalf("first queued run status = %q, want %q", r1.Status, BuildQueued)
	}
	r2, err := m.Start(BuildRequest{ProfileID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	q := m.Queue()
	if len(q) != 2 || q[0].ID != r1.ID || q[1].ID != r2.ID || q[0].ProfileName != "Gradle App" {
		t.Fatalf("queue = %+v, want [r1 r2] for Gradle App", q)
	}
	if !m.CancelQueued(r1.ID) {
		t.Fatal("CancelQueued(r1) = false")
	}
	if m.CancelQueued("no-such-id") {
		t.Fatal("CancelQueued(unknown) = true")
	}
	if q := m.Queue(); len(q) != 1 || q[0].ID != r2.ID {
		t.Fatalf("queue after cancel = %+v, want [r2]", q)
	}
	// Validation still happens at click time for queued builds.
	if _, err := m.Start(BuildRequest{ProfileID: "missing"}); err == nil {
		t.Fatal("Start with unknown profile queued without error")
	}
}

func TestQueueAdvancesWhenRunFinishes(t *testing.T) {
	store, p := gradleProfileFixture(t)
	m := NewBuildManager(store)
	running := &BuildRun{ID: "busy", Status: BuildRunning, StartedAt: time.Now(), subs: map[chan string]struct{}{}, done: make(chan struct{})}
	m.cur = running
	r1, err := m.Start(BuildRequest{ProfileID: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	m.runFinished(running)
	if got := m.Current(); got != r1 {
		t.Fatalf("current after finish = %v, want the queued run", got)
	}
	if r1.Status != BuildRunning {
		t.Fatalf("advanced run status = %q, want running", r1.Status)
	}
	if len(m.Queue()) != 0 {
		t.Fatal("queue not drained after advance")
	}
	r1.cancel() // stop the real pipeline the advance launched
}

func TestRunChainNotesFailuresWithoutFailingBuild(t *testing.T) {
	store, _ := gradleProfileFixture(t)
	m := NewBuildManager(store)
	m.tokenFn = func() string { return "" }
	profile := Profile{
		Name: "Chain", ProjectType: "gradle", PublishRepo: "owner/repo",
		AutoPublish: true, AutoInstall: true, TVAddress: "192.0.2.10",
	}
	record := &BuildRecord{APKs: []APKInfo{{File: "a.apk", ABI: "armeabi-v7a", Path: filepath.Join(t.TempDir(), "a.apk")}}}
	var logs []string
	m.runChain(context.Background(), profile, BuildRequest{}, record, Tools{}, func(f string, a ...any) {
		logs = append(logs, f)
	})
	if len(record.ChainNotes) != 2 {
		t.Fatalf("chain notes = %v, want publish + install failures", record.ChainNotes)
	}
	if !strings.Contains(record.ChainNotes[0], "Auto-publish failed") {
		t.Errorf("note[0] = %q, want auto-publish failure (no token)", record.ChainNotes[0])
	}
	if !strings.Contains(record.ChainNotes[1], "Auto-install failed") {
		t.Errorf("note[1] = %q, want auto-install failure (no adb)", record.ChainNotes[1])
	}
	if record.Published != "" {
		t.Errorf("record.Published = %q, want empty after failed chain publish", record.Published)
	}
}

func TestRunChainSilentWhenTogglesOff(t *testing.T) {
	store, _ := gradleProfileFixture(t)
	m := NewBuildManager(store)
	record := &BuildRecord{}
	m.runChain(context.Background(), Profile{Name: "Plain"}, BuildRequest{}, record, Tools{}, func(string, ...any) {})
	if len(record.ChainNotes) != 0 {
		t.Fatalf("chain notes = %v, want none with toggles off", record.ChainNotes)
	}
}

func TestPeekSetVersionFlutter(t *testing.T) {
	dir := t.TempDir()
	pubspec := "name: demo\nversion: 2.26.0+248\nenvironment:\n  sdk: ^3.0.0\n"
	if err := os.WriteFile(filepath.Join(dir, "pubspec.yaml"), []byte(pubspec), 0o644); err != nil {
		t.Fatal(err)
	}
	pv, err := PeekVersion(dir)
	if err != nil {
		t.Fatal(err)
	}
	if pv.Type != "flutter" || pv.VersionName != "2.26.0" || pv.VersionCode != 248 {
		t.Fatalf("peek = %+v, want flutter 2.26.0+248", pv)
	}
	pv, err = SetVersion(dir, "2.27.0", 249)
	if err != nil {
		t.Fatal(err)
	}
	if pv.VersionName != "2.27.0" || pv.VersionCode != 249 {
		t.Fatalf("after set = %+v, want 2.27.0+249", pv)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "pubspec.yaml"))
	if !strings.Contains(string(b), "version: 2.27.0+249") || !strings.Contains(string(b), "name: demo") {
		t.Errorf("pubspec after set:\n%s", b)
	}
	if _, err := SetVersion(dir, "2.27.0", 0); err == nil {
		t.Error("flutter set without a build number should fail")
	}
}

func TestPeekSetVersionGradle(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	kts := "android {\n    defaultConfig {\n        versionCode = 5\n        versionName = \"1.2.0\"\n    }\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "app", "build.gradle.kts"), []byte(kts), 0o644); err != nil {
		t.Fatal(err)
	}
	pv, err := PeekVersion(dir)
	if err != nil {
		t.Fatal(err)
	}
	if pv.Type != "gradle" || pv.VersionName != "1.2.0" || pv.VersionCode != 5 {
		t.Fatalf("peek = %+v, want gradle 1.2.0 code 5", pv)
	}
	pv, err = SetVersion(dir, "1.3.0", 6)
	if err != nil {
		t.Fatal(err)
	}
	if pv.VersionName != "1.3.0" || pv.VersionCode != 6 {
		t.Fatalf("after set = %+v, want 1.3.0 code 6", pv)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "app", "build.gradle.kts"))
	if !strings.Contains(string(b), "versionCode = 6") || !strings.Contains(string(b), `versionName = "1.3.0"`) {
		t.Errorf("Kotlin DSL style not preserved:\n%s", b)
	}
}

func TestPeekSetVersionGo(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vi := `{"FixedFileInfo":{"FileVersion":{"Major":0,"Minor":4,"Patch":0,"Build":0}},"StringFileInfo":{"FileVersion":"0.4.0"}}`
	if err := os.WriteFile(filepath.Join(dir, "versioninfo.json"), []byte(vi), 0o644); err != nil {
		t.Fatal(err)
	}
	pv, err := PeekVersion(dir)
	if err != nil {
		t.Fatal(err)
	}
	if pv.Type != "go" || pv.VersionName != "0.4.0" {
		t.Fatalf("peek = %+v, want go 0.4.0", pv)
	}
	pv, err = SetVersion(dir, "0.5.0", 0)
	if err != nil {
		t.Fatal(err)
	}
	if pv.VersionName != "0.5.0" {
		t.Fatalf("after set = %+v, want go 0.5.0", pv)
	}
	if _, err := SetVersion(dir, "0.5.1", 0); err != nil {
		t.Fatal(err)
	}
	if got := goProjectVersion(dir); got != "0.5.1" {
		t.Fatalf("goProjectVersion after sets = %q, want 0.5.1", got)
	}
}

func backupFixtureServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := LoadStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	store.Profiles = []Profile{{ID: "a", Name: "App", ProjectType: "gradle", SourceMode: SourceLocal, LocalFolder: "/src", OutputFolder: "/out"}}
	if err := store.SaveProfiles(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"storageBase":"D:/APKBuilder"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "history.json"), []byte(`[]`), 0o644); err != nil {
		t.Fatal(err)
	}
	keyDir := filepath.Join(dir, "keys", "key.properties-abc")
	if err := os.MkdirAll(keyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "key.properties"), []byte("storePassword=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Server{store: store, builds: NewBuildManager(store)}, dir
}

func TestBackupExportImportRoundTrip(t *testing.T) {
	src, _ := backupFixtureServer(t)
	rec := httptest.NewRecorder()
	src.handleBackupExport(rec, httptest.NewRequest("GET", "/api/backup/export", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("export status = %d: %s", rec.Code, rec.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatalf("export is not a zip: %v", err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	for _, want := range []string{"profiles.json", "settings.json", "history.json", "keys/key.properties-abc/key.properties"} {
		if !names[want] {
			t.Errorf("export missing %q (has %v)", want, names)
		}
	}

	dst, dstDir := backupFixtureServer(t)
	// Give the destination a different profile so the restore is observable.
	dst.store.Profiles = []Profile{{ID: "z", Name: "Other"}}
	imp := httptest.NewRecorder()
	dst.handleBackupImport(imp, httptest.NewRequest("POST", "/api/backup/import", bytes.NewReader(rec.Body.Bytes())))
	if imp.Code != http.StatusOK {
		t.Fatalf("import status = %d: %s", imp.Code, imp.Body.String())
	}
	if len(dst.store.Profiles) != 1 || dst.store.Profiles[0].Name != "App" {
		t.Fatalf("restored profiles = %+v, want the source's App", dst.store.Profiles)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "pre-import-backup.zip")); err != nil {
		t.Errorf("pre-import safety copy missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "keys", "key.properties-abc", "key.properties")); err != nil {
		t.Errorf("restored key file missing: %v", err)
	}
}

func TestBackupImportRejectsNonBackups(t *testing.T) {
	dst, _ := backupFixtureServer(t)
	rec := httptest.NewRecorder()
	dst.handleBackupImport(rec, httptest.NewRequest("POST", "/api/backup/import", strings.NewReader("not a zip")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("garbage import status = %d, want 400", rec.Code)
	}
	partial, err := writeBackupZip(map[string][]byte{"profiles.json": []byte("[]")})
	if err != nil {
		t.Fatal(err)
	}
	rec2 := httptest.NewRecorder()
	dst.handleBackupImport(rec2, httptest.NewRequest("POST", "/api/backup/import", bytes.NewReader(partial)))
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("settings-less import status = %d, want 400: %s", rec2.Code, rec2.Body.String())
	}
	evil, err := writeBackupZip(map[string][]byte{
		"profiles.json": []byte("[]"), "settings.json": []byte("{}"),
		"../escape.txt": []byte("x"), "keys/../../escape2.txt": []byte("x"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if backupPayloadOK("../escape.txt") || backupPayloadOK("keys/../../escape2.txt") {
		t.Fatal("backupPayloadOK accepted a traversal name")
	}
	rec3 := httptest.NewRecorder()
	dst.handleBackupImport(rec3, httptest.NewRequest("POST", "/api/backup/import", bytes.NewReader(evil)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("whitelist import status = %d: %s", rec3.Code, rec3.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dst.store.dir, "..", "escape.txt")); !os.IsNotExist(err) {
		t.Fatal("a traversal entry was written outside the store dir")
	}
}

// TestReleaseLoopPack pins the v0.6.0 wiring: chain toggles in
// both editors, the Step 2 version row + disk line, the build
// queue card, Settings notifications + backup, the duplicate
// button, and every backend route they call.
func TestReleaseLoopPack(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	mainBytes, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	html, js, main := string(htmlBytes), string(jsBytes), string(mainBytes)
	for _, id := range []string{
		"s2-autopublish", "s2-autoinstall", "s2-tvaddress",
		"p-autopublish", "p-autoinstall", "p-tvaddress", "p-duplicate",
		"s2-version-row", "s2-version-current", "s2-version-name", "s2-version-code", "s2-version-set", "s2-version-msg", "s2-version-code-wrap",
		"s2-disk", "b-queue-card", "b-queue-note", "b-queue-list",
		"s-notify", "s-notify-msg", "s-backup-download", "s-backup-restore", "s-backup-file", "s-backup-msg",
	} {
		if !strings.Contains(html, `id="`+id+`"`) {
			t.Errorf("release-loop markup missing #%s", id)
		}
	}
	for _, want := range []string{
		"function renderQueue(", "function loadS2Version(", "function updateDiskLine(", "function refreshNotifyButton(",
		"autoPublish: $(\"s2-autopublish\").checked", "autoPublish: $(\"p-autopublish\").checked",
		`apiPost("/api/version/peek"`, `apiPost("/api/version/set"`, `apiPost("/api/build/queue/cancel"`,
		`api("/api/disk?path="`, `api("/api/backup/import"`, `"/api/backup/export"`,
		`$("p-duplicate").addEventListener("click"`, "new Notification(",
		"rec.chainNotes",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("release-loop JS missing %q", want)
		}
	}
	for _, want := range []string{
		"POST /api/build/queue/cancel", "GET /api/disk", "POST /api/version/peek", "POST /api/version/set",
		"GET /api/backup/export", "POST /api/backup/import", "s.builds.tokenFn = s.resolveToken",
	} {
		if !strings.Contains(main, want) {
			t.Errorf("release-loop routes missing %q", want)
		}
	}
}
