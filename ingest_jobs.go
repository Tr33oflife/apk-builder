package main

import (
	"fmt"
	"net/http"
	"sync"
)

// Source-ingest jobs (v0.7.3). Receiving a source used to be ONE
// synchronous request: upload, extract ~4,200 files, then copy
// them all into the warm folder, then walk that folder twice
// more — with the UI showing only "Receiving…" and Next disabled
// until every byte landed. On a fast disk that is seconds; on
// the owner's PC (2017 CPU, spinning disks, antivirus scanning
// every file) it is minutes of silence that read as a hang —
// his 2026-11-10 report: dropped tavv-source-1255.zip, Next
// never enabled. The work now runs as a job with phases and
// file counts the UI polls, so a slow receive is visibly a slow
// receive, and errors surface the moment they happen.

type ingestJob struct {
	mu    sync.Mutex
	phase string // "extracting" | "staging" | "syncing" | "done" | "error"
	done  int
	total int
	err   string
	info  *projectInfo
}

func (j *ingestJob) setPhase(phase string, total int) {
	j.mu.Lock()
	j.phase, j.done, j.total = phase, 0, total
	j.mu.Unlock()
}

func (j *ingestJob) tick() {
	j.mu.Lock()
	j.done++
	j.mu.Unlock()
}

// progress returns an ingestProgress callback feeding this job.
func (j *ingestJob) progress() ingestProgress {
	return func(phase string, done, total int) {
		j.mu.Lock()
		j.phase, j.done, j.total = phase, done, total
		j.mu.Unlock()
	}
}

func (j *ingestJob) finish(info projectInfo) {
	j.mu.Lock()
	j.phase = "done"
	j.info = &info
	j.mu.Unlock()
}

func (j *ingestJob) fail(err error) {
	j.mu.Lock()
	j.phase = "error"
	j.err = err.Error()
	j.mu.Unlock()
}

func (j *ingestJob) running() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.phase == "extracting" || j.phase == "staging" || j.phase == "syncing"
}

// ingestProgress reports ingest progress: the current phase and
// how many of its files are done. Called often; keep it cheap.
type ingestProgress func(phase string, done, total int)

// startIngestJob claims the single ingest slot. One receive at a
// time: two staging merges racing the same warm folder would
// corrupt it.
func (s *Server) startIngestJob() (*ingestJob, error) {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	if s.job != nil && s.job.running() {
		return nil, fmt.Errorf("Another source is still being received — wait for it to finish first.")
	}
	s.job = &ingestJob{phase: "extracting"}
	return s.job, nil
}

type ingestJobView struct {
	Phase string       `json:"phase"`
	Done  int          `json:"done"`
	Total int          `json:"total"`
	Error string       `json:"error,omitempty"`
	Info  *projectInfo `json:"info,omitempty"`
}

// handleSourceJob serves the current (or most recent) ingest
// job's state for the UI's poller.
func (s *Server) handleSourceJob(w http.ResponseWriter, r *http.Request) {
	s.jobMu.Lock()
	job := s.job
	s.jobMu.Unlock()
	if job == nil {
		writeErr(w, http.StatusNotFound, "No source is being received.")
		return
	}
	job.mu.Lock()
	view := ingestJobView{Phase: job.phase, Done: job.done, Total: job.total, Error: job.err, Info: job.info}
	job.mu.Unlock()
	writeJSON(w, http.StatusOK, view)
}
