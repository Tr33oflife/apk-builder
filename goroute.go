package main

// The Go build route (v0.3.0): the owner's Windows desktop apps
// (TavVbox, Download Hub, and kin) are Go modules that compile
// to a single .exe. The route runs `go build` for the module
// root package, applies the project's versioninfo.json resource
// when goversioninfo is available, and verifies the result the
// honest way for an unsigned exe: a real x64 PE, freshly built,
// with its SHA-256 in the log. (His standing ruling: Windows
// apps ship unsigned — there is no signer to check.)

import (
	"crypto/sha256"
	"debug/pe"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// isGoRoot reports whether dir is a Go module root.
func isGoRoot(dir string) bool {
	return fileExists(filepath.Join(dir, "go.mod"))
}

// goProjectVersion reads the project's version the way his Go
// apps carry it: versioninfo.json's FileVersion first, then a
// VERSION file's first line, else "dev".
func goProjectVersion(wf string) string {
	if b, err := os.ReadFile(filepath.Join(wf, "versioninfo.json")); err == nil {
		var vi struct {
			StringFileInfo struct {
				FileVersion string `json:"FileVersion"`
			} `json:"StringFileInfo"`
		}
		if json.Unmarshal(b, &vi) == nil && strings.TrimSpace(vi.StringFileInfo.FileVersion) != "" {
			return strings.TrimSpace(vi.StringFileInfo.FileVersion)
		}
	}
	if b, err := os.ReadFile(filepath.Join(wf, "VERSION")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v := strings.TrimSpace(line); v != "" {
				return strings.TrimPrefix(v, "v")
			}
		}
	}
	return "dev"
}

// goExeBase derives the output exe's base name from the profile
// name (spaces removed — his apps ship as one-word binaries).
func goExeBase(profileName string) string {
	base := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, strings.TrimSpace(profileName))
	if base == "" {
		return "app"
	}
	return base
}

// verifyExe checks a built Windows executable: it exists, it
// parses as a PE, and it targets x64. Returns the record entry
// plus the hex SHA-256 for the log.
func verifyExe(path, versionName string) (APKInfo, string) {
	// Path rides along (v0.9.40): without it the record's
	// artifact could be verified and collected but never
	// published — PublishBuild reads the file by its Path,
	// and an empty one failed every Go-route publish.
	info := APKInfo{File: filepath.Base(path), Path: path, ABI: "windows", VersionName: versionName}
	fi, err := os.Stat(path)
	if err != nil {
		info.Problem = "the built exe is missing: " + err.Error()
		return info, ""
	}
	info.SizeBytes = fi.Size()
	if fi.Size() == 0 {
		info.Problem = "the built exe is empty"
		return info, ""
	}
	f, err := pe.Open(path)
	if err != nil {
		info.Problem = "the output is not a Windows PE executable: " + err.Error()
		return info, ""
	}
	machine := f.Machine
	_ = f.Close()
	if machine != 0x8664 { // IMAGE_FILE_MACHINE_AMD64
		info.Problem = fmt.Sprintf("the output targets machine %#x, not x64 (0x8664)", machine)
		return info, ""
	}
	h := sha256.New()
	r, err := os.Open(path)
	if err != nil {
		info.Problem = "hashing the exe: " + err.Error()
		return info, ""
	}
	defer r.Close()
	if _, err := io.Copy(h, r); err != nil {
		info.Problem = "hashing the exe: " + err.Error()
		return info, ""
	}
	info.SHA256 = fmt.Sprintf("%x", h.Sum(nil))
	return info, info.SHA256
}
