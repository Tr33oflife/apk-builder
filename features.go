package main

// v0.1.12 owner-requested extras: a diagnostics text for bug reports
// (versions and resolved paths — never secrets) and a readout of
// the build caches with a clean-up action.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// handleDiagnostics returns a plain-text summary the owner can paste
// into a bug report. It contains versions and resolved paths only:
// no passwords, no token values (token presence is a yes/no).
func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("zip") == "1" {
		s.handleDiagnosticsZip(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(s.diagnosticsText()))
}

// diagnosticsText is the plain-text summary (v0.1.12),
// shared by the copy button and the diagnostics ZIP.
func (s *Server) diagnosticsText() string {
	tools := resolveTools(s.store.Settings)
	tokenState := "not set"
	if tok, _ := LoadGitHubToken(); tok != "" {
		tokenState = "set (stored in the OS credential store)"
	} else if s.session != "" {
		tokenState = "set (this session only)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "APK Builder diagnostics\n")
	fmt.Fprintf(&b, "App version: %s\n", AppVersion)
	fmt.Fprintf(&b, "OS: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(&b, "Data folder: %s\n", DataDir())
	fmt.Fprintf(&b, "Profiles: %d\n", len(s.store.Profiles))
	fmt.Fprintf(&b, "GitHub token: %s\n", tokenState)
	fmt.Fprintf(&b, "Flutter: %s\n", orNone(tools.Flutter))
	fmt.Fprintf(&b, "Java: %s (home %s)\n", orNone(tools.Java), orNone(tools.JavaHome))
	fmt.Fprintf(&b, "Android SDK: %s (build-tools %s)\n", orNone(tools.SDKRoot), orNone(tools.BuildTools))
	fmt.Fprintf(&b, "Git: %s\n", orNone(tools.Git))
	fmt.Fprintf(&b, "Bash: %s\n", orNone(tools.Bash))
	for _, helper := range []string{"xz", "tar", "curl"} {
		fmt.Fprintf(&b, "Helper %s: %s\n", helper, orNone(findOnBuildPath(tools, helper)))
	}
	return b.String()
}

// scrubSecretsJSON marshals v to JSON with every value
// whose key smells like a credential replaced by a
// placeholder (v1.0.0) — the diagnostics ZIP carries
// settings and profiles so a bug report is complete,
// never the secrets inside them.
func scrubSecretsJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return []byte("{}")
	}
	var scrub func(x any) any
	scrub = func(x any) any {
		switch t := x.(type) {
		case map[string]any:
			out := map[string]any{}
			for k, val := range t {
				lk := strings.ToLower(k)
				if strings.Contains(lk, "token") || strings.Contains(lk, "password") ||
					strings.Contains(lk, "secret") || strings.Contains(lk, "webhook") ||
					strings.Contains(lk, "ntfy") || strings.Contains(lk, "apikey") ||
					strings.Contains(lk, "api_key") || strings.Contains(lk, "keystore") && strings.Contains(lk, "pass") {
					out[k] = "••• redacted •••"
				} else {
					out[k] = scrub(val)
				}
			}
			return out
		case []any:
			for i, e := range t {
				t[i] = scrub(e)
			}
			return t
		}
		return x
	}
	out, err := json.MarshalIndent(scrub(generic), "", "  ")
	if err != nil {
		return []byte("{}")
	}
	return out
}

// handleDiagnosticsZip (v1.0.0): one download for a bug
// report — the diagnostics text, redacted settings and
// profiles, and the newest few build logs.
func (s *Server) handleDiagnosticsZip(w http.ResponseWriter, r *http.Request) {
	files := map[string][]byte{
		"diagnostics.txt": []byte(s.diagnosticsText()),
		"settings.json":   scrubSecretsJSON(s.store.Settings),
		"profiles.json":   scrubSecretsJSON(s.store.Profiles),
	}
	s.store.mu.Lock()
	var logs []string
	for _, rec := range s.store.History {
		if rec.LogFile != "" {
			logs = append(logs, rec.LogFile)
		}
		if len(logs) >= 5 {
			break
		}
	}
	s.store.mu.Unlock()
	for _, lf := range logs {
		if data, err := os.ReadFile(lf); err == nil {
			files["logs/"+filepath.Base(lf)] = data
		}
	}
	zipBytes, err := writeBackupZip(files)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "building the diagnostics zip: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=apk-builder-diagnostics.zip")
	_, _ = w.Write(zipBytes)
}

func orNone(s string) string {
	if s == "" {
		return "(not found)"
	}
	return s
}

// cacheRoots names the folders whose growth the owner can see and
// clear: the pub cache and the Gradle user-home caches.
func cacheRoots() []struct{ ID, Label, Path string } {
	home, _ := os.UserHomeDir()
	pub := os.Getenv("PUB_CACHE")
	if pub == "" {
		if runtime.GOOS == "windows" {
			if lad := os.Getenv("LOCALAPPDATA"); lad != "" {
				pub = filepath.Join(lad, "Pub", "Cache")
			}
		}
		if pub == "" {
			pub = filepath.Join(home, ".pub-cache")
		}
	}
	gradleHome := os.Getenv("GRADLE_USER_HOME")
	if gradleHome == "" {
		gradleHome = filepath.Join(home, ".gradle")
	}
	return []struct{ ID, Label, Path string }{
		{"pub", "Pub cache", pub},
		{"gradle", "Gradle caches", filepath.Join(gradleHome, "caches")},
	}
}

// dirSize sums file sizes under root (missing root = 0).
func dirSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			if info, ierr := d.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// handleCleanOutputs deletes a profile's generated build outputs
// (build/ and .dart_tool/ inside its work folder) — the deliberate
// reset for poisoned-cache failures. Everything Gradle needs to
// rebuild is re-created on the next run; sources are never touched.
func (s *Server) handleCleanOutputs(w http.ResponseWriter, r *http.Request) {
	if run := s.builds.Current(); run != nil && run.Status == BuildRunning {
		writeErr(w, http.StatusConflict, "A build is running — clean-up can wait until it finishes.")
		return
	}
	profile, ok := s.store.FindProfile(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "Profile not found.")
		return
	}
	root := profile.EffectiveWorkFolder()
	if root == "" {
		writeErr(w, http.StatusBadRequest, "This profile has no work folder yet.")
		return
	}
	var freed int64
	for _, sub := range []string{"build", ".dart_tool"} {
		target := filepath.Join(root, sub)
		freed += dirSize(target)
		if err := os.RemoveAll(target); err != nil {
			writeErr(w, http.StatusInternalServerError, "Could not delete "+target+": "+err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"freedBytes": freed})
}

// handleListSources lists the staged source trees with their sizes
// and which profile (if any) builds from each — the disk-reclaim
// view. Staged trees are large; this walks them, so it is called
// on demand, not polled.
func (s *Server) handleListSources(w http.ResponseWriter, r *http.Request) {
	type sourceInfo struct {
		Name    string `json:"name"`
		Path    string `json:"path"`
		Bytes   int64  `json:"bytes"`
		Profile string `json:"profile,omitempty"`
	}
	out := []sourceInfo{}
	root := s.store.SourcesRoot()
	entries, _ := os.ReadDir(root)
	s.store.mu.Lock()
	byPath := map[string]string{}
	for _, p := range s.store.Profiles {
		if p.LocalFolder != "" {
			byPath[p.LocalFolder] = p.Name
		}
	}
	s.store.mu.Unlock()
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(root, e.Name())
		out = append(out, sourceInfo{Name: e.Name(), Path: path, Bytes: dirSize(path), Profile: byPath[path]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bytes > out[j].Bytes })
	writeJSON(w, http.StatusOK, map[string]any{"sources": out})
}

// handleDeleteSource removes one staged source tree by name.
func (s *Server) handleDeleteSource(w http.ResponseWriter, r *http.Request) {
	if run := s.builds.Current(); run != nil && run.Status == BuildRunning {
		writeErr(w, http.StatusConflict, "A build is running — removal can wait until it finishes.")
		return
	}
	name := r.PathValue("name")
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		writeErr(w, http.StatusBadRequest, "Bad source name.")
		return
	}
	target := filepath.Join(s.store.SourcesRoot(), name)
	if !dirExists(target) {
		writeErr(w, http.StatusNotFound, "That staged source is gone already.")
		return
	}
	if err := os.RemoveAll(target); err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not remove it: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
}

// handleCaches reports cache sizes as JSON.
func (s *Server) handleCaches(w http.ResponseWriter, r *http.Request) {
	type cacheInfo struct {
		ID    string `json:"id"`
		Label string `json:"label"`
		Path  string `json:"path"`
		Bytes int64  `json:"bytes"`
	}
	out := []cacheInfo{}
	for _, c := range cacheRoots() {
		out = append(out, cacheInfo{c.ID, c.Label, c.Path, dirSize(c.Path)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	writeJSON(w, http.StatusOK, map[string]any{"caches": out})
}

// handleCachesClean empties the named caches ("pub", "gradle", "all").
func (s *Server) handleCachesClean(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Which string `json:"which"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "Bad request.")
		return
	}
	cleaned := []string{}
	for _, c := range cacheRoots() {
		if body.Which != "all" && body.Which != c.ID {
			continue
		}
		if err := os.RemoveAll(c.Path); err != nil {
			writeErr(w, http.StatusInternalServerError, "Could not clear "+c.Label+": "+err.Error())
			return
		}
		_ = os.MkdirAll(c.Path, 0o755)
		cleaned = append(cleaned, c.Label)
	}
	if len(cleaned) == 0 {
		writeErr(w, http.StatusBadRequest, "Unknown cache: "+body.Which)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cleaned": cleaned})
}
