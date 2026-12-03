package main

// GitHub repo/branch picking for the wizard's start screen (v0.1.1),
// in the shape of Codemagic's connect flow: with a token on file, the
// owner picks from their own repositories and then a branch, instead
// of typing URLs. The token is the same one used for publishing — it
// never leaves the credential store / session, and only ever travels
// in the Authorization header to api.github.com.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// repoSummary is one repository row for the picker.
type repoSummary struct {
	FullName      string `json:"fullName"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"defaultBranch"`
	CloneURL      string `json:"cloneUrl"`
	// PushedAt (v1.1.0) feeds the account watch's change
	// detection: a repo is re-probed for a manifest only
	// when this moves.
	PushedAt string `json:"pushedAt,omitempty"`
}

// listGitHubRepos returns the owner's repositories (owner affiliation,
// most recently updated first), paging the API.
func listGitHubRepos(ctx context.Context, token string) ([]repoSummary, error) {
	if token == "" {
		return nil, fmt.Errorf("no GitHub token on file — add one first (it is the same token used for publishing)")
	}
	var all []repoSummary
	for page := 1; page <= 10; page++ {
		url := fmt.Sprintf("%s/user/repos?per_page=100&page=%d&affiliation=owner&sort=updated", GitHubAPIBase, page)
		status, body, err := ghDo(ctx, http.MethodGet, url, token, nil, "")
		if err != nil {
			return nil, fmt.Errorf("asking GitHub for your repositories: %w", err)
		}
		if status == http.StatusUnauthorized {
			return nil, fmt.Errorf("GitHub rejected the token (401) — check it has repo access, then save it again")
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("asking GitHub for your repositories: GitHub answered %d", status)
		}
		var raw []struct {
			FullName      string `json:"full_name"`
			Private       bool   `json:"private"`
			DefaultBranch string `json:"default_branch"`
			CloneURL      string `json:"clone_url"`
			PushedAt      string `json:"pushed_at"`
		}
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, fmt.Errorf("reading GitHub's repository list: %w", err)
		}
		for _, r := range raw {
			all = append(all, repoSummary(r))
		}
		if len(raw) < 100 {
			break
		}
	}
	if all == nil {
		all = []repoSummary{}
	}
	return all, nil
}

// listGitHubBranches returns a repository's branch names.
func listGitHubBranches(ctx context.Context, token, repo string) ([]string, error) {
	if token == "" {
		return nil, fmt.Errorf("no GitHub token on file")
	}
	if !strings.Contains(repo, "/") {
		return nil, fmt.Errorf("repository must look like owner/name")
	}
	var names []string
	for page := 1; page <= 10; page++ {
		url := fmt.Sprintf("%s/repos/%s/branches?per_page=100&page=%d", GitHubAPIBase, repo, page)
		status, body, err := ghDo(ctx, http.MethodGet, url, token, nil, "")
		if err != nil {
			return nil, fmt.Errorf("asking GitHub for branches: %w", err)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("asking GitHub for branches: GitHub answered %d", status)
		}
		var raw []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, fmt.Errorf("reading GitHub's branch list: %w", err)
		}
		for _, b := range raw {
			names = append(names, b.Name)
		}
		if len(raw) < 100 {
			break
		}
	}
	if names == nil {
		names = []string{}
	}
	return names, nil
}

// handleGitHubRepos serves the repo picker.
func (s *Server) handleGitHubRepos(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	repos, err := listGitHubRepos(ctx, s.resolveToken())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": repos})
}

// handleGitHubBranches serves the branch picker for one repo.
func (s *Server) handleGitHubBranches(w http.ResponseWriter, r *http.Request) {
	repo := r.URL.Query().Get("repo")
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	branches, err := listGitHubBranches(ctx, s.resolveToken(), repo)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"branches": branches})
}
