package main

// Simulated end-to-end build test. The pipeline runs for real — a
// real git clone of a local repo, real step ordering, real signing
// file setup and cleanup, real naming, real log file — but the
// toolchain binaries are stubs: a flutter that "builds" by writing a
// dummy APK (and, like a leaky tool, echoing key.properties so the
// redaction proof has something to catch), a java that reports 21,
// and aapt2/apksigner stubs emitting output captured from a real APK.
// The parsers those stubs feed are separately tested against the
// genuine tool output (verify_test.go).
//
// Skipped on Windows: the stubs are POSIX shell scripts. The shipped
// Windows build gets its live proof on the owner's PC.

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	plantedStorePW = "planted-store-pw-123"
	plantedKeyPW   = "planted-key-pw-456"
	fakeSigner     = "4716fabc9c8bb7712b467844806587e95085cfa6415fd47cd0aeb26ea56217b8"
)

func writeStub(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// setupFakeWorld builds the stub toolchain and source repo, returning
// the store (with settings + profile) and the profile.
func setupFakeWorld(t *testing.T, testCommand string) (*Store, Profile) {
	t.Helper()
	root := t.TempDir()

	// --- source repo -------------------------------------------------
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(filepath.Join(src, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "android", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"pubspec.yaml":                "name: fake\nversion: 1.2.3+45\n",
		"scripts/codegen.sh":          "#!/bin/sh\necho codegen-ran\n",
		"android/app/placeholder.txt": "x",
		"android/placeholder.txt":     "x",
		".gitignore":                  "/build/\n.dart_tool/\n.flutter-plugins-dependencies\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	git := func(args ...string) {
		cmd := exec.Command(gitPath, args...)
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-b", "main")
	git("add", "-A")
	git("-c", "user.email=test@example.invalid", "-c", "user.name=Test", "commit", "-m", "init")

	// --- stub toolchain ----------------------------------------------
	bin := filepath.Join(root, "flutterbin")
	writeStub(t, filepath.Join(bin, "flutter"), `#!/bin/sh
case "$1" in
  --version) echo "Flutter 3.47.9 - channel stable"; exit 0;;
  doctor) echo "[✓] Fake doctor"; exit 0;;
  pub)
    mkdir -p .dart_tool
    printf '%s' '{"plugins":{"android":[],"ios":[]},"dependencyGraph":[],"version":"3.47.9"}' > .flutter-plugins-dependencies
    printf '%s' '{"packages":[{"name":"fake","rootUri":"../"}]}' > .dart_tool/package_config.json
    echo "pub get ok"; exit 0;;
  test) echo "tests ok"; exit 0;;
  build)
    mkdir -p build/app/outputs/flutter-apk
    prev=""
    for a in "$@"; do
      if [ "$prev" = "--target-platform" ]; then
        case "$a" in
          android-arm) abi="armeabi-v7a";;
          android-arm64) abi="arm64-v8a";;
          android-x64) abi="x86_64";;
          *) abi="unknown";;
        esac
        echo "dummy apk bytes" > "build/app/outputs/flutter-apk/app-$abi-release.apk"
        echo "built $abi"
      fi
      prev="$a"
    done
    cat android/key.properties
    exit 0;;
esac
exit 0
`)
	javaHome := filepath.Join(root, "jdk")
	writeStub(t, filepath.Join(javaHome, "bin", "java"), "#!/bin/sh\necho 'openjdk version \"21.0.5\" 2024-10-15' >&2\nexit 0\n")
	sdk := filepath.Join(root, "sdk")
	writeStub(t, filepath.Join(sdk, "build-tools", "36.1.0", "aapt2"),
		"#!/bin/sh\nfor last; do :; done\ncode=1045\nabi='armeabi-v7a'\ncase \"$last\" in *arm64*) code=2045; abi='arm64-v8a';; *x86_64*) code=4045; abi='x86_64';; esac\necho \"package: name='com.example.fake' versionCode='$code' versionName='1.2.3' compileSdkVersion='36'\"\necho \"native-code: '$abi'\"\nexit 0\n")
	writeStub(t, filepath.Join(sdk, "build-tools", "36.1.0", "apksigner"),
		"#!/bin/sh\necho \"Signer #1 certificate SHA-256 digest: "+fakeSigner+"\"\nexit 0\n")

	writeStub(t, filepath.Join(sdk, "platform-tools", "adb"),
		"#!/bin/sh\necho \"$@\" >> \"$ADB_LOG\"\ncase \"$1\" in\n  connect) echo \"connected to $2\";;\n  -s) echo \"Performing Streamed Install\"; echo \"Success\";;\nesac\nexit 0\n")

	keystore := filepath.Join(root, "fake.jks")
	if err := os.WriteFile(keystore, []byte("not a real keystore"), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := LoadStore(filepath.Join(root, "data"))
	if err != nil {
		t.Fatal(err)
	}
	store.Settings = Settings{
		GitPath:     gitPath,
		FlutterPath: filepath.Join(bin, "flutter"),
		JavaHome:    javaHome,
		AndroidSDK:  sdk,
	}
	profile := Profile{
		ID:              "fake1",
		Name:            "Fake",
		RepoURL:         src,
		DefaultBranch:   "main",
		WorkFolder:      filepath.Join(root, "work"),
		OutputFolder:    filepath.Join(root, "out"),
		ExpectedFlutter: "3.47.9",
		CodegenCommand:  "bash scripts/codegen.sh",
		TestCommand:     testCommand,
		ABIs:            []string{"armeabi-v7a"},
		VersionOffsets:  map[string]int{},
		KeystorePath:    keystore,
		KeyAlias:        "fakealias",
		ExpectedSigner:  fakeSigner,
	}
	store.Profiles = []Profile{profile}
	return store, profile
}

// runBuild starts a build and waits for it to finish.
func runBuild(t *testing.T, store *Store, profile Profile) *BuildRecord {
	t.Helper()
	mgr := NewBuildManager(store)
	run, err := mgr.Start(BuildRequest{
		ProfileID:     profile.ID,
		StorePassword: plantedStorePW,
		KeyPassword:   plantedKeyPW,
	})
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

func TestSimulatedBuildEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stubs are POSIX shell scripts")
	}
	store, profile := setupFakeWorld(t, "flutter test")
	record := runBuild(t, store, profile)

	if record.Status != BuildSucceeded {
		t.Fatalf("status = %s, failed step %q, error %q", record.Status, record.FailedStep, record.Error)
	}
	apkPath := filepath.Join(profile.OutputFolder, "Fake-1.2.3-1045-armeabi-v7a.apk")
	if !fileExists(apkPath) {
		t.Fatalf("expected APK at %s", apkPath)
	}
	if len(record.APKs) != 1 || record.APKs[0].VersionCode != 1045 || !record.APKs[0].SignerMatch {
		t.Fatalf("verification record wrong: %+v", record.APKs)
	}
	// Signing files must be gone from the clone.
	if fileExists(filepath.Join(profile.WorkFolder, "android", "key.properties")) {
		t.Fatal("key.properties was left in the clone")
	}
	if fileExists(filepath.Join(profile.WorkFolder, "android", "app", "upload-keystore.jks")) {
		t.Fatal("the keystore copy was left in the clone")
	}
	// The saved log must prove codegen ran and must NOT contain the
	// planted passwords (the stub flutter echoes key.properties).
	if record.LogFile == "" {
		t.Fatal("no log file recorded")
	}
	logBytes, err := os.ReadFile(record.LogFile)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "codegen-ran") {
		t.Fatal("log does not show the codegen step ran")
	}
	if strings.Contains(logText, plantedStorePW) || strings.Contains(logText, plantedKeyPW) {
		t.Fatal("log leaked a planted password — redaction failed")
	}
	// History was persisted.
	if len(store.History) != 1 {
		t.Fatalf("history has %d records, want 1", len(store.History))
	}
}

func TestSimulatedBuildFailsAtTests(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stubs are POSIX shell scripts")
	}
	store, profile := setupFakeWorld(t, "exit 3")
	record := runBuild(t, store, profile)

	if record.Status != BuildFailed {
		t.Fatalf("status = %s, want failed", record.Status)
	}
	if record.FailedStep != "Tests" {
		t.Fatalf("failed step = %q, want Tests", record.FailedStep)
	}
	// Signing never happened, so no signing files may exist.
	if fileExists(filepath.Join(profile.WorkFolder, "android", "key.properties")) {
		t.Fatal("key.properties exists even though signing never ran")
	}
}

func TestStepTimingRecorded(t *testing.T) {
	run := &BuildRun{Steps: []StepState{{Name: "A"}, {Name: "B"}}}
	run.setStep(0, "running")
	time.Sleep(25 * time.Millisecond)
	run.setStep(0, "ok")
	if run.Steps[0].DurationMs < 20 {
		t.Fatalf("duration = %dms, want >= 20", run.Steps[0].DurationMs)
	}
	// The snapshot reports live elapsed for a running step.
	run.setStep(1, "running")
	time.Sleep(15 * time.Millisecond)
	snap := run.Snapshot()
	steps, ok := snap["steps"].([]StepState)
	if !ok || len(steps) != 2 {
		t.Fatalf("snapshot steps wrong: %v", snap["steps"])
	}
	if steps[1].ElapsedMs < 10 {
		t.Fatalf("running step elapsed = %dms, want >= 10", steps[1].ElapsedMs)
	}
}

func TestGradleFailureSummary(t *testing.T) {
	lines := []string{
		"some output",
		"FAILURE: Build failed with an exception.",
		"",
		"* What went wrong:",
		"Execution failed for task ':app:prepareMpvFfmpegDevelopment'.",
		"> Failed to extract FFmpeg 8.0.1 headers",
		"",
		"* Try:",
		"> Run with --stacktrace option",
	}
	got := gradleFailureSummary(lines)
	if !strings.Contains(got, "prepareMpvFfmpegDevelopment") || !strings.Contains(got, "Failed to extract") {
		t.Fatalf("summary missing the cause: %q", got)
	}
	if strings.Contains(got, "--stacktrace") {
		t.Fatalf("summary ran past the Try section: %q", got)
	}
	if gradleFailureSummary([]string{"all good"}) != "" {
		t.Fatal("summary invented for a clean log")
	}
}
