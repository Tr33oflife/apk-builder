package main

// Source ingest for the wizard's start screen (v0.1.1): the owner can
// drop a project source — a zip file or a whole folder — and key
// files onto the app, instead of typing paths. Key files land under
// the app's data folder on this PC; project trees land under the
// ~/ApkBuilder work base (v0.1.14 — out of %APPDATA%, see
// sourcesRoot):
//
//	keys/<name>-<id>/      dropped keystores / keyfiles (data folder)
//	sources/<name>-<id>/   dropped project trees (work base)
//
// Extraction and upload writes are path-guarded (no entry may escape
// its staging folder), and generated trees (.git, build, .dart_tool)
// are skipped and reported, never silently kept or silently dropped.

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ingestState tracks in-progress folder uploads (start -> files ->
// finish). Zip uploads and key uploads complete in one request and
// need no state.
type ingestState struct {
	mu      sync.Mutex
	folders map[string]string // upload id -> staging dir
}

// newIngestState creates the upload tracker.
func newIngestState() *ingestState {
	return &ingestState{folders: map[string]string{}}
}

// skippedDirs are generated/vendor trees never taken from a drop.
var skippedDirs = map[string]bool{".git": true, "build": true, ".dart_tool": true}

// sanitizeName makes a string safe to use as a folder name.
var unsafeNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func sanitizeName(s string) string {
	s = unsafeNameChars.ReplaceAllString(strings.TrimSpace(s), "-")
	s = strings.Trim(s, ".-")
	if s == "" {
		s = "project"
	}
	if len(s) > 60 {
		s = s[:60]
	}
	return s
}

// stagingDir creates a fresh staging folder under the data dir.
func stagingDir(kind, hint string) (string, error) {
	return stagingDirAt(filepath.Join(DataDir(), kind), hint)
}

// stagingDirAt creates a fresh staging folder under an explicit base.
func stagingDirAt(base, hint string) (string, error) {
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", err
	}
	dir := filepath.Join(base, sanitizeName(hint)+"-"+NewID())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// defaultSourcesRoot is the legacy staged-source location, used
// only by package-level tests/helpers that have no Store. Runtime
// handlers use Store.SourcesRoot so the owner can move staged
// sources off the system drive (v0.3.5). Source trees stay out of
// the %APPDATA% data folder: that heavily watched tree is where
// Kotlin's incremental caches failed to close in v0.1.13.
func defaultSourcesRoot() string {
	return filepath.Join(DefaultStorageBase(), "sources")
}

// safeJoin joins rel onto root and refuses anything that escapes root
// (zip-slip / path traversal guard). Absolute paths and any ".."
// segment are rejected outright rather than silently relocated.
func safeJoin(root, rel string) (string, error) {
	slash := filepath.ToSlash(rel)
	if strings.HasPrefix(slash, "/") || strings.HasPrefix(slash, "\\") {
		return "", fmt.Errorf("path %q is absolute", rel)
	}
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return "", fmt.Errorf("path %q escapes its folder", rel)
		}
	}
	target := filepath.Join(root, filepath.Clean("/"+slash))
	cleanRoot := filepath.Clean(root)
	if target != cleanRoot && !strings.HasPrefix(target, cleanRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("path %q escapes its folder", rel)
	}
	return target, nil
}

// firstPathSegment returns the first segment of a slash path.
func firstPathSegment(p string) string {
	p = strings.TrimPrefix(filepath.ToSlash(p), "/")
	if i := strings.Index(p, "/"); i >= 0 {
		return p[:i]
	}
	return p
}

// projectInfo is what the wizard shows after a source lands.
type projectInfo struct {
	Folder      string `json:"folder"`      // detected project root
	Name        string `json:"name"`        // pubspec project name
	VersionName string `json:"versionName"` //
	HasCodegen  bool   `json:"hasCodegen"`  // scripts/codegen.sh present
	Skipped     int    `json:"skipped"`     // generated files/folders not taken
	Type        string `json:"type"`        // "flutter" or "gradle" (v0.2.0 routes)
}

// detectProject finds the Flutter project root inside dir: dir itself
// when it holds pubspec.yaml, otherwise a single top-level subfolder
// that does. It reads the pubspec for the display name and version.
func detectProject(dir string) (projectInfo, error) {
	root := ""
	if fileExists(filepath.Join(dir, "pubspec.yaml")) {
		root = dir
	} else {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return projectInfo{}, err
		}
		for _, e := range entries {
			if e.IsDir() && fileExists(filepath.Join(dir, e.Name(), "pubspec.yaml")) {
				if root != "" {
					return projectInfo{}, fmt.Errorf("more than one project found in the drop — keep one project per drop")
				}
				root = filepath.Join(dir, e.Name())
			}
		}
	}
	if root == "" {
		// Not a Flutter project — try an Android Gradle project
		// (native Kotlin/Java): a gradle wrapper plus a root build
		// or settings file.
		if groot, gname, ok := detectGradleProject(dir); ok {
			return projectInfo{Folder: groot, Name: gname, Type: "gradle"}, nil
		}
		if groot, gname, ok := detectGoProject(dir); ok {
			return projectInfo{Folder: groot, Name: gname, Type: "go"}, nil
		}
		return projectInfo{}, fmt.Errorf("no project found in what was dropped — not a Flutter project (pubspec.yaml), an Android Gradle project (gradlew + build.gradle), or a Go project (go.mod)")
	}
	info := projectInfo{Folder: root, Name: filepath.Base(root), Type: "flutter"}
	if b, err := os.ReadFile(filepath.Join(root, "pubspec.yaml")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "name:") {
				info.Name = strings.TrimSpace(strings.TrimPrefix(line, "name:"))
				break
			}
		}
		if vname, _, err := ParsePubspecVersion(string(b)); err == nil {
			info.VersionName = vname
		}
	}
	info.HasCodegen = fileExists(filepath.Join(root, "scripts", "codegen.sh"))
	return info, nil
}

// --- Zip drop ----------------------------------------------------------

// handleSourceZip accepts one dropped zip file (raw body). The
// receive itself (body → temp file, zip open, path-safety scan)
// is synchronous so malformed drops fail fast; the slow part —
// extracting thousands of files and staging them into the warm
// folder — runs as an ingest job the UI polls (v0.7.3).
func (s *Server) handleSourceZip(w http.ResponseWriter, r *http.Request) {
	hint := r.URL.Query().Get("name")
	dir, err := stagingDirAt(s.store.SourcesRoot(), strings.TrimSuffix(hint, ".zip"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	tmp, err := os.CreateTemp("", "apkbuilder-drop-*.zip")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cleanupTmp := func() { tmp.Close(); os.Remove(tmp.Name()) }
	if _, err := io.Copy(tmp, io.LimitReader(r.Body, 3<<30)); err != nil {
		cleanupTmp()
		writeErr(w, http.StatusBadRequest, "Receiving the zip failed: "+err.Error())
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanupTmp()
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	zr, err := zip.NewReader(tmp, mustSize(tmp))
	if err != nil {
		cleanupTmp()
		writeErr(w, http.StatusBadRequest, "That file is not a readable zip: "+err.Error())
		return
	}
	// Path-safety scan up front (names only, fast): a hostile or
	// broken zip is rejected synchronously, exactly as before.
	for _, f := range zr.File {
		if skippedDirs[firstPathSegment(f.Name)] || strings.Contains(filepath.ToSlash(f.Name), "/build/") {
			continue
		}
		if _, err := safeJoin(dir, f.Name); err != nil {
			cleanupTmp()
			writeErr(w, http.StatusBadRequest, "The zip contains an unsafe path: "+f.Name)
			return
		}
	}
	job, err := s.startIngestJob()
	if err != nil {
		cleanupTmp()
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"job": true})
	go s.runZipIngest(job, tmp, zr, dir)
}

// runZipIngest syncs an accepted zip straight into the warm
// folder (v0.7.3): detection reads the archive listing plus the
// few small files it needs, and only entries whose warm copy is
// missing or changed are extracted at all. The old route —
// extract all ~4,200 files to staging, then copy them all again
// into the warm folder — wrote every byte twice per drop.
func (s *Server) runZipIngest(job *ingestJob, tmp *os.File, zr *zip.Reader, dir string) {
	defer tmp.Close()
	defer os.Remove(tmp.Name())
	_ = os.Remove(dir) // the pre-scan's staging dir stays empty in this flow; drop it if it is
	prefix, info, skipped, err := detectProjectZip(zr)
	if err != nil {
		job.fail(err)
		return
	}
	info.Skipped = skipped
	if err := s.checkNoBuildRunning(); err != nil {
		job.fail(err)
		return
	}
	folder, err := s.syncZipToWarm(zr, prefix, info, job.progress())
	if err != nil {
		job.fail(fmt.Errorf("Staging the source failed: %w", err))
		return
	}
	info.Folder = folder
	job.finish(info)
}

// detectProjectZip mirrors detectProject over an archive listing
// instead of an extracted tree: it finds the project root prefix
// ("" or "somedir/"), reads the pubspec / settings / go.mod
// entries it needs, and returns the same projectInfo the disk
// path would. Equivalence with the disk path is guarded by
// tests that run the same fixtures through both.
func detectProjectZip(zr *zip.Reader) (string, projectInfo, int, error) {
	names := map[string]*zip.File{}
	var topDirs []string
	seenTop := map[string]bool{}
	skipped := 0
	var total uint64
	for _, f := range zr.File {
		if skippedDirs[firstPathSegment(f.Name)] || strings.Contains(filepath.ToSlash(f.Name), "/build/") {
			skipped++
			continue
		}
		if f.FileInfo().IsDir() {
			continue
		}
		total += f.UncompressedSize64
		names[f.Name] = f
		if seg := firstPathSegment(f.Name); seg != f.Name && !seenTop[seg] {
			seenTop[seg] = true
			topDirs = append(topDirs, seg)
		}
	}
	if total > 3<<30 {
		return "", projectInfo{}, skipped, fmt.Errorf("The unzipped project is larger than 3 GB — drop the source without generated folders instead.")
	}
	readEntry := func(name string) (string, bool) {
		f := names[name]
		if f == nil {
			return "", false
		}
		rc, err := f.Open()
		if err != nil {
			return "", false
		}
		defer rc.Close()
		b, err := io.ReadAll(io.LimitReader(rc, 1<<20))
		if err != nil {
			return "", false
		}
		return string(b), true
	}
	// Flutter: pubspec at the root, or in exactly one top folder.
	if _, ok := names["pubspec.yaml"]; ok {
		info := projectInfo{Type: "flutter", Name: "project"}
		if b, ok := readEntry("pubspec.yaml"); ok {
			parsePubspecInto(&info, b)
		}
		_, info.HasCodegen = names["scripts/codegen.sh"]
		return "", info, skipped, nil
	}
	var pubspecDirs []string
	for _, d := range topDirs {
		if _, ok := names[d+"/pubspec.yaml"]; ok {
			pubspecDirs = append(pubspecDirs, d)
		}
	}
	if len(pubspecDirs) > 1 {
		return "", projectInfo{}, skipped, fmt.Errorf("more than one project found in the drop — keep one project per drop")
	}
	if len(pubspecDirs) == 1 {
		prefix := pubspecDirs[0] + "/"
		info := projectInfo{Type: "flutter", Name: pubspecDirs[0]}
		if b, ok := readEntry(prefix + "pubspec.yaml"); ok {
			parsePubspecInto(&info, b)
		}
		_, info.HasCodegen = names[prefix+"scripts/codegen.sh"]
		return prefix, info, skipped, nil
	}
	// Gradle: wrapper + a build/settings file at the root or in
	// a top folder (same rule as detectGradleProject).
	candidates := append([]string{""}, topDirs...)
	for _, c := range candidates {
		p := ""
		if c != "" {
			p = c + "/"
		}
		_, hasWrapper := names[p+"gradlew"]
		if _, ok := names[p+"gradlew.bat"]; ok {
			hasWrapper = true
		}
		hasBuild := false
		for _, bf := range []string{"build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts"} {
			if _, ok := names[p+bf]; ok {
				hasBuild = true
				break
			}
		}
		if hasWrapper && hasBuild {
			name := c
			if name == "" {
				name = "project"
			}
			for _, sf := range []string{"settings.gradle", "settings.gradle.kts"} {
				if b, ok := readEntry(p + sf); ok {
					if m := rootProjectNameRe.FindStringSubmatch(b); m != nil {
						name = strings.Trim(m[1], `"' `)
					}
					break
				}
			}
			return p, projectInfo{Name: name, Type: "gradle"}, skipped, nil
		}
	}
	// Go: a go.mod at the root or in a top folder.
	for _, c := range candidates {
		p := ""
		if c != "" {
			p = c + "/"
		}
		if b, ok := readEntry(p + "go.mod"); ok {
			name := c
			if name == "" {
				name = "project"
			}
			if m := goModuleRe.FindStringSubmatch(b); m != nil {
				parts := strings.Split(strings.TrimSpace(m[1]), "/")
				last := parts[len(parts)-1]
				if strings.HasPrefix(last, "v") && len(parts) > 1 {
					if _, err := strconv.Atoi(last[1:]); err == nil {
						last = parts[len(parts)-2]
					}
				}
				if last != "" {
					name = last
				}
			}
			return p, projectInfo{Name: name, Type: "go"}, skipped, nil
		}
	}
	return "", projectInfo{}, skipped, fmt.Errorf("no project found in what was dropped — not a Flutter project (pubspec.yaml), an Android Gradle project (gradlew + build.gradle), or a Go project (go.mod)")
}

// parsePubspecInto fills Name + VersionName from pubspec text —
// the same lines detectProject reads on disk.
func parsePubspecInto(info *projectInfo, text string) {
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "name:") {
			if v := strings.TrimSpace(strings.TrimPrefix(line, "name:")); v != "" {
				info.Name = v
			}
			break
		}
	}
	if vname, _, err := ParsePubspecVersion(text); err == nil {
		info.VersionName = vname
	}
}

// syncZipToWarm writes an archive's kept entries into the
// project's warm folder, skipping every entry whose warm copy
// already matches in size and timestamp, then prunes files the
// archive no longer carries (sparing the generated trees).
func (s *Server) syncZipToWarm(zr *zip.Reader, prefix string, info projectInfo, progress ingestProgress) (string, error) {
	dest := filepath.Join(s.store.SourcesRoot(), sanitizeName(info.Name)+"-warm")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return "", err
	}
	type entry struct {
		f   *zip.File
		rel string
		dir bool
	}
	var entries []entry
	newFiles := map[string]bool{}
	for _, f := range zr.File {
		if skippedDirs[firstPathSegment(f.Name)] || strings.Contains(filepath.ToSlash(f.Name), "/build/") {
			continue
		}
		if prefix != "" && !strings.HasPrefix(f.Name, prefix) {
			continue
		}
		rel := strings.TrimPrefix(f.Name, prefix)
		if rel == "" {
			continue
		}
		if f.FileInfo().IsDir() {
			entries = append(entries, entry{f, strings.TrimSuffix(rel, "/"), true})
			continue
		}
		newFiles[rel] = true
		entries = append(entries, entry{f, rel, false})
	}
	total := 0
	for _, e := range entries {
		if !e.dir {
			total++
		}
	}
	if progress != nil {
		progress("syncing", 0, total)
	}
	manifest := loadWarmManifest(dest)
	done := 0
	for _, e := range entries {
		target, err := safeJoin(dest, e.rel)
		if err != nil {
			return "", fmt.Errorf("The zip contains an unsafe path: %s", e.f.Name)
		}
		if e.dir {
			_ = os.MkdirAll(target, 0o755)
			continue
		}
		done++
		if progress != nil && (done%50 == 0 || done == total) {
			progress("syncing", done, total)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return "", err
		}
		sig := warmFileSig{Size: int64(e.f.UncompressedSize64), CRC: e.f.CRC32}
		// Skip the extraction when the warm copy is already
		// this exact content. The manifest is the authority;
		// a warm file with no entry yet (a tree that predates
		// the manifest) earns one by being hashed once.
		if st, err := os.Stat(target); err == nil && !st.IsDir() && st.Size() == sig.Size {
			if have, ok := manifest.Files[e.rel]; ok && have == sig {
				continue
			}
			if _, ok := manifest.Files[e.rel]; !ok {
				if crc, err := fileCRC32(target); err == nil && crc == sig.CRC {
					manifest.Files[e.rel] = sig
					continue
				}
			}
		}
		rc, err := e.f.Open()
		if err != nil {
			return "", fmt.Errorf("Reading the zip failed at %s", e.f.Name)
		}
		out, err := os.Create(target)
		if err != nil {
			rc.Close()
			return "", err
		}
		_, copyErr := io.Copy(out, rc)
		out.Close()
		rc.Close()
		if copyErr != nil {
			return "", fmt.Errorf("Extracting failed at %s", e.f.Name)
		}
		if !e.f.Modified.IsZero() {
			_ = os.Chtimes(target, e.f.Modified, e.f.Modified)
		}
		manifest.Files[e.rel] = sig
	}
	// Drop manifest entries for files this archive no longer
	// carries, then prune + save.
	for rel := range manifest.Files {
		if !newFiles[rel] {
			delete(manifest.Files, rel)
		}
	}
	pruneWarmTree(dest, newFiles)
	_ = manifest.save(dest)
	return dest, nil
}

// stageIntoWarm merges a freshly staged tree into the project's
// persistent warm folder (see syncWarmTree) and returns the
// folder the wizard should build from. While a build runs,
// staging a new source is refused: the running build's tree
// must not move. Errors are returned, not written — the caller
// is an ingest job (v0.7.3).
// checkNoBuildRunning refuses source staging while a build
// runs: the running build's tree must not move under it.
func (s *Server) checkNoBuildRunning() error {
	if s.builds != nil {
		if cur := s.builds.Current(); cur != nil && cur.Status == BuildRunning {
			return fmt.Errorf("A build is running — wait for it to finish before staging a new source.")
		}
	}
	return nil
}

func (s *Server) stageIntoWarm(info projectInfo, progress ingestProgress) (string, error) {
	if err := s.checkNoBuildRunning(); err != nil {
		return "", err
	}
	warm, err := s.syncWarmTree(info.Folder, info.Name, progress)
	if err != nil {
		return "", fmt.Errorf("Staging the source failed: %w", err)
	}
	if filepath.Clean(warm) != filepath.Clean(info.Folder) {
		// The upload staging root is the parent of (or equal to)
		// the detected project root; remove the whole staging dir
		// the handler created, never anything outside the sources root.
		root := s.store.SourcesRoot()
		d := info.Folder
		for filepath.Clean(filepath.Dir(d)) != filepath.Clean(root) && filepath.Dir(d) != d {
			d = filepath.Dir(d)
		}
		if filepath.Clean(filepath.Dir(d)) == filepath.Clean(root) {
			_ = os.RemoveAll(d)
		}
	}
	return warm, nil
}

// syncWarmTree merges the project tree at tempRoot into the
// persistent per-project folder under the sources root, keyed by the
// pubspec project name, and returns that folder. Files from the
// new tree overwrite; files the new tree no longer has are
// deleted — EXCEPT the generated build/ and .dart_tool/ trees,
// which survive so the next build of the next version reuses
// Gradle's and Dart's finished work instead of starting cold
// (v0.1.17 warm-tree reuse). Two projects sharing a pubspec name
// share a warm folder; the name is the project's identity.
func (s *Server) syncWarmTree(tempRoot, projectName string, progress ingestProgress) (string, error) {
	dest := filepath.Join(s.store.SourcesRoot(), sanitizeName(projectName)+"-warm")
	if filepath.Clean(tempRoot) == filepath.Clean(dest) {
		return dest, nil
	}
	// Cold fast path (v0.7.3): no warm folder yet — the staged
	// tree IS the warm tree; rename it into place instead of
	// copying every file a second time. An existing-but-empty
	// dest (left by an interrupted run) is removed first,
	// because Windows refuses to rename over any existing dir.
	if st, err := os.Stat(dest); err != nil || (st.IsDir() && dirIsEmpty(dest)) {
		if err == nil {
			_ = os.Remove(dest)
		}
		if rerr := os.Rename(tempRoot, dest); rerr == nil {
			if progress != nil {
				progress("staging", 1, 1)
			}
			// Record the manifest by hashing the tree once,
			// here at cold ingest — later syncs decide skips
			// by content (CRC), not by timestamps, which a
			// same-second same-size edit would defeat.
			m := warmManifest{Files: map[string]warmFileSig{}}
			_ = filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}
				rel, rerr := filepath.Rel(dest, path)
				if rerr != nil {
					return nil
				}
				if crc, cerr := fileCRC32(path); cerr == nil {
					if fi, ferr := d.Info(); ferr == nil {
						m.Files[filepath.ToSlash(rel)] = warmFileSig{Size: fi.Size(), CRC: crc}
					}
				}
				return nil
			})
			_ = m.save(dest)
			return dest, nil
		}
		// Rename refused (cross-volume, locks): fall through
		// to the merging copy below.
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return "", err
	}
	// Count first so progress has a total.
	total := 0
	_ = filepath.WalkDir(tempRoot, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			total++
		}
		return nil
	})
	if progress != nil {
		progress("staging", 0, total)
	}
	manifest := loadWarmManifest(dest)
	done := 0
	newFiles := map[string]bool{}
	err := filepath.WalkDir(tempRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(tempRoot, path)
		if rerr != nil {
			return rerr
		}
		relSlash := filepath.ToSlash(rel)
		newFiles[relSlash] = true
		target := filepath.Join(dest, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		done++
		if progress != nil && (done%50 == 0 || done == total) {
			progress("staging", done, total)
		}
		// Skip the copy when the warm file already holds
		// this exact content. The manifest (CRC) decides
		// when it has an entry — timestamps alone would
		// wave through a same-second, same-size edit.
		// Without an entry, size+timestamp decides this
		// once and the warm file's hash is recorded so the
		// next sync decides by content.
		if sig, ok := manifest.Files[relSlash]; ok {
			if st, serr := os.Stat(path); serr == nil && st.Size() == sig.Size {
				if crc, cerr := fileCRC32(path); cerr == nil && crc == sig.CRC {
					return nil
				}
			}
		} else if sameFileVersion(path, target) {
			if crc, cerr := fileCRC32(target); cerr == nil {
				if st, serr := os.Stat(target); serr == nil {
					manifest.Files[relSlash] = warmFileSig{Size: st.Size(), CRC: crc}
				}
			}
			return nil
		}
		crc, size, cerr := copyFileCRC(path, target)
		if cerr != nil {
			return cerr
		}
		if st, serr := os.Stat(path); serr == nil {
			_ = os.Chtimes(target, st.ModTime(), st.ModTime())
		}
		manifest.Files[relSlash] = warmFileSig{Size: size, CRC: crc}
		return nil
	})
	if err != nil {
		return "", err
	}
	for rel := range manifest.Files {
		if !newFiles[rel] {
			delete(manifest.Files, rel)
		}
	}
	pruneWarmTree(dest, newFiles)
	_ = manifest.save(dest)
	return dest, nil
}

// pruneWarmTree deletes files under dest that the new tree no
// longer carries — sparing the preserved generated trees (build/
// and .dart_tool/ survive so the next build reuses Gradle's and
// Dart's finished work) — then prunes directories the deletions
// emptied, deepest first.
func pruneWarmTree(dest string, newFiles map[string]bool) {
	_ = filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(dest, path)
		if rerr != nil {
			return nil
		}
		seg := firstPathSegment(filepath.ToSlash(rel))
		if seg == "build" || seg == ".dart_tool" {
			return nil
		}
		if relSlash := filepath.ToSlash(rel); relSlash == warmManifestName || relSlash == warmManifestName+".tmp" {
			return nil // the sync's own bookkeeping, never pruned
		}
		if !newFiles[filepath.ToSlash(rel)] {
			_ = os.Remove(path)
		}
		return nil
	})
	var dirs []string
	_ = filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && filepath.Clean(path) != filepath.Clean(dest) {
			dirs = append(dirs, path)
		}
		return nil
	})
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	for _, d := range dirs {
		seg := firstPathSegment(mustRel(dest, d))
		if seg == "build" || seg == ".dart_tool" {
			continue
		}
		_ = os.Remove(d)
	}
}

// mustRel is filepath.Rel that returns "" on error (prune helper).
func mustRel(base, path string) string {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

// mustSize returns a file's size (0 on error; zip.NewReader will fail
// cleanly on a bad size).
func mustSize(f *os.File) int64 {
	if st, err := f.Stat(); err == nil {
		return st.Size()
	}
	return 0
}

// --- Folder drop ---------------------------------------------------------

// handleSourceFolderStart opens a folder upload and returns its id
// and staging folder.
func (s *Server) handleSourceFolderStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	dir, err := stagingDirAt(s.store.SourcesRoot(), body.Name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	id := NewID()
	s.ingest.mu.Lock()
	s.ingest.folders[id] = dir
	s.ingest.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "folder": dir})
}

// handleSourceFolderFile receives one file of a folder upload. The
// relative path travels in the X-File-Path header (URL-escaped by the
// client if needed); generated trees are acknowledged but not stored.
func (s *Server) handleSourceFolderFile(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	rel := r.Header.Get("X-File-Path")
	s.ingest.mu.Lock()
	dir, ok := s.ingest.folders[id]
	s.ingest.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "Upload session not found — start the drop again.")
		return
	}
	if rel == "" {
		writeErr(w, http.StatusBadRequest, "Missing file path.")
		return
	}
	if skippedDirs[firstPathSegment(rel)] {
		writeJSON(w, http.StatusOK, map[string]bool{"skipped": true})
		return
	}
	target, err := safeJoin(dir, rel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out, err := os.Create(target)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, copyErr := io.Copy(out, io.LimitReader(r.Body, 1<<30))
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		writeErr(w, http.StatusInternalServerError, "Saving a file failed.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"saved": true})
}

// handleSourceFolderFinish closes a folder upload and detects the
// project inside it.
func (s *Server) handleSourceFolderFinish(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	s.ingest.mu.Lock()
	dir, ok := s.ingest.folders[body.ID]
	delete(s.ingest.folders, body.ID)
	s.ingest.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "Upload session not found — start the drop again.")
		return
	}
	// Detection + warm staging run as an ingest job (v0.7.3),
	// same as a zip drop — the merge can take minutes on a slow
	// disk and must not sit silent behind one request.
	job, err := s.startIngestJob()
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"job": true})
	go func() {
		info, err := detectProject(dir)
		if err != nil {
			job.fail(err)
			return
		}
		folder, err := s.stageIntoWarm(info, job.progress())
		if err != nil {
			job.fail(err)
			return
		}
		info.Folder = folder
		job.finish(info)
	}()
}

// handleInspectKeyfile shows the user what a keyfile actually
// points at (v0.4.0 — "show what's inside a picked file"): the
// alias it names and the keystore it references, resolved next
// to the keyfile, and whether that keystore is really there.
// Passwords are never returned — only that they are present.
func (s *Server) handleInspectKeyfile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeBody(r, &body); err != nil || strings.TrimSpace(body.Path) == "" {
		writeErr(w, http.StatusBadRequest, "A keyfile path is required.")
		return
	}
	kf, err := LoadKeyFile(body.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "That keyfile could not be read: "+err.Error())
		return
	}
	storePath := ""
	storeExists := false
	if kf.StoreFile != "" {
		storePath = kf.StoreFile
		if !filepath.IsAbs(storePath) {
			storePath = filepath.Join(filepath.Dir(body.Path), storePath)
		}
		if _, err := os.Stat(storePath); err == nil {
			storeExists = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"alias":        kf.KeyAlias,
		"storeFile":    kf.StoreFile,
		"storePath":    storePath,
		"storeExists":  storeExists,
		"hasPasswords": kf.StorePassword != "" || kf.KeyPassword != "",
		"keyfileName":  filepath.Base(body.Path),
	})
}

// --- Key file drop -------------------------------------------------------

// handleKeyUpload stores one dropped key file (raw body) under the
// keys staging area and reports its path and guessed kind. The file
// stays on this PC, in the app's own data folder.
func (s *Server) handleKeyUpload(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.URL.Query().Get("name"))
	if name == "" || name == "." {
		writeErr(w, http.StatusBadRequest, "Missing file name.")
		return
	}
	dir, err := stagingDir("keys", strings.TrimSuffix(name, filepath.Ext(name)))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	target := filepath.Join(dir, name)
	out, err := os.Create(target)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, copyErr := io.Copy(out, io.LimitReader(r.Body, 64<<20))
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		writeErr(w, http.StatusInternalServerError, "Saving the key file failed.")
		return
	}
	kind := "keystore"
	if strings.HasSuffix(strings.ToLower(name), ".properties") {
		kind = "keyfile"
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": target, "kind": kind, "name": name})
}

// detectGradleProject recognises an Android Gradle project inside
// dir (or a single top-level subfolder): a gradle wrapper plus a
// root build/settings file. The display name comes from
// settings.gradle's rootProject.name when present.
func detectGradleProject(dir string) (string, string, bool) {
	candidates := []string{dir}
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() {
				candidates = append(candidates, filepath.Join(dir, e.Name()))
			}
		}
	}
	for _, root := range candidates {
		hasWrapper := fileExists(filepath.Join(root, "gradlew")) || fileExists(filepath.Join(root, "gradlew.bat"))
		hasBuild := fileExists(filepath.Join(root, "build.gradle")) || fileExists(filepath.Join(root, "build.gradle.kts")) ||
			fileExists(filepath.Join(root, "settings.gradle")) || fileExists(filepath.Join(root, "settings.gradle.kts"))
		if hasWrapper && hasBuild {
			name := filepath.Base(root)
			for _, sf := range []string{"settings.gradle", "settings.gradle.kts"} {
				if b, err := os.ReadFile(filepath.Join(root, sf)); err == nil {
					if m := rootProjectNameRe.FindStringSubmatch(string(b)); m != nil {
						name = strings.Trim(m[1], `"' `)
					}
					break
				}
			}
			return root, name, true
		}
	}
	return "", "", false
}

// rootProjectNameRe matches rootProject.name = 'x' / "x" in a
// settings.gradle(.kts).
var rootProjectNameRe = regexp.MustCompile(`rootProject\.name\s*=\s*('[^']*'|"[^"]*")`)

// detectGoProject recognises a Go module (go.mod at the root or
// a single top-level subfolder). The display name is the last
// segment of the module path, minus any /vN major suffix folder.
func detectGoProject(dir string) (string, string, bool) {
	candidates := []string{dir}
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() {
				candidates = append(candidates, filepath.Join(dir, e.Name()))
			}
		}
	}
	for _, root := range candidates {
		b, err := os.ReadFile(filepath.Join(root, "go.mod"))
		if err != nil {
			continue
		}
		name := filepath.Base(root)
		if m := goModuleRe.FindStringSubmatch(string(b)); m != nil {
			parts := strings.Split(strings.TrimSpace(m[1]), "/")
			last := parts[len(parts)-1]
			if strings.HasPrefix(last, "v") && len(parts) > 1 {
				if _, err := strconv.Atoi(last[1:]); err == nil {
					last = parts[len(parts)-2]
				}
			}
			if last != "" {
				name = last
			}
		}
		return root, name, true
	}
	return "", "", false
}

var goModuleRe = regexp.MustCompile(`(?m)^module\s+(\S+)`)

// dirIsEmpty reports whether a directory has no entries.
func dirIsEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) == 0
}

// sameFileVersion reports whether dst already holds src's exact
// content version (v0.7.3): same size and a modification time
// within ZIP's 2-second timestamp granularity. Deliberately a
// heuristic — the pair it serves (zip entry mtime preserved at
// extraction, copied mtime preserved into the warm folder) makes
// unchanged files match exactly across drops.
func sameFileVersion(src, dst string) bool {
	si, err := os.Stat(src)
	if err != nil {
		return false
	}
	di, err := os.Stat(dst)
	if err != nil || di.IsDir() || si.Size() != di.Size() {
		return false
	}
	diff := si.ModTime().Sub(di.ModTime())
	return diff >= -2*time.Second && diff <= 2*time.Second
}

// --- Warm-folder content manifest (v0.7.3) -------------------------
//
// The warm folder keeps a small JSON manifest of every source
// file it holds: size + CRC-32. It exists because ZIP archives
// made by git archive stamp EVERY entry with the commit time,
// so a new version's archive gives unchanged files brand-new
// timestamps — size+mtime comparisons can never skip them. The
// CRC is printed in the archive's own directory (free to read),
// so a repeat or next-version drop can prove "this warm file is
// already that exact content" without reading or writing it.

const warmManifestName = ".apkbuilder-warm.json"

type warmFileSig struct {
	Size int64  `json:"size"`
	CRC  uint32 `json:"crc"`
}

type warmManifest struct {
	Files map[string]warmFileSig `json:"files"`
}

func loadWarmManifest(dest string) warmManifest {
	m := warmManifest{Files: map[string]warmFileSig{}}
	b, err := os.ReadFile(filepath.Join(dest, warmManifestName))
	if err != nil {
		return m
	}
	_ = json.Unmarshal(b, &m)
	if m.Files == nil {
		m.Files = map[string]warmFileSig{}
	}
	return m
}

func (m warmManifest) save(dest string) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dest, warmManifestName+".tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dest, warmManifestName))
}

// fileCRC32 streams a file's CRC-32 (IEEE) — used when the
// manifest has no entry for a warm file yet (a warm tree that
// predates the manifest) and a drop needs to know whether the
// warm copy already matches an archive entry.
func fileCRC32(path string) (uint32, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	h := crc32.NewIEEE()
	if _, err := io.Copy(h, f); err != nil {
		return 0, err
	}
	return h.Sum32(), nil
}

// copyFileCRC copies src to dst, returning the CRC-32 (IEEE)
// and size of the copied content so the warm manifest can record
// exactly what landed.
func copyFileCRC(src, dst string) (uint32, int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, 0, err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return 0, 0, err
	}
	h := crc32.NewIEEE()
	n, copyErr := io.Copy(io.MultiWriter(out, h), in)
	closeErr := out.Close()
	if copyErr != nil {
		return 0, 0, copyErr
	}
	if closeErr != nil {
		return 0, 0, closeErr
	}
	return h.Sum32(), n, nil
}
