package main

import (
	"archive/zip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// --- Manifest + repo-ref units -------------------------------------

func TestParseManifestV070(t *testing.T) {
	m := parseManifest("# a request\nprofile: TavV\nversion: 2.27.0+249\npublish: false\nenabled: true\nsource:\n  sha256: ABC123\n  size: 12345\n  repo: Tr33oflife/plezy-fork\n  commit: deadbeef\n")
	if m.Profile != "TavV" || m.Version != "2.27.0+249" {
		t.Fatalf("manifest = %+v", m)
	}
	if m.Publish == nil || *m.Publish || !m.enabledWanted() || m.publishWanted() {
		t.Errorf("publish/enabled parsing wrong: %+v", m)
	}
	if m.Source == nil || m.Source.SHA256 != "abc123" || m.Source.Size != 12345 || m.Source.Commit != "deadbeef" {
		t.Errorf("source block = %+v", m.Source)
	}
	name, code := splitManifestVersion("2.27.0+249")
	if name != "2.27.0" || code != 249 {
		t.Errorf("split = %q/%d", name, code)
	}
	if n, c := splitManifestVersion("1.0.0"); n != "1.0.0" || c != 0 {
		t.Errorf("bare split = %q/%d", n, c)
	}
	min := parseManifest("profile: X\n")
	if !min.publishWanted() || !min.enabledWanted() {
		t.Errorf("absent publish/enabled must default to true (the push is the request)")
	}
}

func TestParseRepoRefV070(t *testing.T) {
	cases := []struct{ in, owner, clone string }{
		{"Tr33oflife/plezy-fork", "Tr33oflife/plezy-fork", "https://github.com/Tr33oflife/plezy-fork.git"},
		{"https://github.com/edde746/plezy.git", "edde746/plezy", "https://github.com/edde746/plezy.git"},
		{"/tmp/x/remote.git", "", "/tmp/x/remote.git"},
		{"/tmp/x/remote", "", "/tmp/x/remote"},
		{"https://example.com/a/b.git", "", "https://example.com/a/b.git"},
	}
	for _, c := range cases {
		o, u := parseRepoRef(c.in)
		if o != c.owner || u != c.clone {
			t.Errorf("parseRepoRef(%q) = (%q, %q), want (%q, %q)", c.in, o, u, c.owner, c.clone)
		}
	}
	if !sameRepo("Tr33oflife/plezy-fork", "https://github.com/Tr33oflife/plezy-fork.git") {
		t.Error("sameRepo must match owner/repo against its URL")
	}
}

func TestNeedsPasswordV070(t *testing.T) {
	if needsPassword(Profile{ProjectType: "gradle"}) {
		t.Error("self-signing gradle must run unattended")
	}
	if needsPassword(Profile{ProjectType: "gradle", KeyFilePath: "/k.properties"}) {
		t.Error("keyfile gradle must run unattended")
	}
	if !needsPassword(Profile{ProjectType: "gradle", KeystorePath: "/k.jks", KeyAlias: "a"}) {
		t.Error("keystore-without-keyfile gradle must park")
	}
	if needsPassword(Profile{ProjectType: "go", KeystorePath: "/k.jks"}) {
		t.Error("go route never needs passwords")
	}
	if needsPassword(Profile{ProjectType: "flutter", Unsigned: true}) {
		t.Error("unsigned never needs passwords")
	}
}

// --- Fake watched-repo world -----------------------------------------

type watchWorld struct {
	store   *Store
	watcher *Watcher
	mgr     *BuildManager
	src     string // working repo the "sender" pushes from
	remote  string // bare remote the watcher polls
	root    string
	fakeKS  string // the fake keystore path from setupFakeWorld
}

func gitDo(t *testing.T, dir string, args ...string) string {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	cmd := exec.Command(gitPath, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupWatchWorld(t *testing.T) *watchWorld {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stubs are POSIX shell scripts")
	}
	store, fakeProfile := setupFakeWorld(t, "")
	root := t.TempDir()
	store.Settings.StorageBase = filepath.Join(root, "storage")
	src := gradleProject(t, root, false)
	// A versioned app module so manifest version bumps have a target.
	if err := os.WriteFile(filepath.Join(src, "app", "build.gradle"),
		[]byte("android {\n    defaultConfig {\n        versionCode 1\n        versionName \"1.0.0\"\n    }\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitDo(t, src, "init", "-b", "main")
	gitDo(t, src, "add", "-A")
	gitDo(t, src, "-c", "user.email=test@example.invalid", "-c", "user.name=Test", "commit", "-m", "init")
	remote := filepath.Join(root, "remote.git")
	gitDo(t, root, "clone", "--bare", src, remote)
	gitDo(t, src, "remote", "add", "origin", remote)
	return &watchWorld{store: store, mgr: NewBuildManager(store), src: src, remote: remote, root: root, fakeKS: fakeProfile.KeystorePath}
}

func (ww *watchWorld) push(t *testing.T, files map[string]string, msg string) string {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(ww.src, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitDo(t, ww.src, "add", "-A")
	gitDo(t, ww.src, "-c", "user.email=test@example.invalid", "-c", "user.name=Test", "commit", "-m", msg)
	gitDo(t, ww.src, "push", "origin", "main")
	return gitDo(t, ww.src, "rev-parse", "HEAD")
}

func (ww *watchWorld) watcherNew() *Watcher {
	ww.watcher = NewWatcher(ww.store, ww.mgr)
	return ww.watcher
}

func (ww *watchWorld) addWatch(e WatchEntry) WatchEntry {
	e.ID = NewID()
	ww.store.Watches = append(ww.store.Watches, e)
	return e
}

// keyfileProfile registers a gradle git profile signing via a
// keyfile (password-free, runs unattended).
func (ww *watchWorld) keyfileProfile(t *testing.T, name string) Profile {
	t.Helper()
	ksCopy := filepath.Join(ww.root, "fake.jks")
	raw, err := os.ReadFile(ww.fakeKS)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ksCopy, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	kf := filepath.Join(ww.root, "key.properties")
	if err := os.WriteFile(kf, []byte("storePassword=sekrit-store\nkeyPassword=sekrit-key\nkeyAlias=upload\nstoreFile=fake.jks\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := Profile{
		ID: NewID(), Name: name, ProjectType: "gradle", SourceMode: SourceGit,
		RepoURL: ww.remote, DefaultBranch: "main",
		WorkFolder: filepath.Join(ww.root, "wf-"+name), OutputFolder: filepath.Join(ww.root, "out-"+name),
		KeyFilePath: kf,
	}
	ww.store.Profiles = append(ww.store.Profiles, p)
	return p
}

func waitLedgerState(t *testing.T, w *Watcher, watchID, want string) *WatchLedgerEntry {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		w.PollNow() // also finalizes finished builds
		w.store.mu.Lock()
		for _, le := range w.store.Ledger {
			if le.WatchID == watchID && le.State == want {
				cp := le
				w.store.mu.Unlock()
				return &cp
			}
		}
		w.store.mu.Unlock()
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no ledger entry for watch %s reached state %s; ledger: %+v", watchID, want, w.store.Ledger)
	return nil
}

func ledgerOf(w *Watcher, watchID string) []WatchLedgerEntry {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	var out []WatchLedgerEntry
	for _, le := range w.store.Ledger {
		if le.WatchID == watchID {
			out = append(out, le)
		}
	}
	return out
}

// The whole manifest flow: baseline → no-manifest skip → a
// manifest commit builds the matched keyfile profile at the
// pinned SHA with the manifest's version, once ever, and the
// finalize pass writes a receipt.
func TestWatchManifestFlowV070(t *testing.T) {
	ww := setupWatchWorld(t)
	w := ww.watcherNew()
	profile := ww.keyfileProfile(t, "WatchGradle")
	e := ww.addWatch(WatchEntry{Repo: ww.remote, Branch: "main", Mode: "manifest", Enabled: true})

	w.PollNow() // baseline only
	if n := len(ledgerOf(w, e.ID)); n != 0 {
		t.Fatalf("baseline must not ledger, got %d entries", n)
	}
	ww.push(t, map[string]string{"notes.txt": "hello"}, "plain commit")
	w.PollNow()
	entries := ledgerOf(w, e.ID)
	if len(entries) != 1 || entries[0].State != LedgerSkipped {
		t.Fatalf("no-manifest commit must be ledgered skipped, got %+v", entries)
	}
	sha := ww.push(t, map[string]string{"apk_builder.yaml": "profile: WatchGradle\nversion: 1.3.0+6\npublish: false\n"}, "request a build")
	le := waitLedgerState(t, w, e.ID, LedgerSucceeded)
	if le.SHA != sha {
		t.Errorf("built SHA = %s, want the pushed %s", le.SHA, sha)
	}
	if le.Receipt == nil || !le.Receipt.Signed {
		t.Errorf("receipt = %+v, want signed", le.Receipt)
	}
	if le.Receipt != nil && le.Receipt.File == "" {
		t.Error("receipt file must be written beside the outputs")
	}
	// The version override was restored in the clone afterwards.
	wfGradle, err := os.ReadFile(filepath.Join(profile.WorkFolder, "app", "build.gradle"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wfGradle), "versionName \"1.0.0\"") {
		t.Errorf("work tree version file was not restored after the manifest build:\n%s", wfGradle)
	}
	// Once per SHA, ever: more polls change nothing.
	before := len(ledgerOf(w, e.ID))
	w.PollNow()
	w.PollNow()
	if got := len(ledgerOf(w, e.ID)); got != before {
		t.Errorf("ledger grew on re-poll: %d -> %d", before, got)
	}
}

// [skip build] in the commit message wins even with a manifest.
func TestWatchSkipBuildMessageV070(t *testing.T) {
	ww := setupWatchWorld(t)
	w := ww.watcherNew()
	ww.keyfileProfile(t, "WatchGradle")
	e := ww.addWatch(WatchEntry{Repo: ww.remote, Branch: "main", Mode: "manifest", Enabled: true})
	w.PollNow()
	ww.push(t, map[string]string{"apk_builder.yaml": "profile: WatchGradle\n"}, "request [skip build] please")
	w.PollNow()
	entries := ledgerOf(w, e.ID)
	if len(entries) != 1 || entries[0].State != LedgerSkipped {
		t.Fatalf("[skip build] must ledger skipped, got %+v", entries)
	}
}

// A keystore profile parks at NEEDS PASSWORD; Release with the
// passwords queues the very same commit.
func TestWatchNeedsPasswordReleaseV070(t *testing.T) {
	ww := setupWatchWorld(t)
	w := ww.watcherNew()
	p := Profile{
		ID: NewID(), Name: "WatchGradle", ProjectType: "gradle", SourceMode: SourceGit,
		RepoURL: ww.remote, DefaultBranch: "main",
		WorkFolder: filepath.Join(ww.root, "wf-pw"), OutputFolder: filepath.Join(ww.root, "out-pw"),
		KeystorePath: ww.fakeKS, KeyAlias: "fakealias",
	}
	ww.store.Profiles = append(ww.store.Profiles, p)
	e := ww.addWatch(WatchEntry{Repo: ww.remote, Branch: "main", Mode: "manifest", Enabled: true})
	w.PollNow()
	sha := ww.push(t, map[string]string{"apk_builder.yaml": "profile: WatchGradle\npublish: false\n"}, "needs a password")
	le := waitLedgerState(t, w, e.ID, LedgerNeedsPassword)
	if le.SHA != sha {
		t.Fatalf("parked SHA = %s, want %s", le.SHA, sha)
	}
	if err := w.Release(le.ID, "storepw", "keypw"); err != nil {
		t.Fatal(err)
	}
	le = waitLedgerState(t, w, e.ID, LedgerSucceeded)
	if le.Receipt == nil || !le.Receipt.Signed {
		t.Errorf("released build receipt = %+v", le.Receipt)
	}
}

// Unknown profile parks at NEEDS PROFILE; the owner's "build
// unsigned" decision builds the staged repo with a transient
// unsigned profile.
func TestWatchNeedsProfileUnsignedV070(t *testing.T) {
	ww := setupWatchWorld(t)
	w := ww.watcherNew()
	e := ww.addWatch(WatchEntry{Repo: ww.remote, Branch: "main", Mode: "manifest", Enabled: true})
	w.PollNow()
	ww.push(t, map[string]string{"apk_builder.yaml": "profile: Ghost\npublish: false\n"}, "who dis")
	le := waitLedgerState(t, w, e.ID, LedgerNeedsProfile)
	if err := w.ResolveProfile(le.ID, "unsigned", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	le = waitLedgerState(t, w, e.ID, LedgerSucceeded)
	if le.Receipt == nil || le.Receipt.Signed {
		t.Errorf("unsigned build receipt = %+v, want signed=false", le.Receipt)
	}
}

// Bound tags: existing tags baseline as skipped; a new tag
// notifies exactly once.
func TestWatchBoundTagsV070(t *testing.T) {
	ww := setupWatchWorld(t)
	w := ww.watcherNew()
	gitDo(t, ww.src, "tag", "v1.0.0")
	gitDo(t, ww.src, "push", "origin", "--tags")
	e := ww.addWatch(WatchEntry{Repo: ww.remote, Mode: "bound", RefKind: "tags", TagPattern: "v*", Action: "notify", Enabled: true})
	w.PollNow()
	entries := ledgerOf(w, e.ID)
	if len(entries) != 1 || entries[0].State != LedgerSkipped || entries[0].Ref != "v1.0.0" {
		t.Fatalf("baseline tags must ledger skipped, got %+v", entries)
	}
	ww.push(t, map[string]string{"n.txt": "x"}, "another")
	gitDo(t, ww.src, "tag", "v1.1.0")
	gitDo(t, ww.src, "push", "origin", "--tags")
	w.PollNow()
	w.PollNow()
	var notified int
	for _, le := range ledgerOf(w, e.ID) {
		if le.Ref == "v1.1.0" && le.State == LedgerNotified {
			notified++
		}
	}
	if notified != 1 {
		t.Errorf("v1.1.0 notified %d times, want exactly 1; ledger: %+v", notified, ledgerOf(w, e.ID))
	}
}

// Asset drops: a wrong hash fails integrity before anything
// builds; the right one builds with the matched profile's
// signing and lands a receipt.
func TestWatchAssetDropV070(t *testing.T) {
	ww := setupWatchWorld(t)
	w := ww.watcherNew()
	ww.keyfileProfile(t, "AssetGradle")
	// Zip the gradle source tree as the "release asset".
	var buf strings.Builder
	_ = buf
	zipPath := filepath.Join(ww.root, "asset.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	filepath.Walk(ww.src, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || strings.Contains(path, "/.git/") {
			return nil
		}
		rel, _ := filepath.Rel(ww.src, path)
		fh, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		fh.Name = rel
		wr, err := zw.CreateHeader(fh)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, err = wr.Write(raw)
		return err
	})
	zw.Close()
	zf.Close()
	hash, size, err := hexSHA256File(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Write(raw)
	}))
	defer srv.Close()

	e := ww.addWatch(WatchEntry{Repo: ww.remote, Branch: "main", Mode: "manifest", Enabled: true})
	bad := &Manifest{Profile: "AssetGradle", Source: &ManifestSource{AssetURL: srv.URL + "/src.zip", SHA256: strings.Repeat("0", 64), Size: size}}
	leBad := w.newLedgerEntry(e, "dropsha1", "dropsha1", "asset")
	leBad.Manifest = bad
	w.ledgerAdd(leBad)
	w.dispatchAsset(e, leBad, bad)
	if got := w.ledgerGet(leBad.ID); got == nil || got.State != LedgerFailedIntegrity {
		t.Fatalf("wrong hash must fail integrity, got %+v", got)
	}
	good := &Manifest{Profile: "AssetGradle", Source: &ManifestSource{AssetURL: srv.URL + "/src.zip", SHA256: hash, Size: size}}
	pub := false
	good.Publish = &pub
	leGood := w.newLedgerEntry(e, "dropsha2", "dropsha2", "asset")
	leGood.Manifest = good
	w.ledgerAdd(leGood)
	w.dispatchAsset(e, leGood, good)
	le := waitLedgerState(t, w, e.ID, LedgerSucceeded)
	if le.ID != leGood.ID {
		t.Fatalf("the good drop should be the one that succeeded, got %s", le.ID)
	}
	if le.Receipt == nil || !le.Receipt.Signed {
		t.Errorf("asset build receipt = %+v, want signed via the donor profile", le.Receipt)
	}
}

// Commit statuses + API manifest reads go through the token
// channel and never touch the watched branch.
func TestWatchCommitStatusAndAPIManifestV070(t *testing.T) {
	var gotStatus map[string]any
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/statuses/"):
			gotPath = r.URL.Path
			json.NewDecoder(r.Body).Decode(&gotStatus)
			rw.WriteHeader(http.StatusCreated)
			rw.Write([]byte(`{}`))
		case strings.Contains(r.URL.Path, "/contents/apk_builder.yaml"):
			content := base64.StdEncoding.EncodeToString([]byte("profile: TavV\nversion: 2.27.0+249\n"))
			rw.Write([]byte(fmt.Sprintf(`{"content": %q}`, content)))
		default:
			rw.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	old := GitHubAPIBase
	GitHubAPIBase = srv.URL
	defer func() { GitHubAPIBase = old }()

	store, _ := setupFakeWorld(t, "")
	w := NewWatcher(store, NewBuildManager(store))
	w.tokenFn = func() string { return "tok" }
	le := &WatchLedgerEntry{Repo: "owner/repo", SHA: strings.Repeat("a", 40)}
	w.postCommitStatus(le, "success", "APK Builder: build succeeded", "https://example.invalid/release")
	if gotStatus == nil || gotStatus["state"] != "success" || gotStatus["context"] != "apk-builder" {
		t.Errorf("status post = %v at %s", gotStatus, gotPath)
	}
	if !strings.HasSuffix(gotPath, "/repos/owner/repo/statuses/"+strings.Repeat("a", 40)) {
		t.Errorf("status path = %s", gotPath)
	}
	mf, found, err := w.fetchManifest(WatchEntry{Repo: "owner/repo", Branch: "main"}, strings.Repeat("a", 40))
	if err != nil || !found || mf.Profile != "TavV" || mf.Version != "2.27.0+249" {
		t.Errorf("API manifest = %+v found=%v err=%v", mf, found, err)
	}
}

// The plezy seed lands disabled, once, and the UI/routes carry
// the feature.
func TestGitWatchPackV070(t *testing.T) {
	store, _ := setupFakeWorld(t, "")
	seedPlezyWatch(store)
	seedPlezyWatch(store)
	if len(store.Watches) != 1 {
		t.Fatalf("plezy seed must land exactly once, got %d watches", len(store.Watches))
	}
	e := store.Watches[0]
	if e.Repo != "edde746/plezy" || e.Enabled || e.Action != "download" || e.RefKind != "tags" {
		t.Errorf("plezy seed = %+v — want disabled bound tags download", e)
	}
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	mainBytes, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{`id="screen-watches"`, `id="w-ledger"`, `id="w-form"`, `id="nav-watch-badge"`, `id="p-watchpaused"`, `id="s-watch-retention"`} {
		if !strings.Contains(string(htmlBytes), marker) {
			t.Errorf("index.html missing %s", marker)
		}
	}
	for _, marker := range []string{"/api/watches/release", "/api/watches/resolve", "/api/watches/dismiss", "watchRetention", "watchPaused"} {
		if !strings.Contains(string(jsBytes), marker) {
			t.Errorf("app.js missing %s", marker)
		}
	}
	for _, route := range []string{"/api/watches", "/api/watches/poll"} {
		if !strings.Contains(string(mainBytes), route) {
			t.Errorf("main.go routes missing %s", route)
		}
	}
}
