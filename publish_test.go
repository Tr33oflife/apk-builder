package main

// Publish flow tests against a local stand-in for the GitHub API:
// create release -> upload assets -> read back and match sizes. The
// failure case corrupts the read-back size and expects an honest
// error, not a success.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGitHub returns a test server plus a flag to corrupt read-backs.
func fakeGitHub(t *testing.T, corrupt *bool) *httptest.Server {
	t.Helper()
	uploaded := map[string]int64{}
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("POST /repos/o/r/releases", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"id":7,"html_url":%q,"upload_url":%q}`,
			srv.URL+"/rel", srv.URL+"/uploads{?name,label}")
	})
	mux.HandleFunc("POST /uploads", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		uploaded[name] = r.ContentLength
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
			if *corrupt {
				size++
			}
			assets = append(assets, asset{Name: name, Size: size})
		}
		resp["assets"] = assets
		_ = json.NewEncoder(w).Encode(resp)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func publishFixture(t *testing.T) (Profile, BuildRecord) {
	t.Helper()
	dir := t.TempDir()
	apkPath := filepath.Join(dir, "Fake-1.2.3-1045-armeabi-v7a.apk")
	content := []byte("dummy apk bytes")
	if err := os.WriteFile(apkPath, content, 0o644); err != nil {
		t.Fatal(err)
	}
	profile := Profile{Name: "Fake", PublishRepo: "o/r"}
	record := BuildRecord{
		Status:      BuildSucceeded,
		VersionName: "1.2.3",
		APKs: []APKInfo{{
			File:        filepath.Base(apkPath),
			Path:        apkPath,
			VersionCode: 1045,
			SizeBytes:   int64(len(content)),
		}},
	}
	return profile, record
}

func TestPublishHappyPath(t *testing.T) {
	corrupt := false
	srv := fakeGitHub(t, &corrupt)
	oldAPI, oldUp := GitHubAPIBase, GitHubUploadsBase
	GitHubAPIBase, GitHubUploadsBase = srv.URL, srv.URL
	defer func() { GitHubAPIBase, GitHubUploadsBase = oldAPI, oldUp }()

	profile, record := publishFixture(t)
	result, err := PublishBuild(context.Background(), profile, record, "test-token", "notes")
	if err != nil {
		t.Fatal(err)
	}
	if result.Tag != "v1.2.3-1045" {
		t.Fatalf("tag = %q", result.Tag)
	}
	if len(result.Uploaded) != 1 || result.ReleaseURL == "" {
		t.Fatalf("result = %+v", result)
	}
}

func TestPublishReadBackMismatchFails(t *testing.T) {
	corrupt := true
	srv := fakeGitHub(t, &corrupt)
	oldAPI, oldUp := GitHubAPIBase, GitHubUploadsBase
	GitHubAPIBase, GitHubUploadsBase = srv.URL, srv.URL
	defer func() { GitHubAPIBase, GitHubUploadsBase = oldAPI, oldUp }()

	profile, record := publishFixture(t)
	_, err := PublishBuild(context.Background(), profile, record, "test-token", "")
	if err == nil {
		t.Fatal("a size mismatch on read-back must fail the publish")
	}
	if !strings.Contains(err.Error(), "read-back") {
		t.Fatalf("error should name the read-back check, got: %v", err)
	}
}

func TestPublishRequiresTargetAndToken(t *testing.T) {
	profile, record := publishFixture(t)
	profile.PublishRepo = ""
	if _, err := PublishBuild(context.Background(), profile, record, "tok", ""); err == nil {
		t.Fatal("missing publish target must fail")
	}
	profile.PublishRepo = "o/r"
	if _, err := PublishBuild(context.Background(), profile, record, "", ""); err == nil {
		t.Fatal("missing token must fail")
	}
}
