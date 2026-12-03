package main

// v1.0.1 — the New watched project wizard: one submission
// creates the profile (queue recipe machinery) and the bound
// build watch together.

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

type wizardResponse struct {
	Profile Profile    `json:"profile"`
	Watch   WatchEntry `json:"watch"`
	Created bool       `json:"created"`
}

func wizardPost(t *testing.T, srv *Server, body string) (*httptest.ResponseRecorder, wizardResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/watches/new-project", strings.NewReader(body))
	srv.handleNewWatchedProject(rec, req)
	var out wizardResponse
	if rec.Code == 200 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode wizard response: %v", err)
		}
	}
	return rec, out
}

func TestWizardCreatesProfileAndWatch(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	rec, out := wizardPost(t, srv, `{"repo":"Tr33oflife/tv-launcher","route":"gradle","branch":"main"}`)
	if rec.Code != 200 {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	if !out.Created {
		t.Fatal("expected created=true for a fresh repo")
	}
	if out.Profile.Name != "tv-launcher" {
		t.Fatalf("profile name = %q, want the repo name", out.Profile.Name)
	}
	if out.Profile.ProjectType != "gradle" || out.Profile.DefaultBranch != "main" {
		t.Fatalf("profile route/branch = %q/%q", out.Profile.ProjectType, out.Profile.DefaultBranch)
	}
	if !strings.Contains(out.Profile.RepoURL, "github.com/Tr33oflife/tv-launcher") {
		t.Fatalf("profile repo = %q, want the clone URL", out.Profile.RepoURL)
	}
	w := out.Watch
	if !w.bound() || w.Action != "build" || w.ProfileID != out.Profile.ID || !w.Enabled {
		t.Fatalf("watch = %+v, want a bound build watch on the new profile", w)
	}
	if w.Baselined || w.LastSeenSHA != "" {
		t.Fatal("a fresh watch must start un-baselined so its first poll only records the head")
	}
	if len(store.Profiles) != 1 || len(store.Watches) != 1 {
		t.Fatalf("store holds %d profiles / %d watches, want 1/1", len(store.Profiles), len(store.Watches))
	}
}

func TestWizardDuplicateWatchRefused(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	if rec, _ := wizardPost(t, srv, `{"repo":"owner/app","route":"flutter"}`); rec.Code != 200 {
		t.Fatalf("first: status %d", rec.Code)
	}
	rec, _ := wizardPost(t, srv, `{"repo":"https://github.com/owner/app.git","route":"flutter"}`)
	if rec.Code != 409 {
		t.Fatalf("duplicate via URL form: status %d, want 409 (body %s)", rec.Code, rec.Body.String())
	}
	if len(store.Watches) != 1 {
		t.Fatalf("watches = %d, want still 1", len(store.Watches))
	}
}

func TestWizardReusesProfileForSameRepo(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	// A profile for the repo already exists (say, made in the
	// profile editor); the wizard must bind to it, not fork it.
	q := newQueueService(srv)
	existing, err := q.createProfileFromSpec(queueJob{
		Profile: "Existing App",
		Spec:    &queueProfileSpec{Repo: "https://github.com/owner/app.git", Route: "gradle", Branch: "main"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, out := wizardPost(t, srv, `{"repo":"owner/app","route":"gradle","name":"Another Name"}`)
	if rec.Code != 200 {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	if out.Created || out.Profile.ID != existing.ID {
		t.Fatalf("created=%v profile=%q, want the existing profile reused", out.Created, out.Profile.ID)
	}
	if len(store.Profiles) != 1 {
		t.Fatalf("profiles = %d, want 1", len(store.Profiles))
	}
}

func TestWizardNameCollisionRefused(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	if rec, _ := wizardPost(t, srv, `{"repo":"owner/one","route":"go","name":"Shared"}`); rec.Code != 200 {
		t.Fatalf("first: status %d", rec.Code)
	}
	rec, _ := wizardPost(t, srv, `{"repo":"owner/two","route":"go","name":"Shared"}`)
	if rec.Code != 409 {
		t.Fatalf("name collision: status %d, want 409 (body %s)", rec.Code, rec.Body.String())
	}
	if len(store.Profiles) != 1 || len(store.Watches) != 1 {
		t.Fatalf("store holds %d/%d, want 1/1 — nothing extra created", len(store.Profiles), len(store.Watches))
	}
}

func TestWizardValidation(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	for _, body := range []string{
		`{"repo":"","route":"gradle"}`,
		`{"repo":"owner/app","route":"rust"}`,
		`{"repo":"owner/app","route":""}`,
	} {
		if rec, _ := wizardPost(t, srv, body); rec.Code != 400 {
			t.Fatalf("%s: status %d, want 400", body, rec.Code)
		}
	}
	if len(store.Profiles) != 0 || len(store.Watches) != 0 {
		t.Fatal("invalid submissions must create nothing")
	}
}

func TestProjectNameFromRepo(t *testing.T) {
	cases := []struct{ ownerRepo, cloneURL, want string }{
		{"Tr33oflife/tv-launcher", "https://github.com/Tr33oflife/tv-launcher.git", "tv-launcher"},
		{"", "https://example.com/some/thing.git", "thing"},
		{"", "/home/user/projects/localapp", "localapp"},
		{"solo", "https://github.com/solo.git", "solo"},
	}
	for _, c := range cases {
		if got := projectNameFromRepo(c.ownerRepo, c.cloneURL); got != c.want {
			t.Errorf("projectNameFromRepo(%q, %q) = %q, want %q", c.ownerRepo, c.cloneURL, got, c.want)
		}
	}
}
