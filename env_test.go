package main

// Regression tests for the v0.1.4 live failure: Windows presents the
// path variable as "Path=", the old Env() searched case-sensitively
// for "PATH=", found nothing, and handed flutter.bat a PATH holding
// only the tool folders — System32 (and its WHERE helper) missing.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnvValueCaseInsensitive(t *testing.T) {
	env := []string{"Path=C:\\Windows\\System32;D:\\dev", "X=1"}
	if got := envValue(env, "PATH"); got != "C:\\Windows\\System32;D:\\dev" {
		t.Fatalf("envValue = %q", got)
	}
	if got := envValue(env, "path"); got != "C:\\Windows\\System32;D:\\dev" {
		t.Fatalf("envValue lowercase = %q", got)
	}
	if got := envValue(env, "MISSING"); got != "" {
		t.Fatalf("envValue missing = %q", got)
	}
}

func TestSetEnvReplacesAnyCasing(t *testing.T) {
	env := []string{"Path=/old", "X=1"}
	out := setEnv(env, "PATH", "/new")
	count := 0
	for _, e := range out {
		k, v, _ := strings.Cut(e, "=")
		if strings.EqualFold(k, "path") {
			count++
			if v != "/new" {
				t.Fatalf("path value = %q", v)
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one PATH entry, got %d in %v", count, out)
	}
}

func TestMergePathValue(t *testing.T) {
	sep := string(os.PathListSeparator)
	// Neutral segment names: the list separator differs per OS.
	current := strings.Join([]string{"SYS", "DEV"}, sep)
	got := mergePathValue(current, []string{"F"}, []string{"SYS", "WIN"})
	want := strings.Join([]string{"F", "SYS", "DEV", "WIN"}, sep)
	if got != want {
		t.Fatalf("mergePathValue =\n  %q\nwant\n  %q", got, want)
	}
	// An empty current PATH still yields prepend + essentials.
	got = mergePathValue("", []string{"F"}, []string{"E"})
	if got != "F"+sep+"E" {
		t.Fatalf("empty-current merge = %q", got)
	}
}

func TestIsWSLBash(t *testing.T) {
	if !isWSLBash(`C:\WINDOWS\system32\bash.exe`) {
		t.Fatal("System32 bash not recognised as WSL")
	}
	if isWSLBash(`C:\Program Files\Git\bin\bash.exe`) {
		t.Fatal("Git Bash misclassified as WSL")
	}
	if isWSLBash("/usr/bin/bash") {
		t.Fatal("POSIX bash misclassified as WSL")
	}
}

func TestEnvIncludesGitUsrBin(t *testing.T) {
	root := t.TempDir()
	gitExe := filepath.Join(root, "Git", "cmd", "git.exe")
	for _, d := range []string{filepath.Join(root, "Git", "cmd"), filepath.Join(root, "Git", "bin"), filepath.Join(root, "Git", "usr", "bin")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(gitExe, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	tools := Tools{Git: gitExe}
	path := ""
	for _, e := range tools.Env() {
		if strings.HasPrefix(strings.ToUpper(e), "PATH=") {
			path = e[len("PATH="):]
		}
	}
	usrBin := filepath.Join(root, "Git", "usr", "bin")
	if !strings.Contains(path, usrBin) {
		t.Fatalf("PATH lacks Git usr/bin (%s): %s", usrBin, path)
	}
}

func TestBundledHelpersProvisionedOnPath(t *testing.T) {
	// The embedded payloads are the real publisher binaries; their
	// sizes are pinned so a swapped asset fails loudly.
	if len(bundledXZ) != 274958 {
		t.Fatalf("bundled xz.exe size = %d, want 274958", len(bundledXZ))
	}
	if len(bundledLiblzma) != 186894 {
		t.Fatalf("bundled liblzma.dll size = %d, want 186894", len(bundledLiblzma))
	}
	saved := helpersDir
	defer func() { helpersDir = saved }()
	helpersDir = `C:\ApkBuilder\tools\helpers`
	found := false
	for _, e := range (Tools{}).Env() {
		if strings.HasPrefix(strings.ToUpper(e), "PATH=") && strings.Contains(e, helpersDir) {
			found = true
		}
	}
	if !found {
		t.Fatal("helpers dir missing from build PATH")
	}
	// findOnBuildPath must resolve xz from a provisioned folder.
	// (The temp folder gets both names: xz.exe for the Windows
	// lookup list, bare xz for this platform's.)
	dir := t.TempDir()
	for _, name := range []string{"xz.exe", "xz"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	helpersDir = dir
	t.Setenv("PATH", dir)
	if got := findOnBuildPath(Tools{}, "xz"); !strings.HasPrefix(got, dir) {
		t.Fatalf("xz resolved to %q, want inside the helpers folder %q", got, dir)
	}
}

func TestEnvDisablesKotlinIncrementalByDefault(t *testing.T) {
	// Default Tools (zero Settings) must carry the flag: the two
	// live builds that died on cache-close had no opt-out.
	env := (Tools{NoKotlinIncremental: true}).Env()
	opts := envValue(env, "GRADLE_OPTS")
	if !strings.Contains(opts, "-Dorg.gradle.project.kotlin.incremental=false") {
		t.Fatalf("GRADLE_OPTS = %q, want the incremental kill switch", opts)
	}
	env2 := (Tools{NoKotlinIncremental: false}).Env()
	if strings.Contains(envValue(env2, "GRADLE_OPTS"), "kotlin.incremental") {
		t.Fatal("flag present when the owner opted to keep incremental")
	}
	// resolveTools maps the setting: zero Settings = do not keep.
	if !(resolveTools(Settings{}).NoKotlinIncremental) {
		t.Fatal("zero Settings must disable incremental")
	}
	if resolveTools(Settings{KeepKotlinIncremental: true}).NoKotlinIncremental {
		t.Fatal("KeepKotlinIncremental=true must leave incremental on")
	}
}
