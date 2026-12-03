package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// gradleProject writes a minimal fake Gradle project tree whose
// wrapper produces two split release APKs, AGP-shaped.
func gradleProject(t *testing.T, root string, recordArgs bool) string {
	t.Helper()
	src := filepath.Join(root, "houseremote")
	for _, d := range []string{"app/src/main", "gradle/wrapper"} {
		if err := os.MkdirAll(filepath.Join(src, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"settings.gradle":  "rootProject.name = 'houseremote'\n",
		"build.gradle":     "// root\n",
		"app/build.gradle": "// app module\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stub := "#!/bin/sh\n"
	if recordArgs {
		stub += "echo \"$@\" >> gradle-args.txt\n"
	}
	stub += `if [ "$1" = "--version" ]; then echo "Gradle 8.14.3"; exit 0; fi
mkdir -p app/build/outputs/apk/armeabiV7a/release app/build/outputs/apk/arm64V8a/release
echo "dummy" > app/build/outputs/apk/armeabiV7a/release/app-armeabi-v7a-release.apk
echo "dummy" > app/build/outputs/apk/arm64V8a/release/app-arm64-v8a-release.apk
echo "BUILD SUCCESSFUL"
exit 0
`
	writeStub(t, filepath.Join(src, "gradlew"), stub)
	return src
}

// The Gradle route end to end (v0.2.0): a project-signed native
// project builds through its own wrapper, both splits are
// collected with names/versions read from the APKs themselves,
// and verification (signer included) passes.
func TestGradleRouteBuildsAndVerifies(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stubs are POSIX shell scripts")
	}
	store, _ := setupFakeWorld(t, "")
	root := t.TempDir()
	src := gradleProject(t, root, false)
	profile := Profile{
		ID:             "gradle1",
		Name:           "HouseRemote",
		ProjectType:    "gradle",
		SourceMode:     "local",
		LocalFolder:    src,
		OutputFolder:   filepath.Join(root, "out"),
		ExpectedSigner: fakeSigner,
	}
	store.Profiles = append(store.Profiles, profile)
	record := runBuild(t, store, profile)
	if record.Status != BuildSucceeded {
		t.Fatalf("status = %s (%s: %s)", record.Status, record.FailedStep, record.Error)
	}
	if record.VersionName != "1.2.3" {
		t.Errorf("record version = %q, want 1.2.3 (read from the APK)", record.VersionName)
	}
	if len(record.APKs) != 2 {
		t.Fatalf("apks = %d, want 2", len(record.APKs))
	}
	names := map[string]int{}
	for _, a := range record.APKs {
		names[a.File] = a.VersionCode
		if !fileExists(filepath.Join(profile.OutputFolder, a.File)) {
			t.Errorf("collected APK missing: %s", a.File)
		}
		if !a.SignerMatch {
			t.Errorf("%s: signer did not match", a.File)
		}
	}
	if names["HouseRemote-1.2.3-1045-armeabi-v7a.apk"] != 1045 || names["HouseRemote-1.2.3-2045-arm64-v8a.apk"] != 2045 {
		t.Errorf("collected names/codes = %v", names)
	}
}

// With signing material on the profile, the route injects it
// through AGP's signing properties and removes the staged
// keystore copy afterwards.
func TestGradleRouteInjectedSigning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stubs are POSIX shell scripts")
	}
	store, flutterProfile := setupFakeWorld(t, "")
	root := t.TempDir()
	src := gradleProject(t, root, true)
	profile := Profile{
		ID:           "gradle2",
		Name:         "HouseRemote",
		ProjectType:  "gradle",
		SourceMode:   "local",
		LocalFolder:  src,
		OutputFolder: filepath.Join(root, "out"),
		KeystorePath: flutterProfile.KeystorePath, // the fake keystore
		KeyAlias:     "fakealias",
	}
	store.Profiles = append(store.Profiles, profile)
	record := runBuild(t, store, profile)
	if record.Status != BuildSucceeded {
		t.Fatalf("status = %s (%s: %s)", record.Status, record.FailedStep, record.Error)
	}
	b, err := os.ReadFile(filepath.Join(src, "gradle-args.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "android.injected.signing.store.file=") {
		t.Errorf("wrapper args carry no injected signing:\n%s", b)
	}
	if fileExists(filepath.Join(src, ".apkbuilder-signing.jks")) {
		t.Error("staged signing keystore was left in the project tree")
	}
}

// Detection: a Gradle tree dropped on the app is recognised as
// the gradle route, named from settings.gradle.
func TestDetectGradleProject(t *testing.T) {
	root := t.TempDir()
	src := gradleProject(t, root, false)
	info, err := detectProject(src)
	if err != nil {
		t.Fatal(err)
	}
	if info.Type != "gradle" || info.Name != "houseremote" {
		t.Errorf("info = %+v, want type gradle, name houseremote", info)
	}
}

func TestParseNativeCodesAndABILabel(t *testing.T) {
	badging := "package: name='x' versionCode='7' versionName='1.0'\nnative-code: 'armeabi-v7a' 'arm64-v8a'\n"
	codes := ParseNativeCodes(badging)
	if len(codes) != 2 || codes[0] != "armeabi-v7a" || codes[1] != "arm64-v8a" {
		t.Fatalf("codes = %v", codes)
	}
	if got := abiLabel(codes); got != "armeabi-v7a+arm64-v8a" {
		t.Errorf("multi label = %q", got)
	}
	if got := abiLabel(nil); got != "universal" {
		t.Errorf("empty label = %q", got)
	}
	if got := abiLabel([]string{"arm64-v8a"}); got != "arm64-v8a" {
		t.Errorf("single label = %q", got)
	}
}

// A gradle profile needs no ABIs and no signing material to be
// valid — the project decides both.
func TestGradleProfileValidatesBare(t *testing.T) {
	p := Profile{Name: "R", ProjectType: "gradle", SourceMode: "local", LocalFolder: "/x", OutputFolder: "/y"}
	if msg := p.Validate(); msg != "" {
		t.Errorf("validate = %q, want empty", msg)
	}
}

// The cache sweep removes build/<module>/kotlin folders and
// leaves everything else (warm outputs included) alone.
func TestSweepKotlinCaches(t *testing.T) {
	wf := t.TempDir()
	victim := filepath.Join(wf, "build", "background_downloader", "kotlin", "compileReleaseKotlin")
	keep := filepath.Join(wf, "build", "app", "outputs")
	for _, d := range []string{victim, keep} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if n := sweepKotlinCaches(wf); n != 1 {
		t.Fatalf("swept %d, want 1", n)
	}
	if dirExists(filepath.Join(wf, "build", "background_downloader", "kotlin")) {
		t.Error("kotlin cache folder survived the sweep")
	}
	if !dirExists(keep) {
		t.Error("sweep removed outputs it must keep")
	}
}
