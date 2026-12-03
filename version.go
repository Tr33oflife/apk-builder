package main

// Project version peek + set (v0.6.0). Peek reads the version a
// project folder currently carries; Set rewrites it in place.
// Flutter: the pubspec "version: <name>+<build>" line. Gradle:
// versionName / versionCode in the app module's build file. Go:
// the VERSION file, or versioninfo.json's FileVersion.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ProjectVersion is what PeekVersion found in a folder.
type ProjectVersion struct {
	Type        string `json:"type"`
	VersionName string `json:"versionName"`
	VersionCode int    `json:"versionCode,omitempty"`
	File        string `json:"file"`
}

var (
	gradleNameRe = regexp.MustCompile(`versionName\s*=?\s*"([^"]+)"`)
	gradleCodeRe = regexp.MustCompile(`versionCode\s*=?\s*(\d+)`)
)

// gradleBuildFile finds the app module's build file in a Gradle
// project root, in the order a human would look for it.
func gradleBuildFile(folder string) string {
	for _, rel := range []string{
		filepath.Join("app", "build.gradle.kts"),
		filepath.Join("app", "build.gradle"),
		"build.gradle.kts",
		"build.gradle",
	} {
		p := filepath.Join(folder, rel)
		if fileExists(p) {
			return p
		}
	}
	return ""
}

// PeekVersion reads the current version from a project folder.
// The project type is detected the same way source intake detects
// it, so the wizard and Profiles agree on what a folder is.
func PeekVersion(folder string) (ProjectVersion, error) {
	var pv ProjectVersion
	if strings.TrimSpace(folder) == "" || !dirExists(folder) {
		return pv, fmt.Errorf("that folder does not exist")
	}
	switch {
	case fileExists(filepath.Join(folder, "pubspec.yaml")):
		name, build, err := ReadPubspecVersion(folder)
		if err != nil {
			return pv, err
		}
		return ProjectVersion{Type: "flutter", VersionName: name, VersionCode: build, File: filepath.Join(folder, "pubspec.yaml")}, nil
	case fileExists(filepath.Join(folder, "go.mod")):
		return ProjectVersion{Type: "go", VersionName: goProjectVersion(folder), File: folder}, nil
	default:
		bf := gradleBuildFile(folder)
		if bf == "" {
			return pv, fmt.Errorf("no pubspec.yaml, go.mod, or Gradle build file found in that folder")
		}
		b, err := os.ReadFile(bf)
		if err != nil {
			return pv, err
		}
		pv = ProjectVersion{Type: "gradle", File: bf}
		if m := gradleNameRe.FindSubmatch(b); m != nil {
			pv.VersionName = string(m[1])
		}
		if m := gradleCodeRe.FindSubmatch(b); m != nil {
			pv.VersionCode, _ = strconv.Atoi(string(m[1]))
		}
		if pv.VersionName == "" {
			return pv, fmt.Errorf("no versionName found in %s", filepath.Base(bf))
		}
		return pv, nil
	}
}

// SetVersion rewrites the version in a project folder. Flutter
// takes name + build number; Gradle takes name + code; Go takes
// the name only. Only the version lines change — the rest of the
// file is preserved byte for byte.
func SetVersion(folder, versionName string, versionCode int) (ProjectVersion, error) {
	pv, err := PeekVersion(folder)
	if err != nil {
		return pv, err
	}
	versionName = strings.TrimSpace(versionName)
	if versionName == "" {
		return pv, fmt.Errorf("the new version name is empty")
	}
	switch pv.Type {
	case "flutter":
		if versionCode <= 0 {
			return pv, fmt.Errorf("Flutter needs a build number too (the +N in version: name+N)")
		}
		path := filepath.Join(folder, "pubspec.yaml")
		b, err := os.ReadFile(path)
		if err != nil {
			return pv, err
		}
		out := pubspecVersionRe.ReplaceAllString(string(b), "version: "+versionName+"+"+strconv.Itoa(versionCode))
		if out == string(b) {
			return pv, fmt.Errorf("the pubspec version line was not replaced")
		}
		if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
			return pv, err
		}
	case "gradle":
		if versionCode <= 0 {
			return pv, fmt.Errorf("Gradle needs a version code too")
		}
		b, err := os.ReadFile(pv.File)
		if err != nil {
			return pv, err
		}
		content := string(b)
		if !gradleNameRe.MatchString(content) || !gradleCodeRe.MatchString(content) {
			return pv, fmt.Errorf("versionName or versionCode not found in %s", filepath.Base(pv.File))
		}
		// Splice the new values into the capture groups so the
		// file's own assignment style (= vs space, quotes) survives.
		content = spliceFirst(content, gradleNameRe, versionName)
		content = spliceFirst(content, gradleCodeRe, strconv.Itoa(versionCode))
		if err := os.WriteFile(pv.File, []byte(content), 0o644); err != nil {
			return pv, err
		}
	case "go":
		vf := filepath.Join(folder, "VERSION")
		vij := filepath.Join(folder, "versioninfo.json")
		switch {
		case fileExists(vf):
			if err := os.WriteFile(vf, []byte(versionName+"\n"), 0o644); err != nil {
				return pv, err
			}
		case fileExists(vij):
			if err := setVersionInfoVersion(vij, versionName); err != nil {
				return pv, err
			}
		default:
			if err := os.WriteFile(vf, []byte(versionName+"\n"), 0o644); err != nil {
				return pv, err
			}
		}
	}
	return PeekVersion(folder)
}

// spliceFirst replaces the first capture group of re in content
// with value, leaving the rest of the match (the assignment
// punctuation around it) untouched.
func spliceFirst(content string, re *regexp.Regexp, value string) string {
	loc := re.FindStringSubmatchIndex(content)
	if loc == nil || len(loc) < 4 {
		return content
	}
	return content[:loc[2]] + value + content[loc[3]:]
}

// setVersionInfoVersion updates StringFileInfo.FileVersion (and
// the numeric FixedFileInfo quad when the name is dotted numbers)
// inside a goversioninfo JSON file, preserving all other fields.
func setVersionInfoVersion(path, versionName string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var root map[string]any
	if err := json.Unmarshal(b, &root); err != nil {
		return fmt.Errorf("versioninfo.json could not be parsed: %w", err)
	}
	sfi, _ := root["StringFileInfo"].(map[string]any)
	if sfi == nil {
		sfi = map[string]any{}
		root["StringFileInfo"] = sfi
	}
	sfi["FileVersion"] = versionName
	if ffi, _ := root["FixedFileInfo"].(map[string]any); ffi != nil {
		if quad, ok := versionQuad(versionName); ok {
			ffi["FileVersion"] = quad
		}
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o644)
}

// versionQuad converts "1.2.3" to the {Major, Minor, Patch, Build}
// map goversioninfo uses for FixedFileInfo.FileVersion.
func versionQuad(name string) (map[string]any, bool) {
	parts := strings.Split(name, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return nil, false
	}
	nums := make([]int, 4)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		nums[i] = n
	}
	return map[string]any{"Major": nums[0], "Minor": nums[1], "Patch": nums[2], "Build": nums[3]}, true
}

// --- HTTP handlers ---------------------------------------------------

func (s *Server) handleVersionPeek(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Folder string `json:"folder"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	pv, err := PeekVersion(body.Folder)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, pv)
}

func (s *Server) handleVersionSet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Folder      string `json:"folder"`
		VersionName string `json:"versionName"`
		VersionCode int    `json:"versionCode"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	if cur := s.builds.Current(); cur != nil && cur.Status == BuildRunning {
		writeErr(w, http.StatusConflict, "A build is running — changing a version mid-build is refused.")
		return
	}
	pv, err := SetVersion(body.Folder, body.VersionName, body.VersionCode)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, pv)
}
