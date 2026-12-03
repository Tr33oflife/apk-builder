package main

// Outbound build notifications (v0.9.31) — the owner's
// order of 2026-11-19: "Build a, b, and c."
//
//	a) Discord: a channel webhook (not a bot — one-way
//	   posts are all a notification needs; the webhook
//	   URL lives in Settings).
//	b) Phone: ntfy — the app posts to a topic URL, the
//	   ntfy app on the owner's phone receives it.
//	c) A results relay: every FINISHED build's outcome
//	   and full log are posted to a small Worker, where
//	   Igor reads them on a schedule and reports a
//	   failure with its cause — instead of the owner
//	   pasting logs into chat, which is how the whole
//	   morning of 2026-11-19 went.
//
// The events are the ones the tray balloons already
// announce (BuildManager.notifyFn's call sites): queued
// (a watcher/queue/folder grab), started, succeeded,
// failed, cancelled. They reach this file through
// BuildManager.outFn, wired by the Server. Sends never
// block a build: the dispatch runs in its own goroutine
// with a short-timeout client, and a dead endpoint costs
// one logged line in the server log, nothing else.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// outboundEvent is one build event leaving the PC. The
// Log rides only on terminal events to the relay — the
// human channels get the summary, never the firehose.
type outboundEvent struct {
	Kind       string `json:"kind"` // queued | started | succeeded | failed | cancelled
	Profile    string `json:"profile"`
	Branch     string `json:"branch,omitempty"`
	Version    string `json:"version,omitempty"`
	Commit     string `json:"commit,omitempty"`
	Origin     string `json:"origin,omitempty"`
	FailedStep string `json:"failedStep,omitempty"`
	Error      string `json:"error,omitempty"`
	Published  string `json:"published,omitempty"`
	DurationMs int64  `json:"durationMs,omitempty"`
	At         string `json:"at"`
	Log        string `json:"log,omitempty"`
}

func (e outboundEvent) title() string {
	switch e.Kind {
	case "test":
		return "Test notification — APK Builder"
	case "queued":
		return "Build queued — " + e.Profile
	case "started":
		return "Build started — " + e.Profile
	case BuildSucceeded:
		return "Build succeeded — " + e.Profile
	case BuildFailed:
		return "Build failed — " + e.Profile
	case BuildCancelled:
		return "Build cancelled — " + e.Profile
	}
	return "Build " + e.Kind + " — " + e.Profile
}

func (e outboundEvent) body() string {
	var parts []string
	switch e.Kind {
	case "test":
		parts = append(parts, "This is a test from APK Builder's Settings. If you can read this, the channel works.")
	case "queued":
		parts = append(parts, "Grabbed by the "+originPhrase(e.Origin)+"; it starts when the current build finishes.")
	case "started":
		parts = append(parts, "Grabbed by the "+originPhrase(e.Origin)+".")
	case BuildSucceeded:
		if e.Published != "" {
			parts = append(parts, "Published to GitHub.")
		}
		if e.DurationMs > 0 {
			parts = append(parts, "Finished in "+(time.Duration(e.DurationMs)*time.Millisecond).Round(time.Second).String()+".")
		}
	case BuildFailed:
		if e.FailedStep != "" {
			parts = append(parts, "Failed at "+e.FailedStep+": "+e.Error)
		} else {
			parts = append(parts, e.Error)
		}
	}
	if e.Version != "" {
		parts = append(parts, "Version "+e.Version+".")
	}
	return strings.Join(parts, " ")
}

var notifyClient = &http.Client{Timeout: 10 * time.Second}

// sendOutbound is BuildManager.outFn: fire and forget.
func (s *Server) sendOutbound(ev outboundEvent) {
	go s.dispatchOutbound(ev)
}

// dispatchOutbound performs the sends; tests call it
// directly. Each channel is independent — one channel's
// failure never reaches the others or the build.
func (s *Server) dispatchOutbound(ev outboundEvent) {
	s.store.mu.Lock()
	st := s.store.Settings
	s.store.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	if !st.NotifyMuted {
		if url := ntfyEndpoint(st.NotifyNtfyTopic); url != "" {
			_ = postNtfy(ctx, url, ev)
		}
		if strings.TrimSpace(st.NotifyDiscordWebhook) != "" {
			_ = postDiscord(ctx, strings.TrimSpace(st.NotifyDiscordWebhook), ev)
		}
	}
	// The relay takes finished builds only — it exists so
	// Igor can answer "what happened and why" without the
	// owner in the loop, and a build that has not finished
	// has no outcome to report. Muting the owner's phone
	// does not mute it.
	if st.ResultsEnabled && strings.TrimSpace(st.ResultsURL) != "" {
		switch ev.Kind {
		case BuildSucceeded, BuildFailed, BuildCancelled:
			_ = postResult(ctx, st.ResultsURL, ev)
		}
	}
}

// ntfyEndpoint accepts a full URL or a bare topic name.
func ntfyEndpoint(setting string) string {
	setting = strings.TrimSpace(setting)
	if setting == "" {
		return ""
	}
	if strings.HasPrefix(setting, "http://") || strings.HasPrefix(setting, "https://") {
		return setting
	}
	return "https://ntfy.sh/" + setting
}

func postNtfy(ctx context.Context, url string, ev outboundEvent) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(ev.body()))
	if err != nil {
		return err
	}
	req.Header.Set("Title", ev.title())
	if ev.Kind == BuildFailed {
		req.Header.Set("Priority", "5")
		req.Header.Set("Tags", "rotating_light")
	} else if ev.Kind == BuildSucceeded {
		req.Header.Set("Tags", "white_check_mark")
	}
	return doNotify(req)
}

func postDiscord(ctx context.Context, url string, ev outboundEvent) error {
	content := "**" + ev.title() + "**"
	if b := ev.body(); b != "" {
		content += "\n" + b
	}
	if len(content) > 1900 {
		content = content[:1900] + "…"
	}
	payload, err := json.Marshal(map[string]string{"content": content})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return doNotify(req)
}

// resultsEndpoint accepts the relay's base URL, with or
// without the /results suffix.
func resultsEndpoint(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(base, "/results") {
		return base
	}
	return base + "/results"
}

func postResult(ctx context.Context, base string, ev outboundEvent) error {
	tok, err := LoadResultsToken()
	if err != nil || tok == "" {
		return fmt.Errorf("no results token stored")
	}
	// The log is the point of the relay, but it is not
	// unbounded: keep the tail, which is where failures
	// live (and, since v0.9.31, where the failure line
	// itself is written).
	const maxLog = 400_000
	if len(ev.Log) > maxLog {
		ev.Log = "[… earlier log trimmed …]\n" + ev.Log[len(ev.Log)-maxLog:]
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resultsEndpoint(base), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	return doNotify(req)
}

func doNotify(req *http.Request) error {
	resp, err := notifyClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s answered %s", req.URL.Host, resp.Status)
	}
	return nil
}

// --- Results relay settings endpoints (the queue token's
// shape, v0.9.13's pattern): the token lives in the OS
// credential store; settings carry only URL + enabled.

func (s *Server) handleResultsStatus(w http.ResponseWriter, r *http.Request) {
	tok, _ := LoadResultsToken()
	s.store.mu.Lock()
	st := s.store.Settings
	s.store.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":  st.ResultsEnabled,
		"url":      st.ResultsURL,
		"hasToken": tok != "",
	})
}

func (s *Server) handleResultsSetToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeBody(r, &body); err != nil || strings.TrimSpace(body.Token) == "" {
		writeErr(w, http.StatusBadRequest, "Paste the relay's builder token first.")
		return
	}
	token := strings.TrimSpace(body.Token)
	if err := StoreResultsToken(token); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Verified (v0.9.34): "saved" must mean the token
	// reads back. Before this, a save could report
	// nothing at all — the page swallowed the outcome
	// either way — and the owner was left staring at
	// "not set" with no way to tell what happened.
	if err := verifyStoredToken(LoadResultsToken, token); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"saved": true})
}

// verifyStoredToken reads a just-stored token back and
// compares it (v0.9.34). A credential write that cannot
// be read back is not a save, and the caller must hear
// about it in words.
func verifyStoredToken(load func() (string, error), want string) error {
	got, err := load()
	if err != nil {
		return fmt.Errorf("the token was saved but reading it back failed: %v", err)
	}
	if got != want {
		return fmt.Errorf("the token was saved but does not read back — the credential store did not keep it")
	}
	return nil
}

// handleNotifyTest fires one test event down one
// channel (v0.9.34, the owner's order) and reports the
// channel's actual answer. It uses the settings as
// SAVED — the page saves the form before calling — and
// ignores the mute and relay-enabled switches: a test
// the owner explicitly asks for is not a build event.
// The relay test posts under the RelayProbe profile,
// which Igor's relay watch is told to ignore, so a
// test never surfaces as a build result.
func (s *Server) handleNotifyTest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Channel string `json:"channel"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "That test request could not be read.")
		return
	}
	s.store.mu.Lock()
	st := s.store.Settings
	s.store.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	ev := outboundEvent{Kind: "test", Profile: "APK Builder", At: time.Now().Format(time.RFC3339)}
	verdict := func(err error, okText string) {
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "detail": "Test failed: " + err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "detail": okText})
	}
	switch body.Channel {
	case "ntfy":
		url := ntfyEndpoint(st.NotifyNtfyTopic)
		if url == "" {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "detail": "No ntfy topic or URL is saved yet — type it above, then test again."})
			return
		}
		verdict(postNtfy(ctx, url, ev), "Test sent — ntfy accepted it. Check your phone.")
	case "discord":
		hook := strings.TrimSpace(st.NotifyDiscordWebhook)
		if hook == "" {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "detail": "No Discord webhook URL is saved yet — paste it above, then test again."})
			return
		}
		verdict(postDiscord(ctx, hook, ev), "Test sent — Discord accepted it. Check your channel.")
	case "relay":
		if strings.TrimSpace(st.ResultsURL) == "" {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "detail": "No relay URL is saved yet — paste it above, then test again."})
			return
		}
		ev.Profile = "RelayProbe"
		err := postResult(ctx, st.ResultsURL, ev)
		if err != nil {
			verdict(err, "")
			return
		}
		note := "Test posted — the relay accepted it and the token works."
		if !st.ResultsEnabled {
			note += " Note: 'Send finished builds to the results relay' is unticked, so real builds will not post until you tick it."
		}
		verdict(nil, note)
	default:
		writeErr(w, http.StatusBadRequest, "Unknown test channel.")
	}
}

func (s *Server) handleResultsDeleteToken(w http.ResponseWriter, r *http.Request) {
	_ = DeleteResultsToken()
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}
