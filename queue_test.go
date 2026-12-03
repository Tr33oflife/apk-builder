package main

// Remote build-queue tests (v0.9.13): a fake queue server
// (httptest) plus the fake build world prove the whole loop —
// claim → build → report, and claim → park → release →
// build → report — without the real Worker.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeQueue struct {
	mu    sync.Mutex
	jobs  map[string]*queueJob
	order []string
	posts []string // "jobID status" log of status posts
}

func newFakeQueue() *fakeQueue { return &fakeQueue{jobs: map[string]*queueJob{}} }

func (f *fakeQueue) add(j queueJob) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j.Status = "queued"
	f.jobs[j.ID] = &j
	f.order = append(f.order, j.ID)
}

func (f *fakeQueue) statusOf(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j, ok := f.jobs[id]; ok {
		return j.Status
	}
	return ""
}

func (f *fakeQueue) errorOf(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j, ok := f.jobs[id]; ok {
		return j.Error
	}
	return ""
}

func (f *fakeQueue) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer builder-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		out := []queueJob{}
		for _, id := range f.order {
			j := f.jobs[id]
			if r.URL.Query().Get("status") == "" || j.Status == r.URL.Query().Get("status") {
				out = append(out, *j)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jobs": out})
	})
	mux.HandleFunc("/api/jobs/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer builder-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/jobs/"), "/")
		id := parts[0]
		f.mu.Lock()
		defer f.mu.Unlock()
		j, ok := f.jobs[id]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if len(parts) == 2 && parts[1] == "claim" {
			if j.Status != "queued" {
				http.Error(w, "not queued", http.StatusConflict)
				return
			}
			j.Status = "claimed"
			_ = json.NewEncoder(w).Encode(map[string]any{"job": j})
			return
		}
		if len(parts) == 2 && parts[1] == "status" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if s, _ := body["status"].(string); s != "" {
				j.Status = s
				f.posts = append(f.posts, id+" "+s)
			}
			if e, _ := body["error"].(string); e != "" {
				j.Error = e
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"job": j})
			return
		}
		http.Error(w, "bad route", http.StatusNotFound)
	})
	return mux
}

func queueTestWorld(t *testing.T, mutate func(*Profile)) (*queueService, *fakeQueue) {
	t.Helper()
	t.Setenv("APKBUILDER_DATA_DIR", t.TempDir())
	store, profile := setupFakeWorld(t, "flutter test")
	if mutate != nil {
		mutate(&profile)
		store.Profiles[0] = profile
	}
	fq := newFakeQueue()
	ts := httptest.NewServer(fq.handler(t))
	t.Cleanup(ts.Close)
	store.Settings.QueueEnabled = true
	store.Settings.QueueURL = ts.URL
	if err := StoreQueueToken("builder-token"); err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store, builds: NewBuildManager(store)}
	q := newQueueService(srv)
	srv.queue = q
	return q, fq
}

// waitReported polls the reporter until the job reaches a
// final posted status or the deadline passes.
func waitReported(t *testing.T, q *queueService, fq *fakeQueue, id string) string {
	t.Helper()
	client, ok := q.configured()
	if !ok {
		t.Fatal("queue not configured in test")
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		q.reportFinished(client)
		if s := fq.statusOf(id); s == "done" || s == "failed" {
			return s
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fq.statusOf(id)
}

func TestQueueJobBuildsAndReports(t *testing.T) {
	q, fq := queueTestWorld(t, func(p *Profile) { p.Unsigned = true })
	fq.add(queueJob{ID: "job-a", Profile: "Fake"})
	q.tick()
	if got := waitReported(t, q, fq, "job-a"); got != "done" {
		t.Fatalf("job-a final status = %q (error: %s), want done", got, fq.errorOf("job-a"))
	}
}

func TestQueueJobParksAndReleases(t *testing.T) {
	q, fq := queueTestWorld(t, nil) // fake profile needs passwords
	fq.add(queueJob{ID: "job-b", Profile: "Fake"})
	q.tick()
	if got := fq.statusOf("job-b"); got != "parked" {
		t.Fatalf("job-b status = %q, want parked", got)
	}
	if len(q.parked) != 1 {
		t.Fatalf("parked entries = %d, want 1", len(q.parked))
	}
	if err := q.release("job-b", plantedStorePW, plantedKeyPW); err != nil {
		t.Fatal(err)
	}
	if got := waitReported(t, q, fq, "job-b"); got != "done" {
		t.Fatalf("job-b after release = %q (error: %s), want done", got, fq.errorOf("job-b"))
	}
}

func TestQueueJobUnknownProfile(t *testing.T) {
	q, fq := queueTestWorld(t, nil)
	fq.add(queueJob{ID: "job-c", Profile: "No Such Profile"})
	q.tick()
	if got := fq.statusOf("job-c"); got != "failed" {
		t.Fatalf("job-c status = %q, want failed", got)
	}
	if !strings.Contains(fq.errorOf("job-c"), "No profile named") {
		t.Fatalf("job-c error = %q, want the unknown-profile message", fq.errorOf("job-c"))
	}
}

// TestQueueJobCreatesProfileFromSpec (v0.9.43): a job
// naming an unknown profile WITH a recipe creates the
// profile and flows into the normal pipeline — here it
// parks, because a fresh Flutter profile has no signing
// material on file. The created profile's fields are the
// recipe's, with folders under the storage base.
func TestQueueJobCreatesProfileFromSpec(t *testing.T) {
	q, fq := queueTestWorld(t, nil)
	repo := q.srv.store.Profiles[0].RepoURL
	fq.add(queueJob{ID: "job-spec", Profile: "New App", Spec: &queueProfileSpec{
		Repo: repo, Route: "flutter", PublishRepo: "Tr33oflife/new-app",
	}})
	q.tick()
	if got := fq.statusOf("job-spec"); got != "parked" {
		t.Fatalf("job-spec status = %q (error: %s), want parked (created profile, no signing material)", got, fq.errorOf("job-spec"))
	}
	created, found := q.findProfile("New App")
	if !found {
		t.Fatal("the recipe's profile was not created")
	}
	if created.RepoURL != repo || created.Type() != "flutter" || created.PublishRepo != "Tr33oflife/new-app" {
		t.Errorf("created profile = %+v, want the recipe's repo/route/publish target", created)
	}
	if !strings.HasSuffix(created.WorkFolder, filepath.Join("work", "NewApp")) ||
		!strings.HasSuffix(created.OutputFolder, filepath.Join("output", "NewApp")) {
		t.Errorf("created folders = %q / %q, want the storage-base slug folders", created.WorkFolder, created.OutputFolder)
	}
	if len(created.ABIs) != 2 || created.DefaultBranch != "main" {
		t.Errorf("created profile ABIs/branch = %v / %q, want the flutter defaults", created.ABIs, created.DefaultBranch)
	}
}

// TestQueueJobBadSpecFailsClean (v0.9.43): an unusable
// recipe fails the job with the reason and creates
// nothing.
func TestQueueJobBadSpecFailsClean(t *testing.T) {
	q, fq := queueTestWorld(t, nil)
	before := len(q.srv.store.Profiles)
	fq.add(queueJob{ID: "job-badspec", Profile: "Nope App", Spec: &queueProfileSpec{
		Repo: "https://github.com/Tr33oflife/nope.git", Route: "banana",
	}})
	q.tick()
	if got := fq.statusOf("job-badspec"); got != "failed" {
		t.Fatalf("job-badspec status = %q, want failed", got)
	}
	if !strings.Contains(fq.errorOf("job-badspec"), "recipe could not be used") {
		t.Fatalf("job-badspec error = %q, want the recipe refusal", fq.errorOf("job-badspec"))
	}
	if len(q.srv.store.Profiles) != before {
		t.Fatalf("a bad recipe created a profile (%d -> %d)", before, len(q.srv.store.Profiles))
	}
}

// TestQueueJobSpecIgnoredWhenProfileExists (v0.9.43): a
// recipe never rewrites a profile that is already there.
func TestQueueJobSpecIgnoredWhenProfileExists(t *testing.T) {
	q, fq := queueTestWorld(t, func(p *Profile) { p.Unsigned = true })
	before := len(q.srv.store.Profiles)
	fq.add(queueJob{ID: "job-spec2", Profile: "Fake", Spec: &queueProfileSpec{
		Repo: "https://github.com/Tr33oflife/elsewhere.git", Route: "gradle",
	}})
	q.tick()
	if got := waitReported(t, q, fq, "job-spec2"); got != "done" {
		t.Fatalf("job-spec2 final status = %q (error: %s), want done", got, fq.errorOf("job-spec2"))
	}
	if len(q.srv.store.Profiles) != before {
		t.Fatalf("a recipe for an existing profile created another (%d -> %d)", before, len(q.srv.store.Profiles))
	}
	if p, _ := q.findProfile("Fake"); strings.Contains(p.RepoURL, "elsewhere") {
		t.Errorf("the existing profile was rewritten by the recipe: %q", p.RepoURL)
	}
}
