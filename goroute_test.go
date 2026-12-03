package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// The fake Go world: a stub `go` executable that delegates to the
// real toolchain, forcing GOOS=windows/GOARCH=amd64 on build so
// verifyExe checks a genuine Windows PE — the same discipline as
// the fake Flutter world, one route over.

func TestGoRouteBuildsAndVerifies(t *testing.T) {
	realGo := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(realGo); err != nil {
		t.Skip("no real go toolchain for the stub to delegate to")
	}
	root := t.TempDir()
	proj := filepath.Join(root, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":  "module example.com/housetool\n\ngo 1.24\n",
		"main.go": "package main\n\nfunc main() { println(\"house tool\") }\n",
		"VERSION": "1.4.2\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(proj, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(root, "gobin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeStub(t, filepath.Join(bin, "go"), "#!/bin/sh\nif [ \"$1\" = \"build\" ]; then\n  GOOS=windows GOARCH=amd64 exec \""+realGo+"\" \"$@\"\nfi\nexec \""+realGo+"\" \"$@\"\n")

	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.GoPath = filepath.Join(bin, "go")
	out := filepath.Join(root, "out")
	profile := Profile{
		ID: "go1", Name: "House Tool", ProjectType: "go",
		SourceMode: SourceLocal, LocalFolder: proj, OutputFolder: out,
	}
	store.Profiles = []Profile{profile}
	mgr := NewBuildManager(store)
	run, err := mgr.Start(BuildRequest{ProfileID: profile.ID})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(180 * time.Second):
		t.Fatal("go build timed out")
	}
	rec := run.Record
	if rec == nil {
		t.Fatal("build produced no record")
	}
	if rec.Status != BuildSucceeded {
		t.Fatalf("go build failed at %s: %s", rec.FailedStep, rec.Error)
	}
	if rec.VersionName != "1.4.2" {
		t.Fatalf("version = %q, want 1.4.2 (from the VERSION file)", rec.VersionName)
	}
	if len(rec.APKs) != 1 || rec.APKs[0].ABI != "windows" {
		t.Fatalf("artifacts = %+v, want one windows exe", rec.APKs)
	}
	if _, err := os.Stat(filepath.Join(out, "HouseTool.exe")); err != nil {
		t.Fatalf("exe not in the output folder: %v", err)
	}
	if rec.APKs[0].SHA256 == "" {
		t.Fatal("verify step recorded no SHA-256 for the exe")
	}
}

func TestDetectGoProject(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/thing/v2\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	foundRoot, name, ok := detectGoProject(root)
	if !ok {
		t.Fatal("go.mod project not detected")
	}
	if name != "thing" || foundRoot != root {
		t.Fatalf("root=%q name=%q, want the project at its own root named thing (the /v2 suffix is dropped)", foundRoot, name)
	}
}

func TestGoProfileValidatesBare(t *testing.T) {
	p := Profile{Name: "x", ProjectType: "go", SourceMode: SourceLocal, LocalFolder: "/tmp/x", OutputFolder: "/tmp/out"}
	if msg := p.Validate(); msg != "" {
		t.Fatalf("bare go profile should validate, got: %s", msg)
	}
}

func TestVerifyExeRejectsNonPE(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notanexe.exe")
	if err := os.WriteFile(path, []byte("just text"), 0o644); err != nil {
		t.Fatal(err)
	}
	if info, hash := verifyExe(path, "1.0.0"); info.Problem == "" || hash != "" {
		t.Fatalf("a text file must not verify as a Windows exe: %+v hash=%q", info, hash)
	}
	if got := goExeBase("My Cool App"); got != "MyCoolApp" {
		t.Fatalf("goExeBase = %q, want MyCoolApp", got)
	}
	if v := goProjectVersion(t.TempDir()); v != "dev" {
		t.Fatalf("versionless project = %q, want dev", v)
	}
}
