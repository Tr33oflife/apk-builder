package main

// v0.9.32: RELEASE_NOTES.md becomes the GitHub release
// body. The reader takes the file from the BUILT COMMIT
// (git show), never from loose disk state; the chain
// test drives runChain end to end against a fake GitHub
// and checks the created release's body byte for byte.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func notesRepo(t *testing.T) (dir string, gitPath string, shaA, shaB, shaC string) {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	dir = t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		full := append([]string{"-c", "user.email=t@t.invalid", "-c", "user.name=t"}, args...)
		cmd := exec.Command(gitPath, full...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "RELEASE_NOTES.md"), []byte("# Notes A\n\n- first thing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "a")
	shaA = git("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "RELEASE_NOTES.md"), []byte("# Notes B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "b")
	shaB = git("rev-parse", "HEAD")
	git("rm", "-q", "RELEASE_NOTES.md")
	git("commit", "-m", "c")
	shaC = git("rev-parse", "HEAD")
	return dir, gitPath, shaA, shaB, shaC
}

func TestReleaseNotesFor(t *testing.T) {
	dir, gitPath, shaA, shaB, shaC := notesRepo(t)
	tools := Tools{Git: gitPath}
	ctx := context.Background()

	// The pinned commit's notes, exactly — even though
	// the tree has since moved to a commit without any.
	if got := releaseNotesFor(ctx, tools, dir, shaA); got != "# Notes A\n\n- first thing\n" {
		t.Fatalf("commit A notes = %q", got)
	}
	if got := releaseNotesFor(ctx, tools, dir, shaB); got != "# Notes B\n" {
		t.Fatalf("commit B notes = %q", got)
	}
	// A commit without the file, and a bogus commit:
	// empty, never an error.
	if got := releaseNotesFor(ctx, tools, dir, shaC); got != "" {
		t.Fatalf("commit C notes = %q, want empty", got)
	}
	if got := releaseNotesFor(ctx, tools, dir, "0000000000000000000000000000000000000000"); got != "" {
		t.Fatalf("bogus commit notes = %q, want empty", got)
	}
	// An uncommitted file on disk must NOT leak into a
	// commit-pinned read.
	if err := os.WriteFile(filepath.Join(dir, "RELEASE_NOTES.md"), []byte("loose disk state\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := releaseNotesFor(ctx, tools, dir, shaC); got != "" {
		t.Fatalf("disk state leaked into a commit read: %q", got)
	}
	// No pinned commit (local-folder profile): the tree
	// itself is the source.
	if got := releaseNotesFor(ctx, tools, dir, ""); got != "loose disk state\n" {
		t.Fatalf("no-commit read = %q", got)
	}
	if err := os.Remove(filepath.Join(dir, "RELEASE_NOTES.md")); err != nil {
		t.Fatal(err)
	}
	if got := releaseNotesFor(ctx, tools, dir, ""); got != "" {
		t.Fatalf("no-commit absent = %q, want empty", got)
	}
}

func TestRunChainPublishesReleaseNotes(t *testing.T) {
	dir, gitPath, shaA, _, shaC := notesRepo(t)

	var createBody []byte
	uploaded := map[string]int64{}
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("POST /repos/o/r/releases", func(w http.ResponseWriter, r *http.Request) {
		createBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"id":7,"html_url":%q,"upload_url":%q}`, srv.URL+"/rel", srv.URL+"/uploads{?name,label}")
	})
	mux.HandleFunc("POST /uploads", func(w http.ResponseWriter, r *http.Request) {
		uploaded[r.URL.Query().Get("name")] = r.ContentLength
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{}`)
	})
	mux.HandleFunc("GET /repos/o/r/releases/7", func(w http.ResponseWriter, r *http.Request) {
		type asset struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		}
		resp := map[string]any{"id": 7, "html_url": srv.URL + "/rel"}
		var assets []asset
		for name, size := range uploaded {
			assets = append(assets, asset{Name: name, Size: size})
		}
		resp["assets"] = assets
		_ = json.NewEncoder(w).Encode(resp)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	oldAPI, oldUp := GitHubAPIBase, GitHubUploadsBase
	GitHubAPIBase, GitHubUploadsBase = srv.URL, srv.URL
	defer func() { GitHubAPIBase, GitHubUploadsBase = oldAPI, oldUp }()

	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := NewBuildManager(store)
	m.tokenFn = func() string { return "test-token" }

	run := func(sha string) map[string]any {
		createBody = nil
		apkPath := filepath.Join(t.TempDir(), "Fake-1.2.3-1045-armeabi-v7a.apk")
		if err := os.WriteFile(apkPath, []byte("dummy apk bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		profile := Profile{Name: "Fake", PublishRepo: "o/r", AutoPublish: true, WorkFolder: dir}
		record := &BuildRecord{
			Status:      BuildSucceeded,
			VersionName: "1.2.3",
			CommitSHA:   sha,
			APKs:        []APKInfo{{File: filepath.Base(apkPath), Path: apkPath, VersionCode: 1045, SizeBytes: 15}},
		}
		m.runChain(context.Background(), profile, BuildRequest{}, record, Tools{Git: gitPath}, func(string, ...any) {})
		if record.Published == "" {
			t.Fatalf("runChain did not publish (sha %s): %+v", sha, record.ChainNotes)
		}
		var body map[string]any
		if err := json.Unmarshal(createBody, &body); err != nil {
			t.Fatalf("create body not JSON: %v", err)
		}
		return body
	}

	if body := run(shaA); body["body"] != "# Notes A\n\n- first thing\n" {
		t.Fatalf("release body = %q, want commit A's notes exactly", body["body"])
	}
	if body := run(shaC); body["body"] != "" {
		t.Fatalf("release body = %q, want empty for a commit without notes", body["body"])
	}
}
