package main

// Crash recovery (v1.0.0): a build in flight leaves a
// marker in the data folder. If the app (or the PC) dies
// mid-build, the next launch finds the marker, records the
// build honestly as "interrupted" in History — where the
// existing Retry button can rebuild it — tries to stop any
// Gradle daemon the dead run left behind in its work
// folder, and clears the marker. No mystery state.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

type activeBuildMarker struct {
	RunID       string `json:"runId"`
	ProfileID   string `json:"profileId"`
	ProfileName string `json:"profileName"`
	Branch      string `json:"branch"`
	CommitSHA   string `json:"commitSha,omitempty"`
	Origin      string `json:"origin,omitempty"`
	WorkFolder  string `json:"workFolder,omitempty"`
	StartedAt   string `json:"startedAt"`
}

func activeBuildPath() string { return filepath.Join(DataDir(), "active-build.json") }

func writeActiveBuild(run *BuildRun) {
	mk := activeBuildMarker{
		RunID: run.ID, ProfileID: run.ProfileID, ProfileName: run.profile.Name,
		Branch: run.Branch, CommitSHA: run.commitSHA, Origin: run.origin,
		WorkFolder: run.profile.WorkFolder, StartedAt: run.StartedAt.Format(time.RFC3339),
	}
	if data, err := json.Marshal(mk); err == nil {
		_ = os.WriteFile(activeBuildPath(), data, 0o644)
	}
}

func clearActiveBuild(runID string) {
	data, err := os.ReadFile(activeBuildPath())
	if err != nil {
		return
	}
	var mk activeBuildMarker
	if json.Unmarshal(data, &mk) == nil && (runID == "" || mk.RunID == runID) {
		_ = os.Remove(activeBuildPath())
	}
}

// recoverInterruptedBuild runs once at startup. It returns
// the interrupted record it created, or nil when there was
// nothing to recover.
func (s *Server) recoverInterruptedBuild() *BuildRecord {
	data, err := os.ReadFile(activeBuildPath())
	if err != nil {
		return nil
	}
	var mk activeBuildMarker
	if json.Unmarshal(data, &mk) != nil || mk.RunID == "" {
		_ = os.Remove(activeBuildPath())
		return nil
	}
	_ = os.Remove(activeBuildPath())
	// Best effort: stop a Gradle daemon the dead run may
	// have left running in its work folder.
	if mk.WorkFolder != "" {
		if _, err := os.Stat(filepath.Join(mk.WorkFolder, "gradlew.bat")); err == nil {
			tools := resolveTools(s.store.Settings)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			cmd := exec.CommandContext(ctx, filepath.Join(mk.WorkFolder, "gradlew.bat"), "--stop")
			cmd.Dir = mk.WorkFolder
			cmd.Env = tools.Env()
			_ = cmd.Run()
			cancel()
		}
	}
	rec := BuildRecord{
		ID: mk.RunID, ProfileID: mk.ProfileID, ProfileName: mk.ProfileName,
		Branch: mk.Branch, Status: "interrupted",
		StartedAt: mk.StartedAt, EndedAt: time.Now().Format(time.RFC3339),
		CommitSHA: mk.CommitSHA, Origin: mk.Origin,
		Error:        "The app closed while this build was running (crash, restart, or the PC shutting down).",
		PlainFailure: "This build was interrupted when the app closed. Nothing was published. Retry rebuilds it from the same point.",
	}
	s.store.mu.Lock()
	s.store.History = append([]BuildRecord{rec}, s.store.History...)
	s.store.mu.Unlock()
	_ = s.store.SaveHistory()
	return &rec
}
