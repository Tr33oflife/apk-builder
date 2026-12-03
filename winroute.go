package main

// The Windows build route (v0.9.0): a Flutter project built for
// Windows desktop — TavV's Windows bundle — from the same tool
// as the APKs, replacing the one-off kit script. The pipeline
// follows the kit's proven sequence step for step:
//
//   - a SEPARATE Flutter SDK pinned to 3.47.1 (upstream's
//     patched DComp engine is published for that version only;
//     the Android route's 3.47.9 SDK is never touched),
//   - VS 2022 Build Tools with the C++ workload (detected via
//     vswhere; installed once, elevated, from the health panel —
//     never as part of a build),
//   - pub get → precache → the project's own patched-engine
//     script → flutter build windows --release,
//   - verify the bundle exe, then zip the Release folder's
//     contents as <Bundle>-<versionName>-<versionCode>-windows-x64.zip.
//
// Windows builds ship unsigned (the owner's standing ruling):
// the route has no signing step, no keystore, no passwords.

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// WinFlutterVersion is the Windows route's pinned Flutter
// version. The pin is a hard constraint, not a preference: the
// patched DComp engine the app needs is published for this
// SDK's engine stamp only, and its installer refuses others.
const WinFlutterVersion = "3.47.1"

// isWinFlutterRoot reports whether dir is a Flutter project
// with a Windows target (pubspec + a windows/ folder).
func isWinFlutterRoot(dir string) bool {
	return fileExists(filepath.Join(dir, "pubspec.yaml")) && dirExists(filepath.Join(dir, "windows"))
}

// vcToolsLookup reports the VS install path carrying the C++
// tools, via vswhere — the kit's exact test. A var so tests can
// stand in for a machine with (or without) the tools.
var vcToolsLookup = func(env []string) (string, bool) {
	vswhere := filepath.Join(os.Getenv("ProgramFiles(x86)"), "Microsoft Visual Studio", "Installer", "vswhere.exe")
	if !fileExists(vswhere) {
		return "", false
	}
	out, err := runCaptureTimeout(context.Background(), env, 30*time.Second, vswhere,
		"-products", "*", "-requires", "Microsoft.VisualStudio.Component.VC.Tools.x86.x64",
		"-property", "installationPath")
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(out, "\n") {
		if p := strings.TrimSpace(line); p != "" {
			return p, true
		}
	}
	return "", false
}

// winEngineScriptRunner applies the project's patched DComp
// engine (windows/tool/install-patched-engine.ps1) — a
// PowerShell script, run the way the kit runs it. A var so
// tests can stand in for it off Windows.
var winEngineScriptRunner = func(ctx context.Context, run *BuildRun, redactor *Redactor, env []string, wf, script string) error {
	ps, err := lookPath("powershell")
	if err != nil {
		return fmt.Errorf("PowerShell was not found — the patched-engine step runs the project's install-patched-engine.ps1")
	}
	return runCommand(ctx, run, redactor, env, wf, ps, "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script)
}

// winBundleZipName is the published bundle's file name — the
// kit's exact asset name, the one tavv-releases carries.
func winBundleZipName(bundleName, versionName string, versionCode int) string {
	if strings.TrimSpace(bundleName) == "" {
		bundleName = "App"
	}
	return fmt.Sprintf("%s-%s-%d-windows-x64.zip", bundleName, versionName, versionCode)
}

// winReleaseDir is where `flutter build windows` leaves the
// bundle inside the build tree.
func winReleaseDir(wf string) string {
	return filepath.Join(wf, "build", "windows", "x64", "runner", "Release")
}

// findWinExe locates the bundle's executable in the Release
// folder: the profile's named exe when set, otherwise the
// single .exe present. Returns "" plus a plain problem when it
// cannot decide.
func findWinExe(releaseDir, named string) (string, string) {
	if strings.TrimSpace(named) != "" {
		p := filepath.Join(releaseDir, named)
		if fileExists(p) {
			return p, ""
		}
		return "", "the bundle's executable " + named + " is not in the Release folder " + releaseDir
	}
	entries, err := os.ReadDir(releaseDir)
	if err != nil {
		return "", "reading the Release folder: " + err.Error()
	}
	var exes []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".exe") {
			exes = append(exes, e.Name())
		}
	}
	if len(exes) == 1 {
		return filepath.Join(releaseDir, exes[0]), ""
	}
	if len(exes) == 0 {
		return "", "no .exe in the Release folder " + releaseDir + " — the build produced no bundle executable"
	}
	return "", "more than one .exe in the Release folder (" + strings.Join(exes, ", ") + ") — name the bundle's executable in the profile's Windows settings"
}

// zipDirContents zips a folder's CONTENTS (not the folder) to
// zipPath — the bundle layout the kit produces and the
// Windows updater expects: the exe at the zip's root.
func zipDirContents(dir, zipPath string) error {
	out, err := os.Create(zipPath)
	if err != nil {
		return err
	}
	defer out.Close()
	zw := zip.NewWriter(out)
	walkErr := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name:   filepath.ToSlash(rel),
			Method: zip.Deflate,
		})
		if err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	})
	if walkErr != nil {
		zw.Close()
		return walkErr
	}
	return zw.Close()
}

// verifyWinBundle checks the packaged bundle zip — the shipped
// artifact itself: it exists, it is not trivially small, and
// the named executable sits at its root. Returns the record
// entry; Problem carries any failure in plain words.
func verifyWinBundle(zipPath, exeName, versionName string, versionCode int) APKInfo {
	info := APKInfo{
		File: filepath.Base(zipPath), Path: zipPath, ABI: "windows-x64",
		VersionName: versionName, VersionCode: versionCode,
	}
	fi, err := os.Stat(zipPath)
	if err != nil {
		info.Problem = "the bundle zip is missing: " + err.Error()
		return info
	}
	info.SizeBytes = fi.Size()
	if fi.Size() < 1024*1024 {
		info.Problem = fmt.Sprintf("the bundle zip is only %d bytes — a real Windows bundle is tens of megabytes; the packaging step must have missed the bundle's files", fi.Size())
		return info
	}
	h := sha256.New()
	r, err := os.Open(zipPath)
	if err != nil {
		info.Problem = "hashing the bundle zip: " + err.Error()
		return info
	}
	defer r.Close()
	if _, err := io.Copy(h, r); err != nil {
		info.Problem = "hashing the bundle zip: " + err.Error()
		return info
	}
	info.SHA256 = fmt.Sprintf("%x", h.Sum(nil))
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		info.Problem = "the bundle zip does not open: " + err.Error()
		return info
	}
	defer zr.Close()
	found := false
	for _, f := range zr.File {
		if f.Name == exeName {
			found = true
			break
		}
	}
	if !found {
		info.Problem = "the bundle zip does not contain " + exeName + " at its root"
		return info
	}
	return info
}
