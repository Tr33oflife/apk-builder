package main

// v1.0.0 gates: failure summaries, retry classification,
// crash recovery, retention, guardrail defaults, and the
// update watchdog script.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPlainFailurePatterns(t *testing.T) {
	cases := []struct {
		err  string
		want string
	}{
		{"write failed: no space left on device", "disk ran out of space"},
		{"keystore password was incorrect", "keystore password looks wrong"},
		{"JAVA_HOME is not set and no JDK was found", "No usable JDK"},
		{"dial tcp: i/o timeout", "network step failed"},
		{"401 Unauthorized: Bad credentials", "token has likely expired"},
		{"some totally novel compile error", ""},
	}
	for _, c := range cases {
		got := plainFailure(c.err, nil)
		if c.want == "" {
			if got != "" {
				t.Errorf("plainFailure(%q) = %q, want empty", c.err, got)
			}
			continue
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("plainFailure(%q) = %q, want it to mention %q", c.err, got, c.want)
		}
	}
}

func TestTransientFailureClassification(t *testing.T) {
	if !transientFailure("dial tcp 1.2.3.4:443: i/o timeout") {
		t.Error("timeout should be transient")
	}
	if !transientFailure("503 Service Unavailable") {
		t.Error("503 should be transient")
	}
	if transientFailure("401 Bad credentials") {
		t.Error("401 must never be transient")
	}
	if transientFailure("keystore password was incorrect") {
		t.Error("keystore errors must never be transient")
	}
}

func TestGhDoRetryOnceOnTransient(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	code, body, err := ghDoRetry(t.Context(), http.MethodGet, srv.URL, "tok", nil, "")
	if err != nil || code != 200 || string(body) != "ok" {
		t.Fatalf("ghDoRetry = %d %q %v, want 200 ok", code, body, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("server hits = %d, want exactly 2 (one retry)", hits.Load())
	}
}

func TestGhDoRetrySkipsFatal(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(401)
	}))
	defer srv.Close()
	code, _, _ := ghDoRetry(t.Context(), http.MethodGet, srv.URL, "tok", nil, "")
	if code != 401 || hits.Load() != 1 {
		t.Fatalf("401 path: code=%d hits=%d, want 401 with a single attempt", code, hits.Load())
	}
}

func TestCrashRecoveryCreatesInterruptedRecord(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APKBUILDER_DATA_DIR", dir)
	store := &Store{}
	srv := &Server{store: store}
	run := &BuildRun{ID: "run-x", ProfileID: "p1", Branch: "main"}
	run.profile = Profile{ID: "p1", Name: "Demo", WorkFolder: filepath.Join(dir, "work")}
	run.StartedAt = run.StartedAt.Add(-600_000_000_000)
	writeActiveBuild(run)
	rec := srv.recoverInterruptedBuild()
	if rec == nil {
		t.Fatal("expected an interrupted record")
	}
	if rec.Status != "interrupted" || rec.PlainFailure == "" {
		t.Errorf("record = %+v, want interrupted with a plain summary", rec)
	}
	if _, err := os.Stat(activeBuildPath()); !os.IsNotExist(err) {
		t.Error("marker should be cleared after recovery")
	}
	if again := srv.recoverInterruptedBuild(); again != nil {
		t.Error("recovery must run once — second call should find nothing")
	}
	if len(store.History) != 1 {
		t.Errorf("history = %d records, want 1", len(store.History))
	}
}

func TestPruneProfileOutputsKeepsNewest(t *testing.T) {
	out := t.TempDir()
	store := &Store{}
	store.Profiles = []Profile{{ID: "p1", Name: "Demo", OutputFolder: out}}
	var want []string
	for i := 0; i < 12; i++ {
		name := filepath.Join(out, "app-"+string(rune('a'+i))+".apk")
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		want = append(want, name)
		store.History = append(store.History, BuildRecord{ID: string(rune('a' + i)), ProfileID: "p1", APKs: []APKInfo{{Path: name}}})
	}
	removed := store.pruneProfileOutputs("p1", 10)
	if removed != 2 {
		t.Fatalf("removed = %d, want 2 (12 builds, keep 10)", removed)
	}
	// History is newest-first: the LAST two records are the oldest.
	for _, f := range want[:10] {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("kept file missing: %s", f)
		}
	}
	for _, f := range want[10:] {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("oldest file should be pruned: %s", f)
		}
	}
}

func TestGuardrailDefaults(t *testing.T) {
	s := &Store{}
	if s.maxConcurrent() != 2 || s.keepOutputs() != 10 {
		t.Errorf("defaults = %d/%d, want 2/10", s.maxConcurrent(), s.keepOutputs())
	}
	s.Settings.MaxConcurrentBuilds = 1
	s.Settings.KeepOutputsPerProfile = 3
	if s.maxConcurrent() != 1 || s.keepOutputs() != 3 {
		t.Errorf("explicit = %d/%d, want 1/3", s.maxConcurrent(), s.keepOutputs())
	}
}

func TestSwapScriptCarriesRollbackWatchdog(t *testing.T) {
	script := swapScript(4321, `C:\Apps\ApkBuilder.new.exe`, `C:\Apps\ApkBuilder.exe`)
	for _, want := range []string{"ApkBuilder.prev.exe", "update-healthy.flag", "AddSeconds(120)", "Stop-Process"} {
		if !strings.Contains(script, want) {
			t.Errorf("swap script missing %q", want)
		}
	}
}

func TestDiagnosticsScrubHidesSecrets(t *testing.T) {
	out := string(scrubSecretsJSON(map[string]any{
		"ntfyTopic": "my-secret-topic", "queueUrl": "https://example.com",
		"nested": map[string]any{"discordWebhook": "https://discord.com/api/webhooks/123/abc"},
	}))
	if strings.Contains(out, "my-secret-topic") || strings.Contains(out, "webhooks/123") {
		t.Errorf("scrub leaked a secret: %s", out)
	}
	if !strings.Contains(out, "example.com") {
		t.Errorf("scrub should keep non-secret values: %s", out)
	}
}
