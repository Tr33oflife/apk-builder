package main

// Account watch (v1.1.0): watch the owner's whole GitHub account,
// not just individual repos. While enabled, the app lists the
// account's repositories on a slow cycle; any repo that is not
// already watched and carries apk_builder.yaml at the root of
// its default branch becomes a DISCOVERY — offered in the Home
// inbox and on the Watches screen with Watch it / Build now /
// Ignore. With "watch automatically" on, a discovery becomes a
// manifest watch the moment it is found; the watch baselines on
// first sight like any other, so nothing builds until the next
// push. The manifest stays the build request — a repo without
// one is never offered, and an ignored repo is never offered
// again.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Discovery states.
const (
	DiscoveryPending = "pending"
	DiscoveryWatched = "watched"
	DiscoveryIgnored = "ignored"
)

// Discovery is one repo found carrying a manifest.
type Discovery struct {
	Repo    string `json:"repo"`
	Branch  string `json:"branch"` // default branch at discovery time
	Profile string `json:"profile,omitempty"`
	FoundAt string `json:"foundAt"`
	State   string `json:"state"` // pending | watched | ignored
}

// AccountWatchState is the account watcher's bookkeeping
// (account-watch.json): what was probed (so unchanged repos
// cost no API calls) and what was found.
type AccountWatchState struct {
	Probed      map[string]string `json:"probed"` // repo -> pushed_at at last probe
	Discoveries []Discovery       `json:"discoveries"`
	LastRun     string            `json:"lastRun,omitempty"`
	LastError   string            `json:"lastError,omitempty"`
}

func (st *AccountWatchState) discoveryFor(repo string) *Discovery {
	for i := range st.Discoveries {
		if strings.EqualFold(st.Discoveries[i].Repo, repo) {
			return &st.Discoveries[i]
		}
	}
	return nil
}

// SaveAccountWatch persists the account-watch bookkeeping.
func (s *Store) SaveAccountWatch() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeJSONAtomic(s.dir+"/account-watch.json", s.AccountWatch)
}

// setDiscoveryState records a state change for one repo's
// discovery (created pending when missing).
func (s *Store) setDiscoveryState(repo, branch, profile, state string) {
	s.mu.Lock()
	d := s.AccountWatch.discoveryFor(repo)
	if d == nil {
		s.AccountWatch.Discoveries = append([]Discovery{{
			Repo: repo, Branch: branch, Profile: profile,
			FoundAt: time.Now().Format(time.RFC3339), State: state,
		}}, s.AccountWatch.Discoveries...)
	} else {
		d.State = state
		if branch != "" {
			d.Branch = branch
		}
		if profile != "" {
			d.Profile = profile
		}
	}
	s.mu.Unlock()
	_ = s.SaveAccountWatch()
}

// addManifestWatch returns the watch covering a repo, creating
// an enabled manifest watch when none exists. created reports
// whether a new entry was added.
func (s *Store) addManifestWatch(repo, branch string) (WatchEntry, bool) {
	if branch == "" {
		branch = "main"
	}
	s.mu.Lock()
	for _, e := range s.Watches {
		if sameRepo(e.Repo, repo) {
			s.mu.Unlock()
			return e, false
		}
	}
	e := WatchEntry{ID: NewID(), Repo: repo, Branch: branch, Mode: "manifest", Enabled: true}
	s.Watches = append(s.Watches, e)
	s.mu.Unlock()
	_ = s.SaveWatches()
	return e, true
}

// --- Discovery poller --------------------------------------------------

const discoverInterval = 5 * time.Minute
const discoverProbeCap = 25 // probes per cycle; the rest wait for the next

// maybeDiscover runs one discovery cycle when the account watch
// is enabled, a token exists, and the interval has elapsed.
// Called from the watcher's Tick; network work happens outside
// the store lock.
func (w *Watcher) maybeDiscover() {
	if time.Since(w.lastDiscover) < discoverInterval {
		return
	}
	w.store.mu.Lock()
	enabled := w.store.Settings.AccountWatchEnabled
	w.store.mu.Unlock()
	if !enabled || w.token() == "" {
		return
	}
	w.lastDiscover = time.Now()
	w.runDiscovery()
}

// KickDiscovery makes the next Tick run a cycle immediately
// (the owner just turned the account watch on).
func (w *Watcher) KickDiscovery() {
	w.mu.Lock()
	w.lastDiscover = time.Time{}
	w.mu.Unlock()
}

// probeManifest asks GitHub whether ownerRepo carries
// apk_builder.yaml at the given ref. found=false with err=nil
// means definitively absent.
func (w *Watcher) probeManifest(ctx context.Context, ownerRepo, ref string) (mf *Manifest, found bool, err error) {
	u := fmt.Sprintf("%s/repos/%s/contents/apk_builder.yaml?ref=%s", GitHubAPIBase, ownerRepo, url.QueryEscape(ref))
	status, body, gerr := ghDo(ctx, http.MethodGet, u, w.token(), nil, "")
	if gerr != nil {
		return nil, false, gerr
	}
	switch status {
	case http.StatusOK:
		var doc struct {
			Content string `json:"content"`
		}
		if json.Unmarshal(body, &doc) != nil {
			return nil, false, fmt.Errorf("reading GitHub's answer for %s", ownerRepo)
		}
		raw, derr := base64.StdEncoding.DecodeString(strings.ReplaceAll(doc.Content, "\n", ""))
		if derr != nil {
			return nil, false, fmt.Errorf("decoding the manifest of %s", ownerRepo)
		}
		return parseManifest(string(raw)), true, nil
	case http.StatusNotFound:
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("GitHub answered %d for %s", status, ownerRepo)
}

// runDiscovery is one account-watch cycle: list the account's
// repos, probe the new/changed unwatched ones for a manifest,
// and record what turns up.
func (w *Watcher) runDiscovery() {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	repos, err := listGitHubRepos(ctx, w.token())
	if err != nil {
		w.store.mu.Lock()
		w.store.AccountWatch.LastRun = time.Now().Format(time.RFC3339)
		w.store.AccountWatch.LastError = err.Error()
		w.store.mu.Unlock()
		_ = w.store.SaveAccountWatch()
		return
	}
	// Snapshot the coverage + probe bookkeeping.
	w.store.mu.Lock()
	auto := w.store.Settings.AccountWatchAuto
	probed := map[string]string{}
	for k, v := range w.store.AccountWatch.Probed {
		probed[k] = v
	}
	known := map[string]bool{}
	for _, d := range w.store.AccountWatch.Discoveries {
		known[strings.ToLower(d.Repo)] = true
	}
	w.store.mu.Unlock()
	covered := func(repo string) bool {
		for _, e := range w.entriesSnapshot() {
			if sameRepo(e.Repo, repo) {
				return true
			}
		}
		return false
	}

	probes := 0
	var found []Discovery
	for _, r := range repos {
		if r.FullName == "" || covered(r.FullName) || known[strings.ToLower(r.FullName)] {
			continue
		}
		if r.PushedAt != "" && probed[r.FullName] == r.PushedAt {
			continue // unchanged since its last probe
		}
		if probes >= discoverProbeCap {
			break
		}
		probes++
		mf, has, perr := w.probeManifest(ctx, r.FullName, r.DefaultBranch)
		if perr != nil {
			// Infrastructure (rate limit, outage): stop the
			// cycle and say so, rather than half-probing.
			w.store.mu.Lock()
			w.store.AccountWatch.LastRun = time.Now().Format(time.RFC3339)
			w.store.AccountWatch.LastError = perr.Error()
			w.store.mu.Unlock()
			_ = w.store.SaveAccountWatch()
			return
		}
		w.store.mu.Lock()
		if w.store.AccountWatch.Probed == nil {
			w.store.AccountWatch.Probed = map[string]string{}
		}
		w.store.AccountWatch.Probed[r.FullName] = r.PushedAt
		w.store.mu.Unlock()
		if has {
			d := Discovery{Repo: r.FullName, Branch: r.DefaultBranch, FoundAt: time.Now().Format(time.RFC3339), State: DiscoveryPending}
			if mf != nil {
				d.Profile = mf.Profile
			}
			found = append(found, d)
		}
	}
	w.store.mu.Lock()
	w.store.AccountWatch.LastRun = time.Now().Format(time.RFC3339)
	w.store.AccountWatch.LastError = ""
	w.store.mu.Unlock()
	_ = w.store.SaveAccountWatch()

	for _, d := range found {
		if auto {
			if _, created := w.store.addManifestWatch(d.Repo, d.Branch); created {
				w.store.setDiscoveryState(d.Repo, d.Branch, d.Profile, DiscoveryWatched)
				if w.notifyFn != nil {
					w.notifyFn("Now watching "+d.Repo, "It carries an APK Builder manifest — pushes will build it.")
				}
				continue
			}
		}
		w.store.setDiscoveryState(d.Repo, d.Branch, d.Profile, DiscoveryPending)
		if w.notifyFn != nil {
			w.notifyFn("New buildable project found", d.Repo+" carries an APK Builder manifest — watch it or build it from the Watches screen.")
		}
	}
}

// BuildNow dispatches a one-off manifest build of a watch's
// current branch head (the discovery "Build now" action). The
// entry is baselined at that head first, so the poller treats
// later pushes — and only later pushes — as new.
func (w *Watcher) BuildNow(e WatchEntry) {
	_, cloneURL := parseRepoRef(e.Repo)
	branch := e.Branch
	if branch == "" {
		branch = "main"
	}
	head, err := w.lsRemoteHead(cloneURL, branch)
	if err != nil {
		e.LastError = "build now: " + err.Error()
		w.saveEntry(e)
		return
	}
	e.Baselined = true
	e.LastSeenSHA = head
	e.LastError = ""
	w.saveEntry(e)
	if w.ledgerHas(e.ID, head) {
		return
	}
	w.evaluateManifest(e, cloneURL, head, "")
}

// --- Handlers ------------------------------------------------------------

func (s *Server) discoveriesPayload() map[string]any {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	disc := s.store.AccountWatch.Discoveries
	if disc == nil {
		disc = []Discovery{}
	}
	return map[string]any{
		"enabled":     s.store.Settings.AccountWatchEnabled,
		"auto":        s.store.Settings.AccountWatchAuto,
		"lastRun":     s.store.AccountWatch.LastRun,
		"lastError":   s.store.AccountWatch.LastError,
		"discoveries": disc,
	}
}

func (s *Server) handleGetDiscoveries(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.discoveriesPayload())
}

func (s *Server) handleDiscoverySettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled bool `json:"enabled"`
		Auto    bool `json:"auto"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	s.store.mu.Lock()
	was := s.store.Settings.AccountWatchEnabled
	s.store.Settings.AccountWatchEnabled = body.Enabled
	s.store.Settings.AccountWatchAuto = body.Auto
	s.store.mu.Unlock()
	if err := s.store.SaveSettings(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if body.Enabled && !was && s.watcher != nil {
		s.watcher.KickDiscovery()
		go s.watcher.Tick()
	}
	writeJSON(w, http.StatusOK, s.discoveriesPayload())
}

func (s *Server) handleDiscoveryAct(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo   string `json:"repo"`
		Action string `json:"action"` // watch | build | ignore
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	body.Repo = strings.TrimSpace(body.Repo)
	s.store.mu.Lock()
	d := s.store.AccountWatch.discoveryFor(body.Repo)
	var branch, profile string
	if d != nil {
		branch, profile = d.Branch, d.Profile
	}
	s.store.mu.Unlock()
	if d == nil {
		writeErr(w, http.StatusNotFound, "That discovery is gone.")
		return
	}
	switch body.Action {
	case "ignore":
		s.store.setDiscoveryState(body.Repo, branch, profile, DiscoveryIgnored)
	case "watch", "build":
		entry, _ := s.store.addManifestWatch(body.Repo, branch)
		s.store.setDiscoveryState(body.Repo, branch, profile, DiscoveryWatched)
		if body.Action == "build" {
			if s.watcher == nil {
				writeErr(w, http.StatusInternalServerError, "The watcher is not running.")
				return
			}
			go s.watcher.BuildNow(entry)
		}
	default:
		writeErr(w, http.StatusBadRequest, "Unknown discovery action.")
		return
	}
	writeJSON(w, http.StatusOK, s.discoveriesPayload())
}
