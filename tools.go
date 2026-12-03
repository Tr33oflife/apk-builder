package main

// Tool resolution: where git, flutter, java and the Android SDK live.
// Settings overrides win; otherwise PATH and the standard environment
// variables are consulted. Every lookup is re-run on demand so fixing
// a path in Settings takes effect without restarting the app.

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Tools is a snapshot of resolved tool locations for one operation.
type Tools struct {
	Git        string // git executable
	Flutter    string // flutter executable
	JavaHome   string
	Java       string // java executable
	SDKRoot    string
	BuildTools string // newest build-tools dir inside the SDK (aapt2/apksigner live here)
	ADB        string // adb executable from the SDK platform-tools (install-to-TV)
	Go         string // go executable (Go build route, v0.3.0)
	WinFlutter string // flutter executable of the SEPARATE 3.47.1 SDK (Windows route, v0.9.0)

	// GradleParallel / GradleCache mirror the experimental Settings
	// toggles; Env() passes them to Gradle as build options.
	GradleParallel bool
	GradleCache    bool
	Bash           string // bash executable for codegen/test shell commands, "" if none

	// NoKotlinIncremental makes Env() hand Gradle
	// kotlin.incremental=false (see Settings.KeepKotlinIncremental).
	NoKotlinIncremental bool
}

// exeName appends .exe on Windows when the given path has no extension.
func exeName(name string) string {
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		return name + ".exe"
	}
	return name
}

// lookPath is exec.LookPath with the Windows extension rule applied.
func lookPath(name string) (string, error) {
	if runtime.GOOS == "windows" && !strings.ContainsAny(name, `\/`) {
		if p, err := exec.LookPath(name + ".exe"); err == nil {
			return p, nil
		}
		if p, err := exec.LookPath(name + ".bat"); err == nil {
			return p, nil
		}
	}
	return exec.LookPath(name)
}

// resolveTools builds a Tools snapshot from settings + environment.
func resolveTools(st Settings) Tools {
	t := Tools{NoKotlinIncremental: !st.KeepKotlinIncremental, GradleParallel: st.GradleParallel, GradleCache: st.GradleBuildCache}

	if st.GitPath != "" {
		t.Git = st.GitPath
	} else if p, err := lookPath("git"); err == nil {
		t.Git = p
	} else {
		for _, c := range gitCandidates() {
			if fileExists(c) {
				t.Git = c
				break
			}
		}
	}

	if st.FlutterPath != "" {
		t.Flutter = st.FlutterPath
	} else if p, err := lookPath("flutter"); err == nil {
		t.Flutter = p
	} else {
		for _, c := range flutterCandidates() {
			if fileExists(c) {
				t.Flutter = c
				break
			}
		}
	}
	if t.Flutter == "" {
		// The app's own managed downloads are the last resort —
		// and a guarantee: if the Settings pointer to a managed
		// SDK is ever lost, the SDK itself is not orphaned
		// (v0.7.1; the health check reported "not found" on a PC
		// where Flutter existed outside the searched places).
		t.Flutter = managedFlutter()
	}

	if st.GoPath != "" {
		t.Go = st.GoPath
	} else if p, err := lookPath("go"); err == nil {
		t.Go = p
	} else {
		for _, c := range goCandidates() {
			if fileExists(c) {
				t.Go = c
				break
			}
		}
	}
	if t.Go == "" {
		t.Go = managedGo()
	}

	// The Windows route's Flutter is a separate SDK, pinned to
	// 3.47.1 — it must never fall back to the Android route's
	// resolution (PATH or Settings.FlutterPath), because the
	// patched DComp engine is published for 3.47.1 only.
	if st.WinFlutterPath != "" {
		t.WinFlutter = st.WinFlutterPath
	} else {
		for _, c := range winFlutterCandidates() {
			if fileExists(c) {
				t.WinFlutter = c
				break
			}
		}
	}
	if t.WinFlutter == "" {
		t.WinFlutter = managedWinFlutter()
	}

	t.JavaHome = st.JavaHome
	if t.JavaHome == "" {
		t.JavaHome = os.Getenv("JAVA_HOME")
	}
	if t.JavaHome == "" {
		for _, c := range javaHomeCandidates() {
			if fileExists(filepath.Join(c, "bin", exeName("java"))) {
				t.JavaHome = c
				break
			}
		}
	}
	if t.JavaHome == "" {
		t.JavaHome = findJavaHome(filepath.Join(DataDir(), "tools", "jdk-21"))
	}
	if t.JavaHome != "" {
		candidate := filepath.Join(t.JavaHome, "bin", exeName("java"))
		if fileExists(candidate) {
			t.Java = candidate
		}
	}
	if t.Java == "" {
		if p, err := lookPath("java"); err == nil {
			t.Java = p
		}
	}

	t.SDKRoot = st.AndroidSDK
	if t.SDKRoot == "" {
		t.SDKRoot = os.Getenv("ANDROID_HOME")
	}
	if t.SDKRoot == "" {
		t.SDKRoot = os.Getenv("ANDROID_SDK_ROOT")
	}
	if t.SDKRoot == "" {
		for _, c := range sdkCandidates() {
			if dirExists(filepath.Join(c, "build-tools")) {
				t.SDKRoot = c
				break
			}
		}
	}
	if t.SDKRoot != "" {
		t.BuildTools = newestBuildTools(t.SDKRoot)
		if adb := filepath.Join(t.SDKRoot, "platform-tools", exeName("adb")); fileExists(adb) {
			t.ADB = adb
		}
	}

	t.Bash = findBash(t.Git)
	return t
}

// fileExists reports whether path is an existing file.
func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// dirExists reports whether path is an existing directory.
func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// newestBuildTools returns the highest-versioned build-tools directory
// inside an Android SDK root, or "" when there is none.
func newestBuildTools(sdkRoot string) string {
	entries, err := os.ReadDir(filepath.Join(sdkRoot, "build-tools"))
	if err != nil {
		return ""
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	if len(dirs) == 0 {
		return ""
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	return filepath.Join(sdkRoot, "build-tools", dirs[0])
}

// findBash locates a bash capable of running the project's shell
// steps (scripts/codegen.sh and friends). On Windows that means Git
// Bash FIRST: a PATH lookup for "bash" on a WSL machine returns
// System32\bash.exe — the WSL launcher — which runs the scripts
// inside Linux against a Windows SDK and dies on CRLF line endings
// in the SDK's shell scripts (v0.1.7 live report). Git Bash, derived
// from the git executable's location (Git\cmd\git.exe ->
// Git\bin\bash.exe), is what the cloud pipelines use. PATH bash is
// only a last resort on Windows, and the primary route elsewhere.
func findBash(gitPath string) string {
	if runtime.GOOS == "windows" {
		gitPaths := gitCandidates()
		if gitPath != "" {
			gitPaths = append([]string{gitPath}, gitPaths...)
		}
		for _, gp := range gitPaths {
			dir := filepath.Dir(gp)
			for _, candidate := range []string{
				filepath.Join(dir, "bash.exe"),
				filepath.Join(filepath.Dir(dir), "bin", "bash.exe"),
				filepath.Join(filepath.Dir(dir), "usr", "bin", "bash.exe"),
			} {
				if fileExists(candidate) {
					return candidate
				}
			}
		}
	}
	if p, err := lookPath("bash"); err == nil {
		return p
	}
	return ""
}

// findOnBuildPath resolves a helper executable against the exact
// PATH builds receive (the merged Env PATH), the same way a child
// process would find it — including the .exe suffix on Windows.
func findOnBuildPath(t Tools, name string) string {
	pathVal := envValue(t.Env(), "PATH")
	names := []string{name}
	if runtime.GOOS == "windows" {
		names = []string{name + ".exe", name + ".bat", name}
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			continue
		}
		for _, n := range names {
			candidate := filepath.Join(dir, n)
			if fileExists(candidate) {
				return candidate
			}
		}
	}
	return ""
}

// gitPathDirs returns the PATH folders a Git for Windows install
// contributes: the git executable's own folder (cmd\ or bin\), the
// install's bin\, and — the one that matters most — usr\bin\, which
// carries the MSYS tools project build scripts shell out to (xz,
// tar, and friends). TavV's Gradle build runs a bare `xz` to unpack
// its FFmpeg headers; with only Git\cmd on PATH that spawn fails
// and the build dies at "Failed to extract FFmpeg headers"
// (v0.1.10 live report). Folders that do not exist are skipped.
func gitPathDirs(gitPath string) []string {
	if gitPath == "" {
		return nil
	}
	dir := filepath.Dir(gitPath)
	root := filepath.Dir(dir)
	seen := map[string]bool{}
	var dirs []string
	for _, candidate := range []string{dir, filepath.Join(root, "bin"), filepath.Join(root, "usr", "bin")} {
		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		if candidate == dir || dirExists(candidate) {
			dirs = append(dirs, candidate)
		}
	}
	return dirs
}

// isWSLBash reports whether a bash path is the WSL launcher
// (System32\bash.exe) rather than Git Bash.
func isWSLBash(path string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(path, "\\", "/"))
	return strings.HasSuffix(normalized, "/windows/system32/bash.exe")
}

// Env returns the environment the build commands run with: the current
// environment with JAVA_HOME and the Android SDK variables normalised
// to the resolved values, so flutter/gradle see the toolchain the
// health panel verified rather than whatever the shell happened to
// have. The resolved flutter/git directories are also put at the
// front of PATH, so shell steps (codegen, tests) find flutter even
// when it was configured by path instead of installed on PATH.
func (t Tools) Env() []string {
	env := os.Environ()
	set := func(key, val string) {
		if val == "" {
			return
		}
		env = setEnv(env, key, val)
	}
	// No process this app spawns may ever open a credential
	// prompt (v0.9.21). The build's git used to inherit the
	// ambient environment: when the PC's Git Credential
	// Manager cache needed attention it opened its
	// account-picker window and a background build waited
	// forever on a click nobody was home to make. With these
	// set, git fails fast and visibly instead — and github.com
	// operations authenticate with the app's own token before
	// the credential manager is ever consulted (authedGitURL).
	env = setEnv(env, "GIT_TERMINAL_PROMPT", "0")
	env = setEnv(env, "GCM_INTERACTIVE", "never")
	set("JAVA_HOME", t.JavaHome)
	set("ANDROID_HOME", t.SDKRoot)
	set("ANDROID_SDK_ROOT", t.SDKRoot)
	var pathDirs []string
	// The app's own bundled helpers (xz) lead the PATH: they exist
	// precisely because the machine's own copies cannot be assumed.
	if helpersDir != "" {
		pathDirs = append(pathDirs, helpersDir)
	}
	if t.Flutter != "" {
		pathDirs = append(pathDirs, filepath.Dir(t.Flutter))
	}
	if t.Go != "" {
		pathDirs = append(pathDirs, filepath.Dir(t.Go))
	}
	pathDirs = append(pathDirs, gitPathDirs(t.Git)...)
	// PATH is rebuilt as ONE entry: the inherited value (found
	// case-insensitively — Windows presents it as "Path=", and a
	// case-sensitive search once produced a second, broken PATH
	// holding only the tool folders, which starved flutter.bat of
	// System32 and its WHERE helper), the tool folders in front,
	// and any essential system folders the launch environment
	// lacked appended at the end.
	merged := mergePathValue(envValue(env, "PATH"), pathDirs, essentialSystemDirs())
	env = setEnv(env, "PATH", merged)
	// Gradle options ride in GRADLE_OPTS, which the Gradle launcher
	// reads — no project files are touched. Kotlin incremental off
	// is the default (its project property); parallel / build-cache
	// are the owner's experimental A/B toggles.
	var props []string
	if t.NoKotlinIncremental {
		props = append(props, "-Dorg.gradle.project.kotlin.incremental=false")
	}
	if t.GradleParallel {
		props = append(props, "-Dorg.gradle.parallel=true")
	}
	if t.GradleCache {
		props = append(props, "-Dorg.gradle.caching=true")
	}
	if len(props) > 0 {
		opts := envValue(env, "GRADLE_OPTS")
		for _, p := range props {
			key := strings.SplitN(strings.TrimPrefix(p, "-D"), "=", 2)[0]
			if !strings.Contains(opts, key) {
				if opts != "" {
					opts += " "
				}
				opts += p
			}
		}
		env = setEnv(env, "GRADLE_OPTS", opts)
	}
	return env
}

// envValue reads one variable from an environ list, matching the
// key case-insensitively (Windows environment keys are
// case-insensitive and arrive with their own casing, e.g. "Path").
// WinEnv is Env() with the PATH lead corrected for
// Windows-bundle builds (v0.9.30): the pinned Windows
// Flutter's bin directory goes FIRST. The order is
// load-bearing, not cosmetic. Project scripts in the
// Windows route — windows/tool/install-patched-engine.ps1
// above all — locate their SDK from the first flutter.bat
// on PATH and read THAT SDK's engine.stamp; with the
// Android Flutter leading (Env's order), the script read
// the Android SDK's stamp, found it wanting, and refused
// a good build (the 1309 chain's Windows leg died exactly
// this way — the Windows SDK on disk was the correct
// stock 3.47.1 all along). The Android bin stays on the
// path behind it: it carries nuget.exe, which the Windows
// build resolves from there.
func (t Tools) WinEnv() []string {
	env := t.Env()
	if t.WinFlutter == "" {
		return env
	}
	merged := mergePathValue(envValue(env, "PATH"), []string{filepath.Dir(t.WinFlutter)}, nil)
	return setEnv(env, "PATH", merged)
}

func envValue(env []string, key string) string {
	for _, e := range env {
		k, v, found := strings.Cut(e, "=")
		if found && strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

// setEnv returns env with key set to val: every existing entry for
// the key (any casing) is removed and a single entry is appended.
func setEnv(env []string, key, val string) []string {
	out := env[:0]
	for _, e := range env {
		k, _, found := strings.Cut(e, "=")
		if found && strings.EqualFold(k, key) {
			continue
		}
		out = append(out, e)
	}
	return append(out, key+"="+val)
}

// mergePathValue joins a PATH value: prepend dirs first, then the
// current segments, then any essential dirs not already present
// (compared case-insensitively per segment).
func mergePathValue(current string, prepend, essentials []string) string {
	sep := string(os.PathListSeparator)
	var parts []string
	seen := map[string]bool{}
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		key := strings.ToLower(dir)
		if seen[key] {
			return
		}
		seen[key] = true
		parts = append(parts, dir)
	}
	for _, d := range prepend {
		add(d)
	}
	for _, d := range strings.Split(current, sep) {
		add(d)
	}
	for _, d := range essentials {
		add(d)
	}
	return strings.Join(parts, sep)
}

// managedFlutter finds a Flutter SDK the app itself downloaded
// (<data>/tools/flutter-<version>/flutter/bin), newest version
// folder last. Part of tool resolution's last resort (v0.7.1).
func managedFlutter() string {
	dirs, _ := filepath.Glob(filepath.Join(DataDir(), "tools", "flutter-*", "flutter", "bin"))
	sort.Strings(dirs)
	for i := len(dirs) - 1; i >= 0; i-- {
		if bin := flutterBinaryIn(dirs[i]); bin != "" {
			return bin
		}
	}
	return ""
}

// managedWinFlutter finds the Windows route's Flutter SDK the
// app itself downloaded (<data>/tools/flutter-win-<version>/
// flutter/bin).
func managedWinFlutter() string {
	dirs, _ := filepath.Glob(filepath.Join(DataDir(), "tools", "flutter-win-*", "flutter", "bin"))
	sort.Strings(dirs)
	for i := len(dirs) - 1; i >= 0; i-- {
		if bin := flutterBinaryIn(dirs[i]); bin != "" {
			return bin
		}
	}
	return ""
}

// managedGo finds a Go toolchain the app itself downloaded
// (<data>/tools/go-<version>/go/bin).
func managedGo() string {
	dirs, _ := filepath.Glob(filepath.Join(DataDir(), "tools", "go-*", "go", "bin"))
	sort.Strings(dirs)
	for i := len(dirs) - 1; i >= 0; i-- {
		if p := filepath.Join(dirs[i], exeName("go")); fileExists(p) {
			return p
		}
	}
	return ""
}
