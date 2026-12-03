package main

// The build runner (SPEC sections 5 and 9). One build at a time. It
// mirrors the pipeline the project's cloud builds already run:
//
//	sync source -> pub get -> codegen -> tests -> signing setup ->
//	per-ABI flutter build -> name + collect -> verify
//
// Every command's output streams into a per-build log (redacted for
// the keystore passwords before it is stored or shown), and the
// signing files written for the build are deleted on every exit path.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Build statuses.
const (
	BuildRunning   = "running"
	BuildSucceeded = "succeeded"
	BuildFailed    = "failed"
	BuildCancelled = "cancelled"
)

// StepState is one pipeline step's display state.
type StepState struct {
	Name       string `json:"name"`
	Status     string `json:"status"` // pending | running | ok | failed | skipped
	DurationMs int64  `json:"durationMs,omitempty"`
	ElapsedMs  int64  `json:"elapsedMs,omitempty"` // live, for the running step

	startedAt time.Time // unexported: when the step entered "running"
}

// BuildRecord is the durable history entry for one build (running
// builds live only in BuildRun; the record is written at the end).
type BuildRecord struct {
	ID          string    `json:"id"`
	ProfileID   string    `json:"profileId"`
	ProfileName string    `json:"profileName"`
	Branch      string    `json:"branch"`
	Status      string    `json:"status"` // succeeded | failed | cancelled
	StartedAt   string    `json:"startedAt"`
	EndedAt     string    `json:"endedAt"`
	VersionName string    `json:"versionName"`
	FailedStep  string    `json:"failedStep,omitempty"`
	Error       string    `json:"error,omitempty"`
	LogFile     string    `json:"logFile,omitempty"`
	APKs        []APKInfo `json:"apks,omitempty"`
	Published   string    `json:"published,omitempty"` // release URL once published
	// PublishWanted is the dispatch's EFFECTIVE publish
	// intent (v0.9.33), stamped when the record is
	// created: the per-build override when the dispatch
	// carried one, else the profile's AutoPublish. A
	// pointer so "never stamped" (records from before
	// v0.9.33) reads differently from a stamped false.
	// History Retry re-applies it — a retried build must
	// behave like the dispatch it retries.
	PublishWanted *bool        `json:"publishWanted,omitempty"`
	Installed     string       `json:"installed,omitempty"`  // TV install outcome (auto-install chain)
	ChainNotes    []string     `json:"chainNotes,omitempty"` // post-build chain outcomes (v0.6.0)
	DurationMs    int64        `json:"durationMs,omitempty"`
	Steps         []StepTiming `json:"steps,omitempty"`
	// FailureSummary is the extracted "What went wrong" block for a
	// failed build — the part of the log that actually says why.
	FailureSummary string `json:"failureSummary,omitempty"`
	// PlainFailure (v1.0.0): the one-sentence human summary
	// of a failure ("The disk ran out of space…"), computed
	// by plainFailure at finalize. Distinct from
	// FailureSummary, which is the extracted log block.
	PlainFailure string `json:"plainFailure,omitempty"`
	// QueueJobID (v0.9.13): set when this build answers a
	// remote build-queue job.
	QueueJobID string `json:"queueJobId,omitempty"`
	// CommitSHA + Origin (v0.9.28): what the build was
	// pinned to and who dispatched it, recorded so a
	// History retry rebuilds the same commit the same
	// way. Empty on records from before v0.9.28 — those
	// retry at the branch head.
	CommitSHA string `json:"commitSha,omitempty"`
	Origin    string `json:"origin,omitempty"`
}

// gradleFailureSummary extracts Gradle's "* What went wrong:" block
// from build output lines: the lines after the header, up to the
// "* Try:" section, capped so the card stays readable.
func gradleFailureSummary(lines []string) string {
	start := -1
	for i, ln := range lines {
		if strings.HasPrefix(strings.TrimSpace(ln), "* What went wrong:") {
			start = i
			break
		}
	}
	if start < 0 {
		return ""
	}
	var out []string
	for i := start + 1; i < len(lines) && len(out) < 8; i++ {
		ln := strings.TrimRight(lines[i], " \t")
		if strings.HasPrefix(strings.TrimSpace(ln), "* Try:") {
			break
		}
		out = append(out, ln)
	}
	summary := strings.TrimSpace(strings.Join(out, "\n"))
	if len(summary) > 700 {
		summary = summary[:700] + "…"
	}
	return summary
}

// StepTiming is one stage's final duration, kept in the history
// record so past builds show where their time went.
type StepTiming struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	DurationMs int64  `json:"durationMs"`
}

// BuildRequest is one build start request from the UI.
type BuildRequest struct {
	ProfileID     string   `json:"profileId"`
	Branch        string   `json:"branch"`
	ABIs          []string `json:"abis"` // subset of the profile's ABIs; empty = all
	StorePassword string   `json:"storePassword"`
	KeyPassword   string   `json:"keyPassword"`
	// Quick builds only the primary ABI (armeabi-v7a when the
	// profile has it) — the smoke-test build, ~5 minutes cheaper
	// than the release pair on TavV.
	Quick bool `json:"quick"`
	// FastResume skips Dependencies/Codegen/Tests when the resume
	// checkpoint proves a previous run completed them on identical
	// inputs (see resume.go).
	FastResume bool `json:"fastResume"`
	// Watched-build fields (v0.7.0), set by the git watcher —
	// never by the wizard. CommitSHA pins the build to the exact
	// commit that was evaluated (checked out after the source
	// sync). VersionName/VersionCode apply the manifest's
	// requested version in the work tree after sync (restored
	// afterwards in git mode so the clone stays clean).
	// PublishOverride, when non-nil, replaces the profile's
	// auto-publish toggle for this build (the manifest's
	// explicit publish intent). ProfileOverride builds a
	// transient profile that is not in the store (unsigned and
	// drop-source builds). SourceRepo overrides the clone URL.
	CommitSHA       string `json:"commitSha,omitempty"`
	Chained         bool   `json:"-"` // dispatched by an also-build chain; never chains further (v0.9.25)
	VersionName     string `json:"-"`
	VersionCode     int    `json:"-"`
	PublishOverride *bool  `json:"-"`
	// FromRecordID names the History record a Retry
	// build was dispatched from (v0.9.33). The start
	// handler consumes it — re-applying that record's
	// publish intent — before Start ever sees the
	// request; Start itself ignores the field.
	FromRecordID string `json:"fromRecordId,omitempty"`
	// QueueJobID (v0.9.13): the remote build-queue job this
	// build answers, carried into the History record so the
	// queue reporter can post the outcome back.
	QueueJobID      string   `json:"-"`
	ProfileOverride *Profile `json:"-"`
	SourceRepo      string   `json:"-"`
	// Origin (v0.9.17): who started this build — "watch",
	// "folder" or "queue"; "" means the wizard. Carried into
	// the run so the UI can say where a build came from.
	Origin string `json:"origin,omitempty"`
}

// quickABIs resolves Quick Build's ABI set: armeabi-v7a when the
// profile builds it (the 32-bit TV target), else the profile's
// first ABI.
func quickABIs(profile Profile) []string {
	for _, abi := range profile.ABIs {
		if abi == "armeabi-v7a" {
			return []string{"armeabi-v7a"}
		}
	}
	if len(profile.ABIs) > 0 {
		return []string{profile.ABIs[0]}
	}
	return nil
}

// BuildRun is the live state of the current (or most recent) build.
type BuildRun struct {
	ID        string
	ProfileID string
	Branch    string
	Status    string
	StartedAt time.Time
	Steps     []StepState
	Record    *BuildRecord // filled as the build progresses

	publishWanted bool // the dispatch's effective publish intent (v0.9.33), resolved at Start

	queueJobID string // remote queue job this run answers (v0.9.13)
	origin     string // who started the build (v0.9.17): watch / folder / queue / "" (wizard)
	commitSHA  string // the pinned commit the run builds (v0.9.25, for the also-build chain)
	verName    string // project version as soon as it is known (v0.9.44) — the build title shows it
	verCode    int    // its build number, when the project carries one
	chained    bool   // this run was itself dispatched by a chain (v0.9.25)

	// Parallel pairing (v0.9.37): when the pairing toggle
	// is on, a pinned primary's also-build starts alongside
	// it in the manager's pair slot. pairStarted marks a
	// primary whose leg was dispatched in parallel (its
	// finalize must not chain serially); isPairLeg marks
	// the leg; pairPrimary is the leg's primary, whose
	// outcome the leg's publish waits on. finalStatus and
	// finalCh are every run's completion signal: finalize
	// stamps the status and closes the channel.
	pairStarted bool
	isPairLeg   bool
	pairPrimary *BuildRun
	finalStatus string
	finalCh     chan struct{}

	profile   Profile   // the run's own copy, for finalize + display
	lastLogAt time.Time // guarded by mu; the Processes view's zombie tell

	// finalize and runFinished each run at most once per run
	// (v0.8.0): the Processes view's force-kill can finalize a
	// wedged run from outside its goroutine, and the goroutine
	// unwinding later must not write the record twice or start
	// a second queued build.
	finalized  atomic.Bool
	finishOnce atomic.Bool

	mu     sync.Mutex
	lines  []string // live-view buffer
	full   []string // every line, for the saved log file
	subs   map[chan string]struct{}
	cancel context.CancelFunc
	done   chan struct{}
}

// originKey names who started the build, for the UI (v0.9.17).
func (r *BuildRun) originKey() string {
	if r.origin == "" {
		return "manual"
	}
	return r.origin
}

// Snapshot returns a copy of the run's display state for the API.
func (r *BuildRun) Snapshot() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	steps := make([]StepState, len(r.Steps))
	copy(steps, r.Steps)
	// The running step reports its live elapsed time so the UI's
	// per-stage timer ticks with each poll.
	now := time.Now()
	for i := range steps {
		if steps[i].Status == "running" && !steps[i].startedAt.IsZero() {
			steps[i].ElapsedMs = now.Sub(steps[i].startedAt).Milliseconds()
		}
	}
	lines := make([]string, len(r.lines))
	copy(lines, r.lines)
	return map[string]any{
		"id":          r.ID,
		"profileId":   r.ProfileID,
		"profileName": r.profile.Name,
		"origin":      r.originKey(),
		"commitSha":   r.commitSHA,
		"versionName": r.verName,
		"versionCode": r.verCode,
		"branch":      r.Branch,
		"status":      r.Status,
		"startedAt":   r.StartedAt.Format(time.RFC3339),
		"steps":       steps,
		"lines":       lines,
	}
}

// FullLog returns the run's complete log text so far.
func (r *BuildRun) FullLog() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.full, "\n") + "\n"
}

// log appends one line (already redacted by the caller path through
// the run's writer) to the buffer and fans it out to subscribers.
// Every line also lands in r.full: the saved log file is written from
// there, so what the owner sees live and what lands on disk are the
// same text.
func (r *BuildRun) log(line string) {
	r.mu.Lock()
	r.lines = append(r.lines, line)
	r.full = append(r.full, line)
	r.lastLogAt = time.Now()
	subs := make([]chan string, 0, len(r.subs))
	for ch := range r.subs {
		subs = append(subs, ch)
	}
	r.mu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- line:
		default: // a slow subscriber drops lines; the buffer is the record
		}
	}
}

// Subscribe registers a new log subscriber; the caller must call the
// returned unsubscribe function when done.
func (r *BuildRun) Subscribe() (chan string, func()) {
	ch := make(chan string, 256)
	r.mu.Lock()
	r.subs[ch] = struct{}{}
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		delete(r.subs, ch)
		r.mu.Unlock()
	}
}

// setVersion records the project version on the run as
// soon as any stage learns it (the request, the Source
// step's project read, or a built APK's identity), so the
// build title can name what is being built (v0.9.44).
func (r *BuildRun) setVersion(name string, code int) {
	r.mu.Lock()
	if name != "" {
		r.verName = name
	}
	if code != 0 {
		r.verCode = code
	}
	r.mu.Unlock()
}

// setStep updates one step's status by index.
func (r *BuildRun) setStep(i int, status string) {
	r.mu.Lock()
	if i >= 0 && i < len(r.Steps) {
		now := time.Now()
		if status == "running" {
			r.Steps[i].startedAt = now
		} else if r.Steps[i].Status == "running" && !r.Steps[i].startedAt.IsZero() {
			r.Steps[i].DurationMs = now.Sub(r.Steps[i].startedAt).Milliseconds()
		}
		r.Steps[i].Status = status
	}
	r.mu.Unlock()
}

// BuildQueued is the status of a run waiting in the queue.
const BuildQueued = "queued"

// queuedBuild is a prepared build waiting its turn (v0.6.0):
// validation and signing resolution already happened at click
// time, so a queued build starts unattended — passwords live
// only in this in-memory struct, never on disk.
type queuedBuild struct {
	run     *BuildRun
	profile Profile
	req     BuildRequest
	creds   SigningCreds
	branch  string
	abis    []string
	ctx     context.Context
}

// BuildManager owns the build pipeline: one build runs at a
// time; further builds queue (v0.6.0).
type BuildManager struct {
	store   *Store
	mu      sync.Mutex
	cur     *BuildRun
	pair    *BuildRun // the parallel also-build leg (v0.9.37), when one is running
	queue   []*queuedBuild
	tokenFn func() string // wired by the Server for the auto-publish chain
	// notifyFn posts a system notification (v0.9.18), wired
	// by the Server; nil in tests that do not care.
	notifyFn func(title, body string)
	// outFn carries the same events off the PC
	// (v0.9.31: ntfy, Discord, the results relay),
	// wired by the Server alongside notifyFn.
	outFn func(ev outboundEvent)
	// soundFn plays the build-grabbed sound (v0.9.19), wired
	// by the Server alongside notifyFn.
	soundFn func()
}

// NewBuildManager creates a manager bound to a store.
func NewBuildManager(store *Store) *BuildManager {
	return &BuildManager{store: store}
}

// Current returns the live run, if any.
func (m *BuildManager) Current() *BuildRun {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cur
}

// prepare validates a build request up front: profile, signing
// resolution, branch, ABIs. It runs at click time even for builds
// that will queue, so a broken keyfile or missing password fails
// the click, not a build that starts unattended later.
func (m *BuildManager) prepare(req BuildRequest) (profile Profile, creds SigningCreds, branch string, abis []string, err error) {
	var ok bool
	if req.ProfileOverride != nil {
		profile = *req.ProfileOverride
		ok = true
	} else {
		profile, ok = m.store.FindProfile(req.ProfileID)
	}
	if !ok {
		return profile, creds, "", nil, fmt.Errorf("profile not found")
	}
	if msg := profile.Validate(); msg != "" {
		return profile, creds, "", nil, fmt.Errorf("%s", msg)
	}
	// Resolve signing now so a broken keyfile or missing passwords
	// fail the click, not a build that has already cloned and compiled.
	// Gradle-route profiles with no signing material sign through
	// the project's own configuration — nothing to resolve. An
	// Unsigned profile (v0.7.0) resolves nothing by design.
	if !(profile.Unsigned || profile.Type() == "go" || profile.Type() == "flutter-win" || (profile.Type() == "gradle" && profile.KeyFilePath == "" && profile.KeystorePath == "")) {
		creds, err = ResolveSigning(profile, req.StorePassword, req.KeyPassword)
		if err != nil {
			return profile, creds, "", nil, err
		}
	}
	// Branch only exists in git mode. Local-source profiles build
	// the folder as it stands — demanding a branch there blocked
	// every wizard-created local profile (v0.1.6 live report).
	branch = req.Branch
	if profile.Mode() != SourceLocal {
		if branch == "" {
			branch = profile.DefaultBranch
		}
		if branch == "" {
			return profile, creds, "", nil, fmt.Errorf("no branch given and the profile has no default branch")
		}
	}
	// The Gradle route ignores ABI selection entirely: the
	// project's own splits decide the APKs.
	if profile.Type() == "flutter" {
		abis = req.ABIs
		if len(abis) == 0 {
			abis = profile.ABIs
		}
		if req.Quick {
			abis = quickABIs(profile)
		}
		for _, abi := range abis {
			if PlatformForABI(abi) == "" {
				return profile, creds, "", nil, fmt.Errorf("unknown ABI: %s", abi)
			}
		}
	}
	return profile, creds, branch, abis, nil
}

// newRun builds the run shell shared by immediate and queued starts.
func newRun(profile Profile, branch, status string) (*BuildRun, context.Context) {
	ctx, cancel := context.WithCancel(context.Background())
	run := &BuildRun{
		ID:        NewID(),
		ProfileID: profile.ID,
		Branch:    branch,
		Status:    status,
		StartedAt: time.Now(),
		profile:   profile,
		subs:      map[chan string]struct{}{},
		cancel:    cancel,
		done:      make(chan struct{}),
		finalCh:   make(chan struct{}),
	}
	stepNames := []string{"Pre-flight", "Source", "Dependencies", "Codegen", "Tests", "Signing", "Build", "Verify", "Publish"}
	for _, n := range stepNames {
		run.Steps = append(run.Steps, StepState{Name: n, Status: "pending"})
	}
	return run, ctx
}

// Start begins a build, or queues it behind the running one
// (v0.6.0). Validation happens either way at click time; a queued
// run flips to running automatically when the current build ends.
func (m *BuildManager) Start(req BuildRequest) (*BuildRun, error) {
	profile, creds, branch, abis, err := m.prepare(req)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cur != nil && m.cur.Status == BuildRunning {
		if len(m.queue) >= 5 {
			return nil, fmt.Errorf("the build queue is full (5 waiting) — let some finish first")
		}
		run, ctx := newRun(profile, branch, BuildQueued)
		run.publishWanted = effectivePublishWanted(profile, req)
		run.queueJobID = req.QueueJobID
		run.origin = req.Origin
		run.commitSHA = req.CommitSHA
		run.chained = req.Chained
		run.setVersion(req.VersionName, req.VersionCode)
		m.queue = append(m.queue, &queuedBuild{run: run, profile: profile, req: req, creds: creds, branch: branch, abis: abis, ctx: ctx})
		if m.notifyFn != nil && req.Origin != "" {
			m.notifyFn("Build queued — "+profile.Name, "Grabbed by the "+originPhrase(req.Origin)+"; it starts when the current build finishes.")
		}
		if m.outFn != nil {
			m.outFn(outboundEvent{Kind: "queued", Profile: profile.Name, Branch: req.Branch, Commit: req.CommitSHA, Origin: req.Origin, At: time.Now().Format(time.RFC3339)})
		}
		if m.soundFn != nil && req.Origin != "" {
			m.soundFn()
		}
		return run, nil
	}
	run, ctx := newRun(profile, branch, BuildRunning)
	run.publishWanted = effectivePublishWanted(profile, req)
	run.queueJobID = req.QueueJobID
	run.origin = req.Origin
	run.commitSHA = req.CommitSHA
	run.chained = req.Chained
	run.setVersion(req.VersionName, req.VersionCode)
	m.cur = run
	m.startPairLocked(run, profile, req)
	go m.execute(ctx, run, profile, req, creds, branch, abis)
	if m.notifyFn != nil && req.Origin != "" {
		m.notifyFn("Build started — "+profile.Name, "Grabbed by the "+originPhrase(req.Origin)+".")
	}
	if m.outFn != nil {
		m.outFn(outboundEvent{Kind: "started", Profile: profile.Name, Branch: req.Branch, Commit: req.CommitSHA, Origin: req.Origin, At: time.Now().Format(time.RFC3339)})
	}
	if m.soundFn != nil && req.Origin != "" {
		m.soundFn()
	}
	return run, nil
}

// activeRuns counts the builds executing right now
// (the primary plus its paired leg), for the concurrency
// guardrail (v1.0.0). Callers hold m.mu.
func (m *BuildManager) activeRuns() int {
	n := 0
	if m.cur != nil {
		n++
	}
	if m.pair != nil {
		n++
	}
	return n
}

// startPairLocked dispatches the also-build leg IN
// PARALLEL with a primary that has just started
// (v0.9.37), when the owner has paired builds on. The
// leg occupies the manager's pair slot and builds the
// same pinned commit at the same time, instead of
// waiting for the primary to succeed and chaining
// serially. Conditions: the toggle is on, the primary
// is not itself a chained run, the dispatch pins a
// commit (watcher, queue, retry and folder builds do;
// a manual build's commit is only known once its own
// source syncs, so manual builds keep the serial
// chain), the profile names an also-build target, and
// the pair slot is free. A leg that cannot be prepared
// (a signing password the chain cannot carry, above
// all) is logged on the primary and left to the serial
// chain — never fatal. Called with m.mu held.
func (m *BuildManager) startPairLocked(primary *BuildRun, profile Profile, req BuildRequest) {
	if req.Chained || primary.chained || req.CommitSHA == "" {
		return
	}
	if profile.AlsoBuildID == "" || profile.AlsoBuildID == profile.ID {
		return
	}
	if m.pair != nil {
		return
	}
	if m.activeRuns() >= m.store.maxConcurrent() {
		primary.log("Paired build held by the concurrency limit (" + strconv.Itoa(m.store.maxConcurrent()) + " running) — it will build after this one instead.")
		return
	}
	m.store.mu.Lock()
	paired := m.store.Settings.ParallelChainBuilds
	var target Profile
	found := false
	for _, p := range m.store.Profiles {
		if p.ID == profile.AlsoBuildID {
			target, found = p, true
			break
		}
	}
	m.store.mu.Unlock()
	if !paired || !found {
		return
	}
	legReq := BuildRequest{ProfileID: target.ID, CommitSHA: req.CommitSHA, Origin: req.Origin, Chained: true}
	legProfile, legCreds, legBranch, legABIs, err := m.prepare(legReq)
	if err != nil {
		primary.log("Paired build of " + target.Name + " could not start (" + err.Error() + ") \u2014 it will build after this one instead.")
		return
	}
	legRun, legCtx := newRun(legProfile, legBranch, BuildRunning)
	legRun.publishWanted = effectivePublishWanted(legProfile, legReq)
	legRun.origin = req.Origin
	legRun.commitSHA = req.CommitSHA
	legRun.chained = true
	legRun.isPairLeg = true
	legRun.pairPrimary = primary
	m.pair = legRun
	primary.pairStarted = true
	primary.log("Building " + legProfile.Name + " at the same time (paired builds), same commit.")
	go m.execute(legCtx, legRun, legProfile, legReq, legCreds, legBranch, legABIs)
	if m.notifyFn != nil && req.Origin != "" {
		m.notifyFn("Build started \u2014 "+legProfile.Name, "Grabbed by the "+originPhrase(req.Origin)+".")
	}
	if m.outFn != nil {
		m.outFn(outboundEvent{Kind: "started", Profile: legProfile.Name, Branch: legReq.Branch, Commit: req.CommitSHA, Origin: req.Origin, At: time.Now().Format(time.RFC3339)})
	}
	if m.soundFn != nil && req.Origin != "" {
		m.soundFn()
	}
}

// finalize writes a run's outcome — record fields, the saved
// log file, the history entry — exactly once (v0.8.0). execute
// calls it on every normal exit path; the Processes view's
// force-kill calls it for a wedged run whose goroutine may
// still call it again when it eventually unwinds, and the
// atomic gate makes that second call a no-op.
func (m *BuildManager) finalize(run *BuildRun, status, failedStep, errText string) {
	if !run.finalized.CompareAndSwap(false, true) {
		return
	}
	// The completion signal (v0.9.37): a paired leg is
	// waiting on this run's outcome before it publishes.
	defer close(run.finalCh)
	run.finalStatus = status
	record := run.Record
	if record == nil {
		// Killed before execute stamped its record.
		record = &BuildRecord{
			ID:          run.ID,
			ProfileID:   run.ProfileID,
			ProfileName: run.profile.Name,
			Branch:      run.Branch,
			StartedAt:   run.StartedAt.Format(time.RFC3339),
		}
		run.Record = record
	}
	profile := run.profile
	// The publish-intent stamp (v0.9.33), applied here
	// so BOTH record paths carry it: the one execute
	// built and the fallback above.
	if record.PublishWanted == nil {
		pw := run.publishWanted
		record.PublishWanted = &pw
	}
	record.Status = status
	record.FailedStep = failedStep
	record.Error = errText
	record.EndedAt = time.Now().Format(time.RFC3339)
	record.DurationMs = time.Since(run.StartedAt).Milliseconds()
	run.mu.Lock()
	for _, st := range run.Steps {
		record.Steps = append(record.Steps, StepTiming{Name: st.Name, Status: st.Status, DurationMs: st.DurationMs})
	}
	fullLines := make([]string, len(run.full))
	copy(fullLines, run.full)
	run.mu.Unlock()
	if status == BuildFailed {
		record.FailureSummary = gradleFailureSummary(fullLines)
		record.PlainFailure = plainFailure(errText, fullLines)
	}
	clearActiveBuild(run.ID)
	run.Status = status
	// The failure line belongs IN the log (v0.9.31): the
	// record always carried it, but the log — the thing
	// the owner exports and sends — ended at the last
	// step, so a build that died in a silent check (the
	// dirty-tree guard above all) exported as thirteen
	// lines and a footer, twice in one morning.
	if status == BuildFailed && errText != "" {
		line := "== Failed"
		if failedStep != "" {
			line += " at " + failedStep
		}
		run.log(line + ": " + errText + " ==")
	}
	run.log(fmt.Sprintf("== Build %s ==", status))
	// Save the log beside the APKs whenever an output folder exists.
	if profile.OutputFolder != "" {
		if err := os.MkdirAll(profile.OutputFolder, 0o755); err == nil {
			name := "build-" + run.StartedAt.Format("2006-01-02-150405") + ".log"
			path := filepath.Join(profile.OutputFolder, name)
			run.mu.Lock()
			content := strings.Join(run.full, "\n") + "\n"
			run.mu.Unlock()
			if werr := os.WriteFile(path, []byte(content), 0o644); werr == nil {
				record.LogFile = path
			}
		}
	}
	m.store.mu.Lock()
	m.store.History = append([]BuildRecord{*record}, m.store.History...)
	m.store.mu.Unlock()
	_ = m.store.SaveHistory()
	// Disk discipline (v1.0.0): prune this profile's older
	// artifacts down to the retention count.
	if n := m.store.pruneProfileOutputs(profile.ID, m.store.keepOutputs()); n > 0 {
		run.log("Clean up: pruned " + strconv.Itoa(n) + " old build file(s) past the keep-newest-" + strconv.Itoa(m.store.keepOutputs()) + " retention.")
	}
	// The finish is worth a system notification for every
	// origin (v0.9.18): the owner may have started the build
	// and walked away, and background builds were never in
	// front of him at all. finalize runs exactly once per
	// run, so this fires exactly once.
	if m.notifyFn != nil {
		switch status {
		case BuildSucceeded:
			body := "Finished in " + time.Since(run.StartedAt).Round(time.Second).String() + "."
			if record.Published != "" {
				body = "Published to GitHub. " + body
			}
			m.notifyFn("Build succeeded — "+run.profile.Name, body)
		case BuildFailed:
			body := errText
			if failedStep != "" {
				body = "Failed at " + failedStep + ": " + errText
			}
			m.notifyFn("Build failed — "+run.profile.Name, body)
		case BuildCancelled:
			m.notifyFn("Build cancelled — "+run.profile.Name, "")
		}
	}
	if m.outFn != nil {
		ev := outboundEvent{Kind: status, Profile: run.profile.Name, Branch: run.Branch, Version: record.VersionName, Commit: record.CommitSHA, Origin: run.origin, FailedStep: failedStep, Error: errText, Published: record.Published, DurationMs: record.DurationMs, At: time.Now().Format(time.RFC3339), Log: strings.Join(fullLines, "\n")}
		m.outFn(ev)
	}
	if status == BuildSucceeded {
		m.dispatchChain(run)
	}
}

// dispatchChain starts the also-build a succeeded profile
// names (v0.9.25): "build the Windows version at the same
// time as the APKs" — the primary profile points at a
// second profile, and the moment a build of it succeeds,
// that profile is built from the same pinned commit, with
// the same origin (a watch build chains a watch build, so
// the balloons, sounds and queue all treat it as pipeline
// work). One level only: a chained run never chains, and a
// profile cannot chain to itself. The chained profile
// signs and publishes entirely by its own settings — no
// passwords ride the chain, so its signing must come from
// its keyfile (the Windows route needs none).
func (m *BuildManager) dispatchChain(run *BuildRun) {
	if run.chained || run.pairStarted || run.profile.AlsoBuildID == "" {
		return
	}
	m.store.mu.Lock()
	var target Profile
	found := false
	for _, p := range m.store.Profiles {
		if p.ID == run.profile.AlsoBuildID && p.ID != run.profile.ID {
			target, found = p, true
			break
		}
	}
	m.store.mu.Unlock()
	if !found {
		return
	}
	run.log("Also building " + target.Name + " — chained from " + run.profile.Name + " (same commit).")
	if _, err := m.Start(BuildRequest{ProfileID: target.ID, CommitSHA: run.commitSHA, Origin: run.origin, Chained: true}); err != nil {
		if m.notifyFn != nil {
			m.notifyFn("Also-build could not start — "+target.Name, err.Error())
		}
	}
}

// runFinished is deferred by execute: it clears the finished run
// and starts the next queued build, if any. The once-guard
// (v0.8.0) keeps a force-killed run's late unwind from clearing
// or starting anything a second time.
func (m *BuildManager) runFinished(run *BuildRun) {
	if !run.finishOnce.CompareAndSwap(false, true) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pair == run {
		// The paired leg finished (v0.9.37). The queue
		// advances only once the primary is done too —
		// while it still runs, this slot simply frees.
		m.pair = nil
		if m.cur != nil && m.cur.Status == BuildRunning {
			return
		}
		m.advanceQueueLocked()
		return
	}
	if m.pair != nil {
		// The primary finished first; its paired leg is
		// still building. The queue advances when the leg
		// finishes (above), so the pair is the only
		// concurrency there ever is.
		return
	}
	m.advanceQueueLocked()
}

// advanceQueueLocked starts the next queued build, if
// any. Called with m.mu held, when no build is running.
func (m *BuildManager) advanceQueueLocked() {
	if len(m.queue) == 0 {
		// v0.8.1: keep the finished run as Current until the next
		// build replaces it. Clearing it here made the status
		// endpoint answer "idle" the instant a build ended, and
		// the build screen — polling once a second — essentially
		// never caught the moment between the outcome being set
		// and the run being dropped, so it sat on its last
		// running frame forever (the owner's report: the screen
		// frozen on Verify "running · 3s" 24 minutes after
		// History recorded the same build SUCCEEDED). Every
		// Current() consumer checks Status == BuildRunning, so
		// parking a finished run here changes nothing else;
		// Start replaces it, and the queue-advance below still
		// takes precedence whenever a build is waiting.
		return
	}
	if m.cur != nil && m.cur.Status != BuildRunning {
		m.cur = nil
	}
	next := m.queue[0]
	m.queue = m.queue[1:]
	next.run.Status = BuildRunning
	next.run.StartedAt = time.Now()
	m.cur = next.run
	m.startPairLocked(next.run, next.profile, next.req)
	go m.execute(next.ctx, next.run, next.profile, next.req, next.creds, next.branch, next.abis)
	if m.notifyFn != nil && next.run.origin != "" {
		m.notifyFn("Build started \u2014 "+next.profile.Name, "Grabbed by the "+originPhrase(next.run.origin)+".")
	}
	if m.soundFn != nil && next.run.origin != "" {
		m.soundFn()
	}
}

// QueueEntry is one waiting build, for the status API.
// v0.9.39: it also says WHAT the build is — commit,
// branch, and the version when the dispatch pinned one —
// because a bare "+1 queued" count left the owner unable
// to see which builds were waiting.
type QueueEntry struct {
	ID          string `json:"id"`
	ProfileName string `json:"profileName"`
	Origin      string `json:"origin"`
	Commit      string `json:"commit,omitempty"`
	Branch      string `json:"branch,omitempty"`
	VersionName string `json:"versionName,omitempty"`
	VersionCode int    `json:"versionCode,omitempty"`
}

// Queue lists the waiting builds in order.
func (m *BuildManager) Queue() []QueueEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]QueueEntry, 0, len(m.queue))
	for _, q := range m.queue {
		branch := q.branch
		if branch == "" {
			branch = q.req.Branch
		}
		out = append(out, QueueEntry{
			ID: q.run.ID, ProfileName: q.profile.Name, Origin: q.run.originKey(),
			Commit: q.req.CommitSHA, Branch: branch,
			VersionName: q.req.VersionName, VersionCode: q.req.VersionCode,
		})
	}
	return out
}

// CancelQueued removes a waiting build. It never enters history.
func (m *BuildManager) CancelQueued(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, q := range m.queue {
		if q.run.ID == id {
			m.queue = append(m.queue[:i], m.queue[i+1:]...)
			q.run.Status = BuildCancelled
			q.run.cancel()
			close(q.run.done)
			return true
		}
	}
	return false
}

// Cancel stops the running build, if any.
func (m *BuildManager) Cancel() bool {
	m.mu.Lock()
	run := m.cur
	m.mu.Unlock()
	if run == nil || run.Status != BuildRunning {
		return false
	}
	run.cancel()
	return true
}

// RunStatusInfo is one run's row in the Processes view (v0.8.0).
type RunStatusInfo struct {
	ID           string `json:"id"`
	ProfileName  string `json:"profileName"`
	Status       string `json:"status"`
	StartedAt    string `json:"startedAt"`
	ElapsedMs    int64  `json:"elapsedMs"`
	CurrentStep  string `json:"currentStep,omitempty"`
	LogLines     int    `json:"logLines"`
	LastLogAgoMs int64  `json:"lastLogAgoMs"` // -1 until the first line lands
}

// statusInfo snapshots one run for the Processes view. The
// last-log age is the zombie tell: a healthy long step (a
// Gradle compile) still trickles lines, while a wedged run's
// log goes silent.
func (r *BuildRun) statusInfo() RunStatusInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	info := RunStatusInfo{
		ID:           r.ID,
		ProfileName:  r.profile.Name,
		Status:       r.Status,
		StartedAt:    r.StartedAt.Format(time.RFC3339),
		ElapsedMs:    time.Since(r.StartedAt).Milliseconds(),
		LogLines:     len(r.full),
		LastLogAgoMs: -1,
	}
	if r.Record != nil && r.Record.ProfileName != "" {
		info.ProfileName = r.Record.ProfileName
	}
	if r.Status != BuildRunning && r.Status != BuildQueued && r.Record != nil && r.Record.DurationMs > 0 {
		// A finished run's clock stopped with its record. Since
		// v0.8.1 a finished run can stay Current (see runFinished),
		// and its Processes row must not keep counting up.
		info.ElapsedMs = r.Record.DurationMs
	}
	for _, st := range r.Steps {
		if st.Status == "running" {
			info.CurrentStep = st.Name
			break
		}
	}
	if !r.lastLogAt.IsZero() {
		info.LastLogAgoMs = time.Since(r.lastLogAt).Milliseconds()
	}
	return info
}

// RunsStatus lists the current run, then the queue in order —
// every build the manager owns, however it was started
// (manual, queued, or by a watch).
func (m *BuildManager) RunsStatus() []RunStatusInfo {
	m.mu.Lock()
	cur := m.cur
	pair := m.pair
	queued := make([]*queuedBuild, len(m.queue))
	copy(queued, m.queue)
	m.mu.Unlock()
	out := []RunStatusInfo{}
	if cur != nil {
		out = append(out, cur.statusInfo())
	}
	if pair != nil {
		out = append(out, pair.statusInfo())
	}
	for _, q := range queued {
		out = append(out, q.run.statusInfo())
	}
	return out
}

// killRunGrace is how long KillRun waits for a cancelled run
// to end on its own before finalizing it from outside. A var
// so tests can shrink it.
var killRunGrace = 1500 * time.Millisecond

// KillRun force-ends one run (the Processes view's escape
// hatch, v0.8.0). A queued run is simply removed. The running
// run is cancelled and given a brief grace to unwind; if its
// goroutine is wedged and never finishes, the run is finalized
// from here — record written as failed, slot freed, the next
// queued build started — and the once-guards in finalize and
// runFinished make the goroutine's late unwind harmless.
func (m *BuildManager) KillRun(id string) bool {
	m.mu.Lock()
	cur := m.cur
	if (cur == nil || cur.ID != id) && m.pair != nil && m.pair.ID == id {
		cur = m.pair
	}
	queued := false
	for _, q := range m.queue {
		if q.run.ID == id {
			queued = true
			break
		}
	}
	m.mu.Unlock()
	if queued {
		return m.CancelQueued(id)
	}
	if cur == nil || cur.ID != id || cur.Status != BuildRunning {
		return false
	}
	cur.cancel()
	select {
	case <-cur.done:
		return true // it ended on its own via the cancel
	case <-time.After(killRunGrace):
	}
	// Still not done: the goroutine is wedged. Fail its running
	// step and finalize from outside.
	stepIdx, stepName := -1, "Build"
	cur.mu.Lock()
	for i, st := range cur.Steps {
		if st.Status == "running" {
			stepIdx, stepName = i, st.Name
			break
		}
	}
	cur.mu.Unlock()
	if stepIdx >= 0 {
		cur.setStep(stepIdx, "failed")
	}
	m.finalize(cur, BuildFailed, stepName, "Killed from the Processes page — the build had stopped responding, so it was ended from outside. Whatever the tools last wrote is what is on disk.")
	m.runFinished(cur)
	return true
}

// execute runs the pipeline end to end and records the outcome.
func (m *BuildManager) execute(ctx context.Context, run *BuildRun, profile Profile, req BuildRequest, creds SigningCreds, branch string, abis []string) {
	defer close(run.done)
	defer m.runFinished(run)
	settings := m.store.Settings
	tools := resolveTools(settings)
	// Disk discipline (v1.0.0): warn early, fail honestly.
	// A build that dies at minute 19 on a full disk should
	// have been a pre-flight sentence instead.
	if profile.OutputFolder != "" {
		if free, ferr := FreeDiskBytes(profile.OutputFolder); ferr == nil {
			const gb = 1024 * 1024 * 1024
			if free < 2*gb {
				run.log(fmt.Sprintf("Pre-flight: only %.1f GB free on the drive holding the output folder — a build needs room for the work tree and its APKs. Free space before building.", float64(free)/gb))
			} else if free < 5*gb {
				run.log(fmt.Sprintf("Pre-flight note: %.1f GB free on the output drive — enough, but builds are hungry; the Clean up room can reclaim space.", float64(free)/gb))
			}
		}
	}
	// The build's git transport authenticates as the app's
	// connected GitHub account (v0.9.21); the token is also a
	// redactor secret, so a git error that echoes the
	// tokenized URL can never print it into the build log.
	gitToken := ""
	if m.tokenFn != nil {
		gitToken = m.tokenFn()
	}
	redactor := NewRedactor(creds.StorePassword, creds.KeyPassword, gitToken)

	record := &BuildRecord{
		ID:          run.ID,
		ProfileID:   profile.ID,
		ProfileName: profile.Name,
		Branch:      branch,
		Status:      BuildFailed,
		StartedAt:   run.StartedAt.Format(time.RFC3339),
		QueueJobID:  run.queueJobID,
		CommitSHA:   req.CommitSHA,
		Origin:      req.Origin,
	}
	run.Record = record
	writeActiveBuild(run)

	// All output funnels through run.log, which keeps the full text
	// for the saved log file as well as the live view.
	logf := func(format string, args ...any) {
		run.log(redactor.Clean(fmt.Sprintf(format, args...)))
	}
	// The log names the app version that produced it — a pasted or
	// exported log must be diagnosable without guessing which build
	// of the app ran it.
	logf("== APK Builder v%s ==", AppVersion)

	finish := func(status, failedStep, errText string) {
		m.finalize(run, status, failedStep, errText)
	}

	step := 0
	fail := func(err error) {
		run.setStep(step, "failed")
		if ctx.Err() != nil {
			finish(BuildCancelled, run.Steps[step].Name, "Cancelled.")
			return
		}
		finish(BuildFailed, run.Steps[step].Name, err.Error())
	}

	cmd := func(dir, name string, args ...string) error {
		return runCommand(ctx, run, redactor, tools.Env(), dir, name, args...)
	}
	// cmdWin runs a Windows-route step with the Windows
	// Flutter's bin leading the PATH (v0.9.30, Tools.WinEnv).
	cmdWin := func(dir, name string, args ...string) error {
		return runCommand(ctx, run, redactor, tools.WinEnv(), dir, name, args...)
	}
	shell := func(dir, command string) error {
		if tools.Bash == "" {
			return fmt.Errorf("this step needs bash, and none was found (see Settings → Toolchain & settings)")
		}
		return runCommand(ctx, run, redactor, tools.Env(), dir, tools.Bash, "-c", command)
	}

	// --- Step 0: pre-flight ---------------------------------------------
	run.setStep(step, "running")
	logf("== Pre-flight: %s @ %s ==", profile.Name, branch)
	health := RunHealth(ctx, settings, &profile)
	for _, c := range health.Checks {
		logf("[%s] %s — %s", c.Status, c.Label, c.Detail)
	}
	if failures := health.BlockingFailures(); len(failures) > 0 {
		fail(fmt.Errorf("pre-flight failed: %s", strings.Join(failures, "; ")))
		return
	}
	run.setStep(step, "ok")

	// --- Step 1: source ---------------------------------------------------
	step++
	run.setStep(step, "running")
	wf := profile.EffectiveWorkFolder()
	if profile.Mode() == SourceLocal {
		// Local mode builds in place: no clone, no pull, no
		// dirty-tree guard — the folder is the owner's own tree and
		// the build happens in it as it stands.
		logf("Local source mode — building in place at %s", wf)
		if !dirExists(wf) {
			fail(fmt.Errorf("the local source folder does not exist: %s", wf))
			return
		}
		if profile.Type() == "gradle" {
			if !isGradleRoot(wf) {
				fail(fmt.Errorf("no Gradle project in the local source folder %s — it needs gradlew and a root build.gradle or settings.gradle", wf))
				return
			}
		} else if profile.Type() == "go" {
			if !isGoRoot(wf) {
				fail(fmt.Errorf("no Go module in the local source folder %s — it needs a go.mod at its root", wf))
				return
			}
		} else if profile.Type() == "flutter-win" {
			if !fileExists(filepath.Join(wf, "pubspec.yaml")) {
				fail(fmt.Errorf("no pubspec.yaml in the local source folder %s — that does not look like a Flutter project root", wf))
				return
			}
			if !dirExists(filepath.Join(wf, "windows")) {
				fail(fmt.Errorf("the Flutter project in %s has no windows folder — it has no Windows target to build", wf))
				return
			}
		} else if !fileExists(filepath.Join(wf, "pubspec.yaml")) {
			fail(fmt.Errorf("no pubspec.yaml in the local source folder %s — that does not look like a Flutter project root", wf))
			return
		}
	} else if err := syncSource(ctx, run, redactor, tools, profile, branch, req.SourceRepo, req.CommitSHA, gitToken); err != nil {
		fail(err)
		return
	}
	// Watched builds (v0.7.0): the manifest's requested version is
	// applied to the freshly synced tree before anything reads a
	// version from it. In git mode the file is restored when the
	// build ends, so the clone stays clean for the next sync.
	if req.VersionName != "" && profile.Mode() != SourceLocal {
		if pv, perr := PeekVersion(wf); perr == nil {
			vfile := pv.File
			if pv.Type == "go" {
				// PeekVersion reports the folder for Go; the file
				// SetVersion will touch is VERSION or versioninfo.json.
				if fileExists(filepath.Join(wf, "VERSION")) {
					vfile = filepath.Join(wf, "VERSION")
				} else {
					vfile = filepath.Join(wf, "versioninfo.json")
				}
			}
			defer func() {
				_, _ = captureCommand(ctx, tools.Env(), wf, tools.Git, "checkout", "--", vfile)
			}()
		}
	}
	if req.VersionName != "" {
		if _, verr := SetVersion(wf, req.VersionName, req.VersionCode); verr != nil {
			fail(fmt.Errorf("applying the manifest's requested version: %w", verr))
			return
		}
		logf("Manifest version applied: %s (build %d)", req.VersionName, req.VersionCode)
	}
	// Flutter reads its version from pubspec up front; a Gradle
	// project's version is only known once its APKs exist, so
	// the Build step fills record.VersionName from the first one.
	versionName, pubspecBuild := "", 0
	if profile.Type() == "go" {
		if !isGoRoot(wf) {
			fail(fmt.Errorf("no Go module found in %s — it needs a go.mod at its root", wf))
			return
		}
		versionName = goProjectVersion(wf)
		record.VersionName = versionName
		run.setVersion(versionName, 0)
		logf("Project version: %s (from versioninfo.json / VERSION)", versionName)
	} else if profile.Type() == "gradle" {
		if !isGradleRoot(wf) {
			fail(fmt.Errorf("no Gradle project found in %s — it needs gradlew and a root build.gradle or settings.gradle", wf))
			return
		}
		logf("Gradle project — its version is read from the built APKs.")
	} else {
		var err error
		versionName, pubspecBuild, err = ReadPubspecVersion(wf)
		if err != nil {
			fail(fmt.Errorf("reading the project version: %w", err))
			return
		}
		if profile.Type() == "flutter-win" && !dirExists(filepath.Join(wf, "windows")) {
			fail(fmt.Errorf("the Flutter project in %s has no windows folder — it has no Windows target to build", wf))
			return
		}
		record.VersionName = versionName
		run.setVersion(versionName, pubspecBuild)
		logf("Project version: %s (build %d)", versionName, pubspecBuild)
	}
	run.setStep(step, "ok")

	// --- Fast Resume gate -------------------------------------------------
	// The fingerprint describes the tree as it stands after Source;
	// a matching checkpoint means a previous run already completed
	// the next three steps on exactly these inputs.
	fingerprint := buildFingerprint(wf, profile)
	resume := req.FastResume && checkpointMatches(profile, wf, fingerprint)
	// Linkage verification (v0.9.11): a matching checkpoint
	// proves the INPUTS are unchanged, but the 2026-11-13
	// failure lived in the generated plugin linkage the last
	// pub get left behind. For the Flutter route, verify that
	// linkage is complete before trusting the skip; when it
	// is not, decline the resume and have the Dependencies
	// step regenerate it from scratch.
	linkageRepair := false
	if resume && profile.Type() == "flutter" {
		if ok, reason := pluginLinkageOK(wf); !ok {
			logf("Fast resume declined: %s — running the full steps and regenerating the plugin linkage.", reason)
			resume = false
			linkageRepair = true
		}
	}
	if resume {
		logf("Fast resume: dependencies, codegen and tests are unchanged since a run that completed them — skipping those steps.")
	} else if req.FastResume {
		logf("Fast resume requested, but the source or commands changed since the checkpoint — running every step.")
	}

	// --- Step 2: dependencies -------------------------------------------
	step++
	if resume {
		run.setStep(step, "skipped")
	} else if profile.Type() == "go" {
		run.setStep(step, "running")
		if tools.Go == "" {
			run.setStep(step, "failed")
			fail(fmt.Errorf("go executable not resolved — install Go (the health panel offers the managed download) or set its path in Settings"))
			return
		}
		if err := cmd(wf, tools.Go, "mod", "download"); err != nil {
			fail(fmt.Errorf("go mod download: %w", err))
			return
		}
		run.setStep(step, "ok")
	} else if profile.Type() == "gradle" {
		// No package fetch of Flutter's kind: the wrapper check
		// doubles as the dependency warm-up — it downloads the
		// project's pinned Gradle distribution now rather than
		// mid-build.
		run.setStep(step, "running")
		wname, wprefix, werr := gradleWrapper(wf, tools)
		if werr != nil {
			fail(werr)
			return
		}
		wargs := append(append([]string{}, wprefix...), "--version")
		if err := cmd(wf, wname, wargs...); err != nil {
			fail(fmt.Errorf("gradle wrapper: %w", err))
			return
		}
		run.setStep(step, "ok")
	} else if profile.Type() == "flutter-win" {
		// The Windows route resolves packages with its OWN SDK
		// (the pinned 3.47.1), with the kit's exact pub get
		// flags; desktop support is enabled first (idempotent).
		run.setStep(step, "running")
		if tools.WinFlutter == "" {
			run.setStep(step, "failed")
			fail(fmt.Errorf("the Windows Flutter SDK (%s) was not resolved — install it from Settings → Toolchain & settings, or set its path there", WinFlutterVersion))
			return
		}
		if err := cmdWin(wf, tools.WinFlutter, "config", "--enable-windows-desktop"); err != nil {
			fail(fmt.Errorf("flutter config --enable-windows-desktop: %w", err))
			return
		}
		if err := cmdWin(wf, tools.WinFlutter, "pub", "get", "--enforce-lockfile", "--no-example"); err != nil {
			fail(fmt.Errorf("flutter pub get: %w", err))
			return
		}
		run.setStep(step, "ok")
	} else if tools.Flutter == "" {
		run.setStep(step, "failed")
		fail(fmt.Errorf("flutter executable not resolved"))
		return
	} else {
		run.setStep(step, "running")
		if linkageRepair {
			// pub get is incremental and can exit 0 over a
			// stale linkage without rewriting it — remove the
			// generated files so it rebuilds them in full.
			logf("Removing the stale generated plugin linkage so pub get regenerates it in full.")
			_ = os.Remove(filepath.Join(wf, ".flutter-plugins-dependencies"))
			_ = os.Remove(filepath.Join(wf, ".dart_tool", "package_config.json"))
		}
		if err := cmd(wf, tools.Flutter, "pub", "get"); err != nil {
			fail(fmt.Errorf("flutter pub get: %w", err))
			return
		}
		run.setStep(step, "ok")
	}

	// --- Step 3: codegen --------------------------------------------------
	step++
	if resume {
		run.setStep(step, "skipped")
	} else if strings.TrimSpace(profile.CodegenCommand) == "" {
		run.setStep(step, "skipped")
		logf("No codegen command in the profile — skipped.")
	} else {
		run.setStep(step, "running")
		if err := shell(wf, profile.CodegenCommand); err != nil {
			fail(fmt.Errorf("codegen: %w", err))
			return
		}
		run.setStep(step, "ok")
	}

	// --- Step 4: tests ----------------------------------------------------
	step++
	if resume {
		run.setStep(step, "skipped")
	} else if strings.TrimSpace(profile.TestCommand) == "" {
		run.setStep(step, "skipped")
		logf("No test command in the profile — skipped.")
	} else {
		run.setStep(step, "running")
		if err := shell(wf, profile.TestCommand); err != nil {
			fail(fmt.Errorf("tests: %w", err))
			return
		}
		run.setStep(step, "ok")
	}

	// The pre-build steps completed on these inputs: leave the
	// checkpoint Fast Resume checks next time. Best effort — a
	// failed write costs a slower next build, never a wrong one.
	if !resume {
		if err := saveCheckpoint(profile, wf, fingerprint); err != nil {
			logf("Note: the fast-resume checkpoint could not be saved (%v).", err)
		}
	}

	// --- Step 5: signing setup -------------------------------------------
	step++
	run.setStep(step, "running")
	stagedKeystore := ""
	cleanupSigning := func() {}
	if profile.Type() == "go" {
		logf("Signing: Windows builds ship unsigned (standing ruling) — nothing to stage.")
	} else if profile.Type() == "flutter-win" {
		logf("Signing: Windows builds ship unsigned (standing ruling) — nothing to stage.")
	} else if profile.Type() == "gradle" {
		// Gradle route: with signing material on the profile, a
		// copy of the keystore is staged in the work folder and
		// injected through AGP's signing properties at build
		// time; without it, the project's own signing config
		// applies and nothing is staged at all.
		if creds.KeystorePath != "" {
			stagedKeystore = filepath.Join(wf, ".apkbuilder-signing.jks")
			cs := stagedKeystore
			cleanupSigning = func() { _ = os.Remove(cs) }
			defer cleanupSigning()
			if err := copyFile(creds.KeystorePath, stagedKeystore); err != nil {
				fail(fmt.Errorf("staging the keystore for injected signing: %w", err))
				return
			}
			if creds.FromKeyFile {
				logf("Signing credentials read from the profile's keyfile.")
			}
			logf("Signing: the profile's keystore is injected into the Gradle build; the staged copy is deleted when the build ends.")
		} else {
			logf("Signing: no keystore on this profile — the project's own signing configuration applies.")
		}
	} else if profile.Unsigned {
		logf("Signing: this build is UNSIGNED by the owner's choice (watched-build flow) — no signing material is staged; the receipt records it.")
	} else {
		keyPropsPath := filepath.Join(wf, "android", "key.properties")
		keystoreDest := filepath.Join(wf, "android", "app", "upload-keystore.jks")
		cleanupSigning = func() {
			_ = os.Remove(keyPropsPath)
			_ = os.Remove(keystoreDest)
		}
		defer cleanupSigning()
		if err := setupSigning(creds, keyPropsPath, keystoreDest); err != nil {
			fail(err)
			return
		}
		if creds.FromKeyFile {
			logf("Signing credentials read from the profile's keyfile.")
		}
		logf("Signing material in place for the build (deleted again when it ends).")
	}
	run.setStep(step, "ok")

	// --- Step 6: build each ABI -------------------------------------------
	step++
	run.setStep(step, "running")
	// Kotlin cache hygiene (2026-11-09, his repeat failure): with
	// the incremental kill switch on, stale compile caches from
	// earlier builds are swept first — Kotlin's runner still
	// closes them on Windows and a poisoned one fails the build.
	// With the switch off, say so in the log in plain terms, so a
	// failed run's log diagnoses itself.
	if tools.NoKotlinIncremental {
		if n := sweepKotlinCaches(wf); n > 0 {
			logf("Cleared %d stale Kotlin compile cache folder(s) from earlier builds (the ones that fail to close on Windows).", n)
		}
	} else {
		logf("WARNING: Kotlin incremental compilation is ON for this build (see Settings) — that is the mode behind the 'could not close incremental caches' build failures.")
	}
	if err := os.MkdirAll(profile.OutputFolder, 0o755); err != nil {
		fail(fmt.Errorf("creating the output folder: %w", err))
		return
	}
	type builtAPK struct {
		abi         string
		outPath     string
		expectedVer int
	}
	var built []builtAPK
	if profile.Type() == "go" {
		if tools.Go == "" {
			fail(fmt.Errorf("go executable not resolved"))
			return
		}
		outPath := filepath.Join(profile.OutputFolder, goExeBase(profile.Name)+".exe")
		// Version resource: when the project carries a
		// versioninfo.json and goversioninfo is reachable, stamp
		// the exe the same way the hand builds do; the generated
		// .syso is removed again right after the build.
		sysoPath := ""
		if fileExists(filepath.Join(wf, "versioninfo.json")) {
			if gv, err := lookPath("goversioninfo"); err == nil {
				sysoPath = filepath.Join(wf, "resource_windows_amd64.syso")
				if err := cmd(wf, gv, "-64", "-o", sysoPath, "versioninfo.json"); err != nil {
					logf("Note: goversioninfo failed (%v) — building without the version resource.", err)
					sysoPath = ""
				}
			} else {
				logf("Note: this project has a versioninfo.json but goversioninfo was not found on PATH — building without the version resource. (The exe is otherwise identical.)")
			}
		}
		envGo := setEnv(append([]string{}, tools.Env()...), "CGO_ENABLED", "0")
		gargs := []string{"build", "-trimpath", "-ldflags", "-s -w", "-o", outPath, "."}
		logf("-- Building %s with go build --", filepath.Base(outPath))
		buildErr := runCommand(ctx, run, redactor, envGo, wf, tools.Go, gargs...)
		if sysoPath != "" {
			_ = os.Remove(sysoPath)
		}
		if buildErr != nil {
			fail(fmt.Errorf("go build: %w", buildErr))
			return
		}
		logf("Collected %s", filepath.Base(outPath))
		built = append(built, builtAPK{abi: "windows", outPath: outPath, expectedVer: 0})
	} else if profile.Type() == "gradle" {
		wname, wprefix, werr := gradleWrapper(wf, tools)
		if werr != nil {
			fail(werr)
			return
		}
		gargs := append(append([]string{}, wprefix...), "assembleRelease")
		if stagedKeystore != "" {
			gargs = append(gargs, gradleSigningProps(stagedKeystore, creds)...)
		}
		if tools.NoKotlinIncremental {
			logf("Kotlin incremental compilation is OFF for this build (APK Builder setting).")
		}
		logf("-- Building with the project's Gradle wrapper (assembleRelease) --")
		if err := cmd(wf, wname, gargs...); err != nil {
			fail(fmt.Errorf("gradle assembleRelease: %w", err))
			return
		}
		apkPaths := findReleaseAPKs(wf)
		if len(apkPaths) == 0 {
			fail(fmt.Errorf("gradle reported success but no release APKs were found under any build/outputs/apk folder"))
			return
		}
		for _, srcAPK := range apkPaths {
			id, perr := ProbeAPK(ctx, tools, srcAPK)
			if perr != nil {
				fail(fmt.Errorf("reading a built APK's identity: %w", perr))
				return
			}
			label := abiLabel(id.NativeCodes)
			if record.VersionName == "" {
				record.VersionName = id.VersionName
				versionName = id.VersionName
				run.setVersion(id.VersionName, id.VersionCode)
			}
			dst := filepath.Join(profile.OutputFolder, profile.APKFileName(id.VersionName, id.VersionCode, label))
			if err := copyFile(srcAPK, dst); err != nil {
				fail(fmt.Errorf("collecting the APK: %w", err))
				return
			}
			logf("Collected %s", filepath.Base(dst))
			built = append(built, builtAPK{abi: label, outPath: dst, expectedVer: id.VersionCode})
		}
	} else if profile.Type() == "flutter-win" {
		// The kit's build sequence, step for step: precache the
		// Windows engine, apply the project's patched DComp
		// engine, build the release bundle, verify the exe,
		// then zip the Release folder's contents.
		if tools.WinFlutter == "" {
			fail(fmt.Errorf("the Windows Flutter SDK (%s) was not resolved — install it from Settings → Toolchain & settings, or set its path there", WinFlutterVersion))
			return
		}
		logf("-- Fetching the Windows engine (precache) --")
		if err := cmdWin(wf, tools.WinFlutter, "precache", "--windows"); err != nil {
			fail(fmt.Errorf("flutter precache --windows: %w", err))
			return
		}
		engineScript := filepath.Join(wf, "windows", "tool", "install-patched-engine.ps1")
		if !fileExists(engineScript) {
			fail(fmt.Errorf("this project does not carry the patched-engine script (windows\\tool\\install-patched-engine.ps1) — its Windows build needs that script for the patched DComp engine"))
			return
		}
		logf("-- Applying the patched DComp engine --")
		if err := winEngineScriptRunner(ctx, run, redactor, tools.WinEnv(), wf, engineScript); err != nil {
			fail(fmt.Errorf("patched engine script: %w", err))
			return
		}
		wargs := []string{"build", "windows", "--release"}
		keys := make([]string, 0, len(profile.DartDefines))
		for k := range profile.DartDefines {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			wargs = append(wargs, "--dart-define="+k+"="+profile.DartDefines[k])
		}
		logf("-- Building the Windows release bundle --")
		if err := cmdWin(wf, tools.WinFlutter, wargs...); err != nil {
			fail(fmt.Errorf("flutter build windows: %w", err))
			return
		}
		releaseDir := winReleaseDir(wf)
		exePath, problem := findWinExe(releaseDir, profile.WinExeName)
		if problem != "" {
			fail(fmt.Errorf("the build reported success but %s", problem))
			return
		}
		if einfo, _ := verifyExe(exePath, versionName); einfo.Problem != "" {
			fail(fmt.Errorf("the bundle's executable failed its check: %s", einfo.Problem))
			return
		} else {
			logf("Bundle executable %s — Windows x64 exe, %d bytes.", filepath.Base(exePath), einfo.SizeBytes)
		}
		zipName := winBundleZipName(profile.WinBundleName, versionName, pubspecBuild)
		zipPath := filepath.Join(profile.OutputFolder, zipName)
		logf("-- Packaging %s --", zipName)
		if err := zipDirContents(releaseDir, zipPath); err != nil {
			fail(fmt.Errorf("packaging the bundle: %w", err))
			return
		}
		logf("Collected %s", zipName)
		built = append(built, builtAPK{abi: "windows-x64", outPath: zipPath, expectedVer: pubspecBuild})
	} else {
		// One invocation for every selected ABI (v0.1.17): Flutter
		// accepts repeated --target-platform values and Gradle then
		// shares its startup, configuration and common tasks across
		// the splits instead of paying them once per ABI. --no-pub:
		// the Dependencies step already resolved packages.
		flutterArgs := func(list []string) []string {
			args := []string{"build", "apk", "--release", "--split-per-abi", "--no-pub"}
			for _, abi := range list {
				args = append(args, "--target-platform", PlatformForABI(abi))
			}
			keys := make([]string, 0, len(profile.DartDefines))
			for k := range profile.DartDefines {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				args = append(args, "--dart-define="+k+"="+profile.DartDefines[k])
			}
			return args
		}
		if tools.NoKotlinIncremental {
			logf("Kotlin incremental compilation is OFF for this build (APK Builder setting — avoids the Windows incremental-cache failure).")
		}
		if len(abis) > 1 {
			logf("-- Building %s in one invocation --", strings.Join(abis, " + "))
		} else {
			logf("-- Building %s --", abis[0])
		}
		if err := cmd(wf, tools.Flutter, flutterArgs(abis)...); err != nil {
			// Memory rescue (v0.7.4): with both ABIs in one
			// invocation, Gradle can run the two Dart AOT
			// snapshotters side by side (the project's
			// gradle.properties allows 2 workers), each wanting
			// gigabytes, next to the 4G Gradle daemon — on a PC
			// whose Windows commit limit is squeezed (a nearly
			// full system drive caps the pagefile), the
			// snapshotter dies with "Out of memory" and BOTH
			// targets fail (the owner's 1255 build, 2026-11-10:
			// 7m38s in, zone.cc OOM on arm + arm64 together).
			// Retry once, one ABI at a time: peak memory drops
			// to a single snapshotter.
			if len(abis) > 1 && run.tailContainsAny("Out of memory", "AOT snapshotter exited", "snapshotter exited") {
				logf("The Dart AOT compiler ran out of memory building both ABIs at once — retrying one ABI at a time (lower peak memory). The finished parts are cached, so the retry skips most of the work.")
				for _, abi := range abis {
					logf("-- Building %s (memory retry) --", abi)
					if rerr := cmd(wf, tools.Flutter, flutterArgs([]string{abi})...); rerr != nil {
						fail(fmt.Errorf("flutter build (%s): %w", abi, rerr))
						return
					}
				}
			} else if run.tailContainsAny("Out of memory", "AOT snapshotter exited", "snapshotter exited") {
				fail(fmt.Errorf("flutter build (%s): the Dart AOT compiler ran out of memory (the log's 'Out of memory' lines) — see the memory note in the failure guide below: %w", strings.Join(abis, ", "), err))
				return
			} else {
				fail(fmt.Errorf("flutter build (%s): %w", strings.Join(abis, ", "), err))
				return
			}
		}
		for _, abi := range abis {
			src := filepath.Join(wf, "build", "app", "outputs", "flutter-apk", "app-"+abi+"-release.apk")
			if !fileExists(src) {
				fail(fmt.Errorf("the build reported success but %s was not produced", src))
				return
			}
			expected := profile.VersionCodeFor(abi, pubspecBuild)
			dst := filepath.Join(profile.OutputFolder, profile.APKFileName(versionName, expected, abi))
			if err := copyFile(src, dst); err != nil {
				fail(fmt.Errorf("collecting the APK: %w", err))
				return
			}
			logf("Collected %s", filepath.Base(dst))
			built = append(built, builtAPK{abi: abi, outPath: dst, expectedVer: expected})
		}
	}
	run.setStep(step, "ok")
	cleanupSigning() // signing files are gone before verification starts

	// --- Step 7: verify ----------------------------------------------------
	step++
	run.setStep(step, "running")
	var problems []string
	for _, b := range built {
		// Narrate each file before checking it (v0.7.5): a slow
		// verify (a big APK on a busy disk) used to be a silent
		// step — the screen showed "running" with no hint of
		// which file or check it was on.
		if profile.Type() == "flutter-win" {
			logf("Verifying %s — checking the bundle's contents and hash…", filepath.Base(b.outPath))
		} else {
			logf("Verifying %s — reading its hash, identity and signer…", filepath.Base(b.outPath))
		}
		if profile.Type() == "flutter-win" {
			var info APKInfo
			if exePath, problem := findWinExe(winReleaseDir(wf), profile.WinExeName); problem != "" {
				info = APKInfo{File: filepath.Base(b.outPath), Path: b.outPath, ABI: "windows-x64", VersionName: versionName, VersionCode: b.expectedVer, Problem: problem}
			} else {
				info = verifyWinBundle(b.outPath, filepath.Base(exePath), versionName, b.expectedVer)
			}
			record.APKs = append(record.APKs, info)
			if info.Problem != "" {
				problems = append(problems, info.File+": "+info.Problem)
				logf("VERIFY PROBLEM %s: %s", info.File, info.Problem)
			} else {
				logf("Verified %s — Windows x64 bundle %s (%d), %d bytes, sha256 %.12s…", info.File, info.VersionName, info.VersionCode, info.SizeBytes, info.SHA256)
			}
			continue
		}
		if profile.Type() == "go" {
			info, hash := verifyExe(b.outPath, versionName)
			record.APKs = append(record.APKs, info)
			if info.Problem != "" {
				problems = append(problems, info.File+": "+info.Problem)
				logf("VERIFY PROBLEM %s: %s", info.File, info.Problem)
			} else {
				logf("Verified %s — Windows x64 exe, %d bytes, sha256 %.12s…", info.File, info.SizeBytes, hash)
			}
			continue
		}
		info := VerifyAPK(ctx, tools, b.outPath, b.abi, b.expectedVer, profile.ExpectedSigner)
		record.APKs = append(record.APKs, info)
		if info.Problem != "" {
			problems = append(problems, info.File+": "+info.Problem)
			logf("VERIFY PROBLEM %s: %s", info.File, info.Problem)
		} else {
			logf("Verified %s — %s %s (%d), signer %.12s…, %d bytes", info.File, info.Package, info.VersionName, info.VersionCode, info.SignerSHA256, info.SizeBytes)
		}
	}
	if len(problems) > 0 {
		run.setStep(step, "failed")
		finish(BuildFailed, "Verify", strings.Join(problems, "; "))
		return
	}
	run.setStep(step, "ok")

	// A paired leg (v0.9.37) publishes only if its
	// primary succeeded: the release belongs to the main
	// build, and a Windows-only release for a version
	// whose APKs failed would offer the fleet an update
	// with nothing in it. The leg waits for the primary
	// to finalize, then borrows its verdict.
	if run.isPairLeg && run.pairPrimary != nil {
		<-run.pairPrimary.finalCh
		if run.pairPrimary.finalStatus != BuildSucceeded {
			noPub := false
			req.PublishOverride = &noPub
			note := "Paired build held back: the main build did not succeed, so this build was not published. Its files are in the output folder, and it can be published from History."
			record.ChainNotes = append(record.ChainNotes, note)
			logf("== %s ==", note)
		}
	}
	// The Publish step (v0.9.40): until now the step list
	// ended at Verify, so a publish — above all a STUCK
	// publish, like the 2026-11-19 House Remote upload
	// that sat on GitHub's doorstep for its whole HTTP
	// timeout — was invisible: the screen sat at
	// "Verify ok" with nothing running and no log lines.
	step++
	publishAttempted := effectivePublishWanted(profile, req) && profile.PublishRepo != ""
	if publishAttempted {
		run.setStep(step, "running")
	}
	outcome := m.runChain(ctx, profile, req, record, tools, logf)
	if publishAttempted {
		run.setStep(step, outcome)
	} else {
		run.setStep(step, "skipped")
	}
	finish(BuildSucceeded, "", "")
}

// effectivePublishWanted resolves a build's publish
// intent: the dispatch's per-build override when it
// carried one (a watched build's manifest, a queue
// job's flag), else the profile's own AutoPublish
// toggle. runChain publishes by it and the record
// stamps it, from this one computation, so the two can
// never drift.
func effectivePublishWanted(profile Profile, req BuildRequest) bool {
	if req.PublishOverride != nil {
		return *req.PublishOverride
	}
	return profile.AutoPublish
}

// retryPublishOverride returns the publish override a
// History Retry of rec must carry so the retried build
// publishes (or doesn't) exactly as the original
// dispatch did. A stamped record answers for itself.
// A legacy record (built before v0.9.33, no stamp)
// from a watch or folder dispatch gets that
// dispatcher's own default — the manifest's, which is
// publish unless the manifest opted out; a legacy
// opt-out is indistinguishable from no manifest, and
// the default restores the common case (it is what
// left 1309 and 1310 unpublished: watcher builds whose
// retries silently fell back to an unticked profile
// toggle). Any other legacy origin returns nil: the
// profile's setting decides, as it did originally.
func retryPublishOverride(rec *BuildRecord) *bool {
	if rec == nil {
		return nil
	}
	if rec.PublishWanted != nil {
		return rec.PublishWanted
	}
	switch rec.Origin {
	case "watch", "folder":
		t := true
		return &t
	}
	return nil
}

// runChain performs the profile's post-build chain (v0.6.0) after a
// successful, verified build and before the record is saved, so
// the outcomes land in the record and the saved log. A chain
// failure is noted, never fatal: the build itself succeeded.
func (m *BuildManager) runChain(ctx context.Context, profile Profile, req BuildRequest, record *BuildRecord, tools Tools, logf func(string, ...any)) string {
	outcome := "skipped"
	// A watched build's manifest carries its own publish intent
	// (v0.7.0): when set, it replaces the profile's toggle — the
	// manifest is an explicit per-build request.
	wantPublish := effectivePublishWanted(profile, req)
	if wantPublish && profile.PublishRepo != "" {
		token := ""
		if m.tokenFn != nil {
			token = m.tokenFn()
		}
		// The release body (v0.9.32): RELEASE_NOTES.md
		// from the built commit, when the commit carries
		// one — the changelogs the owner missed from the
		// hand-published era. Absent or empty publishes
		// exactly as before.
		notes := releaseNotesFor(ctx, tools, profile.EffectiveWorkFolder(), record.CommitSHA)
		if notes != "" {
			logf("Release notes: RELEASE_NOTES.md from the built commit becomes the release body.")
		}
		logf("Publishing %s %s to %s — creating the release and uploading %d artifact(s)…", profile.Name, record.VersionName, profile.PublishRepo, len(record.APKs))
		res, err := PublishBuild(ctx, profile, *record, token, notes)
		if err != nil {
			outcome = "failed"
			note := "Auto-publish failed: " + err.Error()
			record.ChainNotes = append(record.ChainNotes, note)
			logf("== %s ==", note)
		} else {
			outcome = "ok"
			record.Published = res.ReleaseURL
			note := "Published automatically: " + res.ReleaseURL
			record.ChainNotes = append(record.ChainNotes, note)
			logf("== %s ==", note)
		}
	}
	if profile.AutoInstall && profile.TVAddress != "" && profile.Type() != "go" && profile.Type() != "flutter-win" && len(record.APKs) > 0 {
		pick := record.APKs[0]
		for _, a := range record.APKs {
			if a.ABI == "armeabi-v7a" {
				pick = a
				break
			}
		}
		msg, err := InstallAPKToTV(ctx, tools, profile.TVAddress, pick.Path)
		if err != nil {
			note := "Auto-install failed: " + err.Error()
			record.ChainNotes = append(record.ChainNotes, note)
			logf("== %s ==", note)
		} else {
			record.Installed = msg
			note := "Installed on TV automatically: " + msg
			record.ChainNotes = append(record.ChainNotes, note)
			logf("== %s ==", note)
		}
	}
	return outcome
}

// syncSource clones the profile repo on first use, or fetches and
// fast-forwards an existing clone. A dirty work tree stops the build:
// the app never stashes, resets, or discards the owner's changes.
// repoOverride replaces the clone URL (drop-repo commit pointers,
// v0.7.0); commitSHA, when set, is checked out after the sync so a
// watched build compiles the exact commit that was evaluated — the
// next build's checkout of the branch restores the usual flow.
// porcelainLines splits git status --porcelain output
// into its non-empty lines (" M path", "?? path").
func porcelainLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// stagedResiduePaths are the files a build stages into
// the tree for signing (see the signing step): copies,
// never originals, removed again before verification.
var stagedResiduePaths = []string{"android/key.properties", "android/app/upload-keystore.jks"}

// clearStagedResidue removes untracked copies of the
// builder's own signing staging from the work folder
// and returns what it removed plus the porcelain lines
// that remain — anything else (tracked modifications,
// other files, quoted paths) is left exactly as found.
func clearStagedResidue(wf string, entries []string) (removed, rest []string) {
	for _, l := range entries {
		isResidue := false
		path := ""
		if strings.HasPrefix(l, "?? ") && len(l) > 3 {
			path = strings.TrimSpace(l[3:])
			for _, rp := range stagedResiduePaths {
				if filepath.ToSlash(path) == rp {
					isResidue = true
					break
				}
			}
		}
		if isResidue && os.Remove(filepath.Join(wf, path)) == nil {
			removed = append(removed, path)
			continue
		}
		rest = append(rest, l)
	}
	return removed, rest
}

// flutterGeneratedPaths are the files the Flutter tool
// itself regenerates on every pub get / build. Their
// content is a pure function of the project's plugin
// set, so a modification to one is never an edit — it
// is the previous build's exhaust (v0.9.31).
var flutterGeneratedPaths = map[string]bool{
	"linux/flutter/generated_plugin_registrant.cc":   true,
	"linux/flutter/generated_plugin_registrant.h":    true,
	"linux/flutter/generated_plugins.cmake":          true,
	"macos/Flutter/GeneratedPluginRegistrant.swift":  true,
	"windows/flutter/generated_plugin_registrant.cc": true,
	"windows/flutter/generated_plugin_registrant.h":  true,
	"windows/flutter/generated_plugins.cmake":        true,
}

// partitionGenerated splits porcelain lines into the
// generated files above (paths only) and everything
// else (full lines). A line qualifies only as a tracked
// modification of exactly a generated path — renames,
// untracked copies and quoted paths never qualify.
func partitionGenerated(entries []string) (genPaths, others []string) {
	for _, l := range entries {
		if len(l) > 3 && (l[0] == 'M' || l[1] == 'M') && flutterGeneratedPaths[strings.TrimSpace(l[3:])] {
			genPaths = append(genPaths, strings.TrimSpace(l[3:]))
			continue
		}
		others = append(others, l)
	}
	return genPaths, others
}

// nameDirt renders porcelain lines for an error
// message: up to 12 entries, then "+N more".
func nameDirt(entries []string) string {
	const maxShown = 12
	shown := entries
	more := 0
	if len(entries) > maxShown {
		shown = entries[:maxShown]
		more = len(entries) - maxShown
	}
	s := strings.Join(shown, "; ")
	if more > 0 {
		s += fmt.Sprintf("; +%d more", more)
	}
	return s
}

func syncSource(ctx context.Context, run *BuildRun, redactor *Redactor, tools Tools, profile Profile, branch, repoOverride, commitSHA, token string) error {
	wf := profile.WorkFolder
	git := tools.Git
	if git == "" {
		return fmt.Errorf("git executable not resolved")
	}
	repoURL := profile.RepoURL
	if repoOverride != "" {
		repoURL = repoOverride
	}
	// GitHub remotes authenticate as the app's connected
	// account (v0.9.21): the tokenized URL is built per call
	// and never persisted — a fresh clone's origin is reset
	// to the clean URL, and fetches pass the URL explicitly.
	// Before this, the build's git used the plain URL and the
	// PC's credential manager: when that cache needed
	// attention it opened an account-picker window, and a
	// background build waited on a click that might never
	// come (the owner's report that shipped this fix).
	authedURL := authedGitURL(token, repoURL)
	cmd := func(dir, name string, args ...string) error {
		err := runCommand(ctx, run, redactor, tools.Env(), dir, name, args...)
		if err != nil {
			// Carry the tool's own last words in the error
			// (v0.9.30): "git clone: git.exe exited with exit
			// status 128" told the owner nothing — the fatal:
			// line git printed just above it IS the diagnosis,
			// so it rides the failure message (and therefore
			// the History card and the tray balloon) too.
			if tail := run.tailText(3, 300); tail != "" {
				return fmt.Errorf("%w — git said: %s", err, tail)
			}
		}
		return err
	}
	checkoutSHA := func() error {
		if commitSHA == "" {
			return nil
		}
		if err := cmd(wf, git, "checkout", commitSHA); err != nil {
			return fmt.Errorf("git checkout %s (the watched commit): %w", commitSHA, err)
		}
		return nil
	}
	if !dirExists(filepath.Join(wf, ".git")) {
		if err := os.MkdirAll(filepath.Dir(wf), 0o755); err != nil {
			return err
		}
		if err := cmd("", git, "clone", "--branch", branch, authedURL, wf); err != nil {
			return fmt.Errorf("git clone: %w", err)
		}
		if authedURL != repoURL {
			// The token must not persist in the clone's
			// config: origin goes back to the clean URL.
			if _, err := captureCommand(ctx, tools.Env(), wf, git, "remote", "set-url", "origin", repoURL); err != nil {
				return fmt.Errorf("git remote set-url: %w", err)
			}
		}
		return checkoutSHA()
	}
	// Dirty-tree guard.
	out, err := captureCommand(ctx, tools.Env(), wf, git, "status", "--porcelain")
	if err != nil {
		// Keep git's own words (v0.9.31): captureCommand
		// returns the output even on error, and discarding
		// it is how a locked or wounded tree reported as a
		// bare "git status: exit status 1".
		if said := strings.TrimSpace(out); said != "" {
			return fmt.Errorf("git status: %w — git said: %s", err, said)
		}
		return fmt.Errorf("git status: %w", err)
	}
	if strings.TrimSpace(out) != "" {
		entries := porcelainLines(out)
		// Self-heal (v0.9.27): a build stages two signing
		// files into the tree and removes them before
		// verification; a build interrupted in between
		// (the app closed, updated, or killed) leaves
		// them behind, and the next build then refused
		// on its own residue. Untracked copies of exactly
		// those two files are the builder's own — clear
		// them and proceed. Anything else is reported BY
		// NAME and never touched: until now the guard
		// captured this list and threw it away, so a
		// refusal could not say what was changed.
		removed, rest := clearStagedResidue(wf, entries)
		if len(removed) > 0 {
			run.log("Source: cleared the builder's own leftover signing files from an interrupted build (" + strings.Join(removed, ", ") + ").")
		}
		// Generated-file heal (v0.9.31): flutter pub get
		// rewrites the plugin registrant files on EVERY
		// build, so a tree a build succeeded in is dirty
		// for the next one — the guard read the toolchain's
		// own output as owner edits and refused (the same
		// refusal three builds running: 1309's first
		// attempt, 1310, and the next morning's retry).
		// When the ONLY remaining dirt is those generated
		// files, restore them and proceed; anything else
		// still refuses, with the generated files left
		// exactly as found alongside it.
		genPaths, others := partitionGenerated(rest)
		if len(others) == 0 && len(genPaths) > 0 {
			if _, cerr := captureCommand(ctx, tools.Env(), wf, git, append([]string{"checkout", "--"}, genPaths...)...); cerr == nil {
				run.log("Source: restored the files Flutter's tooling regenerated last build (" + strings.Join(genPaths, ", ") + ") — build output, not edits.")
				rest = nil
			}
		}
		if len(rest) > 0 {
			return fmt.Errorf("the work folder has local changes (%s): %s. The builder will not touch them — commit, move, or clear them, then build again", wf, nameDirt(rest))
		}
	}
	// Fetch the branch explicitly from the (possibly
	// tokenized) URL, then fast-forward locally — the old
	// fetch+pull pair talked to whatever origin URL the
	// clone happened to store, through the PC's credential
	// manager.
	refspec := "+refs/heads/" + branch + ":refs/remotes/origin/" + branch
	if err := cmd(wf, git, "fetch", authedURL, refspec); err != nil {
		if transientFailure(err.Error()) {
			run.log("Network hiccup on fetch — retrying once.")
			err = cmd(wf, git, "fetch", authedURL, refspec)
		}
		if err != nil {
			return fmt.Errorf("git fetch: %w", err)
		}
	}
	if err := cmd(wf, git, "checkout", branch); err != nil {
		return fmt.Errorf("git checkout %s: %w", branch, err)
	}
	if err := cmd(wf, git, "merge", "--ff-only", "origin/"+branch); err != nil {
		return fmt.Errorf("git pull --ff-only: %w", err)
	}
	return checkoutSHA()
}

// setupSigning copies the resolved keystore into the build location
// and writes key.properties — the exact contract the project's Gradle
// config reads (mirrors the cloud pipelines). The caller owns
// deleting both files again on every exit path.
func setupSigning(creds SigningCreds, keyPropsPath, keystoreDest string) error {
	if err := os.MkdirAll(filepath.Dir(keystoreDest), 0o755); err != nil {
		return err
	}
	if err := copyFile(creds.KeystorePath, keystoreDest); err != nil {
		return fmt.Errorf("copying the keystore into the build folder: %w", err)
	}
	content := fmt.Sprintf("storePassword=%s\nkeyPassword=%s\nkeyAlias=%s\nstoreFile=upload-keystore.jks\n",
		creds.StorePassword, creds.KeyPassword, creds.KeyAlias)
	if err := os.WriteFile(keyPropsPath, []byte(content), 0o600); err != nil {
		return fmt.Errorf("writing key.properties: %w", err)
	}
	return nil
}

// runCommand runs one command, streaming its combined output line by
// line into the build log (redacted). Cancelling the context kills the
// whole process tree.
func runCommand(ctx context.Context, run *BuildRun, redactor *Redactor, env []string, dir, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = env
	prepareCommand(cmd)

	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout

	cmdLine := redactor.Clean("$ " + name + " " + strings.Join(args, " "))
	run.log(cmdLine)
	if err := cmd.Start(); err != nil {
		return err
	}
	// The Processes view (v0.8.0) tracks every live child the
	// app spawns. The label is the build log's own redacted
	// command line — Gradle's signing properties carry the
	// passwords on argv, so the raw line must never be reused.
	procs.add(cmd.Process.Pid, "build", run.ID, strings.TrimPrefix(cmdLine, "$ "))
	defer procs.remove(cmd.Process.Pid)

	// Watch for cancellation and take the tree down.
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			killCommandTree(cmd)
		case <-done:
		}
	}()

	// The pipe is drained by its own goroutine; this one does NOT
	// read until EOF (v0.7.5). Build tools spawn background
	// processes — the Gradle daemon, adb's server, the Kotlin
	// daemon — that inherit this pipe and hold it open long after
	// the command itself has exited. Reading until EOF then wedges
	// the step forever: the build is finished on disk while the
	// screen sits on "running", and Cancel cannot help because the
	// process it would kill is already gone (the owner's frozen
	// 1255 build, 2026-11-10; repro in v075_test.go). Instead:
	// wait for the process, give the drain a short grace to
	// deliver what is still buffered, then close our end and
	// move on.
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scanner := bufio.NewScanner(pipe)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			run.log(redactor.Clean(scanner.Text()))
		}
	}()

	err = cmd.Wait()
	close(done)
	select {
	case <-scanDone:
	case <-time.After(2 * time.Second):
		run.log("Note: a background process from that command is still holding its output open — the command itself finished, so the build continues without waiting for it.")
		pipe.Close()
		<-scanDone
	}
	if err != nil {
		return fmt.Errorf("%s exited with %v", filepath.Base(name), err)
	}
	return nil
}

// tailText returns the run's most recent non-empty log
// lines, oldest first, joined for an error message
// (v0.9.30).
func (r *BuildRun) tailText(maxLines, maxChars int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var keep []string
	for i := len(r.full) - 1; i >= 0 && len(keep) < maxLines; i-- {
		if s := strings.TrimSpace(r.full[i]); s != "" {
			keep = append([]string{s}, keep...)
		}
	}
	out := strings.Join(keep, " | ")
	if len(out) > maxChars {
		out = out[len(out)-maxChars:]
	}
	return out
}

// captureCommand runs a command and returns its combined output
// without streaming it (short probes like git status).
func captureCommand(ctx context.Context, env []string, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	// v0.9.12: captureCommand is the watcher's git path — it
	// never had prepareCommand, so under the GUI build every
	// poll flashed a console, and a cancelled capture could
	// orphan git's children. Same treatment as the runners.
	prepareCommand(cmd)
	var buf strings.Builder
	cmd.Stdout = io.Writer(&buf)
	cmd.Stderr = io.Writer(&buf)
	if err := cmd.Start(); err != nil {
		return "", err
	}
	procs.add(cmd.Process.Pid, "probe", "", procLabel(name, args))
	err := cmd.Wait()
	procs.remove(cmd.Process.Pid)
	return buf.String(), err
}

// copyFile copies a file byte for byte.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// tailContainsAny reports whether any of the last 500 log lines
// contains one of the needles — the build's own output is the
// evidence for pattern-driven recovery (v0.7.4's memory retry).
func (r *BuildRun) tailContainsAny(needles ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	start := len(r.full) - 500
	if start < 0 {
		start = 0
	}
	for _, line := range r.full[start:] {
		for _, n := range needles {
			if strings.Contains(line, n) {
				return true
			}
		}
	}
	return false
}
