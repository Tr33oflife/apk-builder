//go:build windows

package main

// Well-known Windows install locations, checked when a tool is not
// on PATH and not set in Settings. A desktop app launched from
// Explorer (or an archive viewer) cannot rely on the PATH a shell
// would have, so the places installers actually put things get a
// say before anything is declared missing.

import (
	"os"
	"path/filepath"
	"sort"
)

// flutterCandidates returns likely flutter executables.
func flutterCandidates() []string {
	home, _ := os.UserHomeDir()
	return []string{
		`C:\flutter\bin\flutter.bat`,
		`C:\src\flutter\bin\flutter.bat`,
		// The owner's dev root lives on D: (Java + Android SDK
		// are under D:\AndroidDev) — C: is a small SSD he keeps
		// clear, so D: homes are first-class candidates (v0.7.1).
		`D:\AndroidDev\flutter\bin\flutter.bat`,
		`D:\flutter\bin\flutter.bat`,
		`D:\src\flutter\bin\flutter.bat`,
		filepath.Join(home, "flutter", "bin", "flutter.bat"),
		filepath.Join(home, "fvm", "default", "bin", "flutter.bat"),
		filepath.Join(home, "development", "flutter", "bin", "flutter.bat"),
	}
}

// javaHomeCandidates returns likely JDK home folders (the folder
// bin\java.exe lives under), newest-looking names last-sorted so the
// caller can iterate in order.
func javaHomeCandidates() []string {
	home, _ := os.UserHomeDir()
	candidates := []string{
		`C:\Program Files\Android\Android Studio\jbr`, // Android Studio's bundled runtime
		filepath.Join(home, ".jdks"),
	}
	// Versioned install roots used by Temurin / Microsoft / Oracle.
	for _, root := range []string{
		`C:\Program Files\Java`,
		`C:\Program Files\Eclipse Adoptium`,
		`C:\Program Files\Microsoft`,
		`C:\Program Files\Amazon Corretto`,
	} {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		var names []string
		for _, e := range entries {
			if e.IsDir() {
				names = append(names, filepath.Join(root, e.Name()))
			}
		}
		sort.Sort(sort.Reverse(sort.StringSlice(names)))
		candidates = append(candidates, names...)
	}
	return candidates
}

// sdkCandidates returns likely Android SDK roots.
func sdkCandidates() []string {
	home, _ := os.UserHomeDir()
	local := os.Getenv("LOCALAPPDATA")
	return []string{
		filepath.Join(local, "Android", "Sdk"),
		filepath.Join(home, "AppData", "Local", "Android", "Sdk"),
		`C:\Android\Sdk`,
		filepath.Join(home, "Android", "Sdk"),
	}
}

// gitCandidates returns likely git executables.
func gitCandidates() []string {
	home, _ := os.UserHomeDir()
	local := os.Getenv("LOCALAPPDATA")
	return []string{
		`C:\Program Files\Git\cmd\git.exe`,
		filepath.Join(local, "Programs", "Git", "cmd", "git.exe"),
		filepath.Join(home, "AppData", "Local", "Programs", "Git", "cmd", "git.exe"),
	}
}

// essentialSystemDirs returns the Windows system folders command
// shells and batch launchers rely on (where.exe, cmd helpers,
// PowerShell). Whatever environment the app itself was launched
// with — Explorer, an archive viewer, a service — the children it
// spawns are guaranteed these on PATH.
func essentialSystemDirs() []string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return []string{
		filepath.Join(root, "System32"),
		root,
		filepath.Join(root, "System32", "Wbem"),
		filepath.Join(root, "System32", "WindowsPowerShell", "v1.0"),
	}
}

// goCandidates returns likely go executables (standard installs).
func goCandidates() []string {
	return []string{
		`C:\Program Files\Go\bin\go.exe`,
		`C:\Go\bin\go.exe`,
	}
}

// winFlutterCandidates returns likely locations of the Windows
// route's separate Flutter 3.47.1 SDK (v0.9.0). The kit's
// install location leads: D:\AndroidDev\tavv-win-flutter.
func winFlutterCandidates() []string {
	home, _ := os.UserHomeDir()
	return []string{
		`D:\AndroidDev\tavv-win-flutter\bin\flutter.bat`,
		`D:\AndroidDev\flutter-win\bin\flutter.bat`,
		filepath.Join(home, "tavv-win-flutter", "bin", "flutter.bat"),
	}
}
