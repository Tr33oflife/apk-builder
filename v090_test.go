package main

// v0.9.0 — the Windows build route ("flutter-win"): a Flutter
// project built for Windows desktop with the separate, pinned
// Flutter 3.47.1 SDK. The end-to-end test drives the whole
// pipeline against a stub flutter whose `build windows`
// fabricates a Release tree holding a REAL Windows PE (compiled
// with the real Go toolchain), so the route's exe verification
// checks a genuine x64 binary, and verifies the packaged
// bundle zip lands in the output folder with the kit's name.

import (
	"archive/zip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// buildPEFixture compiles a tiny real Windows PE for the stub
// bundle to carry.
func buildPEFixture(t *testing.T, dir string) string {
	t.Helper()
	realGo := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(realGo); err != nil {
		t.Skip("no real go toolchain for the PE fixture")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module pefixture\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "tavv.exe")
	cmd := exec.Command(realGo, "build", "-o", out, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compiling the PE fixture: %v\n%s", err, b)
	}
	return out
}

func TestWinRouteBuildsAndPackages(t *testing.T) {
	root := t.TempDir()
	pePath := buildPEFixture(t, filepath.Join(root, "pe"))

	// Fixture project: pubspec + windows/ + the engine script.
	proj := filepath.Join(root, "proj")
	if err := os.MkdirAll(filepath.Join(proj, "windows", "tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "pubspec.yaml"), []byte("name: tavv\ndescription: fixture\nversion: 2.26.0+7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "windows", "tool", "install-patched-engine.ps1"), []byte("# fixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Stub Windows Flutter: answers the version probe at the
	// pinned version and fabricates the Release tree on build.
	bin := filepath.Join(root, "winflutter")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(root, "calls.log")
	stub := "#!/bin/sh\n" +
		"echo \"$@\" >> \"" + calls + "\"\n" +
		"case \"$1\" in\n" +
		"  --version) echo \"Flutter 3.47.1 - channel stable\";;\n" +
		"  build)\n" +
		"    rel=\"build/windows/x64/runner/Release\"\n" +
		"    mkdir -p \"$rel\"\n" +
		"    cp \"" + pePath + "\" \"$rel/tavv.exe\"\n" +
		"    head -c 2097152 /dev/urandom > \"$rel/flutter_windows.dll\"\n" +
		"    ;;\n" +
		"esac\n" +
		"exit 0\n"
	writeStub(t, filepath.Join(bin, "flutter"), stub)

	// The machine seams: VC tools present; the engine script
	// "runs" without PowerShell.
	oldVC, oldEngine := vcToolsLookup, winEngineScriptRunner
	vcToolsLookup = func(env []string) (string, bool) { return `C:\VS`, true }
	winEngineScriptRunner = func(ctx context.Context, run *BuildRun, redactor *Redactor, env []string, wf, script string) error {
		return nil
	}
	defer func() { vcToolsLookup, winEngineScriptRunner = oldVC, oldEngine }()

	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.WinFlutterPath = filepath.Join(bin, "flutter")
	out := filepath.Join(root, "out")
	profile := Profile{
		ID: "win1", Name: "TavV Windows", ProjectType: "flutter-win",
		SourceMode: SourceLocal, LocalFolder: proj, OutputFolder: out,
		DartDefines:   map[string]string{"SUPPORTER_MODE": "unlocked"},
		WinExeName:    "tavv.exe",
		WinBundleName: "TavV",
	}
	store.Profiles = []Profile{profile}
	mgr := NewBuildManager(store)
	run, err := mgr.Start(BuildRequest{ProfileID: profile.ID})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(120 * time.Second):
		t.Fatal("windows build timed out")
	}
	rec := run.Record
	if rec == nil {
		t.Fatal("build produced no record")
	}
	if rec.Status != BuildSucceeded {
		t.Fatalf("windows build failed at %s: %s", rec.FailedStep, rec.Error)
	}
	if rec.VersionName != "2.26.0" {
		t.Fatalf("version = %q, want 2.26.0 (from pubspec)", rec.VersionName)
	}
	if len(rec.APKs) != 1 {
		t.Fatalf("artifacts = %+v, want the single bundle zip", rec.APKs)
	}
	art := rec.APKs[0]
	if art.File != "TavV-2.26.0-7-windows-x64.zip" || art.ABI != "windows-x64" || art.VersionCode != 7 {
		t.Fatalf("artifact = %+v, want the kit-named bundle zip", art)
	}
	if art.Problem != "" || art.SHA256 == "" {
		t.Fatalf("bundle verification incomplete: %+v", art)
	}
	// The zip itself: the exe sits at its root.
	zr, err := zip.OpenReader(filepath.Join(out, art.File))
	if err != nil {
		t.Fatalf("bundle zip does not open: %v", err)
	}
	defer zr.Close()
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	if !names["tavv.exe"] || !names["flutter_windows.dll"] {
		t.Fatalf("bundle zip contents = %v, want tavv.exe + flutter_windows.dll at the root", names)
	}
	// The pipeline ran the kit's sequence with the profile's
	// dart-define on the build line.
	callsBody, _ := os.ReadFile(calls)
	for _, want := range []string{"config --enable-windows-desktop", "pub get --enforce-lockfile --no-example", "precache --windows", "build windows --release --dart-define=SUPPORTER_MODE=unlocked"} {
		if !strings.Contains(string(callsBody), want) {
			t.Errorf("stub flutter never saw %q; calls:\n%s", want, callsBody)
		}
	}
	// Signing was a narrated skip, never a credential path.
	for _, st := range rec.Steps {
		if st.Name == "Signing" && st.Status != "ok" {
			t.Errorf("signing step status = %q, want ok (unsigned narration)", st.Status)
		}
	}
}

func TestWinHealthVersionPin(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	if err := os.MkdirAll(filepath.Join(proj, "windows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "pubspec.yaml"), []byte("name: tavv\nversion: 2.26.0+7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeStub(t, filepath.Join(bin, "flutter"), "#!/bin/sh\necho \"Flutter 3.47.9 - channel stable\"\nexit 0\n")
	writeStub(t, filepath.Join(bin, "flutter-good"), "#!/bin/sh\necho \"Flutter 3.47.1 - channel stable\"\nexit 0\n")

	oldVC := vcToolsLookup
	defer func() { vcToolsLookup = oldVC }()
	vcToolsLookup = func(env []string) (string, bool) { return "", false }

	profile := Profile{ID: "win1", Name: "TavV Windows", ProjectType: "flutter-win",
		SourceMode: SourceLocal, LocalFolder: proj, OutputFolder: filepath.Join(root, "out")}
	find := func(rep HealthReport, id string) HealthCheck {
		for _, c := range rep.Checks {
			if c.ID == id {
				return c
			}
		}
		return HealthCheck{}
	}

	// Wrong SDK version: the pin is a hard FAIL naming the reason.
	rep := RunHealth(context.Background(), Settings{WinFlutterPath: filepath.Join(bin, "flutter")}, &profile)
	if c := find(rep, "winflutter"); c.Status != CheckFail || !strings.Contains(c.Detail, "pinned") {
		t.Errorf("wrong-version winflutter check = %+v, want FAIL naming the pin", c)
	}
	if c := find(rep, "vctools"); c.Status != CheckFail {
		t.Errorf("missing VC tools check = %+v, want FAIL", c)
	}

	// Right version + tools present: both green.
	vcToolsLookup = func(env []string) (string, bool) { return `D:\VSBuildTools`, true }
	rep = RunHealth(context.Background(), Settings{WinFlutterPath: filepath.Join(bin, "flutter-good")}, &profile)
	if c := find(rep, "winflutter"); c.Status != CheckOK {
		t.Errorf("pinned-version winflutter check = %+v, want OK", c)
	}
	if c := find(rep, "vctools"); c.Status != CheckOK {
		t.Errorf("present VC tools check = %+v, want OK", c)
	}
	// And the Android toolchain checks stay out of this route.
	if c := find(rep, "flutter"); c.Label != "" {
		t.Errorf("android flutter check leaked into the windows route: %+v", c)
	}
	if c := find(rep, "keystore"); c.Status != CheckOK {
		t.Errorf("signing check = %+v, want OK (unsigned ruling)", c)
	}
}

func TestWinProfileValidatesBare(t *testing.T) {
	p := Profile{Name: "x", ProjectType: "flutter-win", SourceMode: SourceLocal, LocalFolder: "/tmp/x", OutputFolder: "/tmp/out"}
	if p.Type() != "flutter-win" {
		t.Fatalf("Type() = %q, want flutter-win", p.Type())
	}
	if msg := p.Validate(); msg != "" {
		t.Fatalf("bare windows profile should validate (no ABIs, no signing), got: %s", msg)
	}
}

func TestWinBundleZipName(t *testing.T) {
	if got := winBundleZipName("TavV", "2.26.0", 1259); got != "TavV-2.26.0-1259-windows-x64.zip" {
		t.Fatalf("zip name = %q", got)
	}
	if got := winBundleZipName("", "1.0.0", 3); got != "App-1.0.0-3-windows-x64.zip" {
		t.Fatalf("blank bundle name zip = %q", got)
	}
}

// TestPublishAttachesToExistingRelease: a tag that already has
// a release (the version's APK release) takes the Windows
// bundle onto the SAME release — no create; an asset already
// there at the same size is left alone; a stale same-name
// asset is deleted and replaced.
func TestPublishAttachesToExistingRelease(t *testing.T) {
	dir := t.TempDir()
	apkPath := filepath.Join(dir, "Fake-1.2.3-1045-armeabi-v7a.apk")
	apkBytes := []byte("dummy apk bytes")
	if err := os.WriteFile(apkPath, apkBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	bundlePath := filepath.Join(dir, "TavV-1.2.3-1045-windows-x64.zip")
	bundleBytes := []byte("bundle zip bytes, longer than the stale one")
	if err := os.WriteFile(bundlePath, bundleBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	var srv *httptest.Server
	created := false
	deletedAsset := int64(0)
	uploaded := map[string]int64{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/r/releases/tags/v1.2.3-1045", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":9,"html_url":%q,"upload_url":%q,"assets":[{"id":55,"name":"Fake-1.2.3-1045-armeabi-v7a.apk","size":%d},{"id":56,"name":"TavV-1.2.3-1045-windows-x64.zip","size":3}]}`,
			srv.URL+"/rel9", srv.URL+"/uploads{?name,label}", len(apkBytes))
	})
	mux.HandleFunc("POST /repos/o/r/releases", func(w http.ResponseWriter, r *http.Request) {
		created = true
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("DELETE /repos/o/r/releases/assets/56", func(w http.ResponseWriter, r *http.Request) {
		deletedAsset = 56
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /uploads", func(w http.ResponseWriter, r *http.Request) {
		uploaded[r.URL.Query().Get("name")] = r.ContentLength
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{}`)
	})
	mux.HandleFunc("GET /repos/o/r/releases/9", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":9,"html_url":%q,"assets":[{"id":55,"name":"Fake-1.2.3-1045-armeabi-v7a.apk","size":%d},{"id":57,"name":"TavV-1.2.3-1045-windows-x64.zip","size":%d}]}`,
			srv.URL+"/rel9", len(apkBytes), uploaded["TavV-1.2.3-1045-windows-x64.zip"])
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	oldAPI, oldUp := GitHubAPIBase, GitHubUploadsBase
	GitHubAPIBase, GitHubUploadsBase = srv.URL, srv.URL
	defer func() { GitHubAPIBase, GitHubUploadsBase = oldAPI, oldUp }()

	profile := Profile{Name: "TavV", ProjectType: "flutter-win", PublishRepo: "o/r"}
	record := BuildRecord{
		Status:      BuildSucceeded,
		VersionName: "1.2.3",
		APKs: []APKInfo{
			{File: "Fake-1.2.3-1045-armeabi-v7a.apk", Path: apkPath, VersionCode: 1045, SizeBytes: int64(len(apkBytes))},
			{File: "TavV-1.2.3-1045-windows-x64.zip", Path: bundlePath, VersionCode: 1045, SizeBytes: int64(len(bundleBytes)), ABI: "windows-x64"},
		},
	}
	result, err := PublishBuild(context.Background(), profile, record, "test-token", "")
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("publish created a release even though the tag already had one")
	}
	if deletedAsset != 56 {
		t.Fatalf("stale bundle asset deleted = %d, want 56", deletedAsset)
	}
	if _, ok := uploaded["Fake-1.2.3-1045-armeabi-v7a.apk"]; ok {
		t.Fatal("the APK was re-uploaded even though it was already on the release at the same size")
	}
	if uploaded["TavV-1.2.3-1045-windows-x64.zip"] != int64(len(bundleBytes)) {
		t.Fatalf("uploaded = %v, want the bundle uploaded once at full size", uploaded)
	}
	if len(result.Uploaded) != 2 || result.ReleaseURL != srv.URL+"/rel9" {
		t.Fatalf("result = %+v, want both assets counted on the existing release", result)
	}
}

// TestWinWatchNeverParksForPassword: a watched build naming
// the Windows profile must flow straight to a build — the
// route has no signing, so NEEDS PASSWORD parking or a
// "signed" receipt would both be wrong.
func TestWinWatchNeverParksForPassword(t *testing.T) {
	win := Profile{Name: "TavV Windows", ProjectType: "flutter-win"}
	if needsPassword(win) {
		t.Error("windows profile must never need a signing password")
	}
	if profileSigns(win) {
		t.Error("windows builds ship unsigned — profileSigns must be false")
	}
	flutter := Profile{Name: "TavV", ProjectType: "flutter", KeystorePath: "/x.jks"}
	if !needsPassword(flutter) || !profileSigns(flutter) {
		t.Error("flutter keystore profile must still park for its password and record as signed")
	}
}

// TestToolInstallAdmitsRouteTools guards the install handler's
// tool list — including "go", which runInstall always supported
// but the handler rejected (the health panel's Download Go
// button has silently 400'd since v0.3.0). With an install
// already running, admitted tools answer 409; only a bogus
// tool answers 400.
func TestToolInstallAdmitsRouteTools(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, install: &installState{}}
	s.install.mu.Lock()
	s.install.Running = true
	s.install.mu.Unlock()
	for tool, want := range map[string]int{
		"flutter": http.StatusConflict, "java": http.StatusConflict, "go": http.StatusConflict,
		"flutter-win": http.StatusConflict, "vs": http.StatusConflict,
		"bogus": http.StatusBadRequest,
	} {
		req := httptest.NewRequest("POST", "/api/tools/install", strings.NewReader(`{"tool":"`+tool+`"}`))
		rec := httptest.NewRecorder()
		s.handleToolInstallStart(rec, req)
		if rec.Code != want {
			t.Errorf("tool %q: status = %d, want %d", tool, rec.Code, want)
		}
	}
}

// TestSeedTavVWindowsInstallsAndSticks mirrors the House Remote
// seed contract: lands once behind its flag, carries the right
// shape, and a deletion is not resurrected.
func TestSeedTavVWindowsInstallsAndSticks(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seedTavVWindowsProfile(store)
	if len(store.Profiles) != 1 {
		t.Fatalf("profiles = %d after seed, want 1", len(store.Profiles))
	}
	p := store.Profiles[0]
	if p.Name != "TavV Windows" || p.Type() != "flutter-win" {
		t.Errorf("seeded profile = %q type %q", p.Name, p.Type())
	}
	if p.RepoURL != "https://github.com/Tr33oflife/plezy-fork.git" || p.DefaultBranch != "tavv-working" {
		t.Errorf("seeded source = %q @ %q", p.RepoURL, p.DefaultBranch)
	}
	if p.PublishRepo != "Tr33oflife/tavv-releases" || p.WinExeName != "tavv.exe" || p.WinBundleName != "TavV" {
		t.Errorf("seeded publish/bundle = %q / %q / %q", p.PublishRepo, p.WinExeName, p.WinBundleName)
	}
	if msg := p.Validate(); msg != "" {
		t.Errorf("seeded profile does not validate: %s", msg)
	}
	if !store.Settings.TavVWinSeeded {
		t.Error("seed flag not set after seeding")
	}
	store.Profiles = nil
	seedTavVWindowsProfile(store)
	if len(store.Profiles) != 0 {
		t.Errorf("deleted TavV Windows profile resurrected: %d profiles", len(store.Profiles))
	}
}

// TestWindowsRouteUIWiringV090: the wizard, editor, settings
// and health surfaces all carry the route's controls.
func TestWindowsRouteUIWiringV090(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, js := string(htmlBytes), string(jsBytes)
	for _, want := range []string{
		`value="flutter-win"`, `id="p-win-exe"`, `id="p-win-bundle"`,
		`id="s2-win-hint"`, `id="s2-win-fields"`, `id="s2-win-exe"`, `id="s2-win-bundle"`,
		`id="s2-signing"`, `id="s-winflutter"`, `abi-only`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html missing %q", want)
		}
	}
	for _, want := range []string{
		`wiz.projectType === "flutter-win"`,
		`$("s2-signing").hidden = isWin`,
		`startToolInstall("flutter-win", "", btn)`,
		`startToolInstall("vs", "", btn)`,
		`winFlutterPath: $("s-winflutter").value.trim()`,
		`winExeName: $("s2-win-exe").value.trim()`,
		`["gradle", "go", "flutter-win"].includes(p.projectType)`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing %q", want)
		}
	}
}
