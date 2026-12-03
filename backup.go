package main

// Backup / restore (v0.6.0). One ZIP carries everything that
// makes this installation itself: profiles, settings, history,
// the update-check state, and the dropped key files staged under
// keys/. That ZIP contains keyfiles (with their passwords) and
// keystores — it is a secret, and the UI says so.
//
// Work folders, staged sources and build outputs are NOT in the
// backup: they are large and re-creatable, and profiles point at
// them by path.

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// backupJSONNames are the store documents a backup carries.
var backupJSONNames = []string{"profiles.json", "settings.json", "history.json", "update-check.json"}

// collectBackup gathers the current backup payload as name → bytes.
func (s *Server) collectBackup() (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, name := range backupJSONNames {
		b, err := os.ReadFile(filepath.Join(s.store.dir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		files[name] = b
	}
	keysRoot := filepath.Join(s.store.dir, "keys")
	if dirExists(keysRoot) {
		err := filepath.Walk(keysRoot, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(s.store.dir, path)
			if err != nil {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[filepath.ToSlash(rel)] = b
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// writeBackupZip renders the payload as a ZIP archive.
func writeBackupZip(files map[string][]byte) ([]byte, error) {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(files[n]); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// backupPayloadOK reports whether an import entry name is one a
// backup may carry — nothing outside the whitelist is ever
// written to disk.
func backupPayloadOK(name string) bool {
	for _, n := range backupJSONNames {
		if name == n {
			return true
		}
	}
	if strings.HasPrefix(name, "keys/") {
		clean := filepath.ToSlash(filepath.Clean(name))
		return clean == name && !strings.Contains(clean, "..")
	}
	return false
}

func (s *Server) handleBackupExport(w http.ResponseWriter, r *http.Request) {
	files, err := s.collectBackup()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Reading the current data failed: "+err.Error())
		return
	}
	z, err := writeBackupZip(files)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Building the backup failed: "+err.Error())
		return
	}
	name := "apkbuilder-backup-" + time.Now().Format("2006-01-02") + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	_, _ = w.Write(z)
}

func (s *Server) handleBackupImport(w http.ResponseWriter, r *http.Request) {
	if cur := s.builds.Current(); cur != nil && cur.Status == BuildRunning {
		writeErr(w, http.StatusConflict, "A build is running — restore is refused until it finishes.")
		return
	}
	if len(s.builds.Queue()) > 0 {
		writeErr(w, http.StatusConflict, "Builds are queued — restore is refused until the queue is empty.")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "The backup could not be read.")
		return
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "That file is not a ZIP backup.")
		return
	}
	incoming := map[string][]byte{}
	for _, f := range zr.File {
		name := filepath.ToSlash(f.Name)
		if !backupPayloadOK(name) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			writeErr(w, http.StatusBadRequest, "The backup entry "+name+" could not be read.")
			return
		}
		b, err := io.ReadAll(io.LimitReader(rc, 32<<20))
		rc.Close()
		if err != nil {
			writeErr(w, http.StatusBadRequest, "The backup entry "+name+" could not be read.")
			return
		}
		incoming[name] = b
	}
	// A backup must carry profiles and settings, and they must
	// parse as this app's documents — validate before touching
	// anything on disk.
	var probeProfiles []Profile
	if b, ok := incoming["profiles.json"]; !ok {
		writeErr(w, http.StatusBadRequest, "That backup has no profiles.json — it is not an APK Builder backup.")
		return
	} else if len(b) == 0 || json.Unmarshal(b, &probeProfiles) != nil {
		writeErr(w, http.StatusBadRequest, "The backup's profiles.json does not parse.")
		return
	}
	var probeSettings Settings
	if b, ok := incoming["settings.json"]; !ok {
		writeErr(w, http.StatusBadRequest, "That backup has no settings.json — it is not an APK Builder backup.")
		return
	} else if len(b) == 0 || json.Unmarshal(b, &probeSettings) != nil {
		writeErr(w, http.StatusBadRequest, "The backup's settings.json does not parse.")
		return
	}

	// Safety copy of the current state first: a bad restore must
	// never be able to take the working setup down with it.
	if current, err := s.collectBackup(); err == nil {
		if z, err := writeBackupZip(current); err == nil {
			_ = os.WriteFile(filepath.Join(s.store.dir, "pre-import-backup.zip"), z, 0o600)
		}
	}

	s.store.mu.Lock()
	for name, b := range incoming {
		dst := filepath.Join(s.store.dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			s.store.mu.Unlock()
			writeErr(w, http.StatusInternalServerError, "Writing "+name+" failed: "+err.Error())
			return
		}
		if err := os.WriteFile(dst, b, 0o600); err != nil {
			s.store.mu.Unlock()
			writeErr(w, http.StatusInternalServerError, "Writing "+name+" failed: "+err.Error())
			return
		}
	}
	fresh, err := LoadStore(s.store.dir)
	if err != nil {
		s.store.mu.Unlock()
		writeErr(w, http.StatusInternalServerError, "The restored data could not be reloaded: "+err.Error())
		return
	}
	s.store.Profiles = fresh.Profiles
	s.store.Settings = fresh.Settings
	s.store.History = fresh.History
	counts := map[string]any{"profiles": len(fresh.Profiles), "history": len(fresh.History)}
	s.store.mu.Unlock()

	restored := make([]string, 0, len(incoming))
	for n := range incoming {
		restored = append(restored, n)
	}
	sort.Strings(restored)
	writeJSON(w, http.StatusOK, map[string]any{"restored": restored, "counts": counts, "note": "The previous setup was saved as pre-import-backup.zip in the data folder."})
}
