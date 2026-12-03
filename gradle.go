package main

// The Gradle build route (v0.2.0): standalone Android Gradle
// projects — native Kotlin/Java apps with no Flutter in them.
// The route runs the project's own Gradle wrapper
// (assembleRelease), optionally injects the profile's keystore
// through AGP's injected-signing properties when the profile
// carries signing material, and collects whatever release APKs
// the project's own splits/flavors produced. Identity (package,
// version, ABIs) is read back from the built APKs with aapt2 —
// a Gradle project has no pubspec to pre-read.

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// isGradleRoot reports whether dir itself is an Android Gradle
// project root (wrapper + a root build/settings file).
func isGradleRoot(dir string) bool {
	hasWrapper := fileExists(filepath.Join(dir, "gradlew")) || fileExists(filepath.Join(dir, "gradlew.bat"))
	hasBuild := fileExists(filepath.Join(dir, "build.gradle")) || fileExists(filepath.Join(dir, "build.gradle.kts")) ||
		fileExists(filepath.Join(dir, "settings.gradle")) || fileExists(filepath.Join(dir, "settings.gradle.kts"))
	return hasWrapper && hasBuild
}

// gradleWrapper resolves how to invoke the project's Gradle
// wrapper: on Windows the .bat needs cmd /c (Go cannot exec a
// batch file directly — the apksigner lesson); a bare gradlew
// shell script runs under bash there, and directly elsewhere.
func gradleWrapper(wf string, tools Tools) (string, []string, error) {
	bat := filepath.Join(wf, "gradlew.bat")
	sh := filepath.Join(wf, "gradlew")
	if runtime.GOOS == "windows" {
		if fileExists(bat) {
			return "cmd", []string{"/c", bat}, nil
		}
		if fileExists(sh) {
			if tools.Bash == "" {
				return "", nil, fmt.Errorf("the project has a gradlew script but no gradlew.bat, and no bash was found to run it (Git for Windows provides one)")
			}
			return tools.Bash, []string{sh}, nil
		}
	} else {
		if fileExists(sh) {
			return sh, nil, nil
		}
		if fileExists(bat) {
			return "cmd", []string{"/c", bat}, nil
		}
	}
	return "", nil, fmt.Errorf("no Gradle wrapper (gradlew) found in the project root %s", wf)
}

// findReleaseAPKs returns every release APK the Gradle build
// produced under any module's build/outputs/apk tree, excluding
// androidTest outputs.
func findReleaseAPKs(wf string) []string {
	var out []string
	_ = filepath.WalkDir(wf, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			// Never descend into dependency/vcs trees.
			if d.Name() == ".git" || d.Name() == ".gradle" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".apk") {
			return nil
		}
		slash := filepath.ToSlash(path)
		if !strings.Contains(slash, "/build/outputs/apk/") {
			return nil
		}
		if strings.Contains(slash, "androidTest") || !strings.Contains(slash, "/release") {
			return nil
		}
		out = append(out, path)
		return nil
	})
	sort.Strings(out)
	return out
}

// gradleSigningProps renders AGP's injected-signing properties
// for the staged keystore copy. The values travel on the Gradle
// command line; the build log's copy is redacted like every other
// password the app handles.
func gradleSigningProps(stagedKeystore string, creds SigningCreds) []string {
	return []string{
		"-Pandroid.injected.signing.store.file=" + stagedKeystore,
		"-Pandroid.injected.signing.store.password=" + creds.StorePassword,
		"-Pandroid.injected.signing.key.alias=" + creds.KeyAlias,
		"-Pandroid.injected.signing.key.password=" + creds.KeyPassword,
	}
}

// sweepKotlinCaches deletes the Kotlin compile cache folders
// (build/<module>/kotlin) left in the work folder by earlier
// builds. Kotlin 2.4's compiler runner opens and closes these
// caches even for non-incremental compiles, and on Windows a
// cache tree left behind by a crashed or incremental-era build
// can fail to close and take the whole build down (his 2026-11-09
// report — twice in one morning). The sweep runs only when the
// incremental kill switch is on, i.e. when the caches carry no
// value worth keeping; other Gradle outputs stay warm.
// Returns how many cache folders were removed.
func sweepKotlinCaches(wf string) int {
	removed := 0
	matches, _ := filepath.Glob(filepath.Join(wf, "build", "*", "kotlin"))
	matches = append(matches, globOrNil(filepath.Join(wf, "build", "kotlin"))...)
	for _, m := range matches {
		if err := os.RemoveAll(m); err == nil {
			removed++
		}
	}
	return removed
}

func globOrNil(pattern string) []string {
	m, _ := filepath.Glob(pattern)
	return m
}
