package main

// AI EDITOR STAMP
// AI: Igor
// Date: 2026-12-03
// Build/Version: 1.1.0
// Change: GitHub account watch — a third watch kind that watches the whole signed-in account: on a five-minute cycle it lists the account's repos, probes the new/changed unwatched ones for an apk_builder.yaml at the default branch root, and offers each hit as a discovery (Home inbox + Watches screen card) with Watch it / Build now / Ignore; a Settings toggle makes discoveries become manifest watches automatically (they still baseline first, so nothing builds until the next push). New backend in discover.go (state in account-watch.json, probed-repo map keyed on pushed_at so unchanged repos cost no calls); repoSummary learned pushed_at. Carries v1.0.3 whole.
// Next AI: update this stamp whenever you change the app — replace the values, never stack a second stamp.

// APK Builder — a Windows desktop program that builds signed Android
// APKs locally (see SPEC.md). A Go single exe serving an embedded web
// UI on 127.0.0.1; nothing is exposed off the machine.
//
// Data lives in the data directory (model.go): profiles.json,
// settings.json, history.json. The signing keystore never enters that
// store; keystore passwords are prompted per build and held in memory
// only, and the GitHub token lives in the OS credential store.

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AppVersion is the user-visible version, matched by versioninfo.json.
const AppVersion = "1.1.0"

//go:embed ui
var uiFS embed.FS

// Server bundles the HTTP handlers with the app state.
type Server struct {
	store   *Store
	builds  *BuildManager
	ingest  *ingestState
	install *installState
	watcher *Watcher       // git watcher (v0.7.0), wired in routes()
	queue   *queueService  // remote build queue (v0.9.13), wired in main()
	folders *folderService // folder watches (v0.9.14), wired in main()
	session string         // session-only GitHub token (never persisted by us)
	pickMu  sync.Mutex     // one native picker dialog at a time

	// Source-ingest job (v0.7.3): receiving a big source zip is
	// minutes of work on a slow disk, so it runs as a job the UI
	// polls for progress instead of one silent request.
	jobMu sync.Mutex
	job   *ingestJob
}

// main boots the store, seeds the worked-example profile on first run,
// picks a free localhost port, and serves until killed.
func main() {
	store, err := LoadStore(DataDir())
	if err != nil {
		fmt.Fprintln(os.Stderr, "APK Builder could not load its data:", err)
		fatalDialog("APK Builder could not load its data: " + err.Error())
		os.Exit(1)
	}
	seedExampleProfile(store)
	seedHouseRemoteProfile(store)
	seedTavVWindowsProfile(store)
	seedPlezyWatch(store)
	applyPersonalSeeds(store) // no-op except in the personal build
	provisionHelpers()        // bundled xz et al. onto the build PATH (Windows)

	srv := &Server{store: store, builds: NewBuildManager(store), ingest: newIngestState(), install: &installState{}}
	srv.queue = newQueueService(srv)    // remote build queue (v0.9.13)
	srv.folders = newFolderService(srv) // folder watches (v0.9.14)
	mux := http.NewServeMux()
	srv.routes(mux)
	// Crash recovery (v1.0.0): a build that was in flight
	// when the app last closed becomes an honest
	// "interrupted" History record before any watcher
	// can dispatch new work.
	srv.recoverInterruptedBuild()

	// Static UI.
	sub, _ := fs.Sub(uiFS, "ui")
	mux.Handle("/", http.FileServer(http.FS(sub)))

	// Single instance (v0.7.5): the app is a local server, so
	// closing the browser tab never stopped it — copies piled
	// up in Task Manager, each holding its own port. If a copy
	// at least as new as this one already serves a port, point
	// the browser at it and exit. An OLDER copy does not take
	// the hand-off: this launch is its upgrade, so it binds
	// the next free port instead.
	handoff := func(candidate int) bool {
		other, ok := probeExistingInstance(candidate)
		if !ok || compareVersions(other, AppVersion) < 0 {
			return false
		}
		url := fmt.Sprintf("http://127.0.0.1:%d/", candidate)
		fmt.Printf("APK Builder %s is already running at %s — opening it there.\n", other, url)
		if os.Getenv("APKBUILDER_NO_BROWSER") == "" {
			if !focusExistingWindow() {
				openBrowser(url)
			}
		}
		return true
	}
	port := 0
	var listener net.Listener
	for candidate := 8791; candidate < 8801; candidate++ {
		if handoff(candidate) {
			return
		}
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", candidate))
		if err == nil {
			listener, port = l, candidate
			break
		}
		if handoff(candidate) { // a twin won the bind race
			return
		}
	}
	if listener == nil {
		fmt.Fprintln(os.Stderr, "APK Builder could not find a free local port (8791-8800).")
		fatalDialog("APK Builder could not find a free local port (8791-8800).")
		os.Exit(1)
	}
	go srv.maybeCheckForUpdate() // throttled self-update check (v0.5.0)
	if srv.watcher != nil {
		go srv.watcher.Run() // git watcher (v0.7.0)
	}
	go srv.queue.Run()    // remote build queue poller (v0.9.13)
	go srv.folders.Run()  // folder watch poller (v0.9.14)
	platformNotifyStart() // tray notifications (v0.9.18); no-op off Windows
	// Close-to-tray (v0.9.20): the window shell asks
	// closeToTrayFn at X time; a tray Quit with no window
	// shell (browser fallback) reaches beginShutdown through
	// quitRequestFn.
	closeToTrayFn = func() bool { return !srv.store.Settings.NoCloseToTray }
	quitRequestFn = srv.beginShutdown
	url := fmt.Sprintf("http://127.0.0.1:%d/", port)
	fmt.Printf("APK Builder %s running at %s\n", AppVersion, url)
	fmt.Printf("Data folder: %s\n", DataDir())
	server := &http.Server{Handler: mux}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	confirmUpdateHealthy()
	// The native window shell (v0.9.11): the app's own window
	// on Windows, unless the operator asked for the browser
	// (APKBUILDER_BROWSER=1) or for no UI at all
	// (APKBUILDER_NO_BROWSER). Closing the window runs the
	// same shutdown as /api/quit. When WebView2 is missing,
	// runAppWindow reports false and the browser opens as
	// before — the app can never end up windowless.
	noUI := os.Getenv("APKBUILDER_NO_BROWSER") != ""
	if !noUI && os.Getenv("APKBUILDER_BROWSER") == "" {
		if runAppWindow(url, func() { srv.beginShutdown() }) {
			return
		}
	}
	if !noUI {
		openBrowser(url)
	}
	if err := <-serveErr; err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// probeExistingInstance reports whether an APK Builder server
// already answers on the port, and which version it runs. The
// update-check JSON always carries the running copy's version
// in its "current" field.
func probeExistingInstance(port int) (string, bool) {
	client := &http.Client{Timeout: 300 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/update/check", port))
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var info updateInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&info); err != nil {
		return "", false
	}
	if info.Current == "" {
		return "", false
	}
	return info.Current, true
}

// openBrowser opens the UI in the default browser.
func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

// seedExampleProfile installs the TavV worked-example profile (SPEC
// section 6) the first time the app runs with no profiles. Two fields
// are deliberately left blank — the keystore path and key alias live
// only on the owner's PC, and the health panel will flag them with
// the fix until he fills them in.
func seedExampleProfile(store *Store) {
	if len(store.Profiles) > 0 {
		return
	}
	base := store.StorageBase()
	p := Profile{
		ID:              NewID(),
		Name:            "TavV",
		RepoURL:         "https://github.com/Tr33oflife/plezy-fork.git",
		DefaultBranch:   "tavv-working",
		WorkFolder:      filepath.Join(base, "work", "TavV"),
		OutputFolder:    filepath.Join(base, "output", "TavV"),
		ExpectedFlutter: "3.47.9",
		CodegenCommand:  "bash scripts/codegen.sh",
		TestCommand:     "flutter test test/features_smart_shuffle test/features_tv_view",
		DartDefines:     map[string]string{"SUPPORTER_MODE": "unlocked"},
		ABIs:            []string{"armeabi-v7a", "arm64-v8a"},
		NamePattern:     DefaultNamePattern,
		ExpectedSigner:  "4716fabc9c8bb7712b467844806587e95085cfa6415fd47cd0aeb26ea56217b8",
		PublishRepo:     "Tr33oflife/tavv-releases",
		TagPattern:      DefaultTagPattern,
	}
	store.Profiles = []Profile{p}
	_ = store.SaveProfiles()
}

// seedHouseRemoteProfile installs the House Remote profile — the
// universal-remote app (Tr33oflife/house-remote, Gradle route) —
// at the owner's ask in v0.3.3. Unlike the TavV example, which
// fills an empty list, this one must also land on installs that
// already have profiles, so it is gated on a persisted settings
// flag: the first run with the flag unset adds the profile
// (unless one already points at that repo) and sets the flag, so
// deleting the profile afterwards sticks. No signing material:
// the project signs itself, so Start asks for no passwords.
func seedHouseRemoteProfile(store *Store) {
	if store.Settings.HouseRemoteSeeded {
		return
	}
	store.Settings.HouseRemoteSeeded = true
	_ = store.SaveSettings()
	for _, p := range store.Profiles {
		if p.RepoURL == "https://github.com/Tr33oflife/house-remote.git" {
			return
		}
	}
	base := store.StorageBase()
	p := Profile{
		ID:            NewID(),
		Name:          "House Remote",
		ProjectType:   "gradle",
		RepoURL:       "https://github.com/Tr33oflife/house-remote.git",
		DefaultBranch: "main",
		WorkFolder:    filepath.Join(base, "work", "HouseRemote"),
		OutputFolder:  filepath.Join(base, "output", "HouseRemote"),
		PublishRepo:   "Tr33oflife/house-remote",
	}
	store.Profiles = append(store.Profiles, p)
	_ = store.SaveProfiles()
}

// seedTavVWindowsProfile installs the TavV Windows profile —
// the Windows-bundle route (v0.9.0) for the same repo the TavV
// Android profile builds. Same gating as the House Remote
// seed: lands once behind a persisted settings flag (including
// on installs that already have profiles), so deleting it
// sticks. Its own work/output folders — it never shares the
// Android profile's clone. No signing material exists on this
// route (Windows builds ship unsigned).
func seedTavVWindowsProfile(store *Store) {
	if store.Settings.TavVWinSeeded {
		return
	}
	store.Settings.TavVWinSeeded = true
	_ = store.SaveSettings()
	for _, p := range store.Profiles {
		if p.Type() == "flutter-win" && p.RepoURL == "https://github.com/Tr33oflife/plezy-fork.git" {
			return
		}
	}
	base := store.StorageBase()
	p := Profile{
		ID:            NewID(),
		Name:          "TavV Windows",
		ProjectType:   "flutter-win",
		RepoURL:       "https://github.com/Tr33oflife/plezy-fork.git",
		DefaultBranch: "tavv-working",
		WorkFolder:    filepath.Join(base, "work", "TavVWindows"),
		OutputFolder:  filepath.Join(base, "output", "TavVWindows"),
		DartDefines:   map[string]string{"SUPPORTER_MODE": "unlocked"},
		PublishRepo:   "Tr33oflife/tavv-releases",
		TagPattern:    DefaultTagPattern,
		WinExeName:    "tavv.exe",
		WinBundleName: "TavV",
	}
	store.Profiles = append(store.Profiles, p)
	_ = store.SaveProfiles()
}

// routes registers every API endpoint.
func (s *Server) routes(mux *http.ServeMux) {
	// The auto-publish chain resolves the GitHub token the same
	// way the manual publish button does.
	s.builds.tokenFn = s.resolveToken
	// The git watcher (v0.7.0) shares the token for commit
	// statuses and private manifest reads.
	s.watcher = NewWatcher(s.store, s.builds)
	s.watcher.tokenFn = s.resolveToken
	// System notifications (v0.9.18): build events reach the
	// owner even when the app is in the background.
	s.builds.notifyFn = s.notify
	s.builds.outFn = s.sendOutbound
	s.watcher.notifyFn = s.notify
	s.builds.soundFn = s.startSound
	s.watcher.soundFn = s.startSound
	mux.HandleFunc("GET /api/profiles", s.handleListProfiles)
	mux.HandleFunc("POST /api/profiles", s.handleSaveProfile)
	mux.HandleFunc("DELETE /api/profiles/{id}", s.handleDeleteProfile)
	mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/settings", s.handlePutSettings)
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/branches", s.handleBranches)
	mux.HandleFunc("POST /api/build", s.handleStartBuild)
	mux.HandleFunc("GET /api/build", s.handleBuildStatus)
	mux.HandleFunc("POST /api/build/cancel", s.handleCancelBuild)
	mux.HandleFunc("POST /api/build/queue/cancel", s.handleCancelQueued)
	mux.HandleFunc("POST /api/quit", s.handleQuit)
	mux.HandleFunc("GET /api/processes", s.handleProcesses)
	mux.HandleFunc("POST /api/processes/kill", s.handleKillProcess)
	mux.HandleFunc("POST /api/build/kill", s.handleKillBuild)
	mux.HandleFunc("GET /api/disk", s.handleDisk)
	mux.HandleFunc("POST /api/version/peek", s.handleVersionPeek)
	mux.HandleFunc("POST /api/version/set", s.handleVersionSet)
	mux.HandleFunc("GET /api/backup/export", s.handleBackupExport)
	mux.HandleFunc("POST /api/demo", s.handleDemo)
	mux.HandleFunc("POST /api/watches/new-project", s.handleNewWatchedProject)
	mux.HandleFunc("POST /api/backup/import", s.handleBackupImport)
	mux.HandleFunc("GET /api/watches", s.handleListWatches)
	mux.HandleFunc("POST /api/watches", s.handleSaveWatch)
	mux.HandleFunc("DELETE /api/watches/{id}", s.handleDeleteWatch)
	mux.HandleFunc("POST /api/watches/poll", s.handleWatchPoll)
	mux.HandleFunc("POST /api/watches/release", s.handleWatchRelease)
	mux.HandleFunc("POST /api/watches/resolve", s.handleWatchResolve)
	mux.HandleFunc("POST /api/watches/dismiss", s.handleWatchDismiss)
	mux.HandleFunc("GET /api/discoveries", s.handleGetDiscoveries)
	mux.HandleFunc("POST /api/discoveries/settings", s.handleDiscoverySettings)
	mux.HandleFunc("POST /api/discoveries/act", s.handleDiscoveryAct)
	mux.HandleFunc("GET /api/history", s.handleHistory)
	mux.HandleFunc("POST /api/publish", s.handlePublish)
	mux.HandleFunc("POST /api/install-tv", s.handleInstallTV)
	mux.HandleFunc("GET /api/queue/status", s.handleQueueStatus)
	mux.HandleFunc("POST /api/queue/token", s.handleQueueSetToken)
	mux.HandleFunc("DELETE /api/queue/token", s.handleQueueDeleteToken)
	mux.HandleFunc("POST /api/queue/release", s.handleQueueRelease)
	mux.HandleFunc("GET /api/results/status", s.handleResultsStatus)
	mux.HandleFunc("POST /api/results/token", s.handleResultsSetToken)
	mux.HandleFunc("DELETE /api/results/token", s.handleResultsDeleteToken)
	mux.HandleFunc("POST /api/notify/test", s.handleNotifyTest)
	mux.HandleFunc("GET /api/folder-watches", s.handleFolderWatches)
	mux.HandleFunc("POST /api/folder-watches", s.handleFolderWatchUpsert)
	mux.HandleFunc("DELETE /api/folder-watches", s.handleFolderWatchDelete)
	mux.HandleFunc("GET /api/token", s.handleTokenStatus)
	mux.HandleFunc("POST /api/token", s.handleSetToken)
	mux.HandleFunc("DELETE /api/token", s.handleDeleteToken)
	// Wizard ingest (drops) and GitHub picking.
	mux.HandleFunc("POST /api/source/zip", s.handleSourceZip)
	mux.HandleFunc("GET /api/source/job", s.handleSourceJob)
	mux.HandleFunc("POST /api/source/folder-start", s.handleSourceFolderStart)
	mux.HandleFunc("POST /api/source/folder-file", s.handleSourceFolderFile)
	mux.HandleFunc("POST /api/source/folder-finish", s.handleSourceFolderFinish)
	mux.HandleFunc("POST /api/keys/upload", s.handleKeyUpload)
	mux.HandleFunc("POST /api/keys/inspect", s.handleInspectKeyfile)
	mux.HandleFunc("POST /api/keys/generate", s.handleGenerateKeystore)
	mux.HandleFunc("GET /api/keys/default-dir", s.handleKeygenDefaultDir)
	mux.HandleFunc("GET /api/github/repos", s.handleGitHubRepos)
	mux.HandleFunc("GET /api/github/branches", s.handleGitHubBranches)
	mux.HandleFunc("POST /api/github/connect/start", s.handleGitHubConnectStart)
	mux.HandleFunc("GET /api/github/connect/status", s.handleGitHubConnectStatus)
	mux.HandleFunc("POST /api/github/connect/cancel", s.handleGitHubConnectCancel)
	mux.HandleFunc("GET /api/pick", s.handlePick)
	mux.HandleFunc("POST /api/open-folder", s.handleOpenFolder)
	mux.HandleFunc("GET /api/defaults", s.handleDefaults)
	mux.HandleFunc("GET /api/update/check", s.handleUpdateCheck)
	mux.HandleFunc("POST /api/update/apply", s.handleUpdateApply)
	mux.HandleFunc("POST /api/storage/move-sources", s.handleMoveSources)
	mux.HandleFunc("POST /api/storage/move-workfolders", s.handleMoveWorkfolders)
	mux.HandleFunc("POST /api/tools/install", s.handleToolInstallStart)
	mux.HandleFunc("GET /api/tools/install", s.handleToolInstallStatus)
	mux.HandleFunc("GET /api/doctor", s.handleDoctor)
	mux.HandleFunc("GET /api/logs/live", s.handleLogLive)
	mux.HandleFunc("GET /api/logs/{id}", s.handleLogByID)
	mux.HandleFunc("GET /api/diagnostics", s.handleDiagnostics)
	mux.HandleFunc("GET /api/caches", s.handleCaches)
	mux.HandleFunc("POST /api/caches/clean", s.handleCachesClean)
	mux.HandleFunc("GET /api/cleanup", s.handleCleanup)
	mux.HandleFunc("POST /api/cleanup/delete-file", s.handleCleanupDeleteFile)
	mux.HandleFunc("POST /api/cleanup/prune-logs", s.handleCleanupPruneLogs)
	mux.HandleFunc("POST /api/profiles/{id}/clean-outputs", s.handleCleanOutputs)
	mux.HandleFunc("GET /api/sources", s.handleListSources)
	mux.HandleFunc("DELETE /api/sources/{name}", s.handleDeleteSource)
}

// serveLogText sends log text as a file download.
func serveLogText(w http.ResponseWriter, filename, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+filename+"\"")
	_, _ = w.Write([]byte(text))
}

// handleLogLive exports the current (or most recent) build's log —
// including while it is still running.
func (s *Server) handleLogLive(w http.ResponseWriter, r *http.Request) {
	run := s.builds.Current()
	if run == nil {
		writeErr(w, http.StatusNotFound, "No build has run yet.")
		return
	}
	name := "build-" + run.StartedAt.Format("2006-01-02-150405") + ".log"
	serveLogText(w, name, run.FullLog())
}

// handleLogByID exports a finished build's saved log from history.
func (s *Server) handleLogByID(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.store.mu.Lock()
	var logFile string
	for _, rec := range s.store.History {
		if rec.ID == id {
			logFile = rec.LogFile
			break
		}
	}
	s.store.mu.Unlock()
	if logFile == "" {
		writeErr(w, http.StatusNotFound, "No saved log for that build.")
		return
	}
	b, err := os.ReadFile(logFile)
	if err != nil {
		writeErr(w, http.StatusNotFound, "The log file is gone: "+logFile)
		return
	}
	serveLogText(w, filepath.Base(logFile), string(b))
}

// handleDoctor runs `flutter doctor` on demand. It is deliberately
// not part of the health panel run (slow, diagnostic only, and a
// second flutter invocation invites the startup-lock pileup).
func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	st := s.store.Settings
	s.store.mu.Unlock()
	tools := resolveTools(st)
	if tools.Flutter == "" {
		writeErr(w, http.StatusBadRequest, "Flutter was not found — doctor has nothing to run.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
	defer cancel()
	out, err := runCaptureTimeout(ctx, tools.Env(), 240*time.Second, tools.Flutter, "doctor")
	if err != nil && strings.TrimSpace(out) == "" {
		writeErr(w, http.StatusBadGateway, "flutter doctor did not run: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"output": strings.TrimSpace(out)})
}

// handleDefaults gives the wizard the machine's default folders, so
// it can prefill work/output paths it could never guess from the
// browser side.
func (s *Server) handleDefaults(w http.ResponseWriter, r *http.Request) {
	base := s.store.StorageBase()
	writeJSON(w, http.StatusOK, map[string]string{
		"workBase":    filepath.Join(base, "work"),
		"outputBase":  filepath.Join(base, "output"),
		"sourcesRoot": filepath.Join(base, "sources"),
		"storageBase": base,
		"dataDir":     DataDir(),
	})
}

// handleMoveSources moves staged/warm source trees from the old
// sources root to the currently configured one and rewrites local
// profile folders that pointed into the old root. It copies first
// and only removes the old trees after every copy has succeeded;
// a build in progress blocks the move. Profiles pointing anywhere
// else are not touched.
func (s *Server) handleMoveSources(w http.ResponseWriter, r *http.Request) {
	if cur := s.builds.Current(); cur != nil && cur.Status == BuildRunning {
		writeErr(w, http.StatusConflict, "A build is running — wait for it to finish before moving sources.")
		return
	}
	var body struct {
		From string `json:"from"`
	}
	if r.Body != nil {
		_ = decodeBody(r, &body)
	}
	oldRoot := filepath.Clean(body.From)
	if body.From == "" {
		// The normal UI flow has just saved the new setting, so the
		// previous staged trees are the ones under the legacy home
		// storage base. A caller may pass another old root explicitly
		// (used by tests and by a future multi-hop move).
		oldRoot = defaultSourcesRoot()
	}
	newRoot := s.store.SourcesRoot()
	if samePath(oldRoot, newRoot) {
		writeJSON(w, http.StatusOK, map[string]any{"moved": 0, "profilesUpdated": 0, "message": "The staged sources are already under the selected storage folder."})
		return
	}
	moved, err := moveDirContents(oldRoot, newRoot)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Moving staged sources failed: "+err.Error())
		return
	}
	updated := 0
	s.store.mu.Lock()
	for i := range s.store.Profiles {
		if s.store.Profiles[i].LocalFolder == "" {
			continue
		}
		if rebased, ok := rebasePath(s.store.Profiles[i].LocalFolder, oldRoot, newRoot); ok {
			s.store.Profiles[i].LocalFolder = rebased
			updated++
		}
	}
	s.store.mu.Unlock()
	if updated > 0 {
		if err := s.store.SaveProfiles(); err != nil {
			writeErr(w, http.StatusInternalServerError, "Sources moved, but saving the updated profiles failed: "+err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"moved": moved, "profilesUpdated": updated, "from": oldRoot, "to": newRoot})
}

// handleMoveWorkfolders moves every profile work folder that
// sits under the old storage base's work/ root into the
// configured storage base's work/ root (v0.3.8 — the v0.3.5
// storage setting only changed DEFAULTS, so existing Git clones
// stayed on C: until this). Each tree is copied first and the
// old copy removed only after its copy succeeds; a profile
// whose clone does not exist yet is simply repointed. Profiles
// whose work folder lives anywhere else are counted as skipped
// and never touched.
func (s *Server) handleMoveWorkfolders(w http.ResponseWriter, r *http.Request) {
	if cur := s.builds.Current(); cur != nil && cur.Status == BuildRunning {
		writeErr(w, http.StatusConflict, "A build is running — wait for it to finish before moving work folders.")
		return
	}
	var body struct {
		From string `json:"from"`
	}
	if r.Body != nil {
		_ = decodeBody(r, &body)
	}
	oldRoot := filepath.Join(DefaultStorageBase(), "work")
	if body.From != "" {
		oldRoot = filepath.Clean(body.From)
	}
	newRoot := filepath.Join(s.store.StorageBase(), "work")
	if samePath(oldRoot, newRoot) {
		writeJSON(w, http.StatusOK, map[string]any{"moved": 0, "profilesUpdated": 0, "skipped": 0, "message": "The work folders are already under the selected storage folder."})
		return
	}
	type pending struct {
		idx          int
		oldPath      string
		newPath      string
		existsOnDisk bool
	}
	var moves []pending
	skipped := 0
	s.store.mu.Lock()
	for i := range s.store.Profiles {
		wf := s.store.Profiles[i].WorkFolder
		if wf == "" {
			continue
		}
		if rebased, ok := rebasePath(wf, oldRoot, newRoot); ok {
			moves = append(moves, pending{idx: i, oldPath: wf, newPath: rebased, existsOnDisk: dirExists(wf)})
		} else {
			skipped++
		}
	}
	s.store.mu.Unlock()
	moved := 0
	for _, m := range moves {
		if m.existsOnDisk {
			if _, err := os.Stat(m.newPath); err == nil {
				writeErr(w, http.StatusInternalServerError, "Moving work folders stopped: "+m.newPath+" already exists. Nothing further was moved.")
				return
			}
			if err := copyTree(m.oldPath, m.newPath); err != nil {
				writeErr(w, http.StatusInternalServerError, "Copying "+m.oldPath+" failed: "+err.Error())
				return
			}
			moved++
		}
	}
	// All copies succeeded: remove the old trees, then repoint.
	for _, m := range moves {
		if m.existsOnDisk {
			_ = os.RemoveAll(m.oldPath)
		}
	}
	s.store.mu.Lock()
	for _, m := range moves {
		s.store.Profiles[m.idx].WorkFolder = m.newPath
	}
	s.store.mu.Unlock()
	if len(moves) > 0 {
		if err := s.store.SaveProfiles(); err != nil {
			writeErr(w, http.StatusInternalServerError, "Work folders moved, but saving the updated profiles failed: "+err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"moved": moved, "profilesUpdated": len(moves), "skipped": skipped, "from": oldRoot, "to": newRoot})
}

// rebasePath replaces an old root prefix with a new one.
func rebasePath(path, oldRoot, newRoot string) (string, bool) {
	cleanPath := filepath.Clean(path)
	cleanOld := filepath.Clean(oldRoot)
	if samePath(cleanPath, cleanOld) {
		return filepath.Clean(newRoot), true
	}
	prefix := cleanOld + string(os.PathSeparator)
	if len(cleanPath) > len(prefix) && strings.EqualFold(cleanPath[:len(prefix)], prefix) {
		return filepath.Join(newRoot, cleanPath[len(prefix):]), true
	}
	return "", false
}

// moveDirContents copies every child of from into to, verifies a
// copied file count, then removes the old children. Missing source
// folder is a successful no-op because a fresh storage location
// may not have any staged trees yet.
func moveDirContents(from, to string) (int, error) {
	entries, err := os.ReadDir(from)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		return 0, err
	}
	moved := 0
	for _, e := range entries {
		src := filepath.Join(from, e.Name())
		dst := filepath.Join(to, e.Name())
		if _, err := os.Stat(dst); err == nil {
			return moved, fmt.Errorf("%s already exists in the new storage folder", e.Name())
		}
		if err := copyTree(src, dst); err != nil {
			return moved, err
		}
		moved++
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(from, e.Name())); err != nil {
			return moved, err
		}
	}
	return moved, nil
}

// copyTree recursively copies a file or directory.
func copyTree(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return copyFile(src, dst)
	}
	if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// handlePick shows a native file/folder dialog (Windows build) and
// returns the chosen path; {cancelled:true} when nothing was chosen.
// One dialog at a time: a second request while one is open gets a
// named error instead of stacking another dialog.
func (s *Server) handlePick(w http.ResponseWriter, r *http.Request) {
	if !s.pickMu.TryLock() {
		writeErr(w, http.StatusConflict, "A file dialog is already open — look for it in front of your windows or on the taskbar, choose or cancel it, then try again.")
		return
	}
	defer s.pickMu.Unlock()
	kind := r.URL.Query().Get("kind")
	var path string
	var err error
	if kind == "folder" {
		path, err = PickFolder()
	} else {
		label := r.URL.Query().Get("label")
		if label == "" {
			label = "File"
		}
		var exts []string
		if e := r.URL.Query().Get("exts"); e != "" {
			exts = strings.Split(e, ",")
		}
		path, err = PickFile(label, exts)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "cancelled": path == ""})
}

// handleOpenFolder opens a folder in the platform's file browser.
func (s *Server) handleOpenFolder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeBody(r, &body); err != nil || body.Path == "" {
		writeErr(w, http.StatusBadRequest, "No folder given.")
		return
	}
	if !dirExists(body.Path) {
		writeErr(w, http.StatusBadRequest, "That folder does not exist: "+body.Path)
		return
	}
	if err := openFolderNative(body.Path); err != nil {
		writeErr(w, http.StatusInternalServerError, "Opening the folder failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"opened": true})
}

// --- JSON helpers ------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func decodeBody(r *http.Request, v any) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

// --- Profiles ----------------------------------------------------------

func (s *Server) handleListProfiles(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.Profiles)
}

// handleSaveProfile creates or replaces a profile (matched by id;
// an empty id creates a new one).
func (s *Server) handleSaveProfile(w http.ResponseWriter, r *http.Request) {
	var p Profile
	if err := decodeBody(r, &p); err != nil {
		writeErr(w, http.StatusBadRequest, "That profile data could not be read.")
		return
	}
	if p.ID == "" {
		p.ID = NewID()
	}
	s.store.mu.Lock()
	replaced := false
	for i, existing := range s.store.Profiles {
		if existing.ID == p.ID {
			s.store.Profiles[i] = p
			replaced = true
		}
	}
	if !replaced {
		s.store.Profiles = append(s.store.Profiles, p)
	}
	s.store.mu.Unlock()
	if err := s.store.SaveProfiles(); err != nil {
		writeErr(w, http.StatusInternalServerError, "Saving the profile failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleDeleteProfile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.store.mu.Lock()
	out := s.store.Profiles[:0]
	for _, p := range s.store.Profiles {
		if p.ID != id {
			out = append(out, p)
		}
	}
	s.store.Profiles = out
	s.store.mu.Unlock()
	if err := s.store.SaveProfiles(); err != nil {
		writeErr(w, http.StatusInternalServerError, "Deleting the profile failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// --- Settings ----------------------------------------------------------

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.Settings)
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var st Settings
	if err := decodeBody(r, &st); err != nil {
		writeErr(w, http.StatusBadRequest, "That settings data could not be read.")
		return
	}
	s.store.mu.Lock()
	// The settings form does not carry the seed flags; a save from
	// the UI must never clear them and resurrect deleted seeds.
	st.HouseRemoteSeeded = st.HouseRemoteSeeded || s.store.Settings.HouseRemoteSeeded
	st.PlezyWatchSeeded = st.PlezyWatchSeeded || s.store.Settings.PlezyWatchSeeded
	st.TavVWinSeeded = st.TavVWinSeeded || s.store.Settings.TavVWinSeeded
	// The account-watch toggles live on the Watches screen's
	// own card (v1.1.0); the settings form does not carry
	// them, so a form save must not clear them either.
	st.AccountWatchEnabled = st.AccountWatchEnabled || s.store.Settings.AccountWatchEnabled
	st.AccountWatchAuto = st.AccountWatchAuto || s.store.Settings.AccountWatchAuto
	s.store.Settings = st
	s.store.mu.Unlock()
	if err := s.store.SaveSettings(); err != nil {
		writeErr(w, http.StatusInternalServerError, "Saving settings failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// --- Health ------------------------------------------------------------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	var profile *Profile
	if id := r.URL.Query().Get("profileId"); id != "" {
		if p, ok := s.store.FindProfile(id); ok {
			profile = &p
		}
	}
	report := RunHealth(r.Context(), s.store.Settings, profile)
	writeJSON(w, http.StatusOK, report)
}

// --- Branches ----------------------------------------------------------

// handleBranches lists a profile repo's remote branches for the build
// screen's branch picker.
func (s *Server) handleBranches(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("profileId")
	profile, ok := s.store.FindProfile(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "Profile not found.")
		return
	}
	tools := resolveTools(s.store.Settings)
	if tools.Git == "" {
		writeErr(w, http.StatusBadRequest, "Git was not found — see the Health panel.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	out, err := captureCommand(ctx, tools.Env(), "", tools.Git, "ls-remote", "--heads", authedGitURL(s.resolveToken(), profile.RepoURL))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "Listing branches failed: "+firstLine(out))
		return
	}
	var branches []string
	for _, line := range strings.Split(out, "\n") {
		parts := strings.Fields(line)
		if len(parts) == 2 && strings.HasPrefix(parts[1], "refs/heads/") {
			branches = append(branches, strings.TrimPrefix(parts[1], "refs/heads/"))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"branches": branches})
}

// --- Build -------------------------------------------------------------

func (s *Server) handleStartBuild(w http.ResponseWriter, r *http.Request) {
	var req BuildRequest
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "That build request could not be read.")
		return
	}
	// A History Retry (v0.9.33) re-applies the original
	// record's publish intent: a watcher dispatch that
	// published must not come back from Retry as a
	// build that silently doesn't.
	if req.FromRecordID != "" && req.PublishOverride == nil {
		for i := range s.store.History {
			if s.store.History[i].ID == req.FromRecordID {
				if ov := retryPublishOverride(&s.store.History[i]); ov != nil {
					req.PublishOverride = ov
				}
				break
			}
		}
	}
	run, err := s.builds.Start(req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	resp := map[string]any{"buildId": run.ID, "queued": run.Status == BuildQueued}
	if run.Status == BuildQueued {
		for i, q := range s.builds.Queue() {
			if q.ID == run.ID {
				resp["position"] = i + 1
			}
		}
	}
	writeJSON(w, http.StatusAccepted, resp)
}

// handleBuildStatus returns the current run's snapshot. ?since=N
// returns only log lines from index N onward, so the UI can poll a
// long Gradle log without re-downloading it every second.
func (s *Server) handleBuildStatus(w http.ResponseWriter, r *http.Request) {
	// Parked counts ride along (v0.9.17) so the UI's global
	// build watcher can show a waiting-for-password chip
	// without polling two more endpoints.
	parked := map[string]any{"watch": 0, "queue": 0}
	if s.watcher != nil {
		n := 0
		s.store.mu.Lock()
		for _, e := range s.store.Ledger {
			if e.State == LedgerNeedsPassword || e.State == LedgerNeedsProfile {
				n++
			}
		}
		s.store.mu.Unlock()
		parked["watch"] = n
	}
	if s.queue != nil {
		parked["queue"] = s.queue.parkedCount()
	}
	run := s.builds.Current()
	if run == nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "idle", "queue": s.builds.Queue(), "parked": parked})
		return
	}
	snap := run.Snapshot()
	snap["queue"] = s.builds.Queue()
	snap["parked"] = parked
	if sinceStr := r.URL.Query().Get("since"); sinceStr != "" {
		if since, err := strconv.Atoi(sinceStr); err == nil {
			lines, _ := snap["lines"].([]string)
			if since >= 0 && since < len(lines) {
				snap["lines"] = lines[since:]
			} else if since >= len(lines) {
				snap["lines"] = []string{}
			}
			snap["lineBase"] = since
		}
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleCancelBuild(w http.ResponseWriter, r *http.Request) {
	if s.builds.Cancel() {
		writeJSON(w, http.StatusOK, map[string]bool{"cancelling": true})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"cancelling": false})
}

// handleCancelQueued removes one waiting build from the queue.
func (s *Server) handleCancelQueued(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := decodeBody(r, &body); err != nil || body.ID == "" {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	if !s.builds.CancelQueued(body.ID) {
		writeErr(w, http.StatusNotFound, "That queued build is gone — it may have already started.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": true})
}

// handleQuit is the supported way out (v0.7.5). The app is a
// local server: closing the browser tab never stopped it, and
// copies piled up in Task Manager. A running build is cancelled
// first (best effort, bounded) so its process tree is not
// orphaned, then the process exits.
func (s *Server) handleQuit(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"quitting": true})
	go func() {
		time.Sleep(400 * time.Millisecond) // let the response reach the page
		s.beginShutdown()
	}()
}

// beginShutdown is the one way out (v0.9.11): cancel a running
// build (best effort, bounded) so its process tree is not
// orphaned, then exit. /api/quit and the window's X both end
// here.
func (s *Server) beginShutdown() {
	platformNotifyStop()
	if cur := s.builds.Current(); cur != nil && cur.Status == BuildRunning {
		s.builds.Cancel()
		select {
		case <-cur.done:
		case <-time.After(3 * time.Second):
		}
	}
	os.Exit(0)
}

// handleProcesses serves the Processes view (v0.8.0): the
// manager's runs (current + queued, however they were
// started), the app's live child processes, and a scan of
// the machine's other build-tool processes — the rows a
// page refresh, a second build, or a zombie hunt needs.
func (s *Server) handleProcesses(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"builds":   s.builds.RunsStatus(),
		"children": procs.list(),
		"system":   scanToolProcesses(procs.pidSet()),
	})
}

// handleKillProcess ends one OS process (and its children).
// Only pids the Processes view could show are accepted: the
// app's own registered children, or a process from a fresh
// scan's tool whitelist — and never the app itself.
func (s *Server) handleKillProcess(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PID int `json:"pid"`
	}
	if err := decodeBody(r, &body); err != nil || body.PID <= 0 {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	if body.PID == os.Getpid() {
		writeErr(w, http.StatusBadRequest, "That is APK Builder itself — use Quit instead.")
		return
	}
	allowed := procs.has(body.PID)
	if !allowed {
		for _, p := range scanToolProcesses(procs.pidSet()) {
			if p.PID == body.PID {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		writeErr(w, http.StatusNotFound, "That process is not one of the build-tool processes this page tracks.")
		return
	}
	killPID(body.PID)
	procs.remove(body.PID)
	writeJSON(w, http.StatusOK, map[string]bool{"killed": true})
}

// handleKillBuild force-ends one build run (the Processes
// view's zombie escape hatch): a queued run is removed; a
// running run is cancelled and, if its goroutine is wedged,
// finalized from outside.
func (s *Server) handleKillBuild(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := decodeBody(r, &body); err != nil || body.ID == "" {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	if !s.builds.KillRun(body.ID) {
		writeErr(w, http.StatusNotFound, "That build is not running or queued.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"killed": true})
}

// handleDisk reports the free space on the volume holding a path,
// walking up to the nearest existing folder first (the output
// folder may not exist yet). Used by the Step 2 disk line.
func (s *Server) handleDisk(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if strings.TrimSpace(path) == "" {
		writeErr(w, http.StatusBadRequest, "No path given.")
		return
	}
	p := filepath.Clean(path)
	for p != "" && !dirExists(p) {
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	free, err := FreeDiskBytes(p)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "Could not read free space for "+path+": "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "freeBytes": free})
}

// --- History -----------------------------------------------------------

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.History)
}

// --- Publish + token ---------------------------------------------------

// resolveToken finds the GitHub token: the OS credential store first,
// then the session-only token.
func (s *Server) resolveToken() string {
	if tok, err := LoadGitHubToken(); err == nil && tok != "" {
		return s.freshGitHubToken(tok)
	}
	return s.session
}

func (s *Server) handleTokenStatus(w http.ResponseWriter, r *http.Request) {
	stored, _ := LoadGitHubToken()
	writeJSON(w, http.StatusOK, map[string]any{
		"hasStored":  stored != "",
		"hasSession": s.session != "",
		"storeKind":  map[bool]string{true: "Windows Credential Manager", false: "this session only (no OS credential store in this build)"}[CredentialStoreAvailable()],
	})
}

func (s *Server) handleSetToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token    string `json:"token"`
		Remember bool   `json:"remember"`
	}
	if err := decodeBody(r, &body); err != nil || strings.TrimSpace(body.Token) == "" {
		writeErr(w, http.StatusBadRequest, "Paste a GitHub token first.")
		return
	}
	s.session = strings.TrimSpace(body.Token)
	if body.Remember {
		// A pasted token replaces the OAuth login: its
		// refresh token and expiry no longer apply (v0.9.30).
		_ = DeleteGitHubRefreshToken()
		s.setGitHubTokenExpiry("")
		if err := StoreGitHubToken(s.session); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := verifyStoredToken(LoadGitHubToken, s.session); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"saved": true})
}

func (s *Server) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	s.session = ""
	_ = DeleteGitHubToken()
	_ = DeleteGitHubRefreshToken()
	s.setGitHubTokenExpiry("")
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// handlePublish publishes one history record to its profile's target.
func (s *Server) handlePublish(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RecordID string `json:"recordId"`
		Notes    string `json:"notes"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That publish request could not be read.")
		return
	}
	var record *BuildRecord
	for i := range s.store.History {
		if s.store.History[i].ID == body.RecordID {
			record = &s.store.History[i]
			break
		}
	}
	if record == nil {
		writeErr(w, http.StatusNotFound, "Build record not found.")
		return
	}
	if record.Status != BuildSucceeded {
		writeErr(w, http.StatusBadRequest, "Only a succeeded, verified build can be published.")
		return
	}
	profile, ok := s.store.FindProfile(record.ProfileID)
	if !ok {
		writeErr(w, http.StatusNotFound, "The build's profile no longer exists.")
		return
	}
	result, err := PublishBuild(r.Context(), profile, *record, s.resolveToken(), body.Notes)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	record.Published = result.ReleaseURL
	_ = s.store.SaveHistory()
	writeJSON(w, http.StatusOK, result)
}
