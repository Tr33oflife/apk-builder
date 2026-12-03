package main

// Folder build-drop tests (v0.9.16): a settled .zip with
// apk_builder.yaml at its project root dispatches a real
// build through the watch ledger — park, release, build,
// and delivery of the finished APKs back into the same
// folder. A zip without a manifest is ignored, and each
// unique zip is processed once, ever.

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func zipTree(t *testing.T, srcDir, zipPath string, extra map[string]string) {
	t.Helper()
	out, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	zw := zip.NewWriter(out)
	err = filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil || rel == "." || strings.HasPrefix(rel, ".git") {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		w, err := zw.Create(filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		_, err = w.Write(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range extra {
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
}

func TestFolderBuildDropLoop(t *testing.T) {
	ww := setupWatchWorld(t)
	w := ww.watcherNew()

	// Donor: gradle profile signing with a keystore and NO
	// keyfile — the drop must park for its password.
	donor := Profile{
		ID: NewID(), Name: "DropGradle", ProjectType: "gradle", SourceMode: SourceGit,
		RepoURL: ww.remote, DefaultBranch: "main",
		WorkFolder:   filepath.Join(ww.root, "wf-drop"),
		OutputFolder: filepath.Join(ww.root, "out-drop"),
		KeystorePath: ww.fakeKS, KeyAlias: "fakealias",
	}
	drive := t.TempDir()
	fw := FolderWatch{ID: NewID(), Name: "Drive", Folder: drive, Enabled: true}
	donor.DeliverFolderID = fw.ID
	ww.store.Profiles = append(ww.store.Profiles, donor)
	ww.store.FolderWatches = []FolderWatch{fw}

	srv := &Server{store: ww.store, builds: ww.mgr, watcher: w}
	fs := newFolderService(srv)
	srv.folders = fs

	zipPath := filepath.Join(drive, "drop.zip")
	zipTree(t, ww.src, zipPath, map[string]string{
		"apk_builder.yaml": "profile: DropGradle\nversion: 1.0.0+1\npublish: false\n",
	})

	fs.scanDrops() // first sighting: settle gate, nothing dispatched
	if got := ledgerOf(w, fw.ID); len(got) != 0 {
		t.Fatalf("ledger after first sighting = %d entries, want 0", len(got))
	}
	fs.scanDrops() // settled: dispatch
	entries := ledgerOf(w, fw.ID)
	if len(entries) != 1 {
		t.Fatalf("ledger after settle = %d entries, want 1", len(entries))
	}
	le := entries[0]
	if le.SourceKind != "folder" || le.State != LedgerNeedsPassword {
		t.Fatalf("drop entry = kind %q state %q, want folder/%s", le.SourceKind, le.State, LedgerNeedsPassword)
	}

	// Release with the planted passwords; the build runs.
	if err := w.Release(le.ID, plantedStorePW, plantedKeyPW); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(90 * time.Second)
	var rec *BuildRecord
	for time.Now().Before(deadline) {
		w.PollNow() // finalizes finished watch builds
		ww.store.mu.Lock()
		for i := range ww.store.History {
			if ww.store.History[i].Status == BuildSucceeded {
				cp := ww.store.History[i]
				rec = &cp
			}
		}
		ww.store.mu.Unlock()
		if rec != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if rec == nil {
		t.Fatal("folder-drop build never succeeded")
	}

	// The finished APKs are delivered back into the folder
	// (resolved through the ledger to the donor profile).
	fs.deliverFinished()
	found := false
	ents, _ := os.ReadDir(drive)
	for _, e := range ents {
		if strings.HasSuffix(strings.ToLower(e.Name()), ".apk") {
			found = true
		}
	}
	if !found {
		t.Fatal("no APK delivered back into the watched folder")
	}

	// The same zip is never dispatched twice.
	fs.scanDrops()
	if got := ledgerOf(w, fw.ID); len(got) != 1 {
		t.Fatalf("ledger after re-scan = %d entries, want 1 (once-ever)", len(got))
	}
}

func TestFolderZipWithoutManifestIgnored(t *testing.T) {
	ww := setupWatchWorld(t)
	w := ww.watcherNew()
	drive := t.TempDir()
	fw := FolderWatch{ID: NewID(), Name: "Drive", Folder: drive, Enabled: true}
	ww.store.FolderWatches = []FolderWatch{fw}
	srv := &Server{store: ww.store, builds: ww.mgr, watcher: w}
	fs := newFolderService(srv)
	srv.folders = fs

	zipPath := filepath.Join(drive, "plain.zip")
	zipTree(t, ww.src, zipPath, nil) // a project zip, but no manifest

	fs.scanDrops()
	fs.scanDrops()
	if got := ledgerOf(w, fw.ID); len(got) != 0 {
		t.Fatalf("manifest-less zip produced %d ledger entries, want 0", len(got))
	}
	sawNoManifest := false
	for _, d := range fs.drops {
		if d.NoManifest {
			sawNoManifest = true
		}
	}
	if !sawNoManifest {
		t.Fatal("manifest-less zip was not recorded as seen (it would be re-extracted every poll)")
	}
}
