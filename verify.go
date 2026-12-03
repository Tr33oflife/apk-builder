package main

// Post-build verification (SPEC section 10). Each produced APK is read
// back with the Android SDK's own tools — aapt2 for identity/version,
// apksigner for the signer certificate — plus a size and SHA-256 of
// the file itself. "It built" and "it is the right build" must be the
// same event.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// APKInfo is the verified identity of one built APK.
type APKInfo struct {
	File         string `json:"file"`              // file name in the output folder
	Path         string `json:"path"`              // full path
	ABI          string `json:"abi"`               //
	Package      string `json:"package"`           //
	VersionName  string `json:"versionName"`       //
	VersionCode  int    `json:"versionCode"`       //
	SignerSHA256 string `json:"signerSha256"`      // lowercase hex, no separators
	SignerMatch  bool   `json:"signerMatch"`       // vs the profile's expected fingerprint
	SizeBytes    int64  `json:"sizeBytes"`         //
	SHA256       string `json:"sha256"`            // of the APK file itself
	Problem      string `json:"problem,omitempty"` // set when verification failed or disagreed
}

var (
	badgingRe = regexp.MustCompile(`package: name='([^']*)' versionCode='([0-9]+)' versionName='([^']*)'`)
	certRe    = regexp.MustCompile(`certificate SHA-256 digest:\s*([0-9a-fA-F:]+)`)
)

// ParseBadging extracts package, versionCode and versionName from
// `aapt2 dump badging` output.
func ParseBadging(out string) (pkg string, versionCode int, versionName string, err error) {
	m := badgingRe.FindStringSubmatch(out)
	if m == nil {
		return "", 0, "", fmt.Errorf("could not read package identity from aapt2 output")
	}
	var code int
	if _, serr := fmt.Sscanf(m[2], "%d", &code); serr != nil {
		return "", 0, "", fmt.Errorf("versionCode %q is not a number", m[2])
	}
	return m[1], code, m[3], nil
}

// ParseSignerCert extracts the signer certificate SHA-256 from
// `apksigner verify --print-certs` output, normalised to lowercase
// hex without separators.
func ParseSignerCert(out string) (string, error) {
	m := certRe.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("could not read signer certificate from apksigner output")
	}
	return NormalizeFingerprint(m[1]), nil
}

// NormalizeFingerprint lowercases a certificate fingerprint and strips
// separators (colons, spaces), so fingerprints compare equal regardless
// of how a tool or a human formatted them.
func NormalizeFingerprint(s string) string {
	s = strings.ReplaceAll(s, ":", "")
	s = strings.ReplaceAll(s, " ", "")
	return strings.ToLower(strings.TrimSpace(s))
}

// VerifyAPK inspects one APK file. tools.BuildTools must point at a
// build-tools directory containing aapt2 and apksigner. Expected
// values come from the profile/build: a wrong signer or a wrong
// versionCode sets Problem (it does not hide the rest of the info).
func VerifyAPK(ctx context.Context, tools Tools, apkPath, abi string, expectedCode int, expectedSigner string) APKInfo {
	info := APKInfo{File: filepath.Base(apkPath), Path: apkPath, ABI: abi}

	if st, err := os.Stat(apkPath); err == nil {
		info.SizeBytes = st.Size()
	}
	if sum, err := HashFile(apkPath); err == nil {
		info.SHA256 = sum
	}

	if tools.BuildTools == "" {
		info.Problem = "No Android build-tools found, so this APK could not be verified."
		return info
	}
	aapt2 := filepath.Join(tools.BuildTools, exeName("aapt2"))
	apksigner := filepath.Join(tools.BuildTools, exeName("apksigner"))

	vctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	out, err := runCapture(vctx, tools.Env(), aapt2, "dump", "badging", apkPath)
	if err != nil {
		detail := firstLine(out)
		if detail == "" {
			detail = err.Error()
		}
		info.Problem = "aapt2 could not read the APK: " + detail
		return info
	}
	pkg, code, vname, perr := ParseBadging(out)
	if perr != nil {
		info.Problem = perr.Error()
		return info
	}
	info.Package, info.VersionCode, info.VersionName = pkg, code, vname

	sname, sargs := signerInvocation(tools, apksigner, apkPath)
	sout, err := runCapture(vctx, tools.Env(), sname, sargs...)
	if err != nil {
		detail := firstLine(sout)
		if detail == "" {
			detail = err.Error()
		}
		info.Problem = "apksigner could not verify the APK: " + detail
		return info
	}
	cert, cerr := ParseSignerCert(sout)
	if cerr != nil {
		info.Problem = cerr.Error()
		return info
	}
	info.SignerSHA256 = cert

	if expectedSigner != "" {
		info.SignerMatch = cert == NormalizeFingerprint(expectedSigner)
		if !info.SignerMatch {
			info.Problem = "WRONG KEY: this APK is signed with " + cert + ", but the profile expects " + NormalizeFingerprint(expectedSigner) + ". It will not install over builds signed with the expected key."
			return info
		}
	} else {
		info.SignerMatch = true // nothing to compare against
	}
	if expectedCode > 0 && code != expectedCode {
		info.Problem = fmt.Sprintf("Version code mismatch: the APK reads %d, the build expected %d (pubspec build + ABI offset).", code, expectedCode)
		return info
	}
	return info
}

// HashFile returns the SHA-256 of a file as lowercase hex.
func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// signerInvocation resolves how to run apksigner on this machine.
// Build-tools ships it three ways depending on version/platform: a
// native apksigner(.exe), a Windows apksigner.bat (a batch file Go
// cannot exec directly — it needs cmd /c), and always
// lib/apksigner.jar. The jar, run with the resolved Java, is the
// most portable route and wins when present; then the native
// binary; then the .bat through cmd. (v0.1.15 and earlier called a
// bare "apksigner.exe" that does not exist in build-tools 36 — the
// verify step failed with an empty error on a good APK.)
func signerInvocation(tools Tools, apksignerPath, apkPath string) (string, []string) {
	jar := filepath.Join(filepath.Dir(apksignerPath), "lib", "apksigner.jar")
	tail := []string{"verify", "--print-certs", apkPath}
	return signerInvocationFor(tools.Java, jar, apksignerPath, filepath.Dir(apksignerPath), tail)
}

func signerInvocationFor(java, jar, exePath, buildToolsDir string, tail []string) (string, []string) {
	if java != "" && fileExists(jar) {
		return java, append([]string{"-jar", jar}, tail...)
	}
	if fileExists(exePath) {
		return exePath, tail
	}
	bat := filepath.Join(buildToolsDir, "apksigner.bat")
	if fileExists(bat) {
		return "cmd", append([]string{"/c", bat}, tail...)
	}
	return exePath, tail // let the error name what is missing
}

// nativeCodeRe matches aapt2 badging's native-code line:
// native-code: 'armeabi-v7a' 'arm64-v8a'
var nativeCodeRe = regexp.MustCompile(`(?m)^native-code:((?:\s*'[^']*')+)`)
var quotedRe = regexp.MustCompile(`'([^']*)'`)

// ParseNativeCodes extracts the ABI list from aapt2 badging
// output (empty for a universal APK with no native libraries).
func ParseNativeCodes(badging string) []string {
	m := nativeCodeRe.FindStringSubmatch(badging)
	if m == nil {
		return nil
	}
	var codes []string
	for _, q := range quotedRe.FindAllStringSubmatch(m[1], -1) {
		codes = append(codes, q[1])
	}
	return codes
}

// apkIdentity is what aapt2 badging says about a built APK —
// the Gradle route's source of truth, since a Gradle project
// has no pubspec to read the version from beforehand.
type apkIdentity struct {
	Package     string
	VersionCode int
	VersionName string
	NativeCodes []string
}

// ProbeAPK reads an APK's identity (package, version, ABIs)
// without verifying its signature.
func ProbeAPK(ctx context.Context, tools Tools, apkPath string) (apkIdentity, error) {
	if tools.BuildTools == "" {
		return apkIdentity{}, fmt.Errorf("aapt2 not found in the Android SDK build-tools")
	}
	aapt2 := filepath.Join(tools.BuildTools, exeName("aapt2"))
	out, err := runCapture(ctx, tools.Env(), aapt2, "dump", "badging", apkPath)
	if err != nil {
		detail := strings.TrimSpace(out)
		if detail == "" {
			detail = err.Error()
		}
		return apkIdentity{}, fmt.Errorf("aapt2 could not read the APK: %s", detail)
	}
	pkg, code, vname, err := ParseBadging(out)
	if err != nil {
		return apkIdentity{}, err
	}
	return apkIdentity{Package: pkg, VersionCode: code, VersionName: vname, NativeCodes: ParseNativeCodes(out)}, nil
}

// abiLabel names an APK's ABI set for output filenames:
// one code stands alone, none is "universal", several join
// with + (a multi-ABI universal APK).
func abiLabel(codes []string) string {
	switch len(codes) {
	case 0:
		return "universal"
	case 1:
		return codes[0]
	default:
		return strings.Join(codes, "+")
	}
}
