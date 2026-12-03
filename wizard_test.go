package main

// Tests for the v0.1.1 wizard additions: keyfile parsing/resolution,
// keyfile-driven builds, local-source builds, zip ingest safety, and
// the GitHub repo/branch listing.

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseKeyProperties(t *testing.T) {
	kf := ParseKeyProperties("# comment\nstorePassword = s3cret \n\nkeyPassword=k2\nkeyAlias=upload\nstoreFile=../keys/app.jks\nunknownKey=x\n! another comment\n")
	if kf.StorePassword != "s3cret" || kf.KeyPassword != "k2" || kf.KeyAlias != "upload" || kf.StoreFile != "../keys/app.jks" {
		t.Fatalf("parsed wrong: %+v", kf)
	}
}

func TestResolveSigningFromKeyFile(t *testing.T) {
	dir := t.TempDir()
	kfPath := filepath.Join(dir, "key.properties")
	if err := os.WriteFile(kfPath, []byte("storePassword=pw1\nkeyAlias=up\nstoreFile=app.jks\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := ResolveSigning(Profile{KeyFilePath: kfPath}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// Relative storeFile resolves against the keyfile's folder, and a
	// missing keyPassword falls back to the store password.
	want := filepath.Join(dir, "app.jks")
	if creds.KeystorePath != want || creds.KeyAlias != "up" || creds.StorePassword != "pw1" || creds.KeyPassword != "pw1" || !creds.FromKeyFile {
		t.Fatalf("creds wrong: %+v", creds)
	}
}

func TestResolveSigningNeedsPasswordsWithoutKeyfile(t *testing.T) {
	if _, err := ResolveSigning(Profile{KeystorePath: "x.jks", KeyAlias: "a"}, "", ""); err == nil {
		t.Fatal("expected an error when no passwords and no keyfile")
	}
	creds, err := ResolveSigning(Profile{KeystorePath: "x.jks", KeyAlias: "a"}, "s", "k")
	if err != nil || creds.FromKeyFile || creds.KeyAlias != "a" {
		t.Fatalf("typed-password resolution wrong: %+v, %v", creds, err)
	}
}

// startBuild starts a build with explicit passwords and waits.
func startBuild(t *testing.T, store *Store, profileID, storePW, keyPW string) *BuildRecord {
	t.Helper()
	mgr := NewBuildManager(store)
	run, err := mgr.Start(BuildRequest{ProfileID: profileID, StorePassword: storePW, KeyPassword: keyPW})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(120 * time.Second):
		t.Fatal("build timed out")
	}
	if run.Record == nil {
		t.Fatal("build produced no record")
	}
	return run.Record
}

func TestSimulatedBuildLocalSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stubs are POSIX shell scripts")
	}
	store, gitProfile := setupFakeWorld(t, "flutter test")
	// The fixture source tree becomes a local-mode source: no repo,
	// no work folder, no git involvement.
	local := gitProfile
	local.SourceMode = SourceLocal
	local.DefaultBranch = ""               // the wizard's local profiles carry none
	local.LocalFolder = gitProfile.RepoURL // the fixture source tree
	local.RepoURL = ""
	local.WorkFolder = ""
	store.Profiles = []Profile{local}

	record := startBuild(t, store, local.ID, plantedStorePW, plantedKeyPW)
	if record.Status != BuildSucceeded {
		t.Fatalf("status = %s, failed step %q, error %q", record.Status, record.FailedStep, record.Error)
	}
	if !fileExists(filepath.Join(local.OutputFolder, "Fake-1.2.3-1045-armeabi-v7a.apk")) {
		t.Fatal("expected APK in the output folder")
	}
	// No clone may have been created anywhere.
	if dirExists(filepath.Join(filepath.Dir(local.LocalFolder), "work")) {
		t.Fatal("local mode created a clone work folder")
	}
	// Signing files were cleaned out of the owner's own tree.
	if fileExists(filepath.Join(local.LocalFolder, "android", "key.properties")) {
		t.Fatal("key.properties left in the local source tree")
	}
}

func TestSimulatedBuildKeyfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stubs are POSIX shell scripts")
	}
	store, gitProfile := setupFakeWorld(t, "flutter test")
	keysDir := filepath.Join(filepath.Dir(gitProfile.KeystorePath), "keys")
	if err := os.MkdirAll(keysDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The keyfile sits next to a copy of the keystore and names it by
	// a relative storeFile, exactly like a real project's setup.
	ksCopy := filepath.Join(keysDir, "app.jks")
	if err := copyFile(gitProfile.KeystorePath, ksCopy); err != nil {
		t.Fatal(err)
	}
	kfPath := filepath.Join(keysDir, "key.properties")
	content := "storePassword=" + plantedStorePW + "\nkeyPassword=" + plantedKeyPW + "\nkeyAlias=fakealias\nstoreFile=app.jks\n"
	if err := os.WriteFile(kfPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	kfProfile := gitProfile
	kfProfile.KeystorePath = ""
	kfProfile.KeyAlias = ""
	kfProfile.KeyFilePath = kfPath
	store.Profiles = []Profile{kfProfile}

	// No typed passwords at all — the keyfile carries them.
	record := startBuild(t, store, kfProfile.ID, "", "")
	if record.Status != BuildSucceeded {
		t.Fatalf("status = %s, failed step %q, error %q", record.Status, record.FailedStep, record.Error)
	}
	logBytes, err := os.ReadFile(record.LogFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logBytes), plantedStorePW) || strings.Contains(string(logBytes), plantedKeyPW) {
		t.Fatal("log leaked a keyfile password — redaction failed")
	}
}

// --- Ingest ---------------------------------------------------------------

func zipBytes(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSourceZipIngest(t *testing.T) {
	t.Setenv("APKBUILDER_DATA_DIR", t.TempDir())
	srv := &Server{ingest: newIngestState()}
	body := zipBytes(t, map[string]string{
		"myapp/pubspec.yaml":       "name: droppedapp\nversion: 2.0.0+7\n",
		"myapp/scripts/codegen.sh": "echo hi\n",
		"myapp/build/junk.bin":     "junk",
		"myapp/lib/main.dart":      "void main() {}\n",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/source/zip?name=myapp.zip", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	srv.handleSourceZip(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	info := awaitIngestJobT(t, srv)
	if info.Name != "droppedapp" {
		t.Fatalf("project not detected: %+v", info)
	}
	if !info.HasCodegen {
		t.Fatalf("codegen not detected: %+v", info)
	}
	if info.Skipped != 1 {
		t.Fatalf("build/ entry was not reported skipped: %+v", info)
	}
}

func TestSourceZipRejectsSlip(t *testing.T) {
	t.Setenv("APKBUILDER_DATA_DIR", t.TempDir())
	srv := &Server{ingest: newIngestState()}
	body := zipBytes(t, map[string]string{
		"app/pubspec.yaml": "name: x\nversion: 1.0.0+1\n",
		"../evil.txt":      "pwned",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/source/zip?name=x.zip", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	srv.handleSourceZip(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("zip-slip was not rejected: status %d, body %s", rec.Code, rec.Body.String())
	}
}

// --- GitHub listing ---------------------------------------------------------

func TestGitHubListing(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Error("missing bearer token")
		}
		w.Write([]byte(`[{"full_name":"owner/app","private":true,"default_branch":"dev","clone_url":"https://github.com/owner/app.git"},{"full_name":"owner/lib","private":false,"default_branch":"main","clone_url":"https://github.com/owner/lib.git"}]`))
	})
	mux.HandleFunc("/repos/owner/app/branches", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`[{"name":"main"},{"name":"dev"}]`))
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	old := GitHubAPIBase
	GitHubAPIBase = ts.URL
	defer func() { GitHubAPIBase = old }()

	repos, err := listGitHubRepos(context.Background(), "tok")
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 2 || repos[0].FullName != "owner/app" || !repos[0].Private || repos[0].DefaultBranch != "dev" {
		t.Fatalf("repos wrong: %+v", repos)
	}
	branches, err := listGitHubBranches(context.Background(), "tok", "owner/app")
	if err != nil {
		t.Fatal(err)
	}
	if len(branches) != 2 || branches[1] != "dev" {
		t.Fatalf("branches wrong: %v", branches)
	}
	if _, err := listGitHubRepos(context.Background(), ""); err == nil {
		t.Fatal("expected an error with no token")
	}
}

// TestResolveSigningStoreFileFallback: a keyfile whose storeFile
// does not resolve (keyfile and keystore dropped into different
// folders) falls back to the profile's keystore.
func TestResolveSigningStoreFileFallback(t *testing.T) {
	dir := t.TempDir()
	realKS := filepath.Join(dir, "real.jks")
	if err := os.WriteFile(realKS, []byte("ks"), 0o600); err != nil {
		t.Fatal(err)
	}
	kfPath := filepath.Join(dir, "key.properties")
	if err := os.WriteFile(kfPath, []byte("storePassword=pw\nkeyAlias=up\nstoreFile=missing.jks\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := ResolveSigning(Profile{KeyFilePath: kfPath, KeystorePath: realKS}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if creds.KeystorePath != realKS {
		t.Fatalf("fallback failed: %q", creds.KeystorePath)
	}
}

func TestSourcesRootOutsideDataDir(t *testing.T) {
	root := defaultSourcesRoot()
	if !strings.HasSuffix(root, filepath.Join("ApkBuilder", "sources")) {
		t.Fatalf("sourcesRoot = %q, want .../ApkBuilder/sources", root)
	}
	if strings.Contains(root, "Roaming") || root == DataDir() {
		t.Fatalf("sourcesRoot must not live in the data dir: %q", root)
	}
	dir, err := stagingDirAt(root, "proj")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(dir))
	if !strings.HasPrefix(dir, root) {
		t.Fatalf("staged dir %q not under sources root %q", dir, root)
	}
}
