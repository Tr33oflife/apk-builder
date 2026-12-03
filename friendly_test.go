package main

// Guards for the v0.4.0 user-friendly pack's backend pieces: the
// keyfile inspector (shows what a picked keyfile points at,
// never its passwords) and the BeginnerMode settings round-trip.

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInspectKeyfileShowsTargetWithoutPasswords(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "release.jks"), []byte("dummy"), 0o644); err != nil {
		t.Fatal(err)
	}
	kf := "storePassword=sekrit-store\nkeyPassword=sekrit-key\nkeyAlias=upload\nstoreFile=release.jks\n"
	kfPath := filepath.Join(dir, "key.properties")
	if err := os.WriteFile(kfPath, []byte(kf), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	rec := httptest.NewRecorder()
	s.handleInspectKeyfile(rec, httptest.NewRequest("POST", "/api/keys/inspect",
		strings.NewReader(`{"path":`+jsonStr(kfPath)+`}`)))
	if rec.Code != 200 {
		t.Fatalf("inspect status = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"alias":"upload"`, `"storeExists":true`, `"hasPasswords":true`} {
		if !strings.Contains(body, want) {
			t.Errorf("inspect response missing %s: %s", want, body)
		}
	}
	if strings.Contains(body, "sekrit") {
		t.Fatalf("inspect response leaked a password: %s", body)
	}
}

func TestInspectKeyfileReportsMissingStore(t *testing.T) {
	dir := t.TempDir()
	kfPath := filepath.Join(dir, "key.properties")
	if err := os.WriteFile(kfPath, []byte("keyAlias=upload\nstoreFile=gone.jks\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	rec := httptest.NewRecorder()
	s.handleInspectKeyfile(rec, httptest.NewRequest("POST", "/api/keys/inspect",
		strings.NewReader(`{"path":`+jsonStr(kfPath)+`}`)))
	if rec.Code != 200 {
		t.Fatalf("inspect status = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"storeExists":false`) {
		t.Fatalf("missing store not reported: %s", rec.Body.String())
	}
}

func TestBeginnerModeRoundTripsSettings(t *testing.T) {
	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	rec := httptest.NewRecorder()
	s.handlePutSettings(rec, httptest.NewRequest("PUT", "/api/settings", strings.NewReader(`{"beginnerMode":true}`)))
	if rec.Code != 200 {
		t.Fatalf("settings status = %d: %s", rec.Code, rec.Body.String())
	}
	if !store.Settings.BeginnerMode {
		t.Fatal("beginnerMode did not survive the settings save")
	}
	rec2 := httptest.NewRecorder()
	s.handleGetSettings(rec2, httptest.NewRequest("GET", "/api/settings", nil))
	if !strings.Contains(rec2.Body.String(), `"beginnerMode":true`) {
		t.Fatalf("settings read does not carry beginnerMode: %s", rec2.Body.String())
	}
}
