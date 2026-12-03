package main

// v0.1.17 speed-pack tests: Gradle toggles, Quick Build, the
// combined one-invocation build, Fast Resume, warm-tree staging,
// and Install-to-TV against the fake adb.

import (
	"archive/zip"
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGradleSpeedTogglesReachEnv(t *testing.T) {
	env := resolveTools(Settings{GradleParallel: true, GradleBuildCache: true}).Env()
	opts := envValue(env, "GRADLE_OPTS")
	if !strings.Contains(opts, "-Dorg.gradle.parallel=true") {
		t.Fatalf("parallel flag missing from GRADLE_OPTS: %q", opts)
	}
	if !strings.Contains(opts, "-Dorg.gradle.caching=true") {
		t.Fatalf("cache flag missing from GRADLE_OPTS: %q", opts)
	}
	env2 := resolveTools(Settings{}).Env()
	if strings.Contains(envValue(env2, "GRADLE_OPTS"), "org.gradle.parallel") {
		t.Fatal("parallel flag present without the toggle")
	}
}

func TestQuickABIs(t *testing.T) {
	p := Profile{ABIs: []string{"armeabi-v7a", "arm64-v8a"}}
	if got := quickABIs(p); len(got) != 1 || got[0] != "armeabi-v7a" {
		t.Fatalf("quick ABIs = %v", got)
	}
	p2 := Profile{ABIs: []string{"arm64-v8a"}}
	if got := quickABIs(p2); len(got) != 1 || got[0] != "arm64-v8a" {
		t.Fatalf("quick fallback = %v", got)
	}
}

func stepStatus(rec *BuildRecord, name string) string {
	for _, s := range rec.Steps {
		if s.Name == name {
			return s.Status
		}
	}
	return ""
}

// runBuildReq is runBuild with an explicit request.
func runBuildReq(t *testing.T, mgr *BuildManager, req BuildRequest) *BuildRecord {
	t.Helper()
	run, err := mgr.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(120 * time.Second):
		t.Fatal("build timed out")
	}
	if run.Record == nil {
		t.Fatal("build produced no record")
	}
	return run.Record
}

func TestCombinedBuildProducesBothABIs(t *testing.T) {
	store, profile := setupFakeWorld(t, "flutter test")
	profile.ABIs = []string{"armeabi-v7a", "arm64-v8a"}
	store.Profiles = []Profile{profile}
	mgr := NewBuildManager(store)
	rec := runBuildReq(t, mgr, BuildRequest{ProfileID: profile.ID, StorePassword: plantedStorePW, KeyPassword: plantedKeyPW})
	if rec.Status != BuildSucceeded {
		t.Fatalf("status = %s, failed step %q, error %q", rec.Status, rec.FailedStep, rec.Error)
	}
	if len(rec.APKs) != 2 {
		t.Fatalf("APKs = %d, want 2", len(rec.APKs))
	}
	codes := map[string]int{}
	for _, a := range rec.APKs {
		codes[a.ABI] = a.VersionCode
	}
	if codes["armeabi-v7a"] != 1045 || codes["arm64-v8a"] != 2045 {
		t.Fatalf("codes = %v, want 1045/2045", codes)
	}
	// Quick build on the same profile produces only the 32-bit APK.
	rec2 := runBuildReq(t, mgr, BuildRequest{ProfileID: profile.ID, StorePassword: plantedStorePW, KeyPassword: plantedKeyPW, Quick: true})
	if rec2.Status != BuildSucceeded || len(rec2.APKs) != 1 || rec2.APKs[0].ABI != "armeabi-v7a" {
		t.Fatalf("quick build: status %s, APKs %+v", rec2.Status, rec2.APKs)
	}
}

func TestFastResumeSkipsPreSteps(t *testing.T) {
	store, profile := setupFakeWorld(t, "flutter test")
	mgr := NewBuildManager(store)
	req := BuildRequest{ProfileID: profile.ID, StorePassword: plantedStorePW, KeyPassword: plantedKeyPW}
	rec := runBuildReq(t, mgr, req)
	if rec.Status != BuildSucceeded {
		t.Fatalf("first build: %s %q", rec.Status, rec.Error)
	}
	// Second run, unchanged tree: Fast Resume skips the pre-steps.
	req.FastResume = true
	rec2 := runBuildReq(t, mgr, req)
	if rec2.Status != BuildSucceeded {
		t.Fatalf("resume build: %s %q", rec2.Status, rec2.Error)
	}
	for _, step := range []string{"Dependencies", "Codegen", "Tests"} {
		if got := stepStatus(rec2, step); got != "skipped" {
			t.Fatalf("resume build step %s = %q, want skipped", step, got)
		}
	}
	// Touch a source file: the fingerprint moves, steps run again.
	wf := profile.EffectiveWorkFolder()
	if err := os.MkdirAll(filepath.Join(wf, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wf, "lib", "zz_change.dart"), []byte("// changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec3 := runBuildReq(t, mgr, req)
	if got := stepStatus(rec3, "Codegen"); got == "skipped" {
		t.Fatal("codegen skipped after a source change — fingerprint failed to move")
	}
}

// TestFastResumeDeclinesOnBrokenLinkage (v0.9.11): the
// 2026-11-13 failure end-to-end — after a good build, the
// generated plugin linkage is removed from the warm tree;
// the next fast-resume build must NOT skip Dependencies
// (the gate verifies the linkage), and the repair path
// regenerates it so the build still succeeds.
func TestFastResumeDeclinesOnBrokenLinkage(t *testing.T) {
	store, profile := setupFakeWorld(t, "flutter test")
	mgr := NewBuildManager(store)
	req := BuildRequest{ProfileID: profile.ID, StorePassword: plantedStorePW, KeyPassword: plantedKeyPW}
	rec := runBuildReq(t, mgr, req)
	if rec.Status != BuildSucceeded {
		t.Fatalf("first build: %s %q", rec.Status, rec.Error)
	}
	wf := profile.EffectiveWorkFolder()
	if err := os.Remove(filepath.Join(wf, ".flutter-plugins-dependencies")); err != nil {
		t.Fatal(err)
	}
	req.FastResume = true
	rec2 := runBuildReq(t, mgr, req)
	if rec2.Status != BuildSucceeded {
		t.Fatalf("repair build: %s %q", rec2.Status, rec2.Error)
	}
	if got := stepStatus(rec2, "Dependencies"); got == "skipped" {
		t.Fatal("Dependencies skipped despite the missing plugin linkage — the gate did not verify")
	}
	if _, err := os.Stat(filepath.Join(wf, ".flutter-plugins-dependencies")); err != nil {
		t.Fatalf("the repair build should have regenerated the linkage: %v", err)
	}
}

func TestFingerprintIgnoresGeneratedOutputs(t *testing.T) {
	wf := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wf, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wf, "pubspec.yaml"), []byte("name: x\nversion: 1.0.0+1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gen := filepath.Join(wf, "lib", "model.g.dart")
	if err := os.WriteFile(gen, []byte("// gen v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wf, "lib", "model.dart"), []byte("class A {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := Profile{ID: "p1", CodegenCommand: "bash scripts/codegen.sh"}
	fp1 := buildFingerprint(wf, p)
	if err := os.WriteFile(gen, []byte("// gen v2 — different content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fp2 := buildFingerprint(wf, p); fp2 != fp1 {
		t.Fatal("fingerprint moved when only a generated output changed")
	}
	if err := os.WriteFile(filepath.Join(wf, "lib", "model.dart"), []byte("class A { int x = 1; }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fp3 := buildFingerprint(wf, p); fp3 == fp1 {
		t.Fatal("fingerprint did not move when a source file changed")
	}
}

func TestSyncWarmTreePreservesBuildOutputs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	write := func(root, rel, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	v1 := t.TempDir()
	write(v1, "pubspec.yaml", "name: demo\n")
	write(v1, "lib/a.dart", "a1")
	write(v1, "lib/b.dart", "b1")
	srv := &Server{store: &Store{}}
	dest, err := srv.syncWarmTree(v1, "demo", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a build's generated trees inside the warm folder.
	write(dest, "build/marker.txt", "gradle work")
	write(dest, ".dart_tool/package_config.json", "{}")

	v2 := t.TempDir()
	write(v2, "pubspec.yaml", "name: demo\n")
	write(v2, "lib/a.dart", "a2")
	write(v2, "lib/c.dart", "c2")
	dest2, err := srv.syncWarmTree(v2, "demo", nil)
	if err != nil {
		t.Fatal(err)
	}
	if dest2 != dest {
		t.Fatalf("warm folder moved: %s vs %s", dest2, dest)
	}
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(dest, rel))
		if err != nil {
			return ""
		}
		return string(b)
	}
	if read("lib/a.dart") != "a2" || read("lib/c.dart") != "c2" {
		t.Fatal("new tree did not land")
	}
	if _, err := os.Stat(filepath.Join(dest, "lib", "b.dart")); !os.IsNotExist(err) {
		t.Fatal("deleted source file survived the sync")
	}
	if read("build/marker.txt") != "gradle work" || read(".dart_tool/package_config.json") != "{}" {
		t.Fatal("generated trees were not preserved")
	}
}

func TestInstallTVHandlerUsesADB(t *testing.T) {
	store, profile := setupFakeWorld(t, "flutter test")
	logPath := filepath.Join(t.TempDir(), "adb.log")
	t.Setenv("ADB_LOG", logPath)
	mgr := NewBuildManager(store)
	rec := runBuildReq(t, mgr, BuildRequest{ProfileID: profile.ID, StorePassword: plantedStorePW, KeyPassword: plantedKeyPW})
	if rec.Status != BuildSucceeded {
		t.Fatalf("build: %s %q", rec.Status, rec.Error)
	}
	s := &Server{store: store, builds: mgr}
	req := httptest.NewRequest("POST", "/api/install-tv", strings.NewReader(
		`{"recordId":"`+rec.ID+`","address":"10.0.0.9","abi":"armeabi-v7a"}`))
	w := httptest.NewRecorder()
	s.handleInstallTV(w, req)
	if w.Code != 200 {
		t.Fatalf("install-tv status = %d: %s", w.Code, w.Body.String())
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "connect 10.0.0.9:5555") {
		t.Fatalf("adb connect not called: %s", calls)
	}
	if !strings.Contains(string(calls), "install -r") {
		t.Fatalf("adb install not called: %s", calls)
	}
	// A failed build record cannot be installed.
	bad := httptest.NewRequest("POST", "/api/install-tv", strings.NewReader(
		`{"recordId":"nope","address":"10.0.0.9"}`))
	w2 := httptest.NewRecorder()
	s.handleInstallTV(w2, bad)
	if w2.Code == 200 {
		t.Fatal("unknown record accepted")
	}
}

func TestSourceZipLandsInWarmFolder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, builds: NewBuildManager(store)}
	var buf strings.Builder
	zw := zipWriter{t: t, buf: &buf}
	zw.add("pubspec.yaml", "name: demo\nversion: 1.0.0+7\n")
	zw.add("lib/main.dart", "void main() {}")
	body := zw.close()

	post := func() projectInfo {
		req := httptest.NewRequest("POST", "/api/source/zip?name=demo.zip", strings.NewReader(body))
		w := httptest.NewRecorder()
		s.handleSourceZip(w, req)
		if w.Code != 202 {
			t.Fatalf("zip drop status = %d: %s", w.Code, w.Body.String())
		}
		return awaitIngestJobT(t, s)
	}
	info := post()
	if !strings.HasSuffix(info.Folder, "demo-warm") {
		t.Fatalf("folder = %s, want the -warm folder", info.Folder)
	}
	// A second drop of the same project lands in the SAME folder.
	info2 := post()
	if info2.Folder != info.Folder {
		t.Fatalf("second drop moved: %s vs %s", info2.Folder, info.Folder)
	}
	// Only the warm folder remains under sources/.
	entries, err := os.ReadDir(s.store.SourcesRoot())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("sources root holds %v, want just the warm folder", names)
	}
}

// zipWriter builds an in-memory zip for the drop test.
type zipWriter struct {
	t   *testing.T
	buf *strings.Builder
	zw  *zip.Writer
	bw  *bytes.Buffer
}

func (z *zipWriter) add(name, content string) {
	z.t.Helper()
	if z.zw == nil {
		z.bw = &bytes.Buffer{}
		z.zw = zip.NewWriter(z.bw)
	}
	w, err := z.zw.Create(name)
	if err != nil {
		z.t.Fatal(err)
	}
	if _, err := w.Write([]byte(content)); err != nil {
		z.t.Fatal(err)
	}
}

func (z *zipWriter) close() string {
	z.t.Helper()
	if err := z.zw.Close(); err != nil {
		z.t.Fatal(err)
	}
	return z.bw.String()
}
