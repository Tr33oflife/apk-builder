package main

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// v1.1.0 account watch: the discovery cycle lists the account's
// repos, probes the unwatched ones for apk_builder.yaml, and
// records discoveries — without re-probing unchanged repos,
// without offering watched or ignored repos, and (in auto mode)
// by creating the manifest watch on sight.

type fakeAccount struct {
	probes map[string]int
}

func (f *fakeAccount) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/user/repos", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[
			{"full_name":"me/with-manifest","private":true,"default_branch":"main","clone_url":"https://github.com/me/with-manifest.git","pushed_at":"2026-12-01T00:00:00Z"},
			{"full_name":"me/plain","private":false,"default_branch":"main","clone_url":"https://github.com/me/plain.git","pushed_at":"2026-12-01T00:00:00Z"},
			{"full_name":"me/already-watched","private":true,"default_branch":"main","clone_url":"https://github.com/me/already-watched.git","pushed_at":"2026-12-01T00:00:00Z"}
		]`)
	})
	mux.HandleFunc("/repos/", func(w http.ResponseWriter, r *http.Request) {
		repo := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/contents/apk_builder.yaml")
		f.probes[repo]++
		if repo == "me/with-manifest" || repo == "me/already-watched" {
			content := base64.StdEncoding.EncodeToString([]byte("profile: WithManifest\n"))
			fmt.Fprintf(w, `{"content":%q}`, content)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	})
	return mux
}

func discoverySetup(t *testing.T, auto bool) (*Store, *Watcher, *fakeAccount) {
	t.Helper()
	fa := &fakeAccount{probes: map[string]int{}}
	srv := httptest.NewServer(fa.handler())
	t.Cleanup(srv.Close)
	old := GitHubAPIBase
	GitHubAPIBase = srv.URL
	t.Cleanup(func() { GitHubAPIBase = old })

	store, err := LoadStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.Settings.AccountWatchEnabled = true
	store.Settings.AccountWatchAuto = auto
	// One repo is already covered by a bound watch.
	store.Watches = append(store.Watches, WatchEntry{ID: "w0", Repo: "me/already-watched", Branch: "main", Mode: "bound", RefKind: "branch", Action: "build", Enabled: true})
	w := NewWatcher(store, nil)
	w.tokenFn = func() string { return "tok" }
	return store, w, fa
}

func TestDiscoveryFindsManifestRepo(t *testing.T) {
	store, w, fa := discoverySetup(t, false)
	w.runDiscovery()
	if len(store.AccountWatch.Discoveries) != 1 {
		t.Fatalf("discoveries = %v, want exactly the manifest repo", store.AccountWatch.Discoveries)
	}
	d := store.AccountWatch.Discoveries[0]
	if d.Repo != "me/with-manifest" || d.State != DiscoveryPending || d.Profile != "WithManifest" || d.Branch != "main" {
		t.Errorf("discovery = %+v", d)
	}
	if len(store.Watches) != 1 {
		t.Errorf("no watch should be created in ask-first mode, watches = %v", store.Watches)
	}
	// Second cycle: nothing changed, so nothing is re-probed.
	w.runDiscovery()
	if fa.probes["me/plain"] != 1 || fa.probes["me/with-manifest"] != 1 {
		t.Errorf("unchanged repos were re-probed: %v", fa.probes)
	}
	if fa.probes["me/already-watched"] != 0 {
		t.Errorf("a covered repo was probed: %v", fa.probes)
	}
}

func TestDiscoveryAutoCreatesWatch(t *testing.T) {
	store, w, _ := discoverySetup(t, true)
	w.runDiscovery()
	if len(store.Watches) != 2 {
		t.Fatalf("auto mode should add one watch, watches = %v", store.Watches)
	}
	added := store.Watches[1]
	if added.Repo != "me/with-manifest" || added.Mode != "manifest" || !added.Enabled || added.Baselined {
		t.Errorf("auto watch = %+v (must be an enabled, unbaselined manifest watch)", added)
	}
	if got := store.AccountWatch.discoveryFor("me/with-manifest"); got == nil || got.State != DiscoveryWatched {
		t.Errorf("discovery state = %+v, want watched", got)
	}
}

func TestDiscoveryIgnoreIsSticky(t *testing.T) {
	store, w, _ := discoverySetup(t, false)
	w.runDiscovery()
	store.setDiscoveryState("me/with-manifest", "main", "WithManifest", DiscoveryIgnored)
	// Even with a fresh pushed_at, an ignored repo is not re-offered.
	store.mu.Lock()
	store.AccountWatch.Probed["me/with-manifest"] = ""
	store.mu.Unlock()
	w.runDiscovery()
	if got := store.AccountWatch.discoveryFor("me/with-manifest"); got == nil || got.State != DiscoveryIgnored {
		t.Errorf("ignored discovery changed state: %+v", got)
	}
}

func TestDiscoveryActWatchAndIgnore(t *testing.T) {
	store, _, _ := discoverySetup(t, false)
	store.setDiscoveryState("me/new-app", "main", "NewApp", DiscoveryPending)
	entry, created := store.addManifestWatch("me/new-app", "main")
	if !created || entry.Mode != "manifest" || !entry.Enabled {
		t.Errorf("addManifestWatch = %+v created=%v", entry, created)
	}
	if _, again := store.addManifestWatch("me/new-app", "main"); again {
		t.Error("addManifestWatch created a duplicate for a covered repo")
	}
}
