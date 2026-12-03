package main

import (
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Clean up room (v0.3.0): one inventory of everything that eats
// disk — in-tree build outputs, finished artifacts and logs in
// the output folders, and profiles whose local source folder is
// gone — plus two guarded delete actions. Nothing here touches a
// source tree itself; staged sources and caches keep their own
// endpoints. All deletes refuse while a build is running.

type cleanupOutput struct {
	ProfileID string `json:"profileId"`
	Name      string `json:"name"`
	Root      string `json:"root"`
	Bytes     int64  `json:"bytes"`
}

type cleanupFile struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Bytes   int64     `json:"bytes"`
	ModTime time.Time `json:"modTime"`
	Kind    string    `json:"kind"` // apk | exe | log
}

type cleanupFolder struct {
	Folder  string        `json:"folder"`
	Profile string        `json:"profile"`
	Files   []cleanupFile `json:"files"`
	Bytes   int64         `json:"bytes"`
}

type cleanupStale struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Folder string `json:"folder"`
}

// samePath compares two folder paths the Windows way: cleaned
// and case-insensitive.
func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func artifactKind(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".apk"):
		return "apk"
	case strings.HasSuffix(lower, ".exe"):
		return "exe"
	case strings.HasPrefix(lower, "build-") && strings.HasSuffix(lower, ".log"):
		return "log"
	}
	return ""
}

// outputFolders returns the distinct profile output folders,
// with one owning profile name each.
func (s *Server) outputFolders() []cleanupFolder {
	seen := map[string]bool{}
	var out []cleanupFolder
	for i := range s.store.Profiles {
		p := &s.store.Profiles[i]
		if p.OutputFolder == "" || seen[filepath.Clean(p.OutputFolder)] {
			continue
		}
		seen[filepath.Clean(p.OutputFolder)] = true
		out = append(out, cleanupFolder{Folder: p.OutputFolder, Profile: p.Name, Files: []cleanupFile{}})
	}
	return out
}

func (s *Server) handleCleanup(w http.ResponseWriter, r *http.Request) {
	outputs := []cleanupOutput{}
	stale := []cleanupStale{}
	for i := range s.store.Profiles {
		p := &s.store.Profiles[i]
		if root := p.EffectiveWorkFolder(); root != "" {
			if _, err := os.Stat(root); err == nil {
				bytes := dirSize(filepath.Join(root, "build")) + dirSize(filepath.Join(root, ".dart_tool"))
				outputs = append(outputs, cleanupOutput{ProfileID: p.ID, Name: p.Name, Root: root, Bytes: bytes})
			}
		}
		if p.Mode() == SourceLocal && p.LocalFolder != "" {
			if _, err := os.Stat(p.LocalFolder); os.IsNotExist(err) {
				stale = append(stale, cleanupStale{ID: p.ID, Name: p.Name, Folder: p.LocalFolder})
			}
		}
	}
	folders := s.outputFolders()
	for i := range folders {
		entries, _ := os.ReadDir(folders[i].Folder)
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			kind := artifactKind(e.Name())
			if kind == "" {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			folders[i].Files = append(folders[i].Files, cleanupFile{
				Name: e.Name(), Path: filepath.Join(folders[i].Folder, e.Name()),
				Bytes: info.Size(), ModTime: info.ModTime(), Kind: kind,
			})
			folders[i].Bytes += info.Size()
		}
		sort.Slice(folders[i].Files, func(a, b int) bool {
			return folders[i].Files[a].ModTime.After(folders[i].Files[b].ModTime)
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"outputs": outputs, "folders": folders, "stale": stale,
	})
}

func (s *Server) cleanupGuard(w http.ResponseWriter) bool {
	if run := s.builds.Current(); run != nil && run.Status == BuildRunning {
		writeErr(w, http.StatusConflict, "A build is running — clean-up can wait until it finishes.")
		return false
	}
	return true
}

// handleCleanupDeleteFile deletes ONE artifact/log file, and only
// when it sits directly inside a known profile output folder and
// is an .apk, .exe or build-*.log — the path is never trusted on
// its own.
func (s *Server) handleCleanupDeleteFile(w http.ResponseWriter, r *http.Request) {
	if !s.cleanupGuard(w) {
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeBody(r, &body); err != nil || body.Path == "" {
		writeErr(w, http.StatusBadRequest, "A file path is required.")
		return
	}
	dir := filepath.Clean(filepath.Dir(body.Path))
	allowed := false
	for _, f := range s.outputFolders() {
		if samePath(dir, f.Folder) {
			allowed = true
			break
		}
	}
	if !allowed || artifactKind(filepath.Base(body.Path)) == "" {
		writeErr(w, http.StatusBadRequest, "That file is not a build artifact in a known output folder.")
		return
	}
	info, err := os.Stat(body.Path)
	if err != nil {
		writeErr(w, http.StatusNotFound, "File not found.")
		return
	}
	if err := os.Remove(body.Path); err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not delete: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"freedBytes": info.Size()})
}

// handleCleanupPruneLogs deletes build-*.log files older than the
// given age (default 30 days) across all output folders.
func (s *Server) handleCleanupPruneLogs(w http.ResponseWriter, r *http.Request) {
	if !s.cleanupGuard(w) {
		return
	}
	var body struct {
		Days int `json:"days"`
	}
	_ = decodeBody(r, &body)
	if body.Days <= 0 {
		body.Days = 30
	}
	cutoff := time.Now().AddDate(0, 0, -body.Days)
	removed := 0
	var freed int64
	for _, f := range s.outputFolders() {
		entries, _ := os.ReadDir(f.Folder)
		for _, e := range entries {
			if e.IsDir() || artifactKind(e.Name()) != "log" {
				continue
			}
			info, err := e.Info()
			if err != nil || !info.ModTime().Before(cutoff) {
				continue
			}
			if os.Remove(filepath.Join(f.Folder, e.Name())) == nil {
				removed++
				freed += info.Size()
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": removed, "freedBytes": freed})
}
