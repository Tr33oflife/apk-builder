package main

// Toolchain health panel (SPEC section 7). Each check reports ok /
// warn / fail with a plain-language detail and, when something is
// wrong, the fix. Checks detect and explain; they never install or
// modify anything.

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Check statuses.
const (
	CheckOK   = "ok"
	CheckWarn = "warn"
	CheckFail = "fail"
)

// HealthCheck is one row of the health panel.
type HealthCheck struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Status string `json:"status"` // ok | warn | fail
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// HealthReport is a full panel run for one profile (or globally when
// ProfileID is empty).
type HealthReport struct {
	ProfileID string        `json:"profileId"`
	Checks    []HealthCheck `json:"checks"`
	// FlutterDoctor holds the verbatim `flutter doctor` output for the
	// details toggle. It is diagnostic text, shown as-is.
	FlutterDoctor string `json:"flutterDoctor,omitempty"`
	RanAt         string `json:"ranAt"`
}

// runCapture runs a command with a 60-second timeout and returns
// its combined output.
func runCapture(ctx context.Context, env []string, name string, args ...string) (string, error) {
	return runCaptureTimeout(ctx, env, 60*time.Second, name, args...)
}

// runCaptureTimeout is runCapture with an explicit timeout. On
// timeout the WHOLE process tree dies, not just the direct child:
// the probes run batch launchers (flutter.bat -> dart.exe), and
// killing only the launcher orphans the real process, which keeps
// Flutter's startup lock — the next probe then blocks behind the
// orphan and the panel sits on "Running checks…" (v0.1.5's hang).
//
// The output goes to a temp FILE, not an in-memory buffer
// (v0.7.5). With a buffer, exec runs hidden copy goroutines and
// cmd.Wait only returns once every process holding the output
// pipe — including detached daemons the command spawned — has
// closed it; the old timeout path then blocked on <-done long
// after the deadline whenever the tree kill could not reach an
// escaped grandchild (repro in v075_test.go). A file target has
// no copy goroutines: Wait returns when the command itself
// exits, whatever its daemons do afterwards.
func runCaptureTimeout(ctx context.Context, env []string, timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.Command(name, args...)
	cmd.Env = env
	prepareCommand(cmd)
	out, err := os.CreateTemp("", "apkbuilder-capture-*.log")
	if err != nil {
		return "", err
	}
	defer func() {
		out.Close()
		os.Remove(out.Name())
	}()
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		return "", err
	}
	procs.add(cmd.Process.Pid, "probe", "", procLabel(name, args))
	defer procs.remove(cmd.Process.Pid)
	readBack := func() string {
		if _, serr := out.Seek(0, io.SeekStart); serr != nil {
			return ""
		}
		b, _ := io.ReadAll(out)
		return string(b)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return readBack(), err
	case <-ctx.Done():
		killCommandTree(cmd)
		// The kill ends the direct child, and Wait depends on
		// nothing else now — but bound the wait anyway so a
		// capture can never outlive its timeout by more than a
		// few seconds.
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		return readBack(), ctx.Err()
	}
}

var (
	gitVersionRe     = regexp.MustCompile(`git version ([0-9][^\s]*)`)
	goVersionRe      = regexp.MustCompile(`go version go(\d+\.\d+(?:\.\d+)?)`)
	flutterVersionRe = regexp.MustCompile(`Flutter ([0-9]+\.[0-9]+\.[0-9]+)`)
	javaVersionRe    = regexp.MustCompile(`version "([0-9]+)`)
)

// RunHealth executes every check against the resolved tools. When a
// profile is given, its per-profile checks (expected Flutter version,
// keystore, clone) are included.
func RunHealth(ctx context.Context, st Settings, profile *Profile) HealthReport {
	tools := resolveTools(st)
	env := tools.Env()
	report := HealthReport{RanAt: time.Now().Format(time.RFC3339)}
	if profile != nil {
		report.ProfileID = profile.ID
	}
	add := func(c HealthCheck) { report.Checks = append(report.Checks, c) }

	// --- git (not needed for local-source profiles) ----------------------
	localMode := profile != nil && profile.Mode() == SourceLocal
	if !localMode {
		if tools.Git == "" {
			add(HealthCheck{ID: "git", Label: "Git", Status: CheckFail,
				Detail: "Git was not found on PATH.",
				Fix:    "Install Git for Windows from git-scm.com (it also provides the Bash the codegen step needs), or set the Git path in Settings."})
		} else if out, err := runCapture(ctx, env, tools.Git, "--version"); err != nil {
			add(HealthCheck{ID: "git", Label: "Git", Status: CheckFail,
				Detail: "Git exists but did not run: " + strings.TrimSpace(out),
				Fix:    "Reinstall Git for Windows, or correct the Git path in Settings."})
		} else {
			ver := "unknown version"
			if m := gitVersionRe.FindStringSubmatch(out); m != nil {
				ver = "version " + m[1]
			}
			add(HealthCheck{ID: "git", Label: "Git", Status: CheckOK,
				Detail: fmt.Sprintf("%s at %s", ver, tools.Git)})
		}
	}

	skipAndroid := profile != nil && (profile.Type() == "go" || profile.Type() == "flutter-win")

	// --- flutter (gradle route: the wrapper; go route: the toolchain) ----
	if profile != nil && profile.Type() == "go" {
		if tools.Go == "" {
			add(HealthCheck{ID: "go", Label: "Go toolchain", Status: CheckFail,
				Detail: "Go was not found on PATH.",
				Fix:    "Use the Download Go button under this check — the app fetches the official Go 1.24.4 distribution (about 87 MB, SHA-256 verified) and manages it — or install Go from go.dev yourself, or set the Go path in Settings."})
		} else if out, err := runCapture(ctx, env, tools.Go, "version"); err != nil {
			add(HealthCheck{ID: "go", Label: "Go toolchain", Status: CheckFail,
				Detail: "Go exists but did not run: " + firstLine(out),
				Fix:    "Reinstall Go, or correct the Go path in Settings."})
		} else {
			ver := ""
			if m := goVersionRe.FindStringSubmatch(out); m != nil {
				ver = m[1]
			}
			add(HealthCheck{ID: "go", Label: "Go toolchain", Status: CheckOK,
				Detail: fmt.Sprintf("Go %s at %s", ver, tools.Go)})
		}
	} else if profile != nil && profile.Type() == "gradle" {
		wf := profile.EffectiveWorkFolder()
		if wf != "" && isGradleRoot(wf) {
			add(HealthCheck{ID: "gradle", Label: "Gradle wrapper", Status: CheckOK,
				Detail: "gradlew present in the project root"})
		} else if wf != "" && dirExists(wf) {
			add(HealthCheck{ID: "gradle", Label: "Gradle wrapper", Status: CheckFail,
				Detail: "No Gradle project found in " + wf + ".",
				Fix:    "Point the profile at the project root — the folder holding gradlew and settings.gradle."})
		} else {
			add(HealthCheck{ID: "gradle", Label: "Gradle wrapper", Status: CheckWarn,
				Detail: "The source folder is not in place yet — the wrapper is checked again when a build starts."})
		}
	} else if profile != nil && profile.Type() == "flutter-win" {
		// The Windows route has its own toolchain: a separate
		// Flutter pinned to WinFlutterVersion (the Android SDK
		// above is never used here) plus the VS C++ tools.
		if tools.WinFlutter == "" {
			add(HealthCheck{ID: "winflutter", Label: "Flutter SDK (Windows builds)", Status: CheckFail,
				Detail: "The Windows builds' own Flutter " + WinFlutterVersion + " SDK was not found — not set in Settings, not at D:\\AndroidDev\\tavv-win-flutter, and not in this app's managed downloads.",
				Fix:    "Use the Download button under this check — the app fetches the official Flutter " + WinFlutterVersion + " SDK (about 1.3 GB) into its own tools folder — or set the Windows Flutter path in Settings. The Android Flutter is a different version and cannot be used for Windows builds."})
		} else if out, err := runCaptureTimeout(ctx, env, 180*time.Second, tools.WinFlutter, "--version"); err != nil {
			add(HealthCheck{ID: "winflutter", Label: "Flutter SDK (Windows builds)", Status: CheckFail,
				Detail: "The Windows Flutter exists but did not run: " + firstLine(out),
				Fix:    "Run it from a terminal to see the error, or correct the Windows Flutter path in Settings."})
		} else {
			ver := ""
			if m := flutterVersionRe.FindStringSubmatch(out); m != nil {
				ver = m[1]
			}
			if ver != WinFlutterVersion {
				add(HealthCheck{ID: "winflutter", Label: "Flutter SDK (Windows builds)", Status: CheckFail,
					Detail: fmt.Sprintf("Flutter %s found at %s, but Windows builds are pinned to %s — the patched engine the app needs is published for %s only, and its installer refuses any other version.", ver, tools.WinFlutter, WinFlutterVersion, WinFlutterVersion),
					Fix:    "Point the Windows Flutter path in Settings at a " + WinFlutterVersion + " SDK (D:\\AndroidDev\\tavv-win-flutter if the kit installed it), or use the Download button under this check to fetch a managed copy. Your Android Flutter stays untouched either way."})
			} else {
				add(HealthCheck{ID: "winflutter", Label: "Flutter SDK (Windows builds)", Status: CheckOK,
					Detail: fmt.Sprintf("Flutter %s at %s", ver, tools.WinFlutter)})
			}
		}
		if path, ok := vcToolsLookup(env); ok {
			add(HealthCheck{ID: "vctools", Label: "VS 2022 C++ Build Tools", Status: CheckOK,
				Detail: "Found at " + path})
		} else {
			add(HealthCheck{ID: "vctools", Label: "VS 2022 C++ Build Tools", Status: CheckFail,
				Detail: "No Visual Studio install with the C++ tools (VC.Tools.x86.x64) was found — flutter build windows cannot compile without them.",
				Fix:    "Use the Install button under this check — one UAC prompt, several GB, installed to D:\\VSBuildTools — or install VS 2022 Build Tools with the 'Desktop development with C++' workload yourself."})
		}
	} else if tools.Flutter == "" {
		add(HealthCheck{ID: "flutter", Label: "Flutter SDK", Status: CheckFail,
			Detail: "Flutter was not found — it is not on PATH, not set in Settings, and not in any of the usual install locations (including this app's own managed downloads folder).",
			Fix:    "Use the Download Flutter button under this check — the app fetches the official SDK (about 1.9 GB) and manages it — or install Flutter from flutter.dev yourself, or set the Flutter path in Settings."})
	} else if out, err := runCaptureTimeout(ctx, env, 180*time.Second, tools.Flutter, "--version"); err != nil {
		add(HealthCheck{ID: "flutter", Label: "Flutter SDK", Status: CheckFail,
			Detail: "Flutter exists but did not run: " + firstLine(out),
			Fix:    "Run flutter from a terminal to see the error, or correct the Flutter path in Settings."})
	} else {
		ver := ""
		if m := flutterVersionRe.FindStringSubmatch(out); m != nil {
			ver = m[1]
		}
		check := HealthCheck{ID: "flutter", Label: "Flutter SDK", Status: CheckOK,
			Detail: fmt.Sprintf("Flutter %s at %s", ver, tools.Flutter)}
		if profile != nil && profile.ExpectedFlutter != "" && ver != "" && ver != profile.ExpectedFlutter {
			check.Status = CheckWarn
			check.Detail = fmt.Sprintf("Flutter %s found, but this profile expects %s.", ver, profile.ExpectedFlutter)
			check.Fix = "A version mismatch is a warning, not a block — the project's pinned version is what its cloud builds use, so matching it avoids surprises."
		}
		add(check)
		// flutter doctor is NOT run here: it is slow, purely
		// diagnostic, and a second flutter invocation in the same
		// panel run invites the startup-lock pileup. It has its own
		// on-demand endpoint (/api/doctor) and button.
	}

	// --- java ------------------------------------------------------------
	if skipAndroid {
		// Go-route profiles need no JDK.
	} else if tools.Java == "" {
		add(HealthCheck{ID: "java", Label: "Java (JDK)", Status: CheckFail,
			Detail: "No Java was found (JAVA_HOME is unset and no java is on PATH).",
			Fix:    "Use the Download Java 21 button under this check — the app fetches Temurin JDK 21 (about 200 MB) and manages it — or install it from adoptium.net yourself, or set the Java home in Settings."})
	} else if out, err := runCapture(ctx, env, tools.Java, "-version"); err != nil {
		add(HealthCheck{ID: "java", Label: "Java (JDK)", Status: CheckFail,
			Detail: "Java exists but did not run: " + firstLine(out),
			Fix:    "Reinstall the JDK, or correct the Java home in Settings."})
	} else {
		major := ""
		if m := javaVersionRe.FindStringSubmatch(out); m != nil {
			major = m[1]
		}
		check := HealthCheck{ID: "java", Label: "Java (JDK)", Status: CheckOK,
			Detail: fmt.Sprintf("Java %s at %s", major, tools.Java)}
		if major != "" && major != "21" {
			if profile != nil && profile.Type() == "gradle" {
				// Gradle projects pin their own Java needs (AGP 8
				// wants 17, newer wants 21) — a warning, and the
				// build itself says plainly if this one is wrong.
				check.Status = CheckWarn
				check.Detail = fmt.Sprintf("Java %s found. Gradle projects vary in what they require — if this one is wrong for the project, its build will fail early saying so.", major)
			} else {
				check.Status = CheckFail
				check.Detail = fmt.Sprintf("Java %s found, but the project's builds use Java 21 (both cloud pipelines pin it).", major)
				check.Fix = "Install Temurin JDK 21 from adoptium.net and point JAVA_HOME (or the Java home in Settings) at it. Gradle builds on the wrong major version fail in confusing ways."
			}
		}
		add(check)
	}

	// --- android sdk -----------------------------------------------------
	if skipAndroid {
		// Go-route profiles need no Android SDK.
	} else if tools.SDKRoot == "" || !dirExists(tools.SDKRoot) {
		add(HealthCheck{ID: "sdk", Label: "Android SDK", Status: CheckFail,
			Detail: "No Android SDK was found (ANDROID_HOME is unset).",
			Fix:    "Install the Android SDK command-line tools from developer.android.com, or set the SDK path in Settings."})
	} else if tools.BuildTools == "" {
		add(HealthCheck{ID: "sdk", Label: "Android SDK", Status: CheckFail,
			Detail: "SDK found at " + tools.SDKRoot + " but it has no build-tools folder — aapt2/apksigner live there and the verification step needs them.",
			Fix:    "Install a build-tools package with sdkmanager, e.g. sdkmanager \"build-tools;36.1.0\"."})
	} else {
		add(HealthCheck{ID: "sdk", Label: "Android SDK", Status: CheckOK,
			Detail: fmt.Sprintf("SDK at %s, build-tools %s", tools.SDKRoot, filepath.Base(tools.BuildTools))})
	}

	// --- bash (codegen/test shell) --------------------------------------
	if profile != nil && (profile.CodegenCommand != "" || profile.TestCommand != "") {
		if tools.Bash == "" {
			add(HealthCheck{ID: "bash", Label: "Bash (for codegen/test steps)", Status: CheckFail,
				Detail: "This profile has shell steps but no bash was found.",
				Fix:    "Git for Windows provides bash (Git\\bin\\bash.exe). Install Git for Windows or make sure its bin folder is reachable."})
		} else if isWSLBash(tools.Bash) {
			add(HealthCheck{ID: "bash", Label: "Bash (for codegen/test steps)", Status: CheckWarn,
				Detail: "Only WSL's bash was found (" + tools.Bash + "). Project scripts run through it execute inside Linux against a Windows Flutter SDK and typically fail on line endings and path translation.",
				Fix:    "Install Git for Windows — the app prefers its Git Bash (Git\\bin\\bash.exe) automatically — or set the Git path in Settings so Git Bash can be derived from it."})
		} else {
			add(HealthCheck{ID: "bash", Label: "Bash (for codegen/test steps)", Status: CheckOK,
				Detail: tools.Bash})
		}
	}

	// --- helper tools project scripts shell out to ------------------------
	// Gradle/Kotlin build scripts routinely spawn bare xz / tar /
	// curl (TavV's FFmpeg headers task runs `xz -dc`). They resolve
	// against the PATH builds actually get, so check exactly that.
	if !skipAndroid {
		var missing []string
		for _, helper := range []string{"xz", "tar", "curl"} {
			if findOnBuildPath(tools, helper) == "" {
				missing = append(missing, helper)
			}
		}
		if len(missing) == 0 {
			add(HealthCheck{ID: "helpers", Label: "Helper tools (xz, tar, curl)", Status: CheckOK,
				Detail: "All on the build PATH."})
		} else {
			add(HealthCheck{ID: "helpers", Label: "Helper tools (xz, tar, curl)", Status: CheckWarn,
				Detail: "Not on the build PATH: " + strings.Join(missing, ", ") + ". Project build scripts that shell out to them will fail mid-build with wrapped, cryptic errors.",
				Fix:    "They ship with Git for Windows (Git\\usr\\bin). The app adds that folder to build PATHs automatically when Git is found; otherwise add it under Toolchain paths."})
		}
	}

	// --- disk ------------------------------------------------------------
	diskPath := ""
	if profile != nil && profile.EffectiveWorkFolder() != "" {
		diskPath = profile.EffectiveWorkFolder()
		for !dirExists(diskPath) && filepath.Dir(diskPath) != diskPath {
			diskPath = filepath.Dir(diskPath)
		}
	}
	if diskPath != "" {
		if free, err := FreeDiskBytes(diskPath); err == nil {
			freeGB := float64(free) / (1024 * 1024 * 1024)
			check := HealthCheck{ID: "disk", Label: "Free disk space", Status: CheckOK,
				Detail: fmt.Sprintf("%.0f GB free on the work drive", freeGB)}
			if freeGB < 30 {
				check.Status = CheckWarn
				check.Detail = fmt.Sprintf("Only %.0f GB free on the work drive. Hosted-runner builds of this project family have died on disk space before; 30 GB or more is the safe line.", freeGB)
				check.Fix = "Free space on the drive holding the work folder before building."
			}
			add(check)
		}
	}

	// --- per-profile: signing + source ----------------------------------
	if profile != nil {
		if profile.Type() == "go" || profile.Type() == "flutter-win" {
			add(HealthCheck{ID: "keystore", Label: "Signing", Status: CheckOK,
				Detail: "Windows builds ship unsigned (standing ruling) — no keystore needed."})
		} else if profile.Type() == "gradle" && strings.TrimSpace(profile.KeyFilePath) == "" && strings.TrimSpace(profile.KeystorePath) == "" {
			// Gradle route, project-signed: nothing to check —
			// the project's own signing configuration applies.
			add(HealthCheck{ID: "keystore", Label: "Signing", Status: CheckOK,
				Detail: "The project signs itself (its own signing configuration); no keystore on this profile."})
		} else if strings.TrimSpace(profile.KeyFilePath) != "" {
			// Keyfile mode: the check is that the file parses and the
			// keystore it resolves to exists.
			if creds, err := ResolveSigning(*profile, "", ""); err != nil {
				add(HealthCheck{ID: "keystore", Label: "Signing (keyfile)", Status: CheckFail,
					Detail: err.Error(),
					Fix:    "Check the keyfile path in the profile, and that the file carries storePassword (and keyAlias / storeFile or the profile's own values)."})
			} else if !fileExists(creds.KeystorePath) {
				add(HealthCheck{ID: "keystore", Label: "Signing (keyfile)", Status: CheckFail,
					Detail: "The keyfile resolves to a keystore that does not exist: " + creds.KeystorePath,
					Fix:    "Fix the storeFile entry in the keyfile (relative entries resolve against the keyfile's folder), or set the keystore path in the profile."})
			} else {
				add(HealthCheck{ID: "keystore", Label: "Signing (keyfile)", Status: CheckOK,
					Detail: "Keyfile " + profile.KeyFilePath + " → keystore " + creds.KeystorePath})
			}
		} else if fileExists(profile.KeystorePath) {
			add(HealthCheck{ID: "keystore", Label: "Signing keystore", Status: CheckOK,
				Detail: "Found at " + profile.KeystorePath})
		} else if strings.TrimSpace(profile.KeystorePath) == "" {
			// No path set at all — the seeded example profile
			// ships this way on purpose (signing material lives
			// only on the owner's PC). The old copy printed
			// "was not found at " followed by nothing (v0.7.2).
			add(HealthCheck{ID: "keystore", Label: "Signing keystore", Status: CheckFail,
				Detail: "No keystore is set on this profile yet.",
				Fix:    "Drop the keystore or keyfile on Step 2 of the build (it is saved onto the profile when the build starts), or set it permanently in the profile's Signing section. It never leaves this machine."})
		} else {
			add(HealthCheck{ID: "keystore", Label: "Signing keystore", Status: CheckFail,
				Detail: "The profile's keystore was not found at " + profile.KeystorePath,
				Fix:    "Point the profile at the keystore file on this PC. It never leaves this machine — the app only copies it into the build folder and deletes that copy afterwards."})
		}
		if profile.Mode() == SourceLocal {
			if profile.Type() == "go" {
				if isGoRoot(profile.LocalFolder) {
					add(HealthCheck{ID: "clone", Label: "Local source", Status: CheckOK,
						Detail: "Go module at " + profile.LocalFolder})
				} else {
					add(HealthCheck{ID: "clone", Label: "Local source", Status: CheckFail,
						Detail: "No Go module (go.mod) found at " + profile.LocalFolder,
						Fix:    "Point the profile at the folder that directly contains go.mod."})
				}
			} else if profile.Type() == "gradle" {
				if isGradleRoot(profile.LocalFolder) {
					add(HealthCheck{ID: "clone", Label: "Local source", Status: CheckOK,
						Detail: "Gradle project at " + profile.LocalFolder})
				} else {
					add(HealthCheck{ID: "clone", Label: "Local source", Status: CheckFail,
						Detail: "No Gradle project (gradlew + settings.gradle) found at " + profile.LocalFolder,
						Fix:    "Point the profile at the folder that directly contains gradlew and settings.gradle."})
				}
			} else if profile.Type() == "flutter-win" {
				if isWinFlutterRoot(profile.LocalFolder) {
					add(HealthCheck{ID: "clone", Label: "Local source", Status: CheckOK,
						Detail: "Flutter Windows project at " + profile.LocalFolder})
				} else if fileExists(filepath.Join(profile.LocalFolder, "pubspec.yaml")) {
					add(HealthCheck{ID: "clone", Label: "Local source", Status: CheckFail,
						Detail: "Flutter project at " + profile.LocalFolder + ", but it has no windows folder — this project has no Windows target to build.",
						Fix:    "Point the profile at a Flutter project that carries a windows/ folder, or add the Windows platform to the project (flutter create --platforms=windows) in its own repo first."})
				} else {
					add(HealthCheck{ID: "clone", Label: "Local source", Status: CheckFail,
						Detail: "No Flutter project (pubspec.yaml) found at " + profile.LocalFolder,
						Fix:    "Point the profile at the folder that directly contains pubspec.yaml."})
				}
			} else if dirExists(profile.LocalFolder) && fileExists(filepath.Join(profile.LocalFolder, "pubspec.yaml")) {
				add(HealthCheck{ID: "clone", Label: "Local source", Status: CheckOK,
					Detail: "Flutter project at " + profile.LocalFolder})
			} else {
				add(HealthCheck{ID: "clone", Label: "Local source", Status: CheckFail,
					Detail: "No Flutter project (pubspec.yaml) found at " + profile.LocalFolder,
					Fix:    "Point the profile at the folder that directly contains pubspec.yaml."})
			}
		} else if dirExists(filepath.Join(profile.WorkFolder, ".git")) {
			add(HealthCheck{ID: "clone", Label: "Project clone", Status: CheckOK,
				Detail: "Clone present at " + profile.WorkFolder})
		} else {
			add(HealthCheck{ID: "clone", Label: "Project clone", Status: CheckWarn,
				Detail: "No clone yet at " + profile.WorkFolder + " — the first build will clone it.",
				Fix:    ""})
		}
		if _, err := os.Stat(profile.OutputFolder); err != nil {
			add(HealthCheck{ID: "output", Label: "Output folder", Status: CheckWarn,
				Detail: "Output folder " + profile.OutputFolder + " does not exist yet — the first build creates it."})
		} else {
			add(HealthCheck{ID: "output", Label: "Output folder", Status: CheckOK,
				Detail: profile.OutputFolder})
		}
	}

	return report
}

// BlockingFailures returns the labels of fail-status checks — the
// pre-flight gate a build applies before doing any work (SPEC 5.2).
func (r HealthReport) BlockingFailures() []string {
	var out []string
	for _, c := range r.Checks {
		if c.Status == CheckFail {
			out = append(out, c.Label+": "+c.Detail)
		}
	}
	return out
}

// firstLine returns the first non-empty line of s.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			return strings.TrimSpace(line)
		}
	}
	return strings.TrimSpace(s)
}
