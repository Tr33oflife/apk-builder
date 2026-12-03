package main

// Data model and on-disk storage for APK Builder.
//
// Everything the app persists lives in one data directory:
//   - profiles.json  — project profiles (SPEC section 6). Never contains
//     passwords or tokens; keystore passwords are prompted per build and
//     the GitHub token lives in the OS credential store (see cred_*.go).
//   - settings.json  — app-level tool path overrides.
//   - history.json   — finished build records (SPEC section 10).
//
// The data directory is %APPDATA%\ApkBuilder on Windows. The
// APKBUILDER_DATA_DIR environment variable overrides it, which the test
// suite and the Linux smoke run use to stay out of the real store.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// ABIs the builder knows how to target, mapped to the Flutter
// --target-platform value and the version-code offset field name.
var knownABIs = []struct {
	Slug     string // file-name / Android ABI name, e.g. armeabi-v7a
	Platform string // flutter --target-platform value, e.g. android-arm
}{
	{"armeabi-v7a", "android-arm"},
	{"arm64-v8a", "android-arm64"},
	{"x86_64", "android-x64"},
}

// PlatformForABI returns the Flutter --target-platform value for an ABI
// slug, or "" when the ABI is unknown.
func PlatformForABI(slug string) string {
	for _, a := range knownABIs {
		if a.Slug == slug {
			return a.Platform
		}
	}
	return ""
}

// Source modes for a profile.
const (
	SourceGit   = "git"   // clone/pull from RepoURL into WorkFolder
	SourceLocal = "local" // build in place in LocalFolder, no git sync
)

// Profile is one buildable project (SPEC section 6). All fields are data;
// nothing project-specific may live in code.
type Profile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// ProjectType selects the build route: "flutter" (the
	// original, default for every pre-v0.2.0 profile) or "gradle"
	// for a standalone Android Gradle project (native Kotlin/Java
	// apps — v0.2.0, built for the House Remote project).
	ProjectType     string            `json:"projectType"`
	SourceMode      string            `json:"sourceMode"` // "" means git (pre-v0.1.1 profiles)
	RepoURL         string            `json:"repoUrl"`
	DefaultBranch   string            `json:"defaultBranch"`
	WorkFolder      string            `json:"workFolder"`                // persistent clone location (git mode)
	LocalFolder     string            `json:"localFolder"`               // build-in-place folder (local mode)
	OutputFolder    string            `json:"outputFolder"`              // finished APKs + logs
	DeliverFolderID string            `json:"deliverFolderId,omitempty"` // folder watch (v0.9.14) that receives this profile's finished APKs
	ExpectedFlutter string            `json:"expectedFlutter"`
	CodegenCommand  string            `json:"codegenCommand"` // optional, run via shell
	TestCommand     string            `json:"testCommand"`    // optional, run via shell
	DartDefines     map[string]string `json:"dartDefines"`    // key=value pairs
	ABIs            []string          `json:"abis"`           // selected ABI slugs
	VersionOffsets  map[string]int    `json:"versionOffsets"` // EXTRA per-ABI versionCode offset, beyond Flutter's split-per-abi code*1000
	NamePattern     string            `json:"namePattern"`    // e.g. <Name>-<versionName>-<versionCode>-<abi>.apk
	KeystorePath    string            `json:"keystorePath"`   // on this PC only
	KeyFilePath     string            `json:"keyFilePath"`    // optional key.properties-style file the passwords/alias are read from
	KeyAlias        string            `json:"keyAlias"`
	ExpectedSigner  string            `json:"expectedSigner"`        // signer cert SHA-256 hex (a fingerprint, not key material)
	PublishRepo     string            `json:"publishRepo"`           // optional "owner/repo"
	AlsoBuildID     string            `json:"alsoBuildId,omitempty"` // profile built right after this one succeeds (v0.9.25)
	TagPattern      string            `json:"tagPattern"`            // e.g. v<versionName>-<versionCode>
	// Post-build chain (v0.6.0): after a successful, verified
	// build, publish and/or install to the TV automatically.
	// TVAddress is the per-profile install target (the wizard
	// also remembers the last typed address in the browser).
	AutoPublish bool   `json:"autoPublish"`
	AutoInstall bool   `json:"autoInstall"`
	TVAddress   string `json:"tvAddress,omitempty"`
	// WatchPaused (v0.7.0) pauses git-watch builds for this
	// profile without touching the watch registration.
	WatchPaused bool `json:"watchPaused"`
	// Unsigned (v0.7.0) marks a profile that deliberately
	// builds without signing material (watched-build flow:
	// the owner chose "build unsigned"). Validation and
	// signing resolution are waived; receipts record it.
	Unsigned bool `json:"unsigned,omitempty"`
	// Windows route (v0.9.0, ProjectType "flutter-win"):
	// WinExeName is the bundle's executable (e.g. "tavv.exe");
	// blank means "the single .exe in the Release folder".
	// WinBundleName is the published bundle's display name —
	// the zip is <WinBundleName>-<versionName>-<versionCode>-windows-x64.zip.
	WinExeName    string `json:"winExeName,omitempty"`
	WinBundleName string `json:"winBundleName,omitempty"`
}

// DefaultNamePattern is used when a profile leaves the pattern empty.
const DefaultNamePattern = "<Name>-<versionName>-<versionCode>-<abi>.apk"

// DefaultTagPattern is used when a profile leaves the tag pattern empty.
const DefaultTagPattern = "v<versionName>-<versionCode>"

// Mode returns the profile's effective source mode ("" is git, for
// profiles saved before source modes existed).
func (p *Profile) Mode() string {
	if p.SourceMode == SourceLocal {
		return SourceLocal
	}
	return SourceGit
}

// EffectiveWorkFolder is where the build runs: the local folder in
// local mode, the clone in git mode.
func (p *Profile) EffectiveWorkFolder() string {
	if p.Mode() == SourceLocal {
		return p.LocalFolder
	}
	return p.WorkFolder
}

// Validate checks a profile for the fields a build cannot proceed
// without. It returns a plain-language problem, or "" when valid.
// Type returns the profile's build route, defaulting to flutter
// for profiles written before routes existed.
func (p *Profile) Type() string {
	switch p.ProjectType {
	case "gradle", "go", "flutter-win":
		return p.ProjectType
	}
	return "flutter"
}

func (p *Profile) Validate() string {
	if strings.TrimSpace(p.Name) == "" {
		return "The profile needs a name."
	}
	if p.Mode() == SourceLocal {
		if strings.TrimSpace(p.LocalFolder) == "" {
			return "The profile needs the local source folder to build in."
		}
	} else {
		if strings.TrimSpace(p.RepoURL) == "" {
			return "The profile needs a repository URL."
		}
		if strings.TrimSpace(p.WorkFolder) == "" {
			return "The profile needs a work folder for its clone."
		}
	}
	if strings.TrimSpace(p.OutputFolder) == "" {
		return "The profile needs an output folder."
	}
	if p.Type() == "gradle" || p.Type() == "go" || p.Type() == "flutter-win" {
		// Gradle route: the project's own build decides its APKs
		// (splits, flavors) and may sign itself. Go route: a plain
		// go build, unsigned by the owner's standing ruling.
		// Windows route: one x64 bundle, unsigned by the same
		// ruling. None of them needs an ABI selection or signing
		// material here.
		return ""
	}
	if len(p.ABIs) == 0 {
		return "Pick at least one ABI to build."
	}
	for _, abi := range p.ABIs {
		if PlatformForABI(abi) == "" {
			return "Unknown ABI: " + abi
		}
	}
	// Signing can come from a keyfile (which names the keystore and
	// alias itself) or from the profile's own keystore + alias fields.
	// An Unsigned profile (v0.7.0 watched builds, owner's explicit
	// choice) waives the requirement entirely.
	if strings.TrimSpace(p.KeyFilePath) == "" && !p.Unsigned {
		if strings.TrimSpace(p.KeystorePath) == "" {
			return "The profile needs the path to its signing keystore on this PC (or a keyfile)."
		}
		if strings.TrimSpace(p.KeyAlias) == "" {
			return "The profile needs its key alias (or a keyfile that carries it)."
		}
	}
	if p.PublishRepo != "" && !regexp.MustCompile(`^[^/\s]+/[^/\s]+$`).MatchString(p.PublishRepo) {
		return "The publish target must look like owner/repo."
	}
	return ""
}

// Settings holds app-level tool locations. Empty means "find it on PATH
// / in the environment", which the health panel then verifies.
type Settings struct {
	GitPath     string `json:"gitPath"`
	FlutterPath string `json:"flutterPath"` // path to the flutter executable
	JavaHome    string `json:"javaHome"`
	AndroidSDK  string `json:"androidSdk"` // SDK root (ANDROID_HOME)
	GoPath      string `json:"goPath"`     // path to the go executable (Go route, v0.3.0)
	// WinFlutterPath (v0.9.0) points at the SEPARATE Flutter
	// SDK the Windows route uses — pinned to 3.47.1 (the
	// patched DComp engine exists for that version only) and
	// never the Android route's SDK.
	WinFlutterPath string `json:"winFlutterPath,omitempty"`
	// GitHubClientID (v0.9.5) is the OAuth App client id for the
	// GitHub device-flow login. It is a public identifier (the
	// flow has no secret); a value here overrides the id baked
	// into the release, so the login can be switched on the
	// moment the owner registers the app — no rebuild needed.
	GitHubClientID string `json:"githubClientId,omitempty"`
	// Remote build queue (v0.9.13): when enabled, the app polls
	// this Worker URL for posted build jobs. The token itself
	// lives in the credential store (ApkBuilder/QueueToken),
	// never in settings.
	QueueEnabled bool   `json:"queueEnabled,omitempty"`
	QueueURL     string `json:"queueUrl,omitempty"`
	// Account watch (v1.1.0): when enabled, the app lists the
	// signed-in GitHub account's repos on a slow cycle and
	// offers any unwatched repo carrying apk_builder.yaml as
	// a discovery. Auto skips the offer: the repo becomes a
	// manifest watch on sight (it still baselines first, so
	// nothing builds until the next push). Set from the
	// Watches screen's own card, never from the settings form.
	AccountWatchEnabled bool `json:"accountWatchEnabled,omitempty"`
	AccountWatchAuto    bool `json:"accountWatchAuto,omitempty"`
	// MaxConcurrentBuilds (v1.0.0): the resource guardrail —
	// how many builds may run at once (a paired also-build
	// counts). 0 means the default of 2. The sequential
	// queue is unaffected: it is the overflow.
	MaxConcurrentBuilds int `json:"maxConcurrentBuilds,omitempty"`
	// KeepOutputsPerProfile (v1.0.0): disk discipline — how
	// many finished builds' artifacts (APKs + build logs)
	// are kept per profile; older ones are pruned at the
	// next finalize. 0 means the default of 10.
	KeepOutputsPerProfile int `json:"keepOutputsPerProfile,omitempty"`
	// Outbound build notifications (v0.9.31): the events
	// the tray balloons already announce (grabbed,
	// started, succeeded, failed) also leave the PC —
	// to the owner's phone via ntfy, to a Discord
	// channel via webhook, and, for finished builds,
	// to the results relay Igor reads. Empty fields
	// mean the channel is off. The relay token lives
	// in the credential store (ApkBuilder/ResultsToken),
	// never in settings, like the queue token.
	NotifyNtfyTopic      string `json:"notifyNtfyTopic,omitempty"`
	NotifyDiscordWebhook string `json:"notifyDiscordWebhook,omitempty"`
	NotifyMuted          bool   `json:"notifyMuted,omitempty"`
	ResultsEnabled       bool   `json:"resultsEnabled,omitempty"`
	// ParallelChainBuilds (v0.9.37): a pinned build
	// whose profile names an also-build target starts
	// that target at the same time, in the manager's
	// pair slot, instead of chaining it after success.
	// The leg publishes only if the main build succeeds.
	ParallelChainBuilds bool   `json:"parallelChainBuilds,omitempty"`
	ResultsURL          string `json:"resultsUrl,omitempty"`
	// MuteNotifications (v0.9.18) turns OFF the Windows tray
	// notifications for background build events (grabbed,
	// finished, parked). The zero value keeps them ON — the
	// owner's ask was to be notified.
	MuteNotifications bool `json:"muteNotifications,omitempty"`
	// MuteStartSound (v0.9.19) turns OFF the system sound
	// played when a background build is grabbed (started,
	// queued, or parked for its password). Zero value = the
	// sound plays — the owner's ask.
	MuteStartSound bool `json:"muteStartSound,omitempty"`
	// NoCloseToTray (v0.9.20) turns OFF close-to-tray: with
	// it set, the window's X quits the app as it did before
	// v0.9.20. Zero value = closing the window sends the app
	// to the system tray, still running — the owner's ask.
	NoCloseToTray bool `json:"noCloseToTray,omitempty"`
	// StorageBase is the root for new project work folders, output
	// folders and staged/dropped sources. Empty keeps the legacy
	// ~/ApkBuilder location (usually the fragile system drive).
	// Existing profiles keep their own absolute paths until their
	// staged trees are explicitly moved from Settings.
	StorageBase string `json:"storageBase,omitempty"`
	// KeepKotlinIncremental leaves Kotlin's incremental compilation
	// on. It is OFF by default (zero value): on Windows the Kotlin
	// daemon's incremental caches fail to close ("Could not close
	// incremental caches") and kill builds deep in Gradle — the
	// owner's 1223 and 1225 builds both died there. With this off,
	// builds pass kotlin.incremental=false and never touch those
	// caches.
	KeepKotlinIncremental bool `json:"keepKotlinIncremental"`
	// GradleParallel / GradleBuildCache are experimental speed
	// toggles (v0.1.17): they pass org.gradle.parallel /
	// org.gradle.caching to Gradle. Off by default — the owner
	// A/B-measures them on the same commit before trusting them.
	GradleParallel   bool `json:"gradleParallel"`
	GradleBuildCache bool `json:"gradleBuildCache"`
	// HouseRemoteSeeded records that the House Remote profile seed
	// (v0.3.3) has run. The seed lands once — on the first run of a
	// build that carries it, including installs that already have
	// profiles — and the flag makes deleting that profile stick
	// instead of resurrecting it on the next launch.
	HouseRemoteSeeded bool `json:"houseRemoteSeeded,omitempty"`
	// BeginnerMode (v0.4.0) hides the advanced fields (Dart
	// defines, signer hashes, ABI offsets, name/tag patterns) in
	// the wizard and profile editor, leaving the one-question-
	// per-screen path for users of any skill level. Purely a UI
	// preference — it changes no build behavior.
	BeginnerMode bool `json:"beginnerMode"`
	// WatchRetention (v0.7.0) caps how many staged watch
	// downloads/drop sources the watcher keeps; 0 keeps all.
	// The builder never deletes sender files — this prunes
	// only the watcher's own staging folders.
	WatchRetention int `json:"watchRetention"`
	// PersonalSeeded records that the personal build's seeds
	// (TavV git watch + Drive folder watch) have been applied;
	// only ever set by the personal build (build tag "personal").
	PersonalSeeded bool `json:"personalSeeded,omitempty"`
	// PersonalChainSeeded records that the personal
	// build's v0.9.26 chain seed (the TavV Windows
	// profile + the TavV profile's also-build pointer)
	// has run; separate from PersonalSeeded so installs
	// that already took the v0.9.14 seeds still get it.
	PersonalChainSeeded bool `json:"personalChainSeeded,omitempty"`
	// PersonalWorkRootSeeded (personal build, v0.9.29):
	// the one-time repoint of the TavV profile's work
	// and output folders off the legacy home-based seed
	// paths onto the configured storage base has run.
	PersonalWorkRootSeeded bool `json:"personalWorkRootSeeded,omitempty"`
	// PersonalWorkRootSeededV2 (personal build, v0.9.30):
	// the v0.9.29 repoint covered only the TavV profile;
	// this pass covers every seeded profile shape (TavV,
	// TavV Windows, House Remote). Its own flag, because
	// installs that already took the v0.9.29 pass still
	// need this one.
	PersonalWorkRootSeededV2 bool `json:"personalWorkRootSeededV2,omitempty"`
	// PersonalNotifySeeded (personal build, v0.9.34 preset
	// copy): the one-time preset of the notification
	// channels (relay URL + token, Discord webhook, ntfy
	// topic) has run. Fill-if-empty; later edits stick.
	PersonalNotifySeeded bool `json:"personalNotifySeeded,omitempty"`
	// PersonalTokenRepairSeeded (personal build,
	// v0.9.38): the preset's relay token has been
	// (re)stored by the repair seed. Set only once a
	// token verifiably reads back, so installs whose
	// original preset seed ran while CredWrite was
	// broken heal on a later launch.
	PersonalTokenRepairSeeded bool `json:"personalTokenRepairSeeded,omitempty"`
	// Personal repo-watch seeds (personal build, v0.9.36):
	// one flag per repo, set only when that repo's bound
	// watch has actually been added — a repo whose profile
	// does not exist yet keeps retrying on later launches,
	// and once a watch exists, deleting it sticks.
	PersonalWatchHouseRemoteSeeded bool `json:"personalWatchHouseRemoteSeeded,omitempty"`
	PersonalWatchHarborSeeded      bool `json:"personalWatchHarborSeeded,omitempty"`
	PersonalWatchRecipesSeeded     bool `json:"personalWatchRecipesSeeded,omitempty"`
	// GitHubTokenExpiresAt (v0.9.30): when the stored
	// GitHub OAuth access token lapses (RFC 3339). Empty
	// for pasted tokens, which carry no recorded expiry.
	// Not a secret — the token itself lives in the OS
	// credential store; the refresh token lives there too.
	GitHubTokenExpiresAt string `json:"githubTokenExpiresAt,omitempty"`

	// PlezyWatchSeeded records that the disabled bound-mode
	// plezy watch (v0.7.0) has been seeded once, so deleting
	// it sticks.
	PlezyWatchSeeded bool `json:"plezyWatchSeeded,omitempty"`
	// TavVWinSeeded records that the TavV Windows profile seed
	// (v0.9.0) has run, so deleting that profile sticks.
	TavVWinSeeded bool `json:"tavvWinSeeded,omitempty"`
}

// Store owns the data directory and the in-memory copies of the three
// JSON documents. All access is mutex-guarded; the HTTP handlers and the
// build runner share one Store.
type Store struct {
	mu            sync.Mutex
	dir           string
	Profiles      []Profile
	Settings      Settings
	History       []BuildRecord
	Watches       []WatchEntry       // v0.7.0 git-watch registry (watches.json)
	Ledger        []WatchLedgerEntry // v0.7.0 per-SHA ledger (watch-ledger.json)
	FolderWatches []FolderWatch      // v0.9.14 folder-watch registry (folder-watches.json)
	AccountWatch  AccountWatchState  // v1.1.0 account-watch bookkeeping (account-watch.json)
}

// DataDir resolves the data directory: explicit override first (tests,
// portable runs), then %APPDATA%\ApkBuilder, then a folder beside the
// executable as a last resort.
// maxConcurrent is the resource guardrail (v1.0.0): how
// many builds may run at once. Default 2.
func (s *Store) maxConcurrent() int {
	if s.Settings.MaxConcurrentBuilds > 0 {
		return s.Settings.MaxConcurrentBuilds
	}
	return 2
}

// keepOutputs is the retention count (v1.0.0): finished
// builds whose artifacts are kept per profile. Default 10.
func (s *Store) keepOutputs() int {
	if s.Settings.KeepOutputsPerProfile > 0 {
		return s.Settings.KeepOutputsPerProfile
	}
	return 10
}

func DataDir() string {
	if v := os.Getenv("APKBUILDER_DATA_DIR"); v != "" {
		return v
	}
	if appData := os.Getenv("APPDATA"); appData != "" {
		return filepath.Join(appData, "ApkBuilder")
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "ApkBuilder-data")
	}
	return "ApkBuilder-data"
}

// DefaultStorageBase is the pre-v0.3.5 storage root: the owner's
// home folder. It remains the fallback when Settings.StorageBase
// is empty, so upgrading never silently relocates anything.
func DefaultStorageBase() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "ApkBuilder")
}

// StorageBase returns the configured storage root, or the legacy
// default when the owner has not chosen one.
func (s *Store) StorageBase() string {
	if s == nil {
		return DefaultStorageBase()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(s.Settings.StorageBase) != "" {
		return filepath.Clean(s.Settings.StorageBase)
	}
	return DefaultStorageBase()
}

// SourcesRoot is the folder holding staged uploads and persistent
// per-project warm trees. It follows the configured storage base.
func (s *Store) SourcesRoot() string {
	return filepath.Join(s.StorageBase(), "sources")
}

// LoadStore reads the three JSON documents from dir, tolerating missing
// files (first run) but not corrupt ones — a corrupt file is a loud
// error, never a silent reset of the owner's profiles.
func LoadStore(dir string) (*Store, error) {
	s := &Store{dir: dir}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := readJSON(filepath.Join(dir, "profiles.json"), &s.Profiles); err != nil {
		return nil, fmt.Errorf("profiles.json: %w", err)
	}
	if err := readJSON(filepath.Join(dir, "settings.json"), &s.Settings); err != nil {
		return nil, fmt.Errorf("settings.json: %w", err)
	}
	if err := readJSON(filepath.Join(dir, "history.json"), &s.History); err != nil {
		return nil, fmt.Errorf("history.json: %w", err)
	}
	if err := readJSON(filepath.Join(dir, "watches.json"), &s.Watches); err != nil {
		return nil, fmt.Errorf("watches.json: %w", err)
	}
	if err := readJSON(filepath.Join(dir, "watch-ledger.json"), &s.Ledger); err != nil {
		return nil, fmt.Errorf("watch-ledger.json: %w", err)
	}
	if err := readJSON(filepath.Join(dir, "folder-watches.json"), &s.FolderWatches); err != nil {
		return nil, fmt.Errorf("folder-watches.json: %w", err)
	}
	if err := readJSON(filepath.Join(dir, "account-watch.json"), &s.AccountWatch); err != nil {
		return nil, fmt.Errorf("account-watch.json: %w", err)
	}
	if s.AccountWatch.Probed == nil {
		s.AccountWatch.Probed = map[string]string{}
	}
	if s.AccountWatch.Discoveries == nil {
		s.AccountWatch.Discoveries = []Discovery{}
	}
	if s.Profiles == nil {
		s.Profiles = []Profile{}
	}
	if s.History == nil {
		s.History = []BuildRecord{}
	}
	if s.Watches == nil {
		s.Watches = []WatchEntry{}
	}
	if s.FolderWatches == nil {
		s.FolderWatches = []FolderWatch{}
	}
	if s.Ledger == nil {
		s.Ledger = []WatchLedgerEntry{}
	}
	return s, nil
}

// readJSON loads one JSON file into v; a missing file leaves v untouched.
func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// writeJSONAtomic writes v as indented JSON via a temp file + rename, so
// a crash mid-write cannot truncate the owner's only copy.
func writeJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// SaveProfiles persists the profile list.
func (s *Store) SaveProfiles() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeJSONAtomic(filepath.Join(s.dir, "profiles.json"), s.Profiles)
}

// SaveSettings persists the app settings.
func (s *Store) SaveSettings() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeJSONAtomic(filepath.Join(s.dir, "settings.json"), s.Settings)
}

// SaveHistory persists the build history.
func (s *Store) SaveHistory() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeJSONAtomic(filepath.Join(s.dir, "history.json"), s.History)
}

// SaveWatches persists the git-watch registry (v0.7.0).
func (s *Store) SaveWatches() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeJSONAtomic(filepath.Join(s.dir, "watches.json"), s.Watches)
}

// SaveFolderWatches persists the folder-watch registry (v0.9.14).
func (s *Store) SaveFolderWatches() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeJSONAtomic(filepath.Join(s.dir, "folder-watches.json"), s.FolderWatches)
}

// SaveLedger persists the git-watch SHA ledger (v0.7.0).
func (s *Store) SaveLedger() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeJSONAtomic(filepath.Join(s.dir, "watch-ledger.json"), s.Ledger)
}

// FindProfile returns the profile with the given id, if any.
func (s *Store) FindProfile(id string) (Profile, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.Profiles {
		if p.ID == id {
			return p, true
		}
	}
	return Profile{}, false
}

// NewID returns a short random id for a new profile or build record.
func NewID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "id"
	}
	return hex.EncodeToString(b[:])
}
