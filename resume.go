package main

// Fast Resume (v0.1.17): the dependency, codegen and test steps are
// pure functions of the source tree and the profile's commands.
// When a run completes them, it leaves a checkpoint in the work
// folder holding a fingerprint of everything those steps depend
// on. A later build of the same profile with Fast Resume on and an
// unchanged fingerprint skips straight to signing + build — the
// two-minute-plus codegen and the pub get stop being a per-attempt
// tax on a Gradle failure.
//
// The fingerprint covers pubspec.yaml/lock, the profile's codegen
// and test commands, its dart defines, and a size+mtime stamp of
// every file under lib/ and scripts/ EXCEPT generated outputs
// (.g.dart / .freezed.dart / .gr.dart — codegen rewrites those, so
// letting them into the stamp would invalidate the checkpoint the
// moment codegen ran). It is a convenience heuristic for the
// owner's own tree, not a cryptographic proof.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// resumeCheckpoint is the on-disk record that the pre-build steps
// completed for one exact input fingerprint. It lives in the app's
// data folder, NOT in the work tree: a file dropped into a git
// work folder would trip the builder's own dirty-tree guard on
// the next build.
type resumeCheckpoint struct {
	ProfileID   string `json:"profileId"`
	WorkFolder  string `json:"workFolder"`
	Fingerprint string `json:"fingerprint"`
	// Linkage (v0.9.11): a hash of the generated plugin
	// linkage pub get produced (.flutter-plugins-dependencies
	// + .dart_tool/package_config.json), captured when the
	// checkpoint was saved. The original mechanism certified
	// only the INPUTS; the 2026-11-13 failure lived in these
	// outputs, which nothing ever re-checked.
	Linkage string `json:"linkage,omitempty"`
	SavedAt string `json:"savedAt"`
}

// checkpointPath is where one profile's checkpoint is stored.
func checkpointPath(profile Profile) string {
	return filepath.Join(DataDir(), "resume", profile.ID+".json")
}

// buildFingerprint hashes everything the Dependencies/Codegen/Tests
// steps depend on in the work folder wf for this profile.
func buildFingerprint(wf string, profile Profile) string {
	h := sha256.New()
	for _, name := range []string{"go.mod", "go.sum", "versioninfo.json", "pubspec.yaml", "pubspec.lock",
		"settings.gradle", "settings.gradle.kts", "build.gradle", "build.gradle.kts",
		"gradle.properties",
		filepath.Join("app", "build.gradle"), filepath.Join("app", "build.gradle.kts"),
		filepath.Join("gradle", "wrapper", "gradle-wrapper.properties"),
		// The Flutter route's Android side (v0.9.11): before
		// this, a change under android/ invalidated nothing.
		filepath.Join("android", "settings.gradle"), filepath.Join("android", "settings.gradle.kts"),
		filepath.Join("android", "build.gradle"), filepath.Join("android", "build.gradle.kts"),
		filepath.Join("android", "app", "build.gradle"), filepath.Join("android", "app", "build.gradle.kts"),
		filepath.Join("android", "gradle.properties"),
		filepath.Join("android", "gradle", "wrapper", "gradle-wrapper.properties")} {
		if b, err := os.ReadFile(filepath.Join(wf, name)); err == nil {
			fmt.Fprintf(h, "%s:%x\n", name, sha256.Sum256(b))
		}
	}
	fmt.Fprintf(h, "codegen:%s\ntests:%s\n", profile.CodegenCommand, profile.TestCommand)
	// Go route: the module root's own .go files are sources too.
	if gos, _ := filepath.Glob(filepath.Join(wf, "*.go")); gos != nil {
		sort.Strings(gos)
		for _, g := range gos {
			if fi, err := os.Stat(g); err == nil {
				fmt.Fprintf(h, "rootgo %s %d %d\n", filepath.Base(g), fi.Size(), fi.ModTime().UnixNano())
			}
		}
	}
	keys := make([]string, 0, len(profile.DartDefines))
	for k := range profile.DartDefines {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "define:%s=%s\n", k, profile.DartDefines[k])
	}
	for _, sub := range []string{"lib", "scripts", filepath.Join("app", "src")} {
		root := filepath.Join(wf, sub)
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			name := d.Name()
			if strings.HasSuffix(name, ".g.dart") || strings.HasSuffix(name, ".freezed.dart") || strings.HasSuffix(name, ".gr.dart") {
				return nil // generated output — codegen's product, not its input
			}
			info, ierr := d.Info()
			if ierr != nil {
				return nil
			}
			rel, rerr := filepath.Rel(wf, path)
			if rerr != nil {
				return nil
			}
			fmt.Fprintf(h, "file:%s:%d:%d\n", filepath.ToSlash(rel), info.Size(), info.ModTime().UnixNano())
			return nil
		})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// saveCheckpoint records that the pre-build steps completed for
// this profile, work folder and fingerprint.
func saveCheckpoint(profile Profile, wf, fingerprint string) error {
	cp := resumeCheckpoint{
		ProfileID:   profile.ID,
		WorkFolder:  wf,
		Fingerprint: fingerprint,
		Linkage:     linkageHash(wf),
		SavedAt:     time.Now().Format(time.RFC3339),
	}
	b, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(checkpointPath(profile)), 0o755); err != nil {
		return err
	}
	return os.WriteFile(checkpointPath(profile), b, 0o644)
}

// checkpointMatches reports whether a checkpoint exists for this
// profile, work folder and fingerprint.
func checkpointMatches(profile Profile, wf, fingerprint string) bool {
	b, err := os.ReadFile(checkpointPath(profile))
	if err != nil {
		return false
	}
	var cp resumeCheckpoint
	if json.Unmarshal(b, &cp) != nil {
		return false
	}
	if cp.ProfileID != profile.ID || cp.WorkFolder != wf || cp.Fingerprint != fingerprint {
		return false
	}
	// Linkage drift after the checkpoint was saved (a clean,
	// a re-stage, another tool in the tree) voids the resume.
	if cp.Linkage != "" && cp.Linkage != linkageHash(wf) {
		return false
	}
	return true
}

// linkageHash hashes the generated plugin-linkage files in
// wf. A missing file hashes as its name + "missing", so a
// deletion changes the hash like any edit.
func linkageHash(wf string) string {
	h := sha256.New()
	for _, rel := range []string{".flutter-plugins-dependencies", filepath.Join(".dart_tool", "package_config.json")} {
		b, err := os.ReadFile(filepath.Join(wf, rel))
		if err != nil {
			fmt.Fprintf(h, "%s:missing\n", rel)
			continue
		}
		fmt.Fprintf(h, "%s:%x\n", rel, sha256.Sum256(b))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// pluginLinkageOK verifies the generated plugin linkage on
// disk is complete for the packages pub resolved: every
// package whose directory carries an Android build file (an
// Android plugin) must be named in the android plugin list
// of .flutter-plugins-dependencies. That file is what the
// Flutter Gradle loader reads to link plugin subprojects
// (sentry_flutter's io.sentry:sentry-android among them)
// into the app build; when it is stale, the build runs
// --no-pub straight into unresolved references.
func pluginLinkageOK(wf string) (bool, string) {
	depsBytes, err := os.ReadFile(filepath.Join(wf, ".flutter-plugins-dependencies"))
	if err != nil {
		return false, "the generated plugin linkage (.flutter-plugins-dependencies) is missing"
	}
	var deps struct {
		Plugins map[string][]struct {
			Name string `json:"name"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(depsBytes, &deps); err != nil {
		return false, "the generated plugin linkage (.flutter-plugins-dependencies) is unreadable"
	}
	linked := map[string]bool{}
	for _, p := range deps.Plugins["android"] {
		linked[p.Name] = true
	}
	pcBytes, err := os.ReadFile(filepath.Join(wf, ".dart_tool", "package_config.json"))
	if err != nil {
		return false, "the package map (.dart_tool/package_config.json) is missing"
	}
	var pc struct {
		Packages []struct {
			Name    string `json:"name"`
			RootURI string `json:"rootUri"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(pcBytes, &pc); err != nil {
		return false, "the package map (.dart_tool/package_config.json) is unreadable"
	}
	pcDir := filepath.Join(wf, ".dart_tool")
	for _, pkg := range pc.Packages {
		dir := resolveRootURI(pcDir, pkg.RootURI)
		if dir == "" || filepath.Clean(dir) == filepath.Clean(wf) {
			continue // the project itself, or an off-disk root
		}
		if fileExists(filepath.Join(dir, "android", "build.gradle")) || fileExists(filepath.Join(dir, "android", "build.gradle.kts")) {
			if !linked[pkg.Name] {
				return false, "plugin " + pkg.Name + " has an Android side but is missing from the generated plugin linkage"
			}
		}
	}
	return true, ""
}

// resolveRootURI turns a package_config rootUri into a disk
// path: file:// URIs (pub cache) or paths relative to the
// .dart_tool folder. Anything else resolves to "".
func resolveRootURI(base, uri string) string {
	if u, err := url.Parse(uri); err == nil && u.Scheme == "file" {
		p, err := url.PathUnescape(u.Path)
		if err != nil {
			return ""
		}
		if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
			p = p[1:] // file:///C:/… → C:/…
		}
		return filepath.FromSlash(p)
	}
	if strings.Contains(uri, "://") {
		return ""
	}
	return filepath.Join(base, filepath.FromSlash(uri))
}
