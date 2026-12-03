package main

// Remote build queue (v0.9.13) — the middleman the owner
// asked for: a small Cloudflare Worker holds build jobs
// posted over HTTPS (by Igor, or by the owner from the queue
// page); this service polls it, claims jobs, and builds them
// with profiles that already exist on this PC. Results are
// reported back from the History records, so a build that
// parks for its signing password and is released later still
// reports when it finishes — even across app restarts.
//
// Trust shape (same as the git watcher): a job can only name
// an existing profile and carry build parameters. Signing
// passwords NEVER travel through the queue — a job whose
// profile needs them parks here until the owner types them
// into the app, exactly like a watch drop.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// queueJob mirrors the Worker's job record.
// queueProfileSpec is a job's optional profile recipe
// (v0.9.43): when the named profile does not exist on this
// PC, the app creates it from the spec and builds — a new
// app no longer needs a watch or a hands-on profile setup
// before its first queued build. Signing material is never
// part of a spec: passwords do not travel the queue, and a
// created profile that needs them parks like any other.
type queueProfileSpec struct {
	Repo        string `json:"repo"`
	Route       string `json:"route"`
	PublishRepo string `json:"publishRepo"`
	Branch      string `json:"branch"`
}

type queueJob struct {
	ID          string            `json:"id"`
	Profile     string            `json:"profile"`
	Spec        *queueProfileSpec `json:"spec,omitempty"`
	Branch      string            `json:"branch"`
	SHA         string            `json:"sha"`
	VersionName string            `json:"versionName"`
	VersionCode int               `json:"versionCode"`
	Publish     bool              `json:"publish"`
	Quick       bool              `json:"quick"`
	Note        string            `json:"note"`
	Status      string            `json:"status"`
	Detail      string            `json:"detail"`
	Error       string            `json:"error"`
	ReleaseURL  string            `json:"releaseUrl"`
	Artifacts   []string          `json:"artifacts"`
	CreatedAt   string            `json:"createdAt"`
}

// parkedQueueJob is a claimed job waiting for its signing
// passwords, persisted so it survives restarts.
type parkedQueueJob struct {
	Job      queueJob    `json:"job"`
	Req      queueReqDTO `json:"req"`
	ParkedAt string      `json:"parkedAt"`
}

// queueReqDTO is the persisted form of the build parameters
// (BuildRequest itself carries live-only fields).
type queueReqDTO struct {
	ProfileID   string `json:"profileId"`
	Branch      string `json:"branch"`
	CommitSHA   string `json:"commitSha"`
	VersionName string `json:"versionName"`
	VersionCode int    `json:"versionCode"`
	Publish     bool   `json:"publish"`
	Quick       bool   `json:"quick"`
}

func (d queueReqDTO) request(jobID string) BuildRequest {
	pub := d.Publish
	return BuildRequest{
		ProfileID:       d.ProfileID,
		Branch:          d.Branch,
		CommitSHA:       d.CommitSHA,
		VersionName:     d.VersionName,
		VersionCode:     d.VersionCode,
		PublishOverride: &pub,
		Quick:           d.Quick,
		QueueJobID:      jobID,
		Origin:          "queue",
	}
}

type queueClient struct {
	base  string
	token string
	http  *http.Client
}

func (c *queueClient) do(method, path string, body any, out any) error {
	var buf *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		buf = bytes.NewReader(b)
	} else {
		buf = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, c.base+path, buf)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("queue answered %s for %s %s", resp.Status, method, path)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (c *queueClient) queued() ([]queueJob, error) {
	var res struct {
		Jobs []queueJob `json:"jobs"`
	}
	if err := c.do("GET", "/api/jobs?status=queued", nil, &res); err != nil {
		return nil, err
	}
	return res.Jobs, nil
}

func (c *queueClient) claim(id string) error {
	return c.do("POST", "/api/jobs/"+id+"/claim", map[string]bool{}, nil)
}

func (c *queueClient) postStatus(id string, body map[string]any) error {
	return c.do("POST", "/api/jobs/"+id+"/status", body, nil)
}

// queueService is the poller + reporter + parked-job keeper.
type queueService struct {
	srv *Server

	mu        sync.Mutex
	lastPoll  string
	lastEvent string
	reported  map[string]bool
	parked    []parkedQueueJob
}

func newQueueService(srv *Server) *queueService {
	q := &queueService{srv: srv, reported: map[string]bool{}}
	q.loadState()
	return q
}

func (q *queueService) statePath(name string) string {
	return filepath.Join(DataDir(), name)
}

func (q *queueService) loadState() {
	if b, err := os.ReadFile(q.statePath("queue-reported.json")); err == nil {
		var ids []string
		if json.Unmarshal(b, &ids) == nil {
			for _, id := range ids {
				q.reported[id] = true
			}
		}
	}
	if b, err := os.ReadFile(q.statePath("queue-parked.json")); err == nil {
		_ = json.Unmarshal(b, &q.parked)
	}
}

func (q *queueService) saveState() {
	ids := make([]string, 0, len(q.reported))
	for id := range q.reported {
		ids = append(ids, id)
	}
	if b, err := json.Marshal(ids); err == nil {
		_ = os.WriteFile(q.statePath("queue-reported.json"), b, 0o644)
	}
	if b, err := json.Marshal(q.parked); err == nil {
		_ = os.WriteFile(q.statePath("queue-parked.json"), b, 0o644)
	}
}

// configured returns the client when the queue is enabled and
// both the URL and a token are present.
func (q *queueService) configured() (*queueClient, bool) {
	st := q.srv.store.Settings
	if !st.QueueEnabled || strings.TrimSpace(st.QueueURL) == "" {
		return nil, false
	}
	tok, err := LoadQueueToken()
	if err != nil || tok == "" {
		return nil, false
	}
	return &queueClient{
		base:  strings.TrimRight(strings.TrimSpace(st.QueueURL), "/"),
		token: tok,
		http:  &http.Client{Timeout: 20 * time.Second},
	}, true
}

func (q *queueService) note(event string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.lastEvent = event
}

// Run polls forever (started from main alongside the watcher).
func (q *queueService) Run() {
	for {
		q.tick()
		time.Sleep(45 * time.Second)
	}
}

// tick is one poll cycle: report any finished queue builds,
// then claim the oldest waiting job.
func (q *queueService) tick() {
	client, ok := q.configured()
	if !ok {
		return
	}
	q.mu.Lock()
	q.lastPoll = time.Now().Format(time.RFC3339)
	q.mu.Unlock()

	q.reportFinished(client)

	jobs, err := client.queued()
	if err != nil {
		q.note("poll failed: " + err.Error())
		return
	}
	if len(jobs) == 0 {
		return
	}
	job := jobs[0]
	if err := client.claim(job.ID); err != nil {
		q.note("claim failed: " + err.Error())
		return
	}
	q.note("claimed job " + job.ID + " (" + job.Profile + ")")
	q.dispatch(client, job)
}

// dispatch resolves the profile and either starts the build
// or parks the job for its signing passwords.
func (q *queueService) dispatch(client *queueClient, job queueJob) {
	profile, found := q.findProfile(job.Profile)
	if !found && job.Spec != nil {
		created, err := q.createProfileFromSpec(job)
		if err != nil {
			_ = client.postStatus(job.ID, map[string]any{
				"status": "failed",
				"error":  "The job's profile recipe could not be used: " + err.Error(),
			})
			q.note("job " + job.ID + ": profile recipe refused: " + err.Error())
			return
		}
		profile, found = created, true
		q.note("job " + job.ID + ": created profile " + created.Name + " from the job's recipe")
	}
	if !found {
		_ = client.postStatus(job.ID, map[string]any{
			"status": "failed",
			"error":  "No profile named \"" + job.Profile + "\" exists in APK Builder on this PC.",
		})
		q.note("job " + job.ID + ": unknown profile " + job.Profile)
		return
	}
	dto := queueReqDTO{
		ProfileID:   profile.ID,
		Branch:      job.Branch,
		CommitSHA:   job.SHA,
		VersionName: job.VersionName,
		VersionCode: job.VersionCode,
		Publish:     job.Publish,
		Quick:       job.Quick,
	}
	if needsPassword(profile) {
		q.mu.Lock()
		q.parked = append(q.parked, parkedQueueJob{
			Job:      job,
			Req:      dto,
			ParkedAt: time.Now().Format(time.RFC3339),
		})
		q.saveState()
		q.mu.Unlock()
		_ = client.postStatus(job.ID, map[string]any{
			"status": "parked",
			"detail": "Needs the signing password — release it in APK Builder (Watches room → Remote queue).",
		})
		q.note("job " + job.ID + " parked: needs signing password")
		q.srv.notify("Build waiting for its password", job.Profile+" (remote queue) — release it in the Watches room.")
		q.srv.startSound()
		return
	}
	if _, err := q.srv.builds.Start(dto.request(job.ID)); err != nil {
		_ = client.postStatus(job.ID, map[string]any{
			"status": "failed", "error": "Build could not start: " + err.Error(),
		})
		q.note("job " + job.ID + " start failed: " + err.Error())
		return
	}
	_ = client.postStatus(job.ID, map[string]any{
		"status": "building", "detail": "Building " + profile.Name + " on this PC",
	})
	q.note("job " + job.ID + " building (" + profile.Name + ")")
}

func (q *queueService) findProfile(nameOrID string) (Profile, bool) {
	for _, p := range q.srv.store.Profiles {
		if p.ID == nameOrID {
			return p, true
		}
	}
	for _, p := range q.srv.store.Profiles {
		if strings.EqualFold(p.Name, nameOrID) {
			return p, true
		}
	}
	return Profile{}, false
}

// reportFinished posts outcomes for History records that
// answer queue jobs and have not been reported yet.
func (q *queueService) reportFinished(client *queueClient) {
	q.srv.store.mu.Lock()
	history := make([]BuildRecord, len(q.srv.store.History))
	copy(history, q.srv.store.History)
	q.srv.store.mu.Unlock()
	for _, rec := range history {
		if rec.QueueJobID == "" {
			continue
		}
		q.mu.Lock()
		done := q.reported[rec.QueueJobID]
		q.mu.Unlock()
		if done {
			continue
		}
		body := map[string]any{"detail": "Finished on this PC"}
		if rec.Status == BuildSucceeded {
			body["status"] = "done"
			names := []string{}
			for _, a := range rec.APKs {
				if a.File != "" {
					names = append(names, a.File)
				}
			}
			body["artifacts"] = names
			if len(rec.APKs) > 0 && rec.APKs[0].SignerSHA256 != "" {
				body["signer"] = rec.APKs[0].SignerSHA256
			}
			if rec.Published != "" {
				body["releaseUrl"] = rec.Published
			}
		} else {
			body["status"] = "failed"
			msg := rec.Error
			if rec.FailureSummary != "" {
				msg = rec.FailureSummary
			}
			if msg == "" {
				msg = "Build " + rec.Status
			}
			body["error"] = msg
		}
		if err := client.postStatus(rec.QueueJobID, body); err != nil {
			q.note("report for job " + rec.QueueJobID + " failed: " + err.Error())
			continue
		}
		q.mu.Lock()
		q.reported[rec.QueueJobID] = true
		q.saveState()
		q.mu.Unlock()
		q.note("job " + rec.QueueJobID + " reported " + body["status"].(string))
	}
}

// release starts a parked job with the passwords the owner
// typed into the app. The reporter picks up its finish.
func (q *queueService) release(jobID, storePW, keyPW string) error {
	q.mu.Lock()
	idx := -1
	var parked parkedQueueJob
	for i, p := range q.parked {
		if p.Job.ID == jobID {
			idx, parked = i, p
			break
		}
	}
	q.mu.Unlock()
	if idx < 0 {
		return fmt.Errorf("no parked queue job %s", jobID)
	}
	req := parked.Req.request(jobID)
	req.StorePassword = storePW
	req.KeyPassword = keyPW
	if _, err := q.srv.builds.Start(req); err != nil {
		return err
	}
	q.mu.Lock()
	q.parked = append(q.parked[:idx], q.parked[idx+1:]...)
	q.saveState()
	q.mu.Unlock()
	if client, ok := q.configured(); ok {
		_ = client.postStatus(jobID, map[string]any{
			"status": "building", "detail": "Released from APK Builder — building",
		})
	}
	q.note("job " + jobID + " released from the app")
	return nil
}

// status is the Settings/Watches view of the service.
// parkedCount reports how many claimed jobs are waiting for
// their signing password (v0.9.17, for the build status bar).
func (q *queueService) parkedCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.parked)
}

func (q *queueService) status() map[string]any {
	_, configured := q.configured()
	tok, _ := LoadQueueToken()
	q.mu.Lock()
	defer q.mu.Unlock()
	parked := make([]map[string]any, 0, len(q.parked))
	for _, p := range q.parked {
		parked = append(parked, map[string]any{
			"jobId":    p.Job.ID,
			"profile":  p.Job.Profile,
			"note":     p.Job.Note,
			"parkedAt": p.ParkedAt,
		})
	}
	return map[string]any{
		"enabled":    q.srv.store.Settings.QueueEnabled,
		"url":        q.srv.store.Settings.QueueURL,
		"hasToken":   tok != "",
		"configured": configured,
		"lastPoll":   q.lastPoll,
		"lastEvent":  q.lastEvent,
		"parked":     parked,
	}
}

// --- HTTP handlers (registered in routes()) -----------------

func (s *Server) handleQueueStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.queue.status())
}

func (s *Server) handleQueueSetToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	token := strings.TrimSpace(body.Token)
	if err := StoreQueueToken(token); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if token != "" {
		if err := verifyStoredToken(LoadQueueToken, token); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	writeJSON(w, http.StatusOK, s.queue.status())
}

func (s *Server) handleQueueDeleteToken(w http.ResponseWriter, r *http.Request) {
	_ = DeleteQueueToken()
	writeJSON(w, http.StatusOK, s.queue.status())
}

func (s *Server) handleQueueRelease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		JobID         string `json:"jobId"`
		StorePassword string `json:"storePassword"`
		KeyPassword   string `json:"keyPassword"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	if err := s.queue.release(body.JobID, body.StorePassword, body.KeyPassword); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, s.queue.status())
}

// createProfileFromSpec builds and stores a profile from a
// job's recipe (v0.9.43). The shape mirrors the seeded
// profiles: folders under the storage base named by the
// profile's slug, route defaults, no signing material.
// Validation is authoritative here — the queue Worker's
// checks are shape-only.
func (q *queueService) createProfileFromSpec(job queueJob) (Profile, error) {
	spec := job.Spec
	name := strings.TrimSpace(job.Profile)
	if name == "" {
		return Profile{}, fmt.Errorf("the job names no profile")
	}
	repo := strings.TrimSpace(spec.Repo)
	if repo == "" || strings.ContainsAny(repo, " \t\r\n") {
		return Profile{}, fmt.Errorf("the recipe's repo is missing or malformed")
	}
	if !strings.Contains(repo, "://") && !strings.HasPrefix(repo, "git@") && !filepath.IsAbs(repo) {
		return Profile{}, fmt.Errorf("the recipe's repo %q is not a URL or path a clone can use", repo)
	}
	route := strings.ToLower(strings.TrimSpace(spec.Route))
	switch route {
	case "flutter", "gradle", "go":
	default:
		return Profile{}, fmt.Errorf("the recipe's route %q is not one of flutter, gradle, go", spec.Route)
	}
	publishRepo := strings.TrimSpace(spec.PublishRepo)
	if publishRepo != "" && (!strings.Contains(publishRepo, "/") || strings.ContainsAny(publishRepo, " \t")) {
		return Profile{}, fmt.Errorf("the recipe's publish target %q is not owner/repo", publishRepo)
	}
	slug := profileSlug(name)
	if slug == "" {
		return Profile{}, fmt.Errorf("the profile name %q yields no folder name", name)
	}
	base := q.srv.store.StorageBase()
	p := Profile{
		ID:            NewID(),
		Name:          name,
		ProjectType:   route,
		RepoURL:       repo,
		DefaultBranch: firstNonEmpty(firstNonEmpty(job.Branch, spec.Branch), "main"),
		WorkFolder:    filepath.Join(base, "work", slug),
		OutputFolder:  filepath.Join(base, "output", slug),
		PublishRepo:   publishRepo,
	}
	if route == "flutter" {
		p.ABIs = []string{"armeabi-v7a", "arm64-v8a"}
		p.NamePattern = DefaultNamePattern
		p.TagPattern = DefaultTagPattern
	}
	store := q.srv.store
	store.mu.Lock()
	for _, existing := range store.Profiles {
		if strings.EqualFold(existing.Name, name) {
			store.mu.Unlock()
			return existing, nil
		}
	}
	store.Profiles = append(store.Profiles, p)
	store.mu.Unlock()
	if err := store.SaveProfiles(); err != nil {
		return Profile{}, fmt.Errorf("the profile could not be saved: %w", err)
	}
	return p, nil
}

// profileSlug reduces a profile name to its folder slug —
// letters and digits only ("House Remote" -> "HouseRemote",
// the seeded profiles' convention).
func profileSlug(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
