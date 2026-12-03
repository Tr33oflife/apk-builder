package main

// The demo build (v1.0.0): a new user's first success
// should take two minutes and none of their own projects.
// The demo is a tiny Gradle app hosted in a public repo;
// this endpoint finds or creates its profile — through
// the same recipe machinery the build queue uses — and
// starts a build. The project signs itself (its release
// build uses the debug signing config, the standard demo
// arrangement), so no keystore is involved and nothing is
// published.

import (
	"net/http"
)

const demoRepoURL = "https://github.com/Tr33oflife/apk-builder-demo.git"

func (s *Server) handleDemo(w http.ResponseWriter, r *http.Request) {
	var profID string
	s.store.mu.Lock()
	for _, p := range s.store.Profiles {
		if p.RepoURL == demoRepoURL {
			profID = p.ID
			break
		}
	}
	s.store.mu.Unlock()
	if profID == "" {
		job := queueJob{
			Profile: "Demo App",
			Branch:  "main",
			Spec:    &queueProfileSpec{Repo: demoRepoURL, Route: "gradle", Branch: "main"},
		}
		created, err := s.queue.createProfileFromSpec(job)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "creating the demo profile: "+err.Error())
			return
		}
		profID = created.ID
	}
	run, err := s.builds.Start(BuildRequest{ProfileID: profID, Origin: "demo"})
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profileId": profID, "runId": run.ID})
}
