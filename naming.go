package main

// Version parsing and output naming (SPEC sections 5-6). The pipeline
// mirrors the one in the TavV fork's codemagic.yaml: the pubspec
// version line carries "versionName+buildNumber", and the final APK
// versionCode is buildNumber + a per-ABI offset from the profile.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var pubspecVersionRe = regexp.MustCompile(`(?m)^version:\s*([0-9][^+\s]*)\+([0-9]+)\s*$`)

// ParsePubspecVersion extracts versionName and build number from
// pubspec.yaml content.
func ParsePubspecVersion(content string) (name string, build int, err error) {
	m := pubspecVersionRe.FindStringSubmatch(content)
	if m == nil {
		return "", 0, fmt.Errorf("no 'version: <name>+<build>' line found in pubspec.yaml")
	}
	build, err = strconv.Atoi(m[2])
	if err != nil {
		return "", 0, fmt.Errorf("pubspec build number %q is not a number", m[2])
	}
	return m[1], build, nil
}

// ReadPubspecVersion reads and parses the pubspec.yaml in a project
// directory.
func ReadPubspecVersion(projectDir string) (string, int, error) {
	b, err := os.ReadFile(filepath.Join(projectDir, "pubspec.yaml"))
	if err != nil {
		return "", 0, err
	}
	return ParsePubspecVersion(string(b))
}

// FlutterABICode is Flutter's own per-ABI version-code multiplier
// for --split-per-abi builds (FlutterPluginConstants.ABI_VERSION in
// the Flutter Gradle plugin, verified in the 3.47.9 sources):
// armeabi-v7a 1, arm64-v8a 2, x86_64 4. The plugin sets each split
// APK's versionCodeOverride to code*1000 + the pubspec build number.
// (This is where the familiar 1225/2225 TavV codes come from.)
func FlutterABICode(abi string) int {
	switch abi {
	case "armeabi-v7a":
		return 1
	case "arm64-v8a":
		return 2
	case "x86_64":
		return 4
	}
	return 0
}

// VersionCodeFor returns the versionCode a split-per-abi build will
// actually stamp on one ABI's APK: Flutter's ABI code * 1000, plus
// the pubspec build number, plus the profile's EXTRA offset (0 in
// the normal case — the profile field exists for projects that
// deliberately shift codes beyond Flutter's convention).
func (p *Profile) VersionCodeFor(abi string, pubspecBuild int) int {
	code := FlutterABICode(abi)*1000 + pubspecBuild
	if p.VersionOffsets != nil {
		code += p.VersionOffsets[abi]
	}
	return code
}

// APKFileName renders the profile's naming pattern for one built APK.
func (p *Profile) APKFileName(versionName string, versionCode int, abi string) string {
	pattern := p.NamePattern
	if strings.TrimSpace(pattern) == "" {
		pattern = DefaultNamePattern
	}
	return expandPattern(pattern, p.Name, versionName, versionCode, abi)
}

// ReleaseTag renders the profile's tag pattern for one build.
func (p *Profile) ReleaseTag(versionName string, versionCode int) string {
	pattern := p.TagPattern
	if strings.TrimSpace(pattern) == "" {
		pattern = DefaultTagPattern
	}
	return expandPattern(pattern, p.Name, versionName, versionCode, "")
}

// expandPattern substitutes the known <...> tokens. Unknown tokens are
// left untouched so a typo shows up in the file name instead of being
// silently swallowed.
func expandPattern(pattern, name, versionName string, versionCode int, abi string) string {
	r := strings.NewReplacer(
		"<Name>", name,
		"<versionName>", versionName,
		"<versionCode>", strconv.Itoa(versionCode),
		"<abi>", abi,
	)
	return r.Replace(pattern)
}
