package main

// Fast-resume linkage tests (v0.9.11), for the 2026-11-13
// failure: the checkpoint certified unchanged INPUTS while
// the generated plugin linkage on disk was stale, and the
// build ran --no-pub into unresolved io.sentry references.

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// linkageFixture builds a work folder whose package map names
// one Android plugin (sentry_flutter, in a fake pub-cache dir
// with an android/build.gradle) plus the project itself.
func linkageFixture(t *testing.T, linked bool) string {
	t.Helper()
	root := t.TempDir()
	wf := filepath.Join(root, "work")
	plugDir := filepath.Join(root, "cache", "sentry_flutter-9.0.0")
	writeFile(t, filepath.Join(plugDir, "android", "build.gradle"), "// plugin android side\n")
	plugURL := url.URL{Scheme: "file", Path: filepath.ToSlash(plugDir)}
	plugURI := plugURL.String()
	pc := fmt.Sprintf(`{"packages":[`+
		`{"name":"myapp","rootUri":"../"},`+
		`{"name":"sentry_flutter","rootUri":%q}`+
		`]}`, plugURI)
	writeFile(t, filepath.Join(wf, ".dart_tool", "package_config.json"), pc)
	android := "[]"
	if linked {
		android = `[{"name":"sentry_flutter","path":"x","dependencies":[]}]`
	}
	writeFile(t, filepath.Join(wf, ".flutter-plugins-dependencies"),
		`{"plugins":{"android":`+android+`,"ios":[]},"dependencyGraph":[],"version":"3.47.9"}`)
	return wf
}

func TestPluginLinkageOK(t *testing.T) {
	if ok, reason := pluginLinkageOK(linkageFixture(t, true)); !ok {
		t.Errorf("complete linkage should pass, got: %s", reason)
	}
	ok, reason := pluginLinkageOK(linkageFixture(t, false))
	if ok {
		t.Errorf("a plugin missing from the linkage must fail verification")
	}
	if !strings.Contains(reason, "sentry_flutter") {
		t.Errorf("the reason should name the unlinked plugin, got: %s", reason)
	}
	wf := linkageFixture(t, true)
	_ = os.Remove(filepath.Join(wf, ".flutter-plugins-dependencies"))
	if ok, _ := pluginLinkageOK(wf); ok {
		t.Errorf("a missing linkage file must fail verification")
	}
}

func TestCheckpointLinkageDrift(t *testing.T) {
	wf := linkageFixture(t, true)
	p := Profile{ID: "linkage-test"}
	fp := buildFingerprint(wf, p)
	if err := saveCheckpoint(p, wf, fp); err != nil {
		t.Fatal(err)
	}
	if !checkpointMatches(p, wf, fp) {
		t.Fatalf("a fresh checkpoint should match")
	}
	// Drift: the linkage file disappears after the save (a
	// clean, a re-stage) — the resume must no longer match.
	_ = os.Remove(filepath.Join(wf, ".flutter-plugins-dependencies"))
	if checkpointMatches(p, wf, fp) {
		t.Errorf("linkage drift after save must void the checkpoint")
	}
}

func TestFingerprintCoversAndroidTree(t *testing.T) {
	root := t.TempDir()
	wf := filepath.Join(root, "work")
	writeFile(t, filepath.Join(wf, "pubspec.yaml"), "name: myapp\n")
	writeFile(t, filepath.Join(wf, "android", "app", "build.gradle.kts"), "plugins {}\n")
	p := Profile{ID: "fp-test"}
	before := buildFingerprint(wf, p)
	writeFile(t, filepath.Join(wf, "android", "app", "build.gradle.kts"), "plugins { id(\"x\") }\n")
	after := buildFingerprint(wf, p)
	if before == after {
		t.Errorf("an android/app/build.gradle.kts change must change the fingerprint")
	}
}
