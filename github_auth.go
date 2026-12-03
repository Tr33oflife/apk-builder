package main

// GitHub login (v0.9.5) — Codemagic's connect ceremony, in the
// shape a local app can honestly do: GitHub's OAuth DEVICE flow.
// The owner clicks Connect, the app shows a short code to approve
// at github.com/login/device, and polls until GitHub hands over
// a token. The token lands in the same credential-store slot the
// pasted token uses, so every existing consumer (repo picker,
// publish, watches, commit statuses) works unchanged.
//
// Why device flow and not the redirect flow the hosted services
// use: the web flow needs the OAuth app's client SECRET, which
// would ship inside the exe where anyone can extract it (the
// owner's key-baking rule), and a fixed redirect port, while
// this app floats across a port range. Device flow needs only
// the public client id.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// GitHubWebBase hosts the device-flow endpoints (github.com, not
// api.github.com). A var so tests can point at a fake.
var GitHubWebBase = "https://github.com"

// shippedGitHubClientID is the OAuth App client id baked in at
// release time. It is a PUBLIC identifier (device flow has no
// secret), safe to ship. The app ("Conductor - the apk builder",
// registered on the owner's GitHub account 2026-11-11, Device
// Flow enabled) is shared by this app and Conductor.
var shippedGitHubClientID = "Ov23liU9S1MJ7IPkLfLg"

// deviceSecond scales the poll interval in tests.
var deviceSecond = time.Second

// gitHubClientID resolves the client id: the Settings override
// wins, then the baked-in id.
func (s *Server) gitHubClientID() string {
	s.store.mu.Lock()
	id := strings.TrimSpace(s.store.Settings.GitHubClientID)
	s.store.mu.Unlock()
	if id != "" {
		return id
	}
	return shippedGitHubClientID
}

// deviceFlow is one in-flight login attempt.
type deviceFlow struct {
	mu       sync.Mutex
	state    string // idle | awaiting | done | error | expired | denied
	userCode string
	uri      string
	login    string
	errText  string
	cancel   context.CancelFunc
}

var ghFlow = deviceFlow{state: "idle"}

func (f *deviceFlow) snapshot() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]any{"state": f.state}
	if f.userCode != "" {
		out["userCode"] = f.userCode
		out["verificationUri"] = f.uri
	}
	if f.login != "" {
		out["login"] = f.login
	}
	if f.errText != "" {
		out["error"] = f.errText
	}
	return out
}

func (f *deviceFlow) set(state, errText string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = state
	f.errText = errText
}

// deviceForm posts a form to a github.com login endpoint and
// decodes the JSON answer (the device endpoints answer JSON when
// asked via Accept). No Authorization header: these endpoints
// authenticate by the codes themselves.
func deviceForm(ctx context.Context, path string, form url.Values) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, GitHubWebBase+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("GitHub answered something unreadable (%d)", resp.StatusCode)
	}
	return out, nil
}

// handleGitHubConnectStart begins a device-flow login.
func (s *Server) handleGitHubConnectStart(w http.ResponseWriter, r *http.Request) {
	clientID := s.gitHubClientID()
	if clientID == "" {
		writeErr(w, http.StatusBadRequest, "GitHub login is not set up yet. It needs an OAuth App registered on your GitHub account (Settings → Developer settings → OAuth Apps → New, with Device Flow enabled). Paste its client ID into Settings → GitHub login here, and Connect will work. The token box works in the meantime.")
		return
	}
	ghFlow.mu.Lock()
	if ghFlow.state == "awaiting" {
		ghFlow.mu.Unlock()
		writeErr(w, http.StatusConflict, "A GitHub login is already waiting for approval — finish that one, or cancel it first.")
		return
	}
	ghFlow.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	resp, err := deviceForm(ctx, "/login/device/code", url.Values{
		"client_id": {clientID},
		"scope":     {"repo"},
	})
	if err != nil {
		cancel()
		writeErr(w, http.StatusBadGateway, "Asking GitHub for a login code failed: "+err.Error())
		return
	}
	deviceCode, _ := resp["device_code"].(string)
	userCode, _ := resp["user_code"].(string)
	uri, _ := resp["verification_uri"].(string)
	if deviceCode == "" || userCode == "" {
		cancel()
		writeErr(w, http.StatusBadGateway, "GitHub did not hand back a login code — try again in a moment.")
		return
	}
	interval := 5
	if v, ok := resp["interval"].(float64); ok && v > 0 {
		interval = int(v)
	}
	expires := 900
	if v, ok := resp["expires_in"].(float64); ok && v > 0 {
		expires = int(v)
	}

	ghFlow.mu.Lock()
	ghFlow.state = "awaiting"
	ghFlow.userCode = userCode
	ghFlow.uri = uri
	ghFlow.login = ""
	ghFlow.errText = ""
	ghFlow.cancel = cancel
	ghFlow.mu.Unlock()

	go s.pollDeviceFlow(ctx, clientID, deviceCode, interval, expires)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"userCode": userCode, "verificationUri": uri, "expiresIn": expires,
	})
}

// pollDeviceFlow polls the token endpoint until approval, denial,
// or expiry. On success the token is stored exactly like a pasted
// one and the flow lands in state done with the account login.
func (s *Server) pollDeviceFlow(ctx context.Context, clientID, deviceCode string, interval, expires int) {
	deadline := time.Now().Add(time.Duration(expires) * time.Second)
	wait := time.Duration(interval) * deviceSecond
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if time.Now().After(deadline) {
			ghFlow.set("expired", "The login code expired before it was approved. Start Connect again for a fresh one.")
			return
		}
		resp, err := deviceForm(ctx, "/login/oauth/access_token", url.Values{
			"client_id":   {clientID},
			"device_code": {deviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		})
		if err != nil {
			continue // a flaky poll must not kill a login the owner is mid-approval on
		}
		if token, _ := resp["access_token"].(string); token != "" {
			if err := StoreGitHubToken(token); err != nil {
				// No OS store on this platform/build: the session
				// token still makes the login work right now.
				s.session = token
			}
			s.noteGitHubTokenLifetime(resp)
			login := ""
			if _, body, err := ghDo(ctx, http.MethodGet, GitHubAPIBase+"/user", token, nil, ""); err == nil {
				var u struct {
					Login string `json:"login"`
				}
				if json.Unmarshal(body, &u) == nil {
					login = u.Login
				}
			}
			ghFlow.mu.Lock()
			ghFlow.state = "done"
			ghFlow.login = login
			ghFlow.userCode = ""
			ghFlow.mu.Unlock()
			return
		}
		switch e, _ := resp["error"].(string); e {
		case "authorization_pending":
			// keep waiting at the same pace
		case "slow_down":
			wait += 5 * deviceSecond
		case "access_denied":
			ghFlow.set("denied", "The login was declined on GitHub's page. Nothing was connected.")
			return
		case "expired_token":
			ghFlow.set("expired", "The login code expired before it was approved. Start Connect again for a fresh one.")
			return
		case "":
			// no error and no token: keep waiting
		default:
			ghFlow.set("error", "GitHub answered the login poll with: "+e)
			return
		}
	}
}

// handleGitHubConnectStatus reports the login flow's state (the
// wizard polls it while awaiting).
func (s *Server) handleGitHubConnectStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, ghFlow.snapshot())
}

// handleGitHubConnectCancel abandons a waiting login.
func (s *Server) handleGitHubConnectCancel(w http.ResponseWriter, r *http.Request) {
	ghFlow.mu.Lock()
	if ghFlow.cancel != nil {
		ghFlow.cancel()
	}
	ghFlow.state = "idle"
	ghFlow.userCode = ""
	ghFlow.errText = ""
	ghFlow.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": true})
}

// noteGitHubTokenLifetime records what a successful OAuth
// token response says about the login's lifetime (v0.9.30):
// the refresh token goes to the OS credential store beside
// the access token, and the access token's expiry goes to
// settings. Before this, the device flow stored ONLY the
// short-lived access token — GitHub's refresh token was
// read off the response and thrown away, so the login
// silently died hours later and the next clone failed with
// nothing to sign in with (the owner's "logged out every
// update" report, 2026-11-19).
func (s *Server) noteGitHubTokenLifetime(resp map[string]any) {
	if rt, _ := resp["refresh_token"].(string); rt != "" {
		_ = StoreGitHubRefreshToken(rt)
	}
	if secs, ok := resp["expires_in"].(float64); ok && secs > 0 {
		exp := time.Now().Add(time.Duration(secs) * time.Second).UTC().Format(time.RFC3339)
		s.setGitHubTokenExpiry(exp)
	}
}

// setGitHubTokenExpiry persists (or clears, with "") the
// stored access token's expiry.
func (s *Server) setGitHubTokenExpiry(exp string) {
	s.store.mu.Lock()
	s.store.Settings.GitHubTokenExpiresAt = exp
	s.store.mu.Unlock()
	_ = s.store.SaveSettings()
}

var (
	tokenRefreshMu      sync.Mutex
	tokenRefreshLastTry time.Time
)

// oauthTokenRefresh exchanges a refresh token for a fresh
// access token. A var so tests can stand in for GitHub.
var oauthTokenRefresh = func(ctx context.Context, clientID, refreshToken string) (map[string]any, error) {
	return deviceForm(ctx, "/login/oauth/access_token", url.Values{
		"client_id":     {clientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
}

// freshGitHubToken returns the token to use for a GitHub
// call, renewing the stored OAuth login first when its
// access token is at or near expiry and a refresh token is
// on file (v0.9.30). Any failure falls back to the stored
// token: a renewal hiccup must never make a working login
// look logged out. A dead refresh token (revoked, or past
// its own six-month life) clears the renewal state so the
// app stops trying and the owner reconnects once, cleanly.
func (s *Server) freshGitHubToken(stored string) string {
	s.store.mu.Lock()
	expStr := s.store.Settings.GitHubTokenExpiresAt
	s.store.mu.Unlock()
	if expStr == "" {
		return stored
	}
	exp, err := time.Parse(time.RFC3339, expStr)
	if err != nil || time.Until(exp) > 2*time.Minute {
		return stored
	}
	rt, err := LoadGitHubRefreshToken()
	if err != nil || rt == "" {
		return stored
	}
	tokenRefreshMu.Lock()
	if time.Since(tokenRefreshLastTry) < 5*time.Minute {
		tokenRefreshMu.Unlock()
		return stored
	}
	tokenRefreshLastTry = time.Now()
	tokenRefreshMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := oauthTokenRefresh(ctx, s.gitHubClientID(), rt)
	if err != nil {
		return stored
	}
	if e, _ := resp["error"].(string); e == "bad_refresh_token" {
		_ = DeleteGitHubRefreshToken()
		s.setGitHubTokenExpiry("")
		return stored
	}
	token, _ := resp["access_token"].(string)
	if token == "" {
		return stored
	}
	_ = StoreGitHubToken(token)
	s.noteGitHubTokenLifetime(resp)
	return token
}
