package main

// Disk discipline (v1.0.0): retention by default. Every
// finished build's artifacts stay until the profile has
// more than KeepOutputsPerProfile (default 10) builds in
// History; the older ones' APK files and build logs are
// then removed at the next finalize. Records themselves
// are never deleted — only the files they point at, and
// only files inside the profile's own output folder.

import (
	"os"
	"path/filepath"
	"strings"
)

// pruneProfileOutputs removes artifact files of a
// profile's builds beyond the keep count. Returns how many
// files it removed.
func (s *Store) pruneProfileOutputs(profileID string, keep int) int {
	if keep <= 0 {
		keep = 10
	}
	s.mu.Lock()
	var mine []BuildRecord
	var outFolder string
	for _, p := range s.Profiles {
		if p.ID == profileID {
			outFolder = p.OutputFolder
		}
	}
	for _, rec := range s.History {
		if rec.ProfileID == profileID {
			mine = append(mine, rec)
		}
	}
	s.mu.Unlock()
	if outFolder == "" || len(mine) <= keep {
		return 0
	}
	removed := 0
	for _, rec := range mine[keep:] {
		var files []string
		for _, apk := range rec.APKs {
			files = append(files, apk.Path)
		}
		if rec.LogFile != "" {
			files = append(files, rec.LogFile)
		}
		for _, f := range files {
			if f == "" {
				continue
			}
			// Only ever delete inside the profile's own
			// output folder — a record pointing elsewhere
			// is not ours to prune.
			if !strings.HasPrefix(filepath.Clean(f), filepath.Clean(outFolder)) {
				continue
			}
			if err := os.Remove(f); err == nil {
				removed++
			}
		}
	}
	return removed
}
