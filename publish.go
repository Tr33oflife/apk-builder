package main

// Publishing a verified build to a GitHub releases repo (SPEC
// section 11). Always an explicit click, never automatic. A publish
// counts as done only when the release has been read back and the
// uploaded assets are on it with matching sizes — anything less is
// reported as exactly what happened.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// GitHubAPIBase is the API root; tests point it at a local server.
var GitHubAPIBase = "https://api.github.com"

// GitHubUploadsBase is the asset-upload root; tests override it too.
var GitHubUploadsBase = "https://uploads.github.com"

// githubRelease is the subset of the release object we use.
type githubRelease struct {
	ID        int64  `json:"id"`
	TagName   string `json:"tag_name"`
	Name      string `json:"name"`
	HTMLURL   string `json:"html_url"`
	UploadURL string `json:"upload_url"`
	Assets    []struct {
		ID    int64  `json:"id"`
		Name  string `json:"name"`
		Size  int64  `json:"size"`
		State string `json:"state"`
	} `json:"assets"`
}

// ghDo performs one GitHub API call with the token. The token is only
// ever in the Authorization header — never in a URL, body, or log.
func ghDo(ctx context.Context, method, url, token string, body []byte, contentType string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	// Two minutes per call (v0.9.40): uploads of tens of
	// MB finish in seconds on a working connection. The
	// old 10-minute cap turned one stalled upload —
	// GitHub never answering — into a ~17-minute
	// invisible hang (2026-11-19, House Remote 1.4.0).
	client := &http.Client{Timeout: 2 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	return resp.StatusCode, respBody, err
}

// ghDoRetry is ghDo with retry semantics (v1.0.0): a
// transient failure — a network error or a GitHub 5xx —
// earns exactly ONE retry after a short pause. Auth and
// permission failures return at once: retrying them only
// burns rate limit. The request body is bytes, so the
// retry replays it exactly.
func ghDoRetry(ctx context.Context, method, url, token string, body []byte, contentType string) (int, []byte, error) {
	code, out, err := ghDo(ctx, method, url, token, body, contentType)
	transient := err != nil && transientFailure(err.Error()) || code == 502 || code == 503 || code == 504
	if !transient {
		return code, out, err
	}
	select {
	case <-ctx.Done():
		return code, out, err
	case <-time.After(3 * time.Second):
	}
	return ghDo(ctx, method, url, token, body, contentType)
}

// releaseNotesFor returns the release body for a build
// (v0.9.32): the exact contents of RELEASE_NOTES.md at
// the root of the built tree, read from the BUILT
// COMMIT's checkout — `git show <sha>:RELEASE_NOTES.md`
// in the work folder — never from loose disk state, so
// an uncommitted or later-edited file on disk cannot
// leak into a release it does not belong to. A build
// with no pinned commit (a local-folder profile) reads
// the file from its tree, which for that profile IS the
// source. Absent, empty, or unreadable all return "":
// the publish then proceeds exactly as it did before,
// with an empty body. Nothing in here may fail a build
// or a publish.
func releaseNotesFor(ctx context.Context, tools Tools, workFolder, commitSHA string) string {
	if strings.TrimSpace(workFolder) == "" {
		return ""
	}
	if commitSHA != "" {
		if tools.Git == "" {
			return ""
		}
		out, err := captureCommand(ctx, tools.Env(), workFolder, tools.Git, "show", commitSHA+":RELEASE_NOTES.md")
		if err != nil {
			return ""
		}
		if strings.TrimSpace(out) == "" {
			return ""
		}
		return out
	}
	b, err := os.ReadFile(filepath.Join(workFolder, "RELEASE_NOTES.md"))
	if err != nil || strings.TrimSpace(string(b)) == "" {
		return ""
	}
	return string(b)
}

// PublishResult reports the outcome of a publish attempt.
type PublishResult struct {
	ReleaseURL string   `json:"releaseUrl"`
	Tag        string   `json:"tag"`
	Uploaded   []string `json:"uploaded"`
}

// PublishBuild publishes one history record: it creates the
// release for the record's tag (or reuses the one already
// there), uploads the record's verified artifacts, and reads
// the release back to confirm.
// profile supplies the publish target + tag pattern; token is the
// owner's GitHub token (from the credential store or the session).
func PublishBuild(ctx context.Context, profile Profile, record BuildRecord, token, notes string) (PublishResult, error) {
	var result PublishResult
	if profile.PublishRepo == "" {
		return result, fmt.Errorf("this profile has no publish target (owner/repo)")
	}
	if token == "" {
		return result, fmt.Errorf("no GitHub token available — add one in the Publish section first")
	}
	if len(record.APKs) == 0 {
		return result, fmt.Errorf("this build has no verified artifacts to publish")
	}
	versionName := record.VersionName
	// The tag takes the first APK's version code. A record's APKs are
	// in the profile's ABI order, so the first entry is the primary
	// ABI's code (for the TavV profile: the 32-bit build, the one its
	// release tags have always carried).
	versionCode := record.APKs[0].VersionCode
	tag := profile.ReleaseTag(versionName, versionCode)
	if profile.Type() == "go" && strings.TrimSpace(profile.TagPattern) == "" {
		// Go route: no version codes — the tag is just the version.
		tag = "v" + versionName
	}
	result.Tag = tag
	name := fmt.Sprintf("%s %s (%d)", profile.Name, versionName, versionCode)

	// 1. Reuse the release when the tag already has one — a
	// version's Windows bundle publishes onto the SAME release
	// as its APKs (v0.9.0), and re-publishing any build attaches
	// to its release instead of failing on the taken tag. Only
	// a tag with no release yet gets a fresh one.
	var release githubRelease
	status, respBody, err := ghDoRetry(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/releases/tags/%s", GitHubAPIBase, profile.PublishRepo, url.PathEscape(tag)), token, nil, "")
	if err != nil {
		return result, fmt.Errorf("checking for an existing release: %w", err)
	}
	if status == http.StatusOK {
		if err := json.Unmarshal(respBody, &release); err != nil {
			return result, fmt.Errorf("reading GitHub's release response: %w", err)
		}
	} else if status == http.StatusNotFound {
		createBody, _ := json.Marshal(map[string]any{
			"tag_name": tag,
			"name":     name,
			"body":     notes,
			"draft":    false,
		})
		createURL := fmt.Sprintf("%s/repos/%s/releases", GitHubAPIBase, profile.PublishRepo)
		status, respBody, err = ghDoRetry(ctx, http.MethodPost, createURL, token, createBody, "application/json")
		if err != nil {
			return result, fmt.Errorf("creating the release: %w", err)
		}
		if status != http.StatusCreated {
			return result, fmt.Errorf("creating the release: GitHub answered %d: %s", status, firstLine(string(respBody)))
		}
		if err := json.Unmarshal(respBody, &release); err != nil {
			return result, fmt.Errorf("reading GitHub's release response: %w", err)
		}
	} else {
		return result, fmt.Errorf("checking for an existing release: GitHub answered %d: %s", status, firstLine(string(respBody)))
	}
	result.ReleaseURL = release.HTMLURL

	// 2. Upload each artifact as a release asset. An asset
	// already on the release with the same name AND size is
	// this very file — skip it; same name at a different size
	// is a stale copy, deleted so the new one can take its
	// place (GitHub refuses duplicate asset names).
	uploadBase := release.UploadURL
	if i := strings.Index(uploadBase, "{"); i >= 0 {
		uploadBase = uploadBase[:i]
	}
	if uploadBase == "" {
		uploadBase = fmt.Sprintf("%s/repos/%s/releases/%d/assets", GitHubUploadsBase, profile.PublishRepo, release.ID)
	}
	type assetRef struct {
		id   int64
		size int64
	}
	existing := map[string]assetRef{}
	for _, a := range release.Assets {
		existing[a.Name] = assetRef{id: a.ID, size: a.Size}
	}
	for _, apk := range record.APKs {
		if cur, ok := existing[apk.File]; ok {
			if cur.size == apk.SizeBytes {
				result.Uploaded = append(result.Uploaded, apk.File)
				continue
			}
			dstatus, dbody, derr := ghDoRetry(ctx, http.MethodDelete, fmt.Sprintf("%s/repos/%s/releases/assets/%d", GitHubAPIBase, profile.PublishRepo, cur.id), token, nil, "")
			if derr != nil {
				return result, fmt.Errorf("removing the stale asset %s: %w", apk.File, derr)
			}
			if dstatus != http.StatusNoContent {
				return result, fmt.Errorf("removing the stale asset %s: GitHub answered %d: %s", apk.File, dstatus, firstLine(string(dbody)))
			}
		}
		data, err := os.ReadFile(apk.Path)
		if err != nil {
			return result, fmt.Errorf("reading %s for upload: %w", apk.File, err)
		}
		// The asset name is QUERY-ESCAPED (v0.9.41): House
		// Remote's APK name contains spaces and plus signs
		// ("House Remote-1.4.1-15-arm64-v8a+armeabi-v7a+x86+
		// x86_64.apk"), and raw, the request line is
		// malformed — GitHub's upload edge never answered,
		// so the upload died at the client timeout on both
		// 1.4.0 and 1.4.1 while TavV's clean-named assets
		// uploaded fine. Escaped, the name round-trips
		// exactly (pinned by TestPublishEscapesAssetName).
		assetURL := uploadBase + "?name=" + url.QueryEscape(apk.File)
		status, respBody, err := ghDoRetry(ctx, http.MethodPost, assetURL, token, data, "application/octet-stream")
		if err != nil {
			return result, fmt.Errorf("uploading %s: %w", apk.File, err)
		}
		if status != http.StatusCreated {
			return result, fmt.Errorf("uploading %s: GitHub answered %d: %s", apk.File, status, firstLine(string(respBody)))
		}
		result.Uploaded = append(result.Uploaded, apk.File)
	}

	// 3. Read the release back: publish is only done when GitHub's own
	// record shows every asset uploaded with the right size.
	status, respBody, err = ghDoRetry(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/releases/%d", GitHubAPIBase, profile.PublishRepo, release.ID), token, nil, "")
	if err != nil {
		return result, fmt.Errorf("reading the release back: %w", err)
	}
	if status != http.StatusOK {
		return result, fmt.Errorf("reading the release back: GitHub answered %d", status)
	}
	var confirmed githubRelease
	if err := json.Unmarshal(respBody, &confirmed); err != nil {
		return result, fmt.Errorf("reading the release back: %w", err)
	}
	want := map[string]int64{}
	for _, apk := range record.APKs {
		want[apk.File] = apk.SizeBytes
	}
	for _, asset := range confirmed.Assets {
		if size, ok := want[asset.Name]; ok && asset.Size == size {
			delete(want, asset.Name)
		}
	}
	if len(want) > 0 {
		missing := make([]string, 0, len(want))
		for name := range want {
			missing = append(missing, name)
		}
		return result, fmt.Errorf("the release exists (%s) but GitHub's read-back does not show these assets with matching sizes: %s", confirmed.HTMLURL, strings.Join(missing, ", "))
	}
	result.ReleaseURL = confirmed.HTMLURL
	return result, nil
}
