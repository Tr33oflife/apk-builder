package main

// v0.9.40: the Publish step. Until now the step list ended
// at Verify, so a publish — above all a STUCK publish —
// was invisible on the build screen. These tests run real
// Go-route builds against a fake GitHub and check the
// step's verdict in all three outcomes.

import (
	"encoding/json"
	"fmt"
	"io"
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

type fakePublishGH struct {
	failUpload bool
	uploaded   map[string]int64
}

// publishStepFixture builds the fake GitHub server the
// shape PublishBuild actually talks to: the create
// response's upload_url must point back at this server,
// so the handler is assembled with its own URL in hand.
func publishStepServer(t *testing.T, failUpload bool) *httptest.Server {
	t.Helper()
	f := &fakePublishGH{failUpload: failUpload, uploaded: map[string]int64{}}
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases/tags/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/o/r/releases", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"id":99,"html_url":"https://example.invalid/releases/v1.0.0","upload_url":"%s/upload{?name,label}","assets":[]}`, srv.URL)
	})
	mux.HandleFunc("/repos/o/r/releases/99", func(w http.ResponseWriter, r *http.Request) {
		assets := []map[string]any{}
		for name, size := range f.uploaded {
			assets = append(assets, map[string]any{"name": name, "size": size})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 99, "html_url": "https://example.invalid/releases/v1.0.0", "assets": assets})
	})
	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		if f.failUpload {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		body, _ := io.ReadAll(r.Body)
		f.uploaded[r.URL.Query().Get("name")] = int64(len(body))
		w.WriteHeader(http.StatusCreated)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func runPublishFixtureBuild(t *testing.T, profile Profile) *BuildRun {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the cross-compile stub is a unix shell script")
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not available")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\nif [ \"$1\" = \"build\" ]; then\n  GOOS=windows GOARCH=amd64 exec \"" + realGo + "\" \"$@\"\nfi\nexec \"" + realGo + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.GoPath = filepath.Join(bin, "go")
	proj := filepath.Join(root, "proj")
	writeChainFixture(t, proj, "1.0.0")
	profile.SourceMode = SourceLocal
	profile.LocalFolder = proj
	profile.OutputFolder = filepath.Join(root, "out")
	store.Profiles = []Profile{profile}
	mgr := NewBuildManager(store)
	mgr.tokenFn = func() string { return "tok" }
	run, err := mgr.Start(BuildRequest{ProfileID: profile.ID})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-run.done:
	case <-time.After(180 * time.Second):
		t.Fatal("build timed out")
	}
	if run.Record == nil || run.Record.Status != BuildSucceeded {
		t.Fatalf("build did not succeed: %+v", run.Record)
	}
	return run
}

func publishStepStatus(run *BuildRun) string {
	for _, st := range run.Record.Steps {
		if st.Name == "Publish" {
			return st.Status
		}
	}
	return ""
}

func TestPublishStepOkFailedSkipped(t *testing.T) {
	old := GitHubAPIBase
	defer func() { GitHubAPIBase = old }()

	// Published: the step reads ok and the record
	// carries the release URL.
	GitHubAPIBase = publishStepServer(t, false).URL
	run := runPublishFixtureBuild(t, Profile{
		ID: "pub-ok", Name: "PubOK", ProjectType: "go",
		PublishRepo: "o/r", AutoPublish: true,
	})
	if got := publishStepStatus(run); got != "ok" {
		t.Errorf("publish step = %q, want ok (record %+v)", got, run.Record)
	}
	if run.Record.Published == "" {
		t.Errorf("record.Published empty after a successful publish")
	}

	// Upload fails: the BUILD still succeeds, the step
	// reads failed, and the note says why.
	GitHubAPIBase = publishStepServer(t, true).URL
	run = runPublishFixtureBuild(t, Profile{
		ID: "pub-fail", Name: "PubFail", ProjectType: "go",
		PublishRepo: "o/r", AutoPublish: true,
	})
	if got := publishStepStatus(run); got != "failed" {
		t.Errorf("publish step = %q, want failed", got)
	}
	joined := strings.Join(run.Record.ChainNotes, " | ")
	if !strings.Contains(joined, "Auto-publish failed") {
		t.Errorf("chain notes lack the publish failure: %q", joined)
	}

	// No publish configured: the step reads skipped.
	run = runPublishFixtureBuild(t, Profile{
		ID: "pub-skip", Name: "PubSkip", ProjectType: "go",
	})
	if got := publishStepStatus(run); got != "skipped" {
		t.Errorf("publish step = %q, want skipped", got)
	}
}

// v0.9.41 regression: the asset name goes into the upload
// URL's ?name= query. House Remote's APK name contains
// spaces AND plus signs ("House Remote-1.4.1-15-arm64-v8a+
// armeabi-v7a+x86+x86_64.apk"); unescaped, the request line
// is malformed and GitHub's upload edge never answers —
// the upload died at the client timeout twice (1.4.0 and
// 1.4.1) while TavV's clean-named assets uploaded fine.
// This test pins the exact name arriving at the server.
func TestPublishEscapesAssetName(t *testing.T) {
	old := GitHubAPIBase
	defer func() { GitHubAPIBase = old }()
	var gotName string
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases/tags/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/o/r/releases", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"id":99,"html_url":"https://example.invalid/rel","upload_url":"%s/upload{?name,label}","assets":[]}`, srv.URL)
	})
	mux.HandleFunc("/repos/o/r/releases/99", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":99,"html_url":"https://example.invalid/rel","assets":[{"name":%q,"size":3}]}`, gotName)
	})
	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		gotName = r.URL.Query().Get("name")
		w.WriteHeader(http.StatusCreated)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	GitHubAPIBase = srv.URL

	dir := t.TempDir()
	apkPath := filepath.Join(dir, "asset.bin")
	if err := os.WriteFile(apkPath, []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	const fileName = "House Remote-1.4.1-15-arm64-v8a+armeabi-v7a+x86+x86_64.apk"
	record := BuildRecord{
		VersionName: "1.4.1",
		APKs:        []APKInfo{{File: fileName, Path: apkPath, VersionCode: 15, SizeBytes: 3}},
	}
	profile := Profile{Name: "House Remote", ProjectType: "gradle", PublishRepo: "o/r"}
	if _, err := PublishBuild(t.Context(), profile, record, "tok", ""); err != nil {
		t.Fatalf("PublishBuild: %v", err)
	}
	if gotName != fileName {
		t.Fatalf("server saw asset name %q, want exactly %q", gotName, fileName)
	}
}
