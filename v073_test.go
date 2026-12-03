package main

import (
	"archive/zip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// v0.7.3: source ingest is a polled job with progress, the warm
// sync skips unchanged files, and a cold warm folder is filled
// by rename instead of a second full copy. Origin: the owner's
// tavv-source-1255.zip drop sat on "Receiving…" for minutes —
// the work was real (extract ~4,200 files + copy them all again
// + two full walks of a warm tree that also holds every past
// build's generated files) but completely silent, and Next
// stays disabled until it lands.

// awaitIngestJobT polls the job endpoint until the current job
// finishes, failing the test on error or timeout.
func awaitIngestJobT(t *testing.T, s *Server) projectInfo {
	t.Helper()
	deadline := time.Now().Add(180 * time.Second)
	for time.Now().Before(deadline) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/source/job", nil)
		s.handleSourceJob(rec, req)
		if rec.Code != 200 {
			t.Fatalf("job poll status = %d: %s", rec.Code, rec.Body.String())
		}
		var view ingestJobView
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		switch view.Phase {
		case "done":
			if view.Info == nil {
				t.Fatal("job done without info")
			}
			return *view.Info
		case "error":
			t.Fatalf("ingest failed: %s", view.Error)
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("ingest job did not finish in time")
	return projectInfo{}
}

func TestZipIngestJobFlowV073(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("APKBUILDER_DATA_DIR", t.TempDir())
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, builds: NewBuildManager(store), ingest: newIngestState()}
	var buf strings.Builder
	zw := zipWriter{t: t, buf: &buf}
	zw.add("jobapp/pubspec.yaml", "name: jobapp\nversion: 1.2.3+4\n")
	zw.add("jobapp/lib/main.dart", "void main() {}")
	body := zw.close()
	req := httptest.NewRequest("POST", "/api/source/zip?name=jobapp.zip", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.handleSourceZip(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("zip drop status = %d: %s", rec.Code, rec.Body.String())
	}
	info := awaitIngestJobT(t, s)
	if info.Name != "jobapp" || !strings.HasSuffix(info.Folder, "jobapp-warm") {
		t.Fatalf("info = %+v", info)
	}
	if !fileExists(filepath.Join(info.Folder, "lib", "main.dart")) {
		t.Fatal("warm folder does not hold the project")
	}
	// A finished job's state stays readable for the poller.
	if s.job == nil || s.job.phase != "done" {
		t.Fatal("job state not retained after completion")
	}
}

// While a job runs, a second drop is refused with the plain
// reason (the UI surfaces it in the status line).
func TestIngestBusyConflictV073(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("APKBUILDER_DATA_DIR", t.TempDir())
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, builds: NewBuildManager(store), ingest: newIngestState()}
	if _, err := s.startIngestJob(); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	zw := zipWriter{t: t, buf: &buf}
	zw.add("pubspec.yaml", "name: x\n")
	body := zw.close()
	req := httptest.NewRequest("POST", "/api/source/zip?name=x.zip", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.handleSourceZip(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("second drop during a job: status = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "still being received") {
		t.Fatalf("conflict body lacks the plain reason: %s", rec.Body.String())
	}
}

// The skip-unchanged proof: after the first sync, replace a warm
// file's CONTENT with a same-length sentinel (keeping its size
// and mtime). A second sync of the unchanged source must leave
// the sentinel standing (no copy happened); changing the
// source's size must overwrite it again.
func TestWarmSyncSkipsUnchangedV073(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: store}
	src := t.TempDir()
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	write := func(dir, rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	write(src, "pubspec.yaml", "name: demo\n")
	write(src, "lib/a.dart", "aaaa")
	dest, err := srv.syncWarmTree(src, "demo", nil)
	if err != nil {
		t.Fatal(err)
	}
	warm := filepath.Join(dest, "lib", "a.dart")
	if err := os.WriteFile(warm, []byte("zzzz"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(warm, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.syncWarmTree(src, "demo", nil); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(warm)
	if string(got) != "zzzz" {
		t.Fatalf("unchanged file was re-copied (warm = %q) — the skip is not working", got)
	}
	write(src, "lib/a.dart", "aaaa-BIGGER")
	if _, err := srv.syncWarmTree(src, "demo", nil); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(warm)
	if string(got) != "aaaa-BIGGER" {
		t.Fatalf("changed file was not refreshed (warm = %q)", got)
	}
}

// The real-file timing proof, env-gated: REPRO_ZIP points at a
// full TavV source zip (~188 MB, ~4,200 files). Cold drop then
// an identical repeat drop; the repeat must be much faster
// (skip-unchanged), and both must complete.
func TestZipIngestRealFileTimingV073(t *testing.T) {
	zipPath := os.Getenv("REPRO_ZIP")
	if zipPath == "" {
		t.Skip("REPRO_ZIP not set")
	}
	home := os.Getenv("REPRO_HOME")
	if home == "" {
		home = t.TempDir()
	} else {
		_ = os.MkdirAll(home, 0o755)
	}
	t.Setenv("HOME", home)
	t.Setenv("APKBUILDER_DATA_DIR", filepath.Join(home, "data"))
	store, err := LoadStore(filepath.Join(home, "store"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, builds: NewBuildManager(store), ingest: newIngestState()}
	post := func(label string) time.Duration {
		f, err := os.Open(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		start := time.Now()
		req := httptest.NewRequest("POST", "/api/source/zip?name=tavv-source-1255.zip", f)
		rec := httptest.NewRecorder()
		s.handleSourceZip(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s: status %d: %s", label, rec.Code, rec.Body.String())
		}
		info := awaitIngestJobT(t, s)
		d := time.Since(start)
		t.Logf("%s: %s → %s", label, d.Round(time.Millisecond), info.Folder)
		return d
	}
	cold := post("cold")
	warm := post("repeat (unchanged)")
	if warm >= cold {
		t.Errorf("repeat drop (%s) was not faster than cold (%s) — skips are not engaging", warm, cold)
	}
}

// Detection equivalence: the same project packaged as a zip
// must be detected identically by the archive path
// (detectProjectZip) and by the disk path (extract +
// detectProject) — name, type, version, codegen.
func TestDetectProjectZipEquivalenceV073(t *testing.T) {
	cases := []struct {
		label string
		files map[string]string
	}{
		{"flutter root", map[string]string{
			"pubspec.yaml":       "name: alpha\nversion: 1.0.0+3\n",
			"lib/main.dart":      "void main() {}",
			"scripts/codegen.sh": "echo x",
		}},
		{"flutter wrapped", map[string]string{
			"wrap/pubspec.yaml":       "name: beta\nversion: 2.5.0+9\n",
			"wrap/lib/main.dart":      "void main() {}",
			"wrap/scripts/codegen.sh": "echo x",
		}},
		{"gradle root", map[string]string{
			"gradlew":          "#!/bin/sh",
			"settings.gradle":  "rootProject.name = 'gamma'",
			"app/build.gradle": "{}",
		}},
		{"go wrapped", map[string]string{
			"tool/go.mod":    "module example.com/delta\n",
			"tool/main.go":   "package main",
			"tool/README.md": "x",
		}},
	}
	for _, tc := range cases {
		var buf strings.Builder
		zw := zipWriter{t: t, buf: &buf}
		for name, content := range tc.files {
			zw.add(name, content)
		}
		body := zw.close()
		zr, err := zip.NewReader(strings.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatal(err)
		}
		_, zinfo, _, err := detectProjectZip(zr)
		if err != nil {
			t.Fatalf("%s: zip detect: %v", tc.label, err)
		}
		// Disk path: extract to a folder and detect there.
		dir := t.TempDir()
		for name, content := range tc.files {
			p := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		dinfo, err := detectProject(dir)
		if err != nil {
			t.Fatalf("%s: disk detect: %v", tc.label, err)
		}
		if zinfo.Name != dinfo.Name || zinfo.Type != dinfo.Type ||
			zinfo.VersionName != dinfo.VersionName || zinfo.HasCodegen != dinfo.HasCodegen {
			t.Errorf("%s: zip detected %+v, disk detected %+v", tc.label, zinfo, dinfo)
		}
	}
}

// The zip sync itself: a second drop of the same archive leaves
// a sentinel standing in an unchanged warm file (no extraction
// happened for it), and a changed entry replaces it.
func TestSyncZipToWarmSkipsV073(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	build := func(aContent string) *zip.Reader {
		var buf strings.Builder
		zw := zipWriter{t: t, buf: &buf}
		zw.add("pubspec.yaml", "name: demo\nversion: 1.0.0+1\n")
		zw.add("lib/a.dart", aContent)
		body := zw.close()
		zr, err := zip.NewReader(strings.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatal(err)
		}
		return zr
	}
	zr := build("aaaa")
	prefix, info, _, err := detectProjectZip(zr)
	if err != nil {
		t.Fatal(err)
	}
	dest, err := s.syncZipToWarm(zr, prefix, info, nil)
	if err != nil {
		t.Fatal(err)
	}
	warm := filepath.Join(dest, "lib", "a.dart")
	st, err := os.Stat(warm)
	if err != nil {
		t.Fatal(err)
	}
	// Sentinel: same length, and set the warm mtime to the
	// archive entry's so the version comparison would skip it
	// IF the content were also untouched.
	if err := os.WriteFile(warm, []byte("zzzz"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(warm, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.syncZipToWarm(build("aaaa"), prefix, info, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(warm)
	if string(got) != "zzzz" {
		t.Fatalf("unchanged archive entry was re-extracted (warm = %q)", got)
	}
	if _, err := s.syncZipToWarm(build("aaaa-BIGGER"), prefix, info, nil); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(warm)
	if string(got) != "aaaa-BIGGER" {
		t.Fatalf("changed entry was not refreshed (warm = %q)", got)
	}
}

// The cross-version skip: git archive stamps every entry with
// the commit time, so the SAME content arrives with a NEW
// timestamp on the next version's zip. The manifest's CRC is
// what recognises it. Zip 1 (mtime T1) syncs; a sentinel is
// planted in the warm file; zip 2 (same content, mtime T2)
// must leave the sentinel standing; zip 3 (changed content)
// must replace it.
func TestSyncZipToWarmCRCSkipAcrossVersionsV073(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	build := func(aContent string, stamp time.Time) *zip.Reader {
		var buf strings.Builder
		zw := zip.NewWriter(&buf)
		for name, content := range map[string]string{
			"pubspec.yaml": "name: demo\nversion: 1.0.0+1\n",
			"lib/a.dart":   aContent,
		} {
			hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
			hdr.Modified = stamp
			w, err := zw.CreateHeader(hdr)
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
		body := buf.String()
		zr, err := zip.NewReader(strings.NewReader(body), int64(len(body)))
		if err != nil {
			t.Fatal(err)
		}
		return zr
	}
	t1 := time.Date(2026, 11, 10, 18, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 10, 19, 0, 0, 0, time.UTC)
	sync := func(zr *zip.Reader) string {
		prefix, info, _, err := detectProjectZip(zr)
		if err != nil {
			t.Fatal(err)
		}
		dest, err := s.syncZipToWarm(zr, prefix, info, nil)
		if err != nil {
			t.Fatal(err)
		}
		return dest
	}
	dest := sync(build("aaaa", t1))
	warm := filepath.Join(dest, "lib", "a.dart")
	if err := os.WriteFile(warm, []byte("zzzz"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := sync(build("aaaa", t2)); got != dest {
		t.Fatalf("warm folder moved: %s vs %s", got, dest)
	}
	got, _ := os.ReadFile(warm)
	if string(got) != "zzzz" {
		t.Fatalf("same-content entry with a new archive timestamp was re-extracted (warm = %q) — CRC skip not engaging", got)
	}
	sync(build("aaaa-CHANGED", t2))
	got, _ = os.ReadFile(warm)
	if string(got) != "aaaa-CHANGED" {
		t.Fatalf("changed entry not refreshed (warm = %q)", got)
	}
	// The manifest exists and survived its own prune.
	if !fileExists(filepath.Join(dest, warmManifestName)) {
		t.Fatal("warm manifest missing after syncs")
	}
}
