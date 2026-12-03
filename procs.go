package main

// The Processes view's data (v0.8.0, SPEC "Processes view"):
// a registry of every child process this app spawns, plus a
// filtered scan of the machine's build-tool processes. The
// registry is how a frozen build's leftovers are found; the
// scan is how daemons orphaned by crashed builds are found.

import (
	"context"
	"encoding/csv"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// procInfo is one live child process the app started.
type procInfo struct {
	PID       int       `json:"pid"`
	Label     string    `json:"label"`
	Kind      string    `json:"kind"` // build | probe
	BuildID   string    `json:"buildId,omitempty"`
	StartedAt time.Time `json:"-"`
	AgeMs     int64     `json:"ageMs"`
}

// procRegistry tracks the app's live children by pid.
type procRegistry struct {
	mu sync.Mutex
	m  map[int]*procInfo
}

var procs = &procRegistry{m: map[int]*procInfo{}}

func (r *procRegistry) add(pid int, kind, buildID, label string) {
	if pid <= 0 {
		return
	}
	r.mu.Lock()
	r.m[pid] = &procInfo{PID: pid, Label: label, Kind: kind, BuildID: buildID, StartedAt: time.Now()}
	r.mu.Unlock()
}

func (r *procRegistry) remove(pid int) {
	r.mu.Lock()
	delete(r.m, pid)
	r.mu.Unlock()
}

func (r *procRegistry) has(pid int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.m[pid]
	return ok
}

// list snapshots the registry, oldest first, ages filled in.
func (r *procRegistry) list() []procInfo {
	r.mu.Lock()
	out := make([]procInfo, 0, len(r.m))
	for _, p := range r.m {
		cp := *p
		cp.AgeMs = time.Since(p.StartedAt).Milliseconds()
		out = append(out, cp)
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	return out
}

// pidSet returns the registered pids (scan de-duplication).
func (r *procRegistry) pidSet() map[int]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	set := make(map[int]bool, len(r.m))
	for pid := range r.m {
		set[pid] = true
	}
	return set
}

var urlUserinfoRe = regexp.MustCompile(`://[^\s/@]+@`)

// procLabel renders a short, safe label for a captured command:
// base name plus its first two arguments, with URL userinfo and
// anything password-shaped scrubbed. Build-step commands do NOT
// use this — their labels come from the build log's redacted
// "$ …" line, because Gradle's signing properties carry the
// passwords on argv.
func procLabel(name string, args []string) string {
	parts := []string{filepath.Base(name)}
	for i, a := range args {
		if i >= 2 {
			break
		}
		a = urlUserinfoRe.ReplaceAllString(a, "://***@")
		if eq := strings.Index(a, "="); eq > 0 && strings.Contains(strings.ToLower(a[:eq]), "password") {
			a = a[:eq+1] + "***"
		}
		parts = append(parts, a)
	}
	label := strings.Join(parts, " ")
	if len(label) > 110 {
		label = label[:110] + "…"
	}
	return label
}

// sysProc is one row of the system scan.
type sysProc struct {
	PID      int    `json:"pid"`
	Name     string `json:"name"`
	MemBytes int64  `json:"memBytes"`
}

// toolImageNames is the scan's filter: the processes a build
// can leave behind. cmd.exe is deliberately absent — every
// console on the machine would match, and the batch-launcher
// case is covered by killing the tree from its root instead.
var toolImageNames = map[string]bool{
	"java": true, "java.exe": true,
	"dart": true, "dart.exe": true,
	"adb": true, "adb.exe": true,
	"git": true, "git.exe": true,
	"flutter": true, "flutter.exe": true,
	"gradle": true, "gradle.exe": true,
	"kotlin": true, "kotlin.exe": true,
	"kotlinc": true, "kotlinc.exe": true,
}

// filterToolProcs keeps whitelisted images, drops excluded and
// own pids, and sorts the hungriest first — the runaway is the
// row the owner is looking for.
func filterToolProcs(list []sysProc, exclude map[int]bool) []sysProc {
	out := make([]sysProc, 0, len(list))
	self := os.Getpid()
	for _, p := range list {
		if p.PID <= 0 || p.PID == self || exclude[p.PID] {
			continue
		}
		if !toolImageNames[strings.ToLower(p.Name)] {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].MemBytes != out[j].MemBytes {
			return out[i].MemBytes > out[j].MemBytes
		}
		return out[i].PID < out[j].PID
	})
	return out
}

// parseTasklistCSV parses `tasklist /FO CSV /NH` output:
// "image","pid","session","session#","123,456 K".
func parseTasklistCSV(data string) []sysProc {
	var out []sysProc
	r := csv.NewReader(strings.NewReader(data))
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		return out
	}
	for _, row := range rows {
		if len(row) < 5 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(row[1]))
		if err != nil {
			continue
		}
		memStr := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(row[4]), " K"))
		memKB, _ := strconv.ParseInt(strings.ReplaceAll(memStr, ",", ""), 10, 64)
		out = append(out, sysProc{PID: pid, Name: strings.TrimSpace(row[0]), MemBytes: memKB * 1024})
	}
	return out
}

// parsePSList parses `ps -eo pid=,comm=,rss=` output
// (pid, image name, resident KB per line).
func parsePSList(data string) []sysProc {
	var out []sysProc
	for _, line := range strings.Split(data, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		rssKB, _ := strconv.ParseInt(f[2], 10, 64)
		out = append(out, sysProc{PID: pid, Name: filepath.Base(f[1]), MemBytes: rssKB * 1024})
	}
	return out
}

// scanToolProcesses lists the machine's build-tool processes,
// minus the excluded pids (the registry's own children are
// shown in their own section). Best effort: a failed scan is
// an empty list, never an error on the page.
func scanToolProcesses(exclude map[int]bool) []sysProc {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var raw []sysProc
	if runtime.GOOS == "windows" {
		out, err := runCaptureTimeout(ctx, os.Environ(), 5*time.Second, "tasklist", "/FO", "CSV", "/NH")
		if err != nil {
			return []sysProc{}
		}
		raw = parseTasklistCSV(out)
	} else {
		out, err := runCaptureTimeout(ctx, os.Environ(), 5*time.Second, "ps", "-eo", "pid=,comm=,rss=")
		if err != nil {
			return []sysProc{}
		}
		raw = parsePSList(out)
	}
	return filterToolProcs(raw, exclude)
}
