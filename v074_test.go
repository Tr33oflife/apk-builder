package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// v0.7.4: the Dart AOT out-of-memory rescue. The owner's 1255
// build (2026-11-10) died 7m38s in: "zone.cc: error: Out of
// memory" from the Dart snapshot generator on BOTH ABIs at
// once, under a FAILURE for :app:compileFlutterBuildRelease.
// Both ABIs ride one flutter invocation (v0.1.17) and the
// project's gradle.properties allows 2 workers, so the two
// snapshotters run side by side next to the 4G Gradle daemon;
// on a PC whose commit limit is squeezed that is an allocation
// failure waiting for a big enough app. The build now detects
// the OOM pattern in its own log and retries once, one ABI at
// a time.

// setupOOMWorld mirrors setupFakeWorld with a flutter stub
// whose build step OOM-fails when asked for two target
// platforms at once and succeeds for one.
func setupOOMWorld(t *testing.T) (*Store, Profile) {
	t.Helper()
	root := t.TempDir()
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
		".gitignore":                  "/build/\n.dart_tool/\n",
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

	bin := filepath.Join(root, "flutterbin")
	writeStub(t, filepath.Join(bin, "flutter"), `#!/bin/sh
case "$1" in
  --version) echo "Flutter 3.47.9 - channel stable"; exit 0;;
  doctor) echo "[✓] Fake doctor"; exit 0;;
  pub) echo "pub get ok"; exit 0;;
  test) echo "tests ok"; exit 0;;
  build)
    count=0
    prev=""
    abis=""
    for a in "$@"; do
      if [ "$prev" = "--target-platform" ]; then
        count=$((count+1))
        case "$a" in
          android-arm) abis="$abis armeabi-v7a";;
          android-arm64) abis="$abis arm64-v8a";;
          android-x64) abis="$abis x86_64";;
        esac
      fi
      prev="$a"
    done
    if [ "$count" -gt 1 ]; then
      echo "../../../flutter/third_party/dart/runtime/vm/zone.cc: 95: error: Out of memory."
      echo "Dart snapshot generator failed with exit code -1073740791"
      echo "Target android_aot_release_android-arm failed: Exception: AOT snapshotter exited with code -1073740791"
      exit 1
    fi
    mkdir -p build/app/outputs/flutter-apk
    for abi in $abis; do
      echo "dummy apk bytes" > "build/app/outputs/flutter-apk/app-$abi-release.apk"
      echo "built $abi"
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
		"#!/bin/sh\nexit 0\n")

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
		ABIs:            []string{"armeabi-v7a", "arm64-v8a"},
		VersionOffsets:  map[string]int{},
		KeystorePath:    keystore,
		KeyAlias:        "fakealias",
		ExpectedSigner:  fakeSigner,
	}
	store.Profiles = []Profile{profile}
	if err := store.SaveProfiles(); err != nil {
		t.Fatal(err)
	}
	return store, profile
}

func TestBuildRecoversFromAOTOOM(t *testing.T) {
	store, profile := setupOOMWorld(t)
	mgr := NewBuildManager(store)
	rec := runBuildReq(t, mgr, BuildRequest{ProfileID: profile.ID, StorePassword: plantedStorePW, KeyPassword: plantedKeyPW})
	if rec.Status != BuildSucceeded {
		t.Fatalf("build status = %s, error = %q — the OOM retry did not rescue it", rec.Status, rec.Error)
	}
	if len(rec.APKs) != 2 {
		t.Fatalf("expected 2 APKs after the retry, got %d", len(rec.APKs))
	}
}

func TestTailContainsAnyV074(t *testing.T) {
	r := &BuildRun{}
	r.log("an ordinary line")
	r.log("zone.cc: 95: error: Out of memory.")
	if !r.tailContainsAny("Out of memory") {
		t.Error("OOM line not found in the tail")
	}
	if r.tailContainsAny("snapshotter exited") {
		t.Error("false positive on an absent needle")
	}
}

// The failure guide carries the memory entry, matched on the
// wording the build itself now puts in OOM failure records.
func TestOOMFailureGuideV074(t *testing.T) {
	js, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(js), "The compiler ran out of memory (Dart AOT snapshot)") {
		t.Error("FAILURE_GUIDES has no AOT memory entry")
	}
}
