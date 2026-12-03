package main

// Bundled helper tools. TavV's Gradle build (and many others)
// shells out to a bare `xz` to unpack its FFmpeg source. xz is NOT
// part of Windows, and — contrary to the assumption v0.1.11 shipped
// — it is not present in every Git for Windows install either (the
// owner's Git has no usr\bin\xz.exe; v0.1.12's own preflight proved
// it). So the app carries its own:
//
//   xz 5.8.4 (x86-64) from the official tukaani-project release
//   https://github.com/tukaani-project/xz/releases/tag/v5.8.4
//   asset xz-5.8.4-windows.zip, sha256
//   f31af7638391ecf286d48bc8555ce6e131691a1c52a9e44303bce57069e9de56
//   (matches the digest GitHub publishes for the asset)
//   bin_x86-64/xz.exe    sha256 855aadc2fe3ebc1ecb3b1e38e99dc517dbd12af948ce515cb3749f1b4d5604cf
//   bin_x86-64/liblzma.dll sha256 4d1e6b60f9909bcf3db171fc4272b13f50bf47fdcb7a68a2941ab0fd6e369ca0
//
// xz is public-domain software (see assets/XZ-COPYING.txt). The
// binaries are embedded, extracted to the data folder on first
// run, and that folder leads the PATH every build receives.

import (
	_ "embed"
	"os"
	"path/filepath"
	"runtime"
)

//go:embed assets/xz.exe
var bundledXZ []byte

//go:embed assets/liblzma.dll
var bundledLiblzma []byte

//go:embed assets/XZ-COPYING.txt
var xzCopying []byte

// helpersDir is where bundled helpers live once provisioned; set by
// provisionHelpers at startup. Empty when not provisioned.
var helpersDir string

// provisionHelpers writes the bundled helper binaries into
// <data>/tools/helpers (Windows only) and records the folder for
// Tools.Env(). Idempotent: files of the right size are left alone.
func provisionHelpers() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	dir := filepath.Join(DataDir(), "tools", "helpers")
	files := map[string][]byte{
		"xz.exe":         bundledXZ,
		"liblzma.dll":    bundledLiblzma,
		"XZ-COPYING.txt": xzCopying,
	}
	for name, data := range files {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && info.Size() == int64(len(data)) {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return ""
		}
		if err := os.WriteFile(path, data, 0o755); err != nil {
			return ""
		}
	}
	helpersDir = dir
	return dir
}
