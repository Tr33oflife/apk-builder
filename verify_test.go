package main

// Parser tests against real tool output captured from the TavV
// 2.25.0 (1219) APK with the SDK's own aapt2/apksigner on 2026-11-05.

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Real first line of `aapt2 dump badging` for that APK.
const realBadgingLine = "package: name='com.t4v3rn.tavv' versionCode='1219' versionName='2.25.0' platformBuildVersionName='16' platformBuildVersionCode='36' compileSdkVersion='36' compileSdkVersionCodename='16'"

// Real signer line of `apksigner verify --print-certs` for that APK.
const realCertLine = "Signer #1 certificate SHA-256 digest: 4716fabc9c8bb7712b467844806587e95085cfa6415fd47cd0aeb26ea56217b8"

func TestParseBadgingRealOutput(t *testing.T) {
	pkg, code, name, err := ParseBadging(realBadgingLine)
	if err != nil {
		t.Fatal(err)
	}
	if pkg != "com.t4v3rn.tavv" || code != 1219 || name != "2.25.0" {
		t.Fatalf("got %q %d %q", pkg, code, name)
	}
	if _, _, _, err := ParseBadging("no package here"); err == nil {
		t.Fatal("expected an error for junk output")
	}
}

func TestParseSignerCertRealOutput(t *testing.T) {
	cert, err := ParseSignerCert(realCertLine)
	if err != nil {
		t.Fatal(err)
	}
	want := "4716fabc9c8bb7712b467844806587e95085cfa6415fd47cd0aeb26ea56217b8"
	if cert != want {
		t.Fatalf("got %q want %q", cert, want)
	}
	// Colon-separated formatting must normalise to the same value.
	colon := "Signer #1 certificate SHA-256 digest: 47:16:fa:bc:9c:8b:b7:71:2b:46:78:44:80:65:87:e9:50:85:cf:a6:41:5f:d4:7c:d0:ae:b2:6e:a5:62:17:b8"
	cert2, err := ParseSignerCert(colon)
	if err != nil || cert2 != want {
		t.Fatalf("colon form: got %q err %v", cert2, err)
	}
	if _, err := ParseSignerCert("nothing here"); err == nil {
		t.Fatal("expected an error for junk output")
	}
}

func TestVersionCodeForUsesFlutterSplitCodes(t *testing.T) {
	p := &Profile{}
	if got := p.VersionCodeFor("armeabi-v7a", 225); got != 1225 {
		t.Fatalf("v7a = %d, want 1225 (1*1000 + 225)", got)
	}
	if got := p.VersionCodeFor("arm64-v8a", 225); got != 2225 {
		t.Fatalf("arm64 = %d, want 2225 (2*1000 + 225)", got)
	}
	// The profile field is an EXTRA shift only (the pre-0.1.16 model
	// added it to the bare build number and named good APKs wrong).
	p.VersionOffsets = map[string]int{"armeabi-v7a": 5}
	if got := p.VersionCodeFor("armeabi-v7a", 225); got != 1230 {
		t.Fatalf("v7a with extra 5 = %d, want 1230", got)
	}
}

func TestSignerInvocationPrefersJar(t *testing.T) {
	dir := t.TempDir()
	jar := filepath.Join(dir, "lib", "apksigner.jar")
	if err := os.MkdirAll(filepath.Dir(jar), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jar, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "apksigner")
	tail := []string{"verify", "--print-certs", "a.apk"}
	name, args := signerInvocationFor("/jdk/bin/java", jar, exe, dir, tail)
	if name != "/jdk/bin/java" || len(args) < 2 || args[0] != "-jar" || args[1] != jar {
		t.Fatalf("jar route: %s %v", name, args)
	}
	// No jar, native present -> direct.
	os.Remove(jar)
	os.WriteFile(exe, []byte("x"), 0o755)
	name, _ = signerInvocationFor("/jdk/bin/java", jar, exe, dir, tail)
	if name != exe {
		t.Fatalf("exe route: %s", name)
	}
	// Only the .bat -> cmd /c.
	os.Remove(exe)
	os.WriteFile(filepath.Join(dir, "apksigner.bat"), []byte("x"), 0o644)
	name, args = signerInvocationFor("", jar, exe, dir, tail)
	if name != "cmd" || len(args) < 2 || args[0] != "/c" {
		t.Fatalf("bat route: %s %v", name, args)
	}
}

// TestVerifyRealTavVAPK runs VerifyAPK against a real signed TavV
// APK and the real SDK when they are present (this VM carries
// both); it skips cleanly anywhere else. This is the regression the
// v0.1.15 empty apksigner error demanded.
func TestVerifyRealTavVAPK(t *testing.T) {
	apk := os.ExpandEnv("$HOME/workspace/your_files/TavV-2.25.0-v6-armeabi-v7a.apk")
	sdk := os.ExpandEnv("$HOME/workspace/android-toolchain/sdk")
	java := os.ExpandEnv("$HOME/workspace/android-toolchain/jdk17/bin/java")
	if !fileExists(apk) || !dirExists(filepath.Join(sdk, "build-tools")) || !fileExists(java) {
		t.Skip("real fixtures not present on this machine")
	}
	tools := Tools{Java: java, BuildTools: filepath.Join(sdk, "build-tools", "36.1.0"), SDKRoot: sdk}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	info := VerifyAPK(ctx, tools, apk, "armeabi-v7a", 0, "4716fabc9c8bb7712b467844806587e95085cfa6415fd47cd0aeb26ea56217b8")
	if info.Problem != "" {
		t.Fatalf("real APK failed verification: %s", info.Problem)
	}
	if info.Package != "com.t4v3rn.tavv" || !info.SignerMatch || info.VersionCode <= 0 {
		t.Fatalf("unexpected identity: %+v", info)
	}
	t.Logf("verified %s: code %d, signer %.12s…", info.File, info.VersionCode, info.SignerSHA256)
}
