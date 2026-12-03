package main

// New watched project wizard (v1.0.1): one submission creates
// the project profile and the bound git watch that builds it,
// so starting a watched project no longer needs a seeded
// build or the two-form path (profile editor first, then the
// watch form, which only accepts existing profiles). The
// profile comes from the queue recipe machinery
// (createProfileFromSpec, v0.9.43) — the seeded shape: work
// and output folders under the storage base, route defaults,
// the named branch. Project-specific setup (keystore, publish
// target, delivery folder) stays on the profile editor, which
// the UI offers to open straight after.

import (
	"fmt"
	"net/http"
	"strings"
)

type newProjectRequest struct {
	Repo   string `json:"repo"`
	Name   string `json:"name,omitempty"`
	Branch string `json:"branch,omitempty"`
	Route  string `json:"route"`
}

// projectNameFromRepo derives a default profile name from a
// repo reference: the repo half of "owner/repo", else the last
// path segment of the clone URL without ".git".
func projectNameFromRepo(ownerRepo, cloneURL string) string {
	if ownerRepo != "" {
		if i := strings.LastIndex(ownerRepo, "/"); i >= 0 {
			return ownerRepo[i+1:]
		}
		return ownerRepo
	}
	name := cloneURL
	if i := strings.LastIndexAny(name, "/\\"); i >= 0 {
		name = name[i+1:]
	}
	return strings.TrimSuffix(name, ".git")
}

func (s *Server) handleNewWatchedProject(w http.ResponseWriter, r *http.Request) {
	var req newProjectRequest
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "That project could not be read.")
		return
	}
	repo := strings.TrimSpace(req.Repo)
	if repo == "" {
		writeErr(w, http.StatusBadRequest, "A project needs a repository (owner/repo or a git URL).")
		return
	}
	ownerRepo, cloneURL := parseRepoRef(repo)
	if cloneURL == "" || strings.ContainsAny(cloneURL, " \t\r\n") {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("The repository %q is not a URL a clone can use.", repo))
		return
	}
	route := strings.ToLower(strings.TrimSpace(req.Route))
	switch route {
	case "flutter", "gradle", "go":
	default:
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("The route %q is not one of flutter, gradle, go.", req.Route))
		return
	}
	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		branch = "main"
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = projectNameFromRepo(ownerRepo, cloneURL)
	}
	if name == "" {
		writeErr(w, http.StatusBadRequest, "The project needs a name.")
		return
	}

	// Resolve the profile before creating anything: reuse the
	// profile that already builds this repo; refuse a name that
	// belongs to a different repo (createProfileFromSpec would
	// hand it back by name, silently binding the watch to the
	// wrong project); refuse a duplicate watch outright.
	s.store.mu.Lock()
	var profile *Profile
	nameTaken := false
	for i := range s.store.Profiles {
		p := s.store.Profiles[i]
		if sameRepo(p.RepoURL, cloneURL) {
			cp := p
			profile = &cp
		}
		if strings.EqualFold(p.Name, name) {
			nameTaken = true
		}
	}
	alreadyWatched := false
	for _, we := range s.store.Watches {
		if we.bound() && we.Action == "build" && sameRepo(we.Repo, repo) &&
			strings.EqualFold(firstNonEmpty(we.Branch, "main"), branch) {
			alreadyWatched = true
		}
	}
	s.store.mu.Unlock()
	if alreadyWatched {
		writeErr(w, http.StatusConflict, "That repository and branch are already watched — the watch is in the list above.")
		return
	}
	created := false
	if profile == nil {
		if nameTaken {
			writeErr(w, http.StatusConflict, fmt.Sprintf("A profile named %q already exists for a different repository — give this project a different name.", name))
			return
		}
		q := s.queue
		if q == nil {
			q = newQueueService(s)
		}
		p, err := q.createProfileFromSpec(queueJob{
			Profile: name,
			Branch:  branch,
			Spec:    &queueProfileSpec{Repo: cloneURL, Route: route, Branch: branch},
		})
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		profile = &p
		created = true
	}

	entry := WatchEntry{
		ID:          NewID(),
		Repo:        repo,
		Branch:      branch,
		Mode:        "bound",
		RefKind:     "branch",
		ProfileID:   profile.ID,
		Action:      "build",
		Enabled:     true,
		PollSeconds: 120,
	}
	s.store.mu.Lock()
	s.store.Watches = append(s.store.Watches, entry)
	s.store.mu.Unlock()
	if err := s.store.SaveWatches(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"profile": profile,
		"watch":   entry,
		"created": created,
	})
}
