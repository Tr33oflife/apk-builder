package main

// Git-watch HTTP handlers (v0.7.0): the registry, the ledger,
// and the owner's actions on parked entries.

import (
	"net/http"
	"strings"
)

func (s *Server) handleListWatches(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	resp := map[string]any{
		"watches": s.store.Watches,
		"ledger":  s.store.Ledger,
	}
	s.store.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSaveWatch(w http.ResponseWriter, r *http.Request) {
	var e WatchEntry
	if err := decodeBody(r, &e); err != nil {
		writeErr(w, http.StatusBadRequest, "That watch could not be read.")
		return
	}
	e.Repo = strings.TrimSpace(e.Repo)
	if e.Repo == "" {
		writeErr(w, http.StatusBadRequest, "A watch needs a repository (owner/repo or a git URL).")
		return
	}
	if e.Mode != "bound" {
		e.Mode = "manifest"
		e.Action = ""
		e.RefKind = ""
	} else {
		if e.RefKind != "tags" {
			e.RefKind = "branch"
		}
		if e.Action != "download" && e.Action != "build" {
			e.Action = "notify"
		}
	}
	if e.Branch == "" && e.RefKind != "tags" {
		e.Branch = "main"
	}
	s.store.mu.Lock()
	if e.ID == "" {
		e.ID = NewID()
		s.store.Watches = append(s.store.Watches, e)
	} else {
		found := false
		for i := range s.store.Watches {
			if s.store.Watches[i].ID == e.ID {
				// Poll state survives edits — a repo/branch change
				// is a new watch (delete + add), not an edit.
				e.LastSeenSHA = s.store.Watches[i].LastSeenSHA
				e.Baselined = s.store.Watches[i].Baselined
				e.LastPoll = s.store.Watches[i].LastPoll
				s.store.Watches[i] = e
				found = true
				break
			}
		}
		if !found {
			s.store.Watches = append(s.store.Watches, e)
		}
	}
	s.store.mu.Unlock()
	if err := s.store.SaveWatches(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, e)
}

func (s *Server) handleDeleteWatch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.store.mu.Lock()
	before := len(s.store.Watches)
	kept := s.store.Watches[:0]
	for _, e := range s.store.Watches {
		if e.ID != id {
			kept = append(kept, e)
		}
	}
	s.store.Watches = kept
	s.store.mu.Unlock()
	if len(s.store.Watches) == before {
		writeErr(w, http.StatusNotFound, "That watch is gone.")
		return
	}
	_ = s.store.SaveWatches()
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleWatchPoll(w http.ResponseWriter, r *http.Request) {
	if s.watcher == nil {
		writeErr(w, http.StatusInternalServerError, "The watcher is not running.")
		return
	}
	go s.watcher.PollNow()
	writeJSON(w, http.StatusAccepted, map[string]bool{"started": true})
}

func (s *Server) handleWatchRelease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		LedgerID      string `json:"ledgerId"`
		StorePassword string `json:"storePassword"`
		KeyPassword   string `json:"keyPassword"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	if err := s.watcher.Release(body.LedgerID, body.StorePassword, body.KeyPassword); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"released": true})
}

func (s *Server) handleWatchResolve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		LedgerID     string `json:"ledgerId"`
		Mode         string `json:"mode"`
		ProfileID    string `json:"profileId"`
		KeystorePath string `json:"keystorePath"`
		KeyFilePath  string `json:"keyfilePath"`
		KeyAlias     string `json:"keyAlias"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	if err := s.watcher.ResolveProfile(body.LedgerID, body.Mode, body.ProfileID, body.KeystorePath, body.KeyFilePath, body.KeyAlias); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"resolved": true})
}

func (s *Server) handleWatchDismiss(w http.ResponseWriter, r *http.Request) {
	var body struct {
		LedgerID string `json:"ledgerId"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	if err := s.watcher.Dismiss(body.LedgerID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"dismissed": true})
}
