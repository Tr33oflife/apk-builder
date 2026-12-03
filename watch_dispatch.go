package main

// Watch evaluation + dispatch (v0.7.0): turning a new head or tag
// on a watched repo into a ledger verdict — skipped, parked
// (NEEDS PASSWORD / NEEDS PROFILE), downloaded, notified, or a
// queued build — and finalizing builds into receipts.

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// evaluate runs one watch entry through its mode's flow.
func (w *Watcher) evaluate(e WatchEntry) {
	_, cloneURL := parseRepoRef(e.Repo)
	if e.bound() && e.RefKind == "tags" {
		w.evaluateTags(e, cloneURL)
		return
	}
	branch := e.Branch
	if branch == "" {
		branch = "main"
	}
	head, err := w.lsRemoteHead(cloneURL, branch)
	if err != nil {
		e.LastError = err.Error()
		e.LastPoll = time.Now().Format(time.RFC3339)
		w.saveEntry(e)
		return
	}
	e.LastPoll = time.Now().Format(time.RFC3339)
	e.LastError = ""
	if !e.Baselined {
		// First sight: baseline. The current head is recorded as
		// seen; only pushes from now on are build requests.
		e.Baselined = true
		e.LastSeenSHA = head
		w.saveEntry(e)
		return
	}
	if head == e.LastSeenSHA {
		w.saveEntry(e)
		return
	}
	if w.ledgerHas(e.ID, head) {
		e.LastSeenSHA = head
		w.saveEntry(e)
		return
	}
	// From here the outcome is ledgered; LastSeen advances no
	// matter the verdict, because the ledger itself is the guard.
	// (One exception, inside evaluateManifest: a manifest READ
	// failure is infrastructure, not a verdict — it rolls
	// LastSeen back so the next poll retries the commit.)
	prevSeen := e.LastSeenSHA
	e.LastSeenSHA = head
	w.saveEntry(e)

	if e.bound() {
		w.evaluateBoundBranch(e, cloneURL, head)
		return
	}
	w.evaluateManifest(e, cloneURL, head, prevSeen)
}

// evaluateManifest is manifest mode at a new head SHA.
func (w *Watcher) evaluateManifest(e WatchEntry, cloneURL, head, prevSeen string) {
	le := w.newLedgerEntry(e, head, head, "git")
	if strings.Contains(w.commitMessage(e, head), "[skip build]") {
		le.transition(LedgerSkipped, "[skip build] in the commit message")
		le.Reason = "[skip build] in the commit message"
		w.ledgerAdd(le)
		return
	}
	mf, found, err := w.fetchManifest(e, head)
	if err != nil {
		// Infrastructure failure — do NOT ledger: roll LastSeen
		// back so the next poll retries this commit, and record
		// the failure on the entry where the owner sees it.
		e.LastSeenSHA = prevSeen
		e.LastError = "reading apk_builder.yaml: " + err.Error()
		w.saveEntry(e)
		return
	}
	if !found {
		le.transition(LedgerSkipped, "no apk_builder.yaml at this commit — a manifest is the build request")
		le.Reason = "no apk_builder.yaml at this commit"
		w.ledgerAdd(le)
		return
	}
	le.Manifest = mf
	if !mf.enabledWanted() {
		le.transition(LedgerSkipped, "manifest enabled: false")
		le.Reason = "the manifest says enabled: false"
		w.ledgerAdd(le)
		return
	}
	// Drop-repo pointers redirect the source.
	if mf.Source != nil && mf.Source.AssetURL != "" {
		le.SourceKind = "asset"
		w.ledgerAdd(le)
		w.dispatchAsset(e, le, mf)
		return
	}
	if mf.Source != nil && mf.Source.Commit != "" {
		le.SourceKind = "commit"
		w.ledgerAdd(le)
		w.dispatchCommitPointer(e, le, mf)
		return
	}
	w.ledgerAdd(le)
	w.dispatchGitBuild(e, le, mf, e.Repo, head, nil)
}

// dispatchGitBuild matches the manifest to a profile and queues
// the build, or parks the ledger entry with the reason.
func (w *Watcher) dispatchGitBuild(e WatchEntry, le *WatchLedgerEntry, mf *Manifest, sourceRepo, sha string, transient *Profile) {
	profile, ok := w.matchProfile(mf, transient)
	if !ok {
		le.transition(LedgerNeedsProfile, "the manifest names profile "+quotedName(mf.Profile)+" — none exists; supply a key, pick a profile, or build unsigned")
		le.Reason = le.Transitions[len(le.Transitions)-1].Note
		w.ledgerUpdate(le)
		w.postCommitStatus(le, "pending", "APK Builder: waiting — the manifest's profile does not exist yet", "")
		return
	}
	le.ProfileID = profile.ID
	le.ProfileName = profile.Name
	le.OutputFolder = profile.OutputFolder
	le.Signed = profileSigns(profile)
	if transient == nil {
		if profile.WatchPaused {
			le.transition(LedgerSkipped, "watching is paused on profile "+profile.Name)
			le.Reason = "profile watch paused"
			w.ledgerUpdate(le)
			return
		}
		if profile.Mode() != SourceGit {
			le.transition(LedgerNeedsProfile, "profile "+profile.Name+" builds a local folder — a watched commit needs a git profile for this repo")
			le.Reason = "matched profile is not a git profile"
			w.ledgerUpdate(le)
			return
		}
		if !sameRepo(profile.RepoURL, sourceRepo) {
			le.transition(LedgerNeedsProfile, "profile "+profile.Name+" points at a different repo than the watched one")
			le.Reason = "matched profile points at another repo"
			w.ledgerUpdate(le)
			return
		}
	}
	if needsPassword(profile) {
		if transient != nil {
			le.Resolved = transient
		}
		le.transition(LedgerNeedsPassword, "profile "+profile.Name+" signs with a keystore and no keyfile — type its password to release this build")
		le.Reason = "waiting for the signing password at the PC"
		w.ledgerUpdate(le)
		w.postCommitStatus(le, "pending", "APK Builder: waiting for the signing password at the PC", "")
		return
	}
	w.startWatchedBuild(e, le, mf, profile, transient, sha, "", "")
}

// matchProfile resolves the profile for a manifest: an explicit
// transient (already resolved) wins; otherwise the manifest's
// profile name, matched case-insensitively against the store.
func (w *Watcher) matchProfile(mf *Manifest, transient *Profile) (Profile, bool) {
	if transient != nil {
		return *transient, true
	}
	name := strings.TrimSpace(mf.Profile)
	if name == "" {
		return Profile{}, false
	}
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	for _, p := range w.store.Profiles {
		if strings.EqualFold(p.Name, name) {
			return p, true
		}
	}
	return Profile{}, false
}

// startWatchedBuild queues the actual build and marks the ledger.
// warmWatchWorkFolder picks the work folder for a watched
// git build (v0.9.22). Until now every watched build cloned
// into a per-entry folder (watch-builds/<ledger id>), so
// every pipeline build paid the full cold cost — fresh
// clone, cold codegen, a Gradle run with nothing up to date
// (the owner's 1303 log: codegen 186s, Gradle 1201s). Now
// the tree persists between builds: when the profile's own
// repo is the watched one, the build uses the profile's own
// work folder — the warm tree local builds use; otherwise
// a per-watch folder (watch-builds/<watch id>) is reused
// across that watch's builds. The stored profile is never
// repointed: callers put the result on their transient copy.
func (w *Watcher) warmWatchWorkFolder(e WatchEntry, profile Profile, repoURL string) string {
	if profile.WorkFolder != "" && profile.Mode() == SourceGit && sameRepo(profile.RepoURL, repoURL) {
		return profile.WorkFolder
	}
	key := e.ID
	if key == "" {
		key = "watch"
	}
	return filepath.Join(w.store.StorageBase(), "watch-builds", key)
}

// healWatchTree wipes a reused watch tree that a previous
// build left dirty, so the source sync clones fresh instead
// of refusing (v0.9.22). Only folders under watch-builds/
// are ever wiped — they are the app's own trees and nothing
// human edits them. A profile's own work folder is never
// wiped: the sync's dirty guard protects it exactly as it
// does for a wizard build.
func (w *Watcher) healWatchTree(dir string) {
	root := filepath.Join(w.store.StorageBase(), "watch-builds")
	if dir == "" || !strings.HasPrefix(dir, root+string(filepath.Separator)) {
		return
	}
	if !dirExists(filepath.Join(dir, ".git")) {
		return
	}
	if out, err := w.gitCapture(dir, "status", "--porcelain"); err == nil && strings.TrimSpace(out) == "" {
		return // clean — keep the warm tree
	}
	_ = os.RemoveAll(dir)
}

func (w *Watcher) startWatchedBuild(e WatchEntry, le *WatchLedgerEntry, mf *Manifest, profile Profile, transient *Profile, sha, storePW, keyPW string) {
	name, code := splitManifestVersion(mf.Version)
	req := BuildRequest{
		Branch:        e.Branch,
		CommitSHA:     sha,
		VersionName:   name,
		VersionCode:   code,
		StorePassword: storePW,
		KeyPassword:   keyPW,
	}
	if req.Branch == "" {
		req.Branch = profile.DefaultBranch
	}
	pub := mf.publishWanted()
	req.PublishOverride = &pub
	if le.SourceKind == "folder" {
		req.Origin = "folder"
	} else {
		req.Origin = "watch"
	}
	if transient != nil {
		req.ProfileOverride = transient
		if _, cloneURL := parseRepoRef(e.Repo); transient.Mode() == SourceGit && !sameRepo(transient.RepoURL, e.Repo) {
			req.SourceRepo = cloneURL
		}
	} else {
		req.ProfileID = profile.ID
	}
	if transient != nil {
		w.healWatchTree(transient.WorkFolder)
	}
	run, err := w.builds.Start(req)
	if err != nil {
		le.transition(LedgerFailed, "queueing the build failed: "+err.Error())
		le.Reason = err.Error()
		w.ledgerUpdate(le)
		w.postCommitStatus(le, "failure", "APK Builder: could not queue the build — "+err.Error(), "")
		return
	}
	le.BuildID = run.ID
	le.transition(LedgerQueued, "build queued")
	w.ledgerUpdate(le)
	w.postCommitStatus(le, "pending", "APK Builder: build queued on the owner's PC", "")
}

// quotedName renders a manifest's profile name for notes.
func quotedName(s string) string {
	if s == "" {
		return "(unnamed)"
	}
	return "‘" + s + "’"
}

// --- Bound mode --------------------------------------------------------

func (w *Watcher) evaluateBoundBranch(e WatchEntry, cloneURL, head string) {
	le := w.newLedgerEntry(e, head, head, "bound")
	le.SHA = head
	w.ledgerAdd(le)
	w.runBoundAction(e, le, e.Branch, head)
}

func (w *Watcher) evaluateTags(e WatchEntry, cloneURL string) {
	tags, err := w.lsRemoteTags(cloneURL)
	if err != nil {
		e.LastError = err.Error()
		e.LastPoll = time.Now().Format(time.RFC3339)
		w.saveEntry(e)
		return
	}
	e.LastPoll = time.Now().Format(time.RFC3339)
	e.LastError = ""
	pattern := e.TagPattern
	if pattern == "" {
		pattern = "*"
	}
	var names []string
	for name := range tags {
		if ok, _ := path.Match(pattern, name); ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if !e.Baselined {
		// Existing tags are the baseline: ledgered as skipped so
		// they can never fire later, and visibly accounted for.
		for _, name := range names {
			le := w.newLedgerEntry(e, name, tags[name], "bound")
			le.transition(LedgerSkipped, "baseline — this tag existed when the watch started")
			le.Reason = "baseline tag"
			w.ledgerAdd(le)
		}
		e.Baselined = true
		w.saveEntry(e)
		return
	}
	w.saveEntry(e)
	for _, name := range names {
		if w.ledgerHas(e.ID, name) {
			continue
		}
		le := w.newLedgerEntry(e, name, tags[name], "bound")
		w.ledgerAdd(le)
		w.runBoundAction(e, le, name, tags[name])
	}
}

// runBoundAction performs a bound entry's action for one ref.
func (w *Watcher) runBoundAction(e WatchEntry, le *WatchLedgerEntry, ref, sha string) {
	switch e.Action {
	case "download":
		dir, err := w.stageMirror(e, ref)
		if err != nil {
			le.transition(LedgerFailed, "staging the source failed: "+err.Error())
			le.Reason = err.Error()
			w.ledgerUpdate(le)
			return
		}
		le.AssetFolder = dir
		le.transition(LedgerDownloaded, "source staged at "+dir)
		w.ledgerUpdate(le)
	case "build":
		profile, ok := w.storeFindProfile(e.ProfileID)
		if !ok {
			le.transition(LedgerNeedsProfile, "the watch names a profile that no longer exists")
			le.Reason = "bound profile missing"
			w.ledgerUpdate(le)
			return
		}
		le.ProfileID = profile.ID
		le.ProfileName = profile.Name
		le.OutputFolder = profile.OutputFolder
		le.Signed = profileSigns(profile)
		le.Manifest = &Manifest{Profile: profile.Name}
		// A bound build compiles the watched repo in a warm,
		// persistent tree via a transient profile (the stored
		// one is never repointed): the profile's own work
		// folder when the repo is its own, else this watch's
		// folder under watch-builds/ (v0.9.22).
		transient := profile
		transient.RepoURL = mustCloneURL(e.Repo)
		transient.WorkFolder = w.warmWatchWorkFolder(e, profile, transient.RepoURL)
		transient.SourceMode = SourceGit
		if needsPassword(profile) {
			le.Resolved = &transient
			le.transition(LedgerNeedsPassword, "profile "+profile.Name+" needs its signing password to release this build")
			le.Reason = "waiting for the signing password at the PC"
			w.ledgerUpdate(le)
			return
		}
		w.startWatchedBuild(e, le, le.Manifest, profile, &transient, sha, "", "")
	default: // notify
		le.transition(LedgerNotified, "new ref on "+e.Repo+": "+ref)
		w.ledgerUpdate(le)
	}
}

func mustCloneURL(repo string) string {
	_, u := parseRepoRef(repo)
	return u
}

func (w *Watcher) storeFindProfile(id string) (Profile, bool) {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	for _, p := range w.store.Profiles {
		if p.ID == id {
			return p, true
		}
	}
	return Profile{}, false
}

// stageMirror keeps a working mirror of a bound repo under the
// watcher's staging: cloned once, then fetched and checked out
// at the requested ref. It is a mirror — the folder is the
// watcher's own, never a sender's tree.
func (w *Watcher) stageMirror(e WatchEntry, ref string) (string, error) {
	_, cloneURL := parseRepoRef(e.Repo)
	dir := filepath.Join(w.store.StorageBase(), "watch-downloads", e.ID)
	if !dirExists(filepath.Join(dir, ".git")) {
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return "", err
		}
		if _, err := w.gitCapture("", "clone", w.authedCloneURL(cloneURL), dir); err != nil {
			return "", err
		}
		// Keep the token out of the mirror's stored origin.
		_, _ = w.gitCapture(dir, "remote", "set-url", "origin", cloneURL)
	}
	if _, err := w.gitCapture(dir, "fetch", w.authedCloneURL(cloneURL), "--tags"); err != nil {
		return "", err
	}
	if _, err := w.gitCapture(dir, "checkout", "-f", ref); err != nil {
		// A branch ref may need its remote-tracking form.
		if _, err2 := w.gitCapture(dir, "checkout", "-f", "origin/"+ref); err2 != nil {
			return "", err
		}
	}
	return dir, nil
}

// --- Drop-repo pointers --------------------------------------------------

// dispatchCommitPointer builds a commit that lives in another
// repo than the drop repo the manifest arrived in.
func (w *Watcher) dispatchCommitPointer(e WatchEntry, le *WatchLedgerEntry, mf *Manifest) {
	src := mf.Source
	le.SHA = src.Commit
	le.Ref = src.Commit
	profile, ok := w.matchProfile(mf, nil)
	if !ok {
		le.transition(LedgerNeedsProfile, "the manifest names profile "+quotedName(mf.Profile)+" — none exists")
		le.Reason = "unknown profile"
		w.ledgerUpdate(le)
		return
	}
	le.ProfileID = profile.ID
	le.ProfileName = profile.Name
	le.OutputFolder = profile.OutputFolder
	le.Signed = profileSigns(profile)
	// Build in a warm, persistent tree when the pointer's
	// repo is not the profile's own — the stored profile is
	// never moved (v0.9.22).
	transient := profile
	transient.RepoURL = mustCloneURL(src.Repo)
	transient.WorkFolder = w.warmWatchWorkFolder(e, profile, transient.RepoURL)
	transient.SourceMode = SourceGit
	useTransient := !sameRepo(profile.RepoURL, src.Repo) || profile.Mode() != SourceGit
	if needsPassword(profile) {
		if useTransient {
			le.Resolved = &transient
		}
		le.transition(LedgerNeedsPassword, "profile "+profile.Name+" needs its signing password to release this build")
		le.Reason = "waiting for the signing password at the PC"
		w.ledgerUpdate(le)
		return
	}
	if useTransient {
		w.startWatchedBuild(e, le, mf, profile, &transient, src.Commit, "", "")
		return
	}
	w.startWatchedBuild(e, le, mf, profile, nil, src.Commit, "", "")
}

// dispatchAsset downloads a release-asset source, verifies it
// against the manifest, extracts it, and builds it as a local
// source whose signing comes from the matched profile.
func (w *Watcher) dispatchAsset(e WatchEntry, le *WatchLedgerEntry, mf *Manifest) {
	src := mf.Source
	dir := filepath.Join(w.store.StorageBase(), "watch-drops", le.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		le.transition(LedgerFailed, "creating the drop folder failed: "+err.Error())
		w.ledgerUpdate(le)
		return
	}
	zipPath := filepath.Join(dir, "source.zip")
	if err := w.downloadAsset(src.AssetURL, zipPath); err != nil {
		le.transition(LedgerFailed, "downloading the source asset failed: "+err.Error())
		le.Reason = err.Error()
		w.ledgerUpdate(le)
		return
	}
	hash, size, err := hexSHA256File(zipPath)
	if err != nil {
		le.transition(LedgerFailed, "reading the downloaded source failed: "+err.Error())
		w.ledgerUpdate(le)
		return
	}
	if src.Size > 0 && size != src.Size {
		le.transition(LedgerFailedIntegrity, fmt.Sprintf("size mismatch — manifest says %d bytes, the download is %d", src.Size, size))
		le.Reason = "integrity check failed (size)"
		w.ledgerUpdate(le)
		return
	}
	if src.SHA256 != "" && !strings.EqualFold(hash, src.SHA256) {
		le.transition(LedgerFailedIntegrity, "sha256 mismatch — manifest says "+src.SHA256+", the download hashes to "+hash)
		le.Reason = "integrity check failed (sha256)"
		w.ledgerUpdate(le)
		return
	}
	extractDir := filepath.Join(dir, "src")
	if err := extractZipSafe(zipPath, extractDir); err != nil {
		le.transition(LedgerFailed, "extracting the source failed: "+err.Error())
		le.Reason = err.Error()
		w.ledgerUpdate(le)
		return
	}
	w.dispatchStagedDrop(e, le, mf, extractDir)
}

// dispatchStagedDrop runs a build drop whose source is
// already extracted on disk: detect the project, build the
// transient local profile from the manifest's named donor,
// and park or start exactly like a git drop. Shared by the
// manifest asset path and the folder-watch drop path
// (v0.9.16).
func (w *Watcher) dispatchStagedDrop(e WatchEntry, le *WatchLedgerEntry, mf *Manifest, extractDir string) {
	root := projectRootOf(extractDir)
	typ := detectTypeIn(root)
	if typ == "" {
		le.transition(LedgerFailed, "the extracted source is not a Flutter, Gradle or Go project")
		le.Reason = "unrecognized project"
		w.ledgerUpdate(le)
		return
	}
	le.AssetFolder = root
	le.AssetType = typ
	profile, matched := w.matchProfile(mf, nil)
	transient := Profile{
		ID:           "watch-" + le.ID,
		Name:         firstNonEmpty(mf.Profile, filepath.Base(root)),
		ProjectType:  typ,
		SourceMode:   SourceLocal,
		LocalFolder:  root,
		OutputFolder: filepath.Join(w.store.StorageBase(), "output", firstNonEmpty(mf.Profile, "watched")),
		ABIs:         []string{"armeabi-v7a", "arm64-v8a"},
	}
	if matched {
		transient.KeystorePath = profile.KeystorePath
		transient.KeyFilePath = profile.KeyFilePath
		transient.KeyAlias = profile.KeyAlias
		transient.ExpectedSigner = profile.ExpectedSigner
		transient.PublishRepo = profile.PublishRepo
		transient.TagPattern = profile.TagPattern
		transient.OutputFolder = profile.OutputFolder
		transient.ABIs = profile.ABIs
		le.ProfileID = profile.ID
		le.ProfileName = profile.Name
	} else {
		transient.Unsigned = true
	}
	le.OutputFolder = transient.OutputFolder
	le.Signed = matched && !transient.Unsigned && typ != "go" && typ != "flutter-win" && (transient.KeyFilePath != "" || transient.KeystorePath != "" || typ == "gradle")
	if !matched {
		le.Resolved = &transient
		le.transition(LedgerNeedsProfile, "the manifest names profile "+quotedName(mf.Profile)+" — none exists; the source is staged and verified, pick a profile, supply a key, or build it unsigned")
		le.Reason = "unknown profile (source staged)"
		w.ledgerUpdate(le)
		return
	}
	if needsPassword(transient) {
		le.Resolved = &transient
		le.transition(LedgerNeedsPassword, "profile "+profile.Name+" needs its signing password to release this build")
		le.Reason = "waiting for the signing password at the PC"
		w.ledgerUpdate(le)
		return
	}
	w.startWatchedBuild(e, le, mf, transient, &transient, "", "", "")
}

// DispatchFolderDrop turns a settled .zip in a watched
// folder into a build drop (v0.9.16): the archive carries
// its own apk_builder.yaml at the project root — the same
// manifest as a git drop. A zip without one is not a drop
// (returns nil, false, and nothing is ledgered). The entry
// rides the ordinary watch ledger, so NEEDS PASSWORD /
// NEEDS PROFILE parking and release work unchanged.
func (w *Watcher) DispatchFolderDrop(fw FolderWatch, zipPath, sha string) (*WatchLedgerEntry, bool) {
	e := WatchEntry{ID: fw.ID, Repo: "folder:" + fw.Name, Mode: "manifest"}
	le := w.newLedgerEntry(e, filepath.Base(zipPath), sha, "folder")
	dir := filepath.Join(w.store.StorageBase(), "watch-drops", le.ID)
	extractDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		le.transition(LedgerFailed, "creating the drop folder failed: "+err.Error())
		w.ledgerAdd(le)
		return le, true
	}
	if err := extractZipSafe(zipPath, extractDir); err != nil {
		le.transition(LedgerFailed, "extracting the dropped zip failed: "+err.Error())
		le.Reason = err.Error()
		w.ledgerAdd(le)
		return le, true
	}
	root := projectRootOf(extractDir)
	b, err := os.ReadFile(filepath.Join(root, "apk_builder.yaml"))
	if err != nil {
		b, err = os.ReadFile(filepath.Join(extractDir, "apk_builder.yaml"))
	}
	if err != nil {
		// No manifest — not a build drop. Clean the staging
		// and leave no ledger trace.
		_ = os.RemoveAll(dir)
		return nil, false
	}
	mf := parseManifest(string(b))
	le.Manifest = mf
	w.ledgerAdd(le)
	if !mf.enabledWanted() {
		le.transition(LedgerSkipped, "manifest enabled: false")
		le.Reason = "the manifest says enabled: false"
		w.ledgerUpdate(le)
		return le, true
	}
	w.dispatchStagedDrop(e, le, mf, extractDir)
	return le, true
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// projectRootOf unwraps a single top-level folder inside an
// extracted zip (the usual shape of a source archive).
func projectRootOf(dir string) string {
	if detectTypeIn(dir) != "" {
		return dir
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return dir
	}
	inner := filepath.Join(dir, entries[0].Name())
	if detectTypeIn(inner) != "" {
		return inner
	}
	return dir
}

// downloadAsset fetches a source asset (release assets take up
// to 2 GB and uploading them bills nothing). A stored token is
// sent for GitHub hosts so private release assets work.
func (w *Watcher) downloadAsset(url, dest string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if strings.Contains(url, "github") {
		if tok := w.token(); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		req.Header.Set("Accept", "application/octet-stream")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d from the asset URL", resp.StatusCode)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, io.LimitReader(resp.Body, 3<<30))
	return err
}

// extractZipSafe extracts a zip with the same slip guard the
// source intake uses.
func extractZipSafe(zipPath, dir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	var total uint64
	for _, f := range zr.File {
		target, err := safeJoin(dir, f.Name)
		if err != nil {
			return fmt.Errorf("the zip contains an unsafe path: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			_ = os.MkdirAll(target, 0o755)
			continue
		}
		total += f.UncompressedSize64
		if total > 3<<30 {
			return fmt.Errorf("the unzipped project is larger than 3 GB")
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.Create(target)
		if err != nil {
			rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, rc)
		out.Close()
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
		// Preserve the stored file mode — above all the
		// executable bit on gradlew / build scripts, which a
		// plain create would silently drop.
		if perm := f.Mode().Perm(); perm != 0 {
			_ = os.Chmod(target, perm)
		}
		// Zips made by tools that store no Unix modes at all
		// (a Windows-made zip, several zip libraries) would
		// still leave gradlew and shell scripts unusable on
		// POSIX: force the bit on the names that must run.
		if base := filepath.Base(target); base == "gradlew" || strings.HasSuffix(base, ".sh") {
			_ = os.Chmod(target, 0o755)
		}
	}
	return nil
}

// --- Finalization + receipts ---------------------------------------------

func (w *Watcher) finalizePending() {
	w.store.mu.Lock()
	var pending []WatchLedgerEntry
	for _, le := range w.store.Ledger {
		if le.State == LedgerQueued && le.BuildID != "" {
			pending = append(pending, le)
		}
	}
	history := make(map[string]BuildRecord, len(w.store.History))
	for _, rec := range w.store.History {
		history[rec.ID] = rec
	}
	w.store.mu.Unlock()
	for i := range pending {
		le := pending[i]
		rec, ok := history[le.BuildID]
		if !ok || rec.Status == BuildRunning {
			continue
		}
		w.finalize(&le, rec)
	}
}

func (w *Watcher) finalize(le *WatchLedgerEntry, rec BuildRecord) {
	signed := le.Signed
	receipt := &WatchReceipt{
		BuildID: rec.ID, Commit: le.SHA, Profile: le.ProfileName,
		Signed: signed, Status: rec.Status, Published: rec.Published, Error: rec.Error,
	}
	for _, apk := range rec.APKs {
		receipt.APKs = append(receipt.APKs, ReceiptAPK{Name: apk.File, SHA256: apk.SHA256})
	}
	le.Receipt = receipt
	if rec.Status == BuildSucceeded {
		le.transition(LedgerSucceeded, "build succeeded")
	} else {
		le.transition(LedgerFailed, "build "+rec.Status+": "+rec.Error)
		le.Reason = rec.Error
	}
	if le.OutputFolder != "" {
		if file, err := writeReceiptFile(le, receipt); err == nil {
			receipt.File = file
		}
	}
	w.ledgerUpdate(le)
	if rec.Status == BuildSucceeded {
		desc := "APK Builder: build succeeded"
		if rec.Published != "" {
			desc += " and published"
		}
		w.postCommitStatus(le, "success", desc, rec.Published)
	} else {
		w.postCommitStatus(le, "failure", "APK Builder: build "+rec.Status, "")
	}
}

// writeReceiptFile renders the apk_received.yaml record beside
// the build's outputs — a local file, never a commit on the
// watched branch.
func writeReceiptFile(le *WatchLedgerEntry, r *WatchReceipt) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# APK Builder receipt — written by the builder, never committed to the watched branch\n")
	fmt.Fprintf(&b, "build_id: %s\ncommit: %s\nrepo: %s\nprofile: %s\nsigned: %v\nstatus: %s\n", r.BuildID, r.Commit, le.Repo, r.Profile, r.Signed, r.Status)
	b.WriteString("transitions:\n")
	for _, t := range le.Transitions {
		fmt.Fprintf(&b, "  - state: %s\n    at: %s\n", t.State, t.At)
		if t.Note != "" {
			fmt.Fprintf(&b, "    note: %q\n", t.Note)
		}
	}
	if len(r.APKs) > 0 {
		b.WriteString("apks:\n")
		for _, a := range r.APKs {
			fmt.Fprintf(&b, "  - file: %s\n    sha256: %s\n", a.Name, a.SHA256)
		}
	}
	if r.Published != "" {
		fmt.Fprintf(&b, "published: %s\n", r.Published)
	}
	if r.Error != "" {
		fmt.Fprintf(&b, "error: %q\n", r.Error)
	}
	if err := os.MkdirAll(le.OutputFolder, 0o755); err != nil {
		return "", err
	}
	name := "apk_received-" + le.ID[:8] + ".yaml"
	p := filepath.Join(le.OutputFolder, name)
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	return p, nil
}

// pruneRetention enforces Settings.WatchRetention over staged
// drop sources (the watcher's own folders only — sender files
// are never deleted).
func (w *Watcher) pruneRetention() {
	keep := w.store.Settings.WatchRetention
	if keep <= 0 {
		return
	}
	base := filepath.Join(w.store.StorageBase(), "watch-drops")
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	type dirInfo struct {
		name string
		mod  time.Time
	}
	var dirs []dirInfo
	for _, e := range entries {
		if e.IsDir() {
			if info, err := e.Info(); err == nil {
				dirs = append(dirs, dirInfo{e.Name(), info.ModTime()})
			}
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mod.After(dirs[j].mod) })
	for _, d := range dirs[min(keep, len(dirs)):] {
		_ = os.RemoveAll(filepath.Join(base, d.name))
	}
}

// --- Owner actions on parked entries ---------------------------------

// entryFor reconstructs the watch entry context for a ledger
// entry (the live registration when it still exists).
func (w *Watcher) entryFor(le *WatchLedgerEntry) WatchEntry {
	for _, e := range w.entriesSnapshot() {
		if e.ID == le.WatchID {
			return e
		}
	}
	return WatchEntry{ID: le.WatchID, Repo: le.Repo, Branch: le.Branch, Mode: "manifest"}
}

// Release dispatches a NEEDS PASSWORD entry with the typed
// passwords. They go straight into the build request — memory
// only, never stored, exactly like a wizard build.
func (w *Watcher) Release(ledgerID, storePW, keyPW string) error {
	le := w.ledgerGet(ledgerID)
	if le == nil {
		return fmt.Errorf("that watch entry is gone")
	}
	if le.State != LedgerNeedsPassword {
		return fmt.Errorf("that entry is not waiting for a password (it is %s)", le.State)
	}
	e := w.entryFor(le)
	mf := le.Manifest
	var profile Profile
	var transient *Profile
	if le.Resolved != nil {
		transient = le.Resolved
		profile = *transient
	} else {
		p, ok := w.storeFindProfile(le.ProfileID)
		if !ok {
			return fmt.Errorf("the profile for this build no longer exists")
		}
		profile = p
	}
	if mf == nil {
		mf = &Manifest{Profile: profile.Name}
	}
	w.startWatchedBuild(e, le, mf, profile, transient, le.SHA, storePW, keyPW)
	if le.State == LedgerFailed {
		return fmt.Errorf("%s", le.Reason)
	}
	return nil
}

// ResolveProfile settles a NEEDS PROFILE entry: use an existing
// profile, supply signing key files, or build unsigned.
func (w *Watcher) ResolveProfile(ledgerID, mode, profileID, keystorePath, keyfilePath, keyAlias string) error {
	le := w.ledgerGet(ledgerID)
	if le == nil {
		return fmt.Errorf("that watch entry is gone")
	}
	if le.State != LedgerNeedsProfile {
		return fmt.Errorf("that entry is not waiting for a profile decision (it is %s)", le.State)
	}
	e := w.entryFor(le)
	mf := le.Manifest
	if mf == nil {
		mf = &Manifest{}
	}
	switch mode {
	case "existing":
		p, ok := w.storeFindProfile(profileID)
		if !ok {
			return fmt.Errorf("that profile no longer exists")
		}
		mf.Profile = p.Name
		le.Manifest = mf
		switch le.SourceKind {
		case "asset", "folder":
			return w.dispatchAssetResolved(e, le, mf, &p, false)
		case "commit":
			w.dispatchCommitPointer(e, le, mf)
		default:
			w.dispatchGitBuild(e, le, mf, e.Repo, le.SHA, nil)
		}
		if le.State == LedgerFailed {
			return fmt.Errorf("%s", le.Reason)
		}
		return nil
	case "unsigned", "key":
		unsigned := mode == "unsigned"
		return w.dispatchWithTransient(e, le, mf, unsigned, keystorePath, keyfilePath, keyAlias)
	default:
		return fmt.Errorf("unknown resolution mode %q", mode)
	}
}

// dispatchWithTransient builds the transient profile for the
// unsigned / supply-a-key resolutions, per source kind.
func (w *Watcher) dispatchWithTransient(e WatchEntry, le *WatchLedgerEntry, mf *Manifest, unsigned bool, keystorePath, keyfilePath, keyAlias string) error {
	name := firstNonEmpty(mf.Profile, "Watched")
	switch le.SourceKind {
	case "asset", "folder":
		donor := &Profile{KeystorePath: keystorePath, KeyFilePath: keyfilePath, KeyAlias: keyAlias}
		if unsigned {
			donor = nil
		}
		return w.dispatchAssetResolved(e, le, mf, donor, unsigned)
	case "commit", "git":
		repo := e.Repo
		sha := le.SHA
		branch := e.Branch
		if le.SourceKind == "commit" && mf.Source != nil {
			repo = mf.Source.Repo
			sha = mf.Source.Commit
		}
		typ := ""
		if dir, err := w.scratchSync(e, mustCloneURL(repo)); err == nil {
			typ = detectTypeIn(dir)
		}
		if typ == "" {
			typ = "flutter"
		}
		transient := &Profile{
			ID:            "watch-" + le.ID,
			Name:          name,
			ProjectType:   typ,
			SourceMode:    SourceGit,
			RepoURL:       mustCloneURL(repo),
			DefaultBranch: branch,
			WorkFolder:    w.warmWatchWorkFolder(e, Profile{}, mustCloneURL(repo)),
			OutputFolder:  filepath.Join(w.store.StorageBase(), "output", name),
			ABIs:          []string{"armeabi-v7a", "arm64-v8a"},
			Unsigned:      unsigned,
			KeystorePath:  keystorePath,
			KeyFilePath:   keyfilePath,
			KeyAlias:      keyAlias,
		}
		if branch == "" {
			transient.DefaultBranch = "main"
		}
		le.ProfileName = name
		le.OutputFolder = transient.OutputFolder
		le.Signed = !unsigned && typ != "go"
		if needsPassword(*transient) {
			le.Resolved = transient
			le.transition(LedgerNeedsPassword, "the supplied keystore needs its password to release this build")
			le.Reason = "waiting for the signing password at the PC"
			w.ledgerUpdate(le)
			return nil
		}
		w.startWatchedBuild(e, le, mf, *transient, transient, sha, "", "")
		if le.State == LedgerFailed {
			return fmt.Errorf("%s", le.Reason)
		}
		return nil
	}
	return fmt.Errorf("this entry's source kind (%s) cannot be resolved this way", le.SourceKind)
}

// dispatchAssetResolved (re)builds the staged-asset transient
// profile with a signing donor (or unsigned) and dispatches it.
func (w *Watcher) dispatchAssetResolved(e WatchEntry, le *WatchLedgerEntry, mf *Manifest, donor *Profile, unsigned bool) error {
	if le.AssetFolder == "" {
		return fmt.Errorf("the staged source for this entry is gone")
	}
	typ := le.AssetType
	if typ == "" {
		typ = detectTypeIn(le.AssetFolder)
	}
	transient := &Profile{
		ID:           "watch-" + le.ID,
		Name:         firstNonEmpty(mf.Profile, "Watched"),
		ProjectType:  typ,
		SourceMode:   SourceLocal,
		LocalFolder:  le.AssetFolder,
		OutputFolder: filepath.Join(w.store.StorageBase(), "output", firstNonEmpty(mf.Profile, "watched")),
		ABIs:         []string{"armeabi-v7a", "arm64-v8a"},
		Unsigned:     unsigned,
	}
	if donor != nil {
		transient.KeystorePath = donor.KeystorePath
		transient.KeyFilePath = donor.KeyFilePath
		transient.KeyAlias = donor.KeyAlias
		transient.ExpectedSigner = donor.ExpectedSigner
		transient.PublishRepo = donor.PublishRepo
		transient.TagPattern = donor.TagPattern
		if donor.OutputFolder != "" {
			transient.OutputFolder = donor.OutputFolder
		}
		if len(donor.ABIs) > 0 {
			transient.ABIs = donor.ABIs
		}
		le.ProfileID = donor.ID
		le.ProfileName = donor.Name
	}
	le.OutputFolder = transient.OutputFolder
	le.Signed = !unsigned && typ != "go" && (transient.KeyFilePath != "" || transient.KeystorePath != "")
	if needsPassword(*transient) {
		le.Resolved = transient
		le.transition(LedgerNeedsPassword, "the chosen signing needs a password to release this build")
		le.Reason = "waiting for the signing password at the PC"
		w.ledgerUpdate(le)
		return nil
	}
	w.startWatchedBuild(e, le, mf, *transient, transient, "", "", "")
	if le.State == LedgerFailed {
		return fmt.Errorf("%s", le.Reason)
	}
	return nil
}

// Dismiss parks a stalled entry away (the SHA stays ledgered —
// dismissing never re-arms a commit).
func (w *Watcher) Dismiss(ledgerID string) error {
	le := w.ledgerGet(ledgerID)
	if le == nil {
		return fmt.Errorf("that watch entry is gone")
	}
	if le.State != LedgerNeedsPassword && le.State != LedgerNeedsProfile {
		return fmt.Errorf("only a parked entry can be dismissed (it is %s)", le.State)
	}
	le.transition(LedgerDismissed, "dismissed by the owner — this commit will not be built")
	w.ledgerUpdate(le)
	return nil
}

// seedPlezyWatch installs the canonical bound watch (upstream
// plezy release tags → notify + stage for sync, never auto-build)
// DISABLED, once. Deleting it sticks (settings flag).
func seedPlezyWatch(store *Store) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.Settings.PlezyWatchSeeded {
		return
	}
	store.Settings.PlezyWatchSeeded = true
	store.Watches = append(store.Watches, WatchEntry{
		ID: NewID(), Repo: "edde746/plezy", Mode: "bound", RefKind: "tags",
		TagPattern: "v*", Action: "download", Enabled: false,
	})
	_ = writeJSONAtomic(filepath.Join(store.dir, "watches.json"), store.Watches)
	_ = writeJSONAtomic(filepath.Join(store.dir, "settings.json"), store.Settings)
}
