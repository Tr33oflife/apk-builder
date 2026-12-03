package main

// Folder watches (v0.9.14): a watched local folder — in
// practice a Google Drive sync folder — that works both
// ways:
//
//   - DELIVERY: when a build succeeds for a profile whose
//     DeliverFolderID names a folder watch, the finished
//     APKs are copied into the folder (temp file + rename,
//     so a sync client never picks up a half-written APK).
//     Delivered record ids persist across restarts.
//   - LANDINGS: the folder is polled; every .apk that
//     appears — from a delivery, another tool, or a manual
//     drop — is verified (package, version, signer, file
//     hash) once its size is stable across two polls (a
//     sync still in flight is never read half-way) and
//     entered in the landings ledger.
//
// A missing folder (Drive not mounted, drive letter gone)
// is a waiting state, never an error storm: the poll notes
// it and tries again next cycle.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// FolderWatch is one watched folder (folder-watches.json).
type FolderWatch struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Folder  string `json:"folder"`
	Enabled bool   `json:"enabled"`
}

// Landing is one verified arrival in a watched folder.
type Landing struct {
	WatchID      string `json:"watchId"`
	File         string `json:"file"`
	SizeBytes    int64  `json:"sizeBytes"`
	Package      string `json:"package"`
	VersionName  string `json:"versionName"`
	VersionCode  int    `json:"versionCode"`
	SignerSHA256 string `json:"signerSha256"`
	SHA256       string `json:"sha256"`
	FirstSeen    string `json:"firstSeen"`
	Status       string `json:"status"` // "verified" | "unreadable"
}

type pendingFile struct {
	Size    int64
	ModUnix int64
}

// folderDrop records one processed drop archive: each
// unique zip (by SHA-256, per watch) is dispatched once,
// ever — the folder analogue of the git watcher's ledger
// guard.
type folderDrop struct {
	File       string `json:"file"`
	LedgerID   string `json:"ledgerId,omitempty"`
	NoManifest bool   `json:"noManifest,omitempty"`
	At         string `json:"at"`
}

type folderService struct {
	srv *Server

	mu        sync.Mutex
	landings  []Landing
	delivered map[string]string // record id -> delivered-at RFC3339
	drops     map[string]folderDrop
	pending   map[string]pendingFile
	status    map[string]string // watch id -> "ok" | "missing"
	lastEvent string
}

func newFolderService(srv *Server) *folderService {
	f := &folderService{
		srv:       srv,
		delivered: map[string]string{},
		drops:     map[string]folderDrop{},
		pending:   map[string]pendingFile{},
		status:    map[string]string{},
	}
	dir := srv.store.dir
	if b, err := os.ReadFile(filepath.Join(dir, "folder-landings.json")); err == nil {
		_ = json.Unmarshal(b, &f.landings)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "folder-delivered.json")); err == nil {
		_ = json.Unmarshal(b, &f.delivered)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "folder-drops.json")); err == nil {
		_ = json.Unmarshal(b, &f.drops)
	}
	if f.landings == nil {
		f.landings = []Landing{}
	}
	return f
}

func (f *folderService) persist(name string, v any) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(f.srv.store.dir, name), b, 0o644)
}

// Run polls every minute until the process exits.
func (f *folderService) Run() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	f.tick()
	for range t.C {
		f.tick()
	}
}

func (f *folderService) tick() {
	f.deliverFinished()
	f.scanLandings()
	f.scanDrops()
}

// scanDrops dispatches build drops (v0.9.16): a settled
// .zip carrying apk_builder.yaml at its project root is a
// build request, handed to the watcher's staged-drop
// dispatch — the same machinery as a manifest asset drop,
// ledger, parking and all. A zip without a manifest is
// recorded as seen and never re-examined.
func (f *folderService) scanDrops() {
	watcher := f.srv.watcher
	if watcher == nil {
		return
	}
	store := f.srv.store
	store.mu.Lock()
	watches := append([]FolderWatch(nil), store.FolderWatches...)
	store.mu.Unlock()

	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range watches {
		if !w.Enabled {
			continue
		}
		entries, err := os.ReadDir(w.Folder)
		if err != nil {
			continue // missing folder: the landings scan owns that status
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".zip") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			key := "zip|" + w.ID + "|" + e.Name()
			seen, ok := f.pending[key]
			if !ok || seen.Size != info.Size() || seen.ModUnix != info.ModTime().Unix() {
				f.pending[key] = pendingFile{Size: info.Size(), ModUnix: info.ModTime().Unix()}
				continue
			}
			path := filepath.Join(w.Folder, e.Name())
			sha, _, err := hexSHA256File(path)
			if err != nil {
				continue
			}
			identity := w.ID + "|" + sha
			if _, done := f.drops[identity]; done {
				continue
			}
			le, isDrop := watcher.DispatchFolderDrop(w, path, sha)
			rec := folderDrop{File: e.Name(), At: time.Now().Format(time.RFC3339)}
			if isDrop && le != nil {
				rec.LedgerID = le.ID
				f.lastEvent = fmt.Sprintf("Build drop in %s: %s (%s)", w.Name, e.Name(), le.State)
			} else {
				rec.NoManifest = true
			}
			f.drops[identity] = rec
			f.persist("folder-drops.json", f.drops)
		}
	}
}

// deliverFinished copies finished APKs for profiles bound
// to a folder watch. Runs off the History scan (like the
// queue reporter), so it survives restarts.
func (f *folderService) deliverFinished() {
	store := f.srv.store
	store.mu.Lock()
	watches := map[string]FolderWatch{}
	for _, w := range store.FolderWatches {
		if w.Enabled {
			watches[w.ID] = w
		}
	}
	profiles := map[string]Profile{}
	for _, p := range store.Profiles {
		profiles[p.ID] = p
	}
	history := append([]BuildRecord(nil), store.History...)
	ledger := append([]WatchLedgerEntry(nil), store.Ledger...)
	store.mu.Unlock()
	if len(watches) == 0 {
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rec := range history {
		if rec.Status != BuildSucceeded || rec.ProfileID == "" {
			continue
		}
		if _, done := f.delivered[rec.ID]; done {
			continue
		}
		prof, ok := profiles[rec.ProfileID]
		if !ok {
			// A watch build (git or folder drop) runs under a
			// transient profile id; resolve it through the
			// ledger to the donor profile it was merged from.
			for _, le := range ledger {
				if le.BuildID != rec.ID {
					continue
				}
				for _, p := range profiles {
					if strings.EqualFold(p.Name, le.ProfileName) {
						prof, ok = p, true
					}
				}
			}
		}
		if !ok || prof.DeliverFolderID == "" {
			continue
		}
		w, ok := watches[prof.DeliverFolderID]
		if !ok {
			continue
		}
		if err := deliverRecord(w, rec); err != nil {
			f.lastEvent = fmt.Sprintf("Delivery to %s failed: %v", w.Name, err)
			continue // retried next tick
		}
		f.delivered[rec.ID] = time.Now().Format(time.RFC3339)
		f.persist("folder-delivered.json", f.delivered)
		f.lastEvent = fmt.Sprintf("Delivered %s build %s to %s", prof.Name, rec.VersionName, w.Name)
	}
}

// deliverRecord copies every APK of one record into the
// watched folder via temp-then-rename.
func deliverRecord(w FolderWatch, rec BuildRecord) error {
	if _, err := os.Stat(w.Folder); err != nil {
		return fmt.Errorf("folder unavailable: %w", err)
	}
	for _, apk := range rec.APKs {
		if apk.Path == "" {
			continue
		}
		src, err := os.Open(apk.Path)
		if err != nil {
			return err
		}
		tmp := filepath.Join(w.Folder, "."+apk.File+".tmp")
		dst, err := os.Create(tmp)
		if err != nil {
			src.Close()
			return err
		}
		_, err = io.Copy(dst, src)
		src.Close()
		if cerr := dst.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(tmp)
			return err
		}
		final := filepath.Join(w.Folder, apk.File)
		_ = os.Remove(final) // Windows rename cannot overwrite
		if err := os.Rename(tmp, final); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return nil
}

// scanLandings verifies newly-settled APKs in each watched
// folder and appends them to the ledger.
func (f *folderService) scanLandings() {
	store := f.srv.store
	store.mu.Lock()
	watches := append([]FolderWatch(nil), store.FolderWatches...)
	settings := store.Settings
	store.mu.Unlock()

	tools := resolveTools(settings)
	ctx := context.Background()

	f.mu.Lock()
	defer f.mu.Unlock()
	changed := false
	for _, w := range watches {
		if !w.Enabled {
			continue
		}
		entries, err := os.ReadDir(w.Folder)
		if err != nil {
			f.status[w.ID] = "missing"
			continue
		}
		f.status[w.ID] = "ok"
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".apk") {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			key := w.ID + "|" + e.Name()
			seen, ok := f.pending[key]
			if !ok || seen.Size != info.Size() || seen.ModUnix != info.ModTime().Unix() {
				// First sighting (or still changing): record
				// and wait for a stable second sighting.
				f.pending[key] = pendingFile{Size: info.Size(), ModUnix: info.ModTime().Unix()}
				continue
			}
			// Stable across two polls: verify once per
			// (file, size, sha) identity.
			path := filepath.Join(w.Folder, e.Name())
			info2 := VerifyAPK(ctx, tools, path, "", 0, "")
			identity := key + "|" + fmt.Sprint(info.Size()) + "|" + info2.SHA256
			dupe := false
			for _, l := range f.landings {
				if l.WatchID+"|"+l.File+"|"+fmt.Sprint(l.SizeBytes)+"|"+l.SHA256 == identity {
					dupe = true
					break
				}
			}
			if dupe {
				continue
			}
			status := "verified"
			if info2.Package == "" {
				status = "unreadable"
			}
			f.landings = append([]Landing{{
				WatchID: w.ID, File: e.Name(), SizeBytes: info.Size(),
				Package: info2.Package, VersionName: info2.VersionName,
				VersionCode: info2.VersionCode, SignerSHA256: info2.SignerSHA256,
				SHA256: info2.SHA256, FirstSeen: time.Now().Format(time.RFC3339),
				Status: status,
			}}, f.landings...)
			if len(f.landings) > 200 {
				f.landings = f.landings[:200]
			}
			changed = true
			f.lastEvent = fmt.Sprintf("Landing in %s: %s %s", w.Name, e.Name(), info2.VersionName)
		}
	}
	if changed {
		f.persist("folder-landings.json", f.landings)
	}
}

// --- HTTP ------------------------------------------------

type folderWatchPayload struct {
	Watches   []FolderWatch     `json:"watches"`
	Landings  []Landing         `json:"landings"`
	Status    map[string]string `json:"status"`
	LastEvent string            `json:"lastEvent"`
}

func (f *folderService) payload() folderWatchPayload {
	store := f.srv.store
	store.mu.Lock()
	watches := append([]FolderWatch(nil), store.FolderWatches...)
	store.mu.Unlock()
	sort.Slice(watches, func(i, j int) bool { return watches[i].Name < watches[j].Name })
	f.mu.Lock()
	defer f.mu.Unlock()
	landings := f.landings
	if len(landings) > 50 {
		landings = landings[:50]
	}
	st := map[string]string{}
	for k, v := range f.status {
		st[k] = v
	}
	return folderWatchPayload{Watches: watches, Landings: landings, Status: st, LastEvent: f.lastEvent}
}

func (s *Server) handleFolderWatches(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.folders.payload())
}

func (s *Server) handleFolderWatchUpsert(w http.ResponseWriter, r *http.Request) {
	var fw FolderWatch
	if err := decodeBody(r, &fw); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	fw.Name = strings.TrimSpace(fw.Name)
	fw.Folder = strings.TrimSpace(fw.Folder)
	if fw.Name == "" || fw.Folder == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "a name and a folder are required"})
		return
	}
	store := s.store
	store.mu.Lock()
	if fw.ID == "" {
		fw.ID = NewID()
		store.FolderWatches = append(store.FolderWatches, fw)
	} else {
		found := false
		for i := range store.FolderWatches {
			if store.FolderWatches[i].ID == fw.ID {
				store.FolderWatches[i] = fw
				found = true
			}
		}
		if !found {
			store.FolderWatches = append(store.FolderWatches, fw)
		}
	}
	store.mu.Unlock()
	if err := store.SaveFolderWatches(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.folders.payload())
}

func (s *Server) handleFolderWatchDelete(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	store := s.store
	store.mu.Lock()
	kept := store.FolderWatches[:0]
	for _, fw := range store.FolderWatches {
		if fw.ID != id {
			kept = append(kept, fw)
		}
	}
	store.FolderWatches = kept
	store.mu.Unlock()
	if err := store.SaveFolderWatches(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.folders.payload())
}
