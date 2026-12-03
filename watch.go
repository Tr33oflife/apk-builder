package main

// Git watching + build-drop protocol (v0.7.0). The design is the
// owner's (SPEC "Feature spec — v0.7.0 candidate"): a project repo
// carries apk_builder.yaml and the push is the drop; the builder
// polls with git ls-remote (git traffic bills no Actions minutes;
// only workflow runs do — watch/drop repos stay workflow-free).
//
// Trust note, carried from the spec: the watched repos and the
// drop point are effectively a signing oracle — anything that
// lands there gets built, and matched projects get signed.
// Private repos only, never shared.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// --- Registry --------------------------------------------------------

type WatchEntry struct {
	ID          string `json:"id"`
	Repo        string `json:"repo"` // "owner/repo" or a git URL
	Branch      string `json:"branch"`
	Mode        string `json:"mode"`    // "manifest" | "bound"
	RefKind     string `json:"refKind"` // bound: "branch" | "tags"
	TagPattern  string `json:"tagPattern,omitempty"`
	ProfileID   string `json:"profileId,omitempty"` // bound mode
	Action      string `json:"action,omitempty"`    // bound: notify | download | build
	Enabled     bool   `json:"enabled"`
	PollMinutes int    `json:"pollMinutes,omitempty"` // legacy whole minutes; PollSeconds wins when set
	PollSeconds int    `json:"pollSeconds,omitempty"` // 0 = default 2 minutes
	LastSeenSHA string `json:"lastSeenSha,omitempty"`
	Baselined   bool   `json:"baselined,omitempty"`
	LastPoll    string `json:"lastPoll,omitempty"`
	LastError   string `json:"lastError,omitempty"`
}

// interval is the watch's poll spacing (v0.9.23): the
// dropdown's seconds when set (clamped to 30s–30min), else
// the legacy whole minutes, else the 2-minute default (it
// was 5 before v0.9.23 — the owner asked for a shorter
// default and a 30s–30min choice).
func (e *WatchEntry) interval() time.Duration {
	if e.PollSeconds > 0 {
		s := e.PollSeconds
		if s < 30 {
			s = 30
		}
		if s > 30*60 {
			s = 30 * 60
		}
		return time.Duration(s) * time.Second
	}
	if e.PollMinutes > 0 {
		return time.Duration(e.PollMinutes) * time.Minute
	}
	return 2 * time.Minute
}

func (e *WatchEntry) bound() bool { return e.Mode == "bound" }

// --- Manifest --------------------------------------------------------

type ManifestSource struct {
	SHA256   string `json:"sha256,omitempty"`
	Size     int64  `json:"size,omitempty"`
	Repo     string `json:"repo,omitempty"`
	Commit   string `json:"commit,omitempty"`
	AssetURL string `json:"assetUrl,omitempty"`
}

type Manifest struct {
	Profile string          `json:"profile"`
	Version string          `json:"version,omitempty"`
	Publish *bool           `json:"publish,omitempty"`
	Enabled *bool           `json:"enabled,omitempty"`
	Source  *ManifestSource `json:"source,omitempty"`
}

func (m *Manifest) publishWanted() bool {
	if m == nil || m.Publish == nil {
		return true
	}
	return *m.Publish
}

func (m *Manifest) enabledWanted() bool {
	if m == nil || m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

// splitManifestVersion splits "2.27.0+249" into name and code; a
// bare name yields code 0 (fine for Go, an error later for the
// routes that require one).
func splitManifestVersion(v string) (string, int) {
	v = strings.TrimSpace(v)
	if i := strings.LastIndex(v, "+"); i > 0 {
		if code, err := strconv.Atoi(strings.TrimSpace(v[i+1:])); err == nil {
			return strings.TrimSpace(v[:i]), code
		}
	}
	return v, 0
}

// parseManifest reads the flat YAML subset apk_builder.yaml uses:
// top-level scalars plus one nested `source:` block. It is a
// request file the sender controls, so unknown keys are ignored
// and anything malformed degrades to empty fields, never a crash.
func parseManifest(content string) *Manifest {
	m := &Manifest{}
	inSource := false
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimRight(raw, " \t\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		indented := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
		trimmed := strings.TrimSpace(line)
		key, val, found := strings.Cut(trimmed, ":")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		val = stripYAMLComment(strings.TrimSpace(val))
		val = strings.Trim(val, `"'`)
		if !indented {
			inSource = false
			switch key {
			case "profile":
				m.Profile = val
			case "version":
				m.Version = val
			case "publish":
				if b, err := strconv.ParseBool(val); err == nil {
					m.Publish = &b
				}
			case "enabled":
				if b, err := strconv.ParseBool(val); err == nil {
					m.Enabled = &b
				}
			case "source":
				inSource = true
				if m.Source == nil {
					m.Source = &ManifestSource{}
				}
			}
			continue
		}
		if inSource && m.Source != nil {
			switch key {
			case "sha256":
				m.Source.SHA256 = strings.ToLower(val)
			case "size":
				m.Source.Size, _ = strconv.ParseInt(val, 10, 64)
			case "repo":
				m.Source.Repo = val
			case "commit":
				m.Source.Commit = val
			case "asset_url", "assetUrl", "asset":
				m.Source.AssetURL = val
			}
		}
	}
	return m
}

func stripYAMLComment(v string) string {
	if i := strings.Index(v, " #"); i >= 0 {
		return strings.TrimSpace(v[:i])
	}
	return v
}

// --- Ledger ----------------------------------------------------------

// Ledger states. Parked states (needs-password, needs-profile)
// are first-class and visible: a stalled watched build is never
// silent.
const (
	LedgerSkipped         = "skipped"
	LedgerNeedsPassword   = "needs-password"
	LedgerNeedsProfile    = "needs-profile"
	LedgerQueued          = "queued"
	LedgerNotified        = "notified"
	LedgerDownloaded      = "downloaded"
	LedgerSucceeded       = "succeeded"
	LedgerFailed          = "failed"
	LedgerFailedIntegrity = "failed-integrity"
	LedgerDismissed       = "dismissed"
)

type WatchTransition struct {
	State string `json:"state"`
	At    string `json:"at"`
	Note  string `json:"note,omitempty"`
}

type ReceiptAPK struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// WatchReceipt is the apk_received.yaml record, kept with the
// build's outputs and in the ledger — never on the watched branch.
type WatchReceipt struct {
	BuildID   string       `json:"buildId"`
	Commit    string       `json:"commit"`
	Profile   string       `json:"profile"`
	Signed    bool         `json:"signed"`
	Status    string       `json:"status"`
	APKs      []ReceiptAPK `json:"apks,omitempty"`
	Published string       `json:"published,omitempty"`
	Error     string       `json:"error,omitempty"`
	File      string       `json:"file,omitempty"`
}

type WatchLedgerEntry struct {
	ID           string            `json:"id"`
	WatchID      string            `json:"watchId"`
	Repo         string            `json:"repo"`
	Branch       string            `json:"branch,omitempty"`
	Ref          string            `json:"ref"` // commit SHA or tag name
	SHA          string            `json:"sha,omitempty"`
	State        string            `json:"state"`
	Reason       string            `json:"reason,omitempty"`
	ProfileID    string            `json:"profileId,omitempty"`
	ProfileName  string            `json:"profileName,omitempty"`
	BuildID      string            `json:"buildId,omitempty"`
	OutputFolder string            `json:"outputFolder,omitempty"`
	SourceKind   string            `json:"sourceKind"` // git | asset | bound
	Signed       bool              `json:"signed"`
	Manifest     *Manifest         `json:"manifest,omitempty"`
	Resolved     *Profile          `json:"resolved,omitempty"`
	AssetFolder  string            `json:"assetFolder,omitempty"`
	AssetType    string            `json:"assetType,omitempty"`
	Receipt      *WatchReceipt     `json:"receipt,omitempty"`
	Transitions  []WatchTransition `json:"transitions"`
	CreatedAt    string            `json:"createdAt"`
	UpdatedAt    string            `json:"updatedAt"`
}

func (le *WatchLedgerEntry) transition(state, note string) {
	le.State = state
	le.UpdatedAt = time.Now().Format(time.RFC3339)
	le.Transitions = append(le.Transitions, WatchTransition{State: state, At: le.UpdatedAt, Note: note})
}

// --- Repo references ---------------------------------------------------

// parseRepoRef normalizes "owner/repo", a github.com URL, or any
// other git URL/path into (ownerRepo for the API — "" when not
// GitHub-shaped, cloneURL). Local paths and non-GitHub URLs pass
// through untouched.
func parseRepoRef(repo string) (ownerRepo, cloneURL string) {
	repo = strings.TrimSpace(repo)
	if strings.HasPrefix(repo, "https://github.com/") || strings.HasPrefix(repo, "http://github.com/") {
		ownerRepo = strings.TrimPrefix(strings.TrimPrefix(repo, "https://github.com/"), "http://github.com/")
		ownerRepo = strings.TrimSuffix(ownerRepo, ".git")
		return ownerRepo, "https://github.com/" + ownerRepo + ".git"
	}
	if !strings.Contains(repo, "://") && !strings.HasPrefix(repo, "/") && !strings.HasPrefix(repo, ".") &&
		!strings.Contains(repo, "@") && strings.Count(repo, "/") == 1 {
		return repo, "https://github.com/" + repo + ".git"
	}
	return "", repo
}

func sameRepo(a, b string) bool {
	oa, _ := parseRepoRef(a)
	ob, _ := parseRepoRef(b)
	if oa != "" && ob != "" {
		return strings.EqualFold(oa, ob)
	}
	_, ca := parseRepoRef(a)
	_, cb := parseRepoRef(b)
	return strings.EqualFold(ca, cb)
}

// --- Watcher -----------------------------------------------------------

type Watcher struct {
	store   *Store
	builds  *BuildManager
	tokenFn func() string
	// notifyFn posts a system notification (v0.9.18), wired
	// by the Server; nil in tests that do not care.
	notifyFn func(title, body string)
	// soundFn plays the build-grabbed sound (v0.9.19) when a
	// build parks — a detection that needs the owner.
	soundFn  func()
	mu       sync.Mutex
	lastPoll map[string]time.Time
	// lastDiscover throttles the account-watch cycle (v1.1.0).
	lastDiscover time.Time
}

func NewWatcher(store *Store, builds *BuildManager) *Watcher {
	return &Watcher{store: store, builds: builds, lastPoll: map[string]time.Time{}}
}

func (w *Watcher) tools() Tools {
	return resolveTools(w.store.Settings)
}

func (w *Watcher) token() string {
	if w.tokenFn != nil {
		return w.tokenFn()
	}
	return ""
}

// authedCloneURL embeds the app's GitHub token in a
// github.com HTTPS clone URL (v0.9.15). The watcher's git
// transport used to rely entirely on the PC's ambient git
// credential helper — on a private repo that can prompt,
// hang a poll for the full capture timeout, or fail
// outright, while the app's own token (which the API paths
// already use) sat unused. The tokenized URL is built per
// call and never persisted: clones get their origin reset
// to the clean URL immediately, and fetches pass the URL
// explicitly. Non-GitHub URLs and a missing token pass
// through unchanged.
func (w *Watcher) authedCloneURL(cloneURL string) string {
	return authedGitURL(w.token(), cloneURL)
}

// authedGitURL is the shared form of the watcher's fix, used
// by every git transport in the app (the watcher, the build's
// source sync, the branch listing): github.com operations
// authenticate as the app's connected GitHub account, so the
// PC's credential manager — and its account-picker window —
// is never consulted for them.
func authedGitURL(token, cloneURL string) string {
	if token == "" {
		return cloneURL
	}
	const prefix = "https://github.com/"
	if !strings.HasPrefix(cloneURL, prefix) {
		return cloneURL
	}
	return "https://x-access-token:" + token + "@github.com/" + strings.TrimPrefix(cloneURL, prefix)
}

// scrubToken removes the GitHub token from any text that
// could reach the UI, the ledger, or a log — git happily
// echoes a tokenized URL in its error output.
func (w *Watcher) scrubToken(s string) string {
	if token := w.token(); token != "" {
		s = strings.ReplaceAll(s, token, "***")
	}
	return s
}

// Run is the poll loop: a 10-second ticker driving
// per-entry intervals, plus build finalization every tick.
// 10s (was 20s) so the shortest dropdown interval (30s)
// lands within a tick or two of its mark.
func (w *Watcher) Run() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	w.Tick()
	for range t.C {
		w.Tick()
	}
}

// Tick runs one due-check pass. Safe to call any time.
func (w *Watcher) Tick() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.finalizePending()
	now := time.Now()
	for _, e := range w.entriesSnapshot() {
		if !e.Enabled {
			continue
		}
		if last, ok := w.lastPoll[e.ID]; ok && now.Sub(last) < e.interval() {
			continue
		}
		w.lastPoll[e.ID] = now
		w.evaluate(e)
	}
	w.pruneRetention()
	w.maybeDiscover()
}

// PollNow evaluates every enabled entry immediately (the UI's
// Check now button) and finalizes finished builds.
func (w *Watcher) PollNow() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.finalizePending()
	for _, e := range w.entriesSnapshot() {
		if !e.Enabled {
			continue
		}
		w.lastPoll[e.ID] = time.Now()
		w.evaluate(e)
	}
}

func (w *Watcher) entriesSnapshot() []WatchEntry {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	out := make([]WatchEntry, len(w.store.Watches))
	copy(out, w.store.Watches)
	return out
}

func (w *Watcher) saveEntry(e WatchEntry) {
	w.store.mu.Lock()
	for i := range w.store.Watches {
		if w.store.Watches[i].ID == e.ID {
			w.store.Watches[i] = e
			break
		}
	}
	w.store.mu.Unlock()
	_ = w.store.SaveWatches()
}

// ledgerHas reports whether a watch+ref was already evaluated —
// the once-per-SHA-ever rule.
func (w *Watcher) ledgerHas(watchID, ref string) bool {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	for _, le := range w.store.Ledger {
		if le.WatchID == watchID && le.Ref == ref {
			return true
		}
	}
	return false
}

func (w *Watcher) ledgerAdd(le *WatchLedgerEntry) {
	w.store.mu.Lock()
	w.store.Ledger = append([]WatchLedgerEntry{*le}, w.store.Ledger...)
	w.store.mu.Unlock()
	_ = w.store.SaveLedger()
}

func (w *Watcher) ledgerUpdate(le *WatchLedgerEntry) {
	w.store.mu.Lock()
	oldState := ""
	for i := range w.store.Ledger {
		if w.store.Ledger[i].ID == le.ID {
			oldState = w.store.Ledger[i].State
			w.store.Ledger[i] = *le
			break
		}
	}
	w.store.mu.Unlock()
	_ = w.store.SaveLedger()
	// Entering a parked state is a system-notification event
	// (v0.9.18): the build now waits on the owner, and he may
	// not be looking at the app. Transitions that stay parked
	// (a note update, a re-save) do not re-fire.
	if w.notifyFn != nil && oldState != le.State {
		switch le.State {
		case LedgerNeedsPassword:
			w.notifyFn("Build waiting for its password", le.ProfileName+" — release it in the Watches room.")
		case LedgerNeedsProfile:
			w.notifyFn("Build needs a profile", "A drop named ‘"+le.ProfileName+"’, which does not exist here — fix it in the Watches room.")
		}
	}
	if w.soundFn != nil && oldState != le.State &&
		(le.State == LedgerNeedsPassword || le.State == LedgerNeedsProfile) {
		w.soundFn()
	}
}

func (w *Watcher) ledgerGet(id string) *WatchLedgerEntry {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	for i := range w.store.Ledger {
		if w.store.Ledger[i].ID == id {
			cp := w.store.Ledger[i]
			return &cp
		}
	}
	return nil
}

// newLedgerEntry starts an evaluation record in state "seen"; the
// caller transitions it to its real first verdict.
func (w *Watcher) newLedgerEntry(e WatchEntry, ref, sha, kind string) *WatchLedgerEntry {
	now := time.Now().Format(time.RFC3339)
	le := &WatchLedgerEntry{
		ID: NewID(), WatchID: e.ID, Repo: e.Repo, Branch: e.Branch,
		Ref: ref, SHA: sha, SourceKind: kind, CreatedAt: now, UpdatedAt: now,
	}
	le.transition("seen", "")
	return le
}

// --- git plumbing ------------------------------------------------------

func (w *Watcher) gitCapture(dir string, args ...string) (string, error) {
	return w.gitCaptureT(dir, 120*time.Second, args...)
}

func (w *Watcher) gitCaptureT(dir string, timeout time.Duration, args ...string) (string, error) {
	tools := w.tools()
	if tools.Git == "" {
		return "", fmt.Errorf("git executable not resolved")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// Never let git ask for credentials interactively: a
	// prompt can hang a poll until the capture timeout, and
	// the watcher holds its mutex the whole time. Fail fast
	// and legibly instead (v0.9.15).
	env := tools.Env()
	env = setEnv(env, "GIT_TERMINAL_PROMPT", "0")
	env = setEnv(env, "GCM_INTERACTIVE", "never")
	out, err := captureCommand(ctx, env, dir, tools.Git, args...)
	return w.scrubToken(out), err
}

func (w *Watcher) lsRemoteHead(cloneURL, branch string) (string, error) {
	out, err := w.gitCaptureT("", 45*time.Second, "ls-remote", w.authedCloneURL(cloneURL), "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) < 1 {
		return "", fmt.Errorf("branch %s not found on the remote", branch)
	}
	return fields[0], nil
}

// lsRemoteTags returns tag name → commit SHA (peeled where the
// remote offers a peeled ref).
func (w *Watcher) lsRemoteTags(cloneURL string) (map[string]string, error) {
	out, err := w.gitCaptureT("", 45*time.Second, "ls-remote", "--tags", w.authedCloneURL(cloneURL))
	if err != nil {
		return nil, err
	}
	tags := map[string]string{}
	peeled := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || !strings.HasPrefix(fields[1], "refs/tags/") {
			continue
		}
		name := strings.TrimPrefix(fields[1], "refs/tags/")
		if strings.HasSuffix(name, "^{}") {
			peeled[strings.TrimSuffix(name, "^{}")] = fields[0]
		} else {
			tags[name] = fields[0]
		}
	}
	for name, sha := range peeled {
		tags[name] = sha
	}
	return tags, nil
}

// scratchDir is the watcher's own throwaway clone of a watched
// repo — used to read manifests/messages and to detect project
// types. It is ours to reset; sender files and profile trees are
// never touched this way.
func (w *Watcher) scratchDir(entryID string) string {
	return filepath.Join(w.store.StorageBase(), "watch-scratch", entryID)
}

// scratchSync refreshes the scratch clone to the branch head and
// returns its directory.
func (w *Watcher) scratchSync(e WatchEntry, cloneURL string) (string, error) {
	dir := w.scratchDir(e.ID)
	if dirExists(filepath.Join(dir, ".git")) {
		refspec := "+refs/heads/" + e.Branch + ":refs/remotes/origin/" + e.Branch
		if _, err := w.gitCapture(dir, "fetch", w.authedCloneURL(cloneURL), refspec); err != nil {
			return "", err
		}
		if _, err := w.gitCapture(dir, "checkout", "-f", "origin/"+e.Branch); err != nil {
			return "", err
		}
		return dir, nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	if _, err := w.gitCapture("", "clone", "--depth", "1", "--branch", e.Branch, w.authedCloneURL(cloneURL), dir); err != nil {
		return "", err
	}
	// The clone stored its origin — reset it to the clean
	// URL so no token sits in the scratch repo's config.
	_, _ = w.gitCapture(dir, "remote", "set-url", "origin", cloneURL)
	return dir, nil
}

// fetchManifest gets apk_builder.yaml at the given commit: the
// GitHub contents API first (no clone), then the scratch-clone
// fallback. found=false with err=nil means definitively absent.
func (w *Watcher) fetchManifest(e WatchEntry, sha string) (mf *Manifest, found bool, err error) {
	ownerRepo, cloneURL := parseRepoRef(e.Repo)
	if ownerRepo != "" {
		url := fmt.Sprintf("%s/repos/%s/contents/apk_builder.yaml?ref=%s", GitHubAPIBase, ownerRepo, sha)
		status, body, gerr := ghDo(context.Background(), http.MethodGet, url, w.token(), nil, "")
		if gerr == nil && status == http.StatusOK {
			var doc struct {
				Content string `json:"content"`
			}
			if json.Unmarshal(body, &doc) == nil {
				if raw, derr := base64.StdEncoding.DecodeString(strings.ReplaceAll(doc.Content, "\n", "")); derr == nil {
					return parseManifest(string(raw)), true, nil
				}
			}
		} else if gerr == nil && status == http.StatusNotFound {
			return nil, false, nil
		}
	}
	// Fallback: read it from a scratch clone at the branch head.
	dir, serr := w.scratchSync(e, cloneURL)
	if serr != nil {
		return nil, false, serr
	}
	b, rerr := os.ReadFile(filepath.Join(dir, "apk_builder.yaml"))
	if os.IsNotExist(rerr) {
		return nil, false, nil
	}
	if rerr != nil {
		return nil, false, rerr
	}
	return parseManifest(string(b)), true, nil
}

// commitMessage reads the head commit's message (API first, then
// the scratch clone's log).
func (w *Watcher) commitMessage(e WatchEntry, sha string) string {
	ownerRepo, _ := parseRepoRef(e.Repo)
	if ownerRepo != "" {
		url := fmt.Sprintf("%s/repos/%s/commits/%s", GitHubAPIBase, ownerRepo, sha)
		status, body, err := ghDo(context.Background(), http.MethodGet, url, w.token(), nil, "")
		if err == nil && status == http.StatusOK {
			var doc struct {
				Commit struct {
					Message string `json:"message"`
				} `json:"commit"`
			}
			if json.Unmarshal(body, &doc) == nil {
				return doc.Commit.Message
			}
		}
	}
	_, cloneURL := parseRepoRef(e.Repo)
	if dir, err := w.scratchSync(e, cloneURL); err == nil {
		if out, err := w.gitCapture(dir, "log", "-1", "--format=%B"); err == nil {
			return out
		}
	}
	return ""
}

// postCommitStatus sets a GitHub commit status for a watched
// build (the preferred receipt channel — it lands on the commit,
// never as a commit ON the watched branch). Best effort: no token
// or a non-GitHub repo simply skips it.
func (w *Watcher) postCommitStatus(le *WatchLedgerEntry, state, desc, target string) {
	ownerRepo, _ := parseRepoRef(le.Repo)
	token := w.token()
	if ownerRepo == "" || token == "" || len(le.SHA) < 7 {
		return
	}
	if len(desc) > 140 {
		desc = desc[:140]
	}
	body, _ := json.Marshal(map[string]any{
		"state": state, "description": desc, "target_url": target, "context": "apk-builder",
	})
	url := fmt.Sprintf("%s/repos/%s/statuses/%s", GitHubAPIBase, ownerRepo, le.SHA)
	_, _, _ = ghDo(context.Background(), http.MethodPost, url, token, body, "application/json")
}

// hexSHA256File hashes a file for integrity checks and receipts.
func hexSHA256File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// detectTypeIn mirrors the version peek's project detection.
func detectTypeIn(folder string) string {
	switch {
	case fileExists(filepath.Join(folder, "pubspec.yaml")):
		return "flutter"
	case fileExists(filepath.Join(folder, "go.mod")):
		return "go"
	case isGradleRoot(folder):
		return "gradle"
	}
	return ""
}

// needsPassword reports whether a build with this profile must
// stop for typed passwords: keystore signing without a keyfile.
// Keyfile profiles, self-signing Gradle projects, Go projects
// and deliberately unsigned profiles run unattended.
// profileSigns reports whether a build of this profile is
// signed at all: the Go and Windows routes ship unsigned by
// the owner's standing ruling, and an Unsigned profile opts
// out explicitly. Watched-build receipts record it.
func profileSigns(p Profile) bool {
	return !p.Unsigned && p.Type() != "go" && p.Type() != "flutter-win"
}

func needsPassword(p Profile) bool {
	if p.Unsigned || p.Type() == "go" || p.Type() == "flutter-win" {
		return false
	}
	if p.Type() == "gradle" && p.KeyFilePath == "" && p.KeystorePath == "" {
		return false
	}
	return p.KeyFilePath == ""
}
