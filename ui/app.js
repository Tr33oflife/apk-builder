"use strict";
// APK Builder wizard UI (v0.1.1). Three steps:
//   1 · Source — drop a project + key files, or connect GitHub and
//       pick a repo + branch (or reuse an existing project).
//   2 · Set up — confirm what was detected, ABIs, signing.
//   3 · Build  — live steps + log, then the result in place.
// Vanilla JS, no dependencies — the app must work fully offline.

const $ = (id) => document.getElementById(id);
const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({
  "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;",
}[c]));

// fmtDur renders milliseconds the way build logs read best:
// 42s, 3m 05s, 1h 02m 10s.
function fmtDur(ms) {
  if (!ms || ms < 0) return "";
  const s = Math.round(ms / 1000);
  if (s < 60) return s + "s";
  const m = Math.floor(s / 60);
  const rs = s % 60;
  if (m < 60) return m + "m " + String(rs).padStart(2, "0") + "s";
  const h = Math.floor(m / 60);
  return h + "h " + String(m % 60).padStart(2, "0") + "m " + String(rs).padStart(2, "0") + "s";
}

// downloadURL triggers a browser download without leaving the page.
function downloadURL(url) {
  const a = document.createElement("a");
  a.href = url;
  a.download = "";
  document.body.appendChild(a);
  a.click();
  a.remove();
}

const KNOWN_ABIS = ["armeabi-v7a", "arm64-v8a", "x86_64"];
const SEP = navigator.platform && navigator.platform.startsWith("Win") ? "\\" : "/";

let profiles = [];
let defaults = { workBase: "", outputBase: "", dataDir: "" };
let buildPoll = null;
let logLineCount = 0;
let buildLogLines = [];
let lastBuildStatus = "idle";
let currentBuildId = "";
let currentRecord = null;

// The wizard's working state. source is one of:
//   {kind:"drop", info}            — a dropped local project
//   {kind:"github", repo, branch, cloneUrl}
//   {kind:"manual", url, branch}
//   {kind:"profile", profile}      — an existing profile card
const wiz = {
  source: null,
  keystore: null, // {path, name}
  keyfile: null,  // {path, name}
  profileId: "",  // set when reusing/editing an existing profile
  rebuildOf: "",  // profile name when "Build again with a different source" is in play (v0.4.0)
};

// ---------- API ----------
async function api(path, options) {
  const res = await fetch(path, options);
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || ("Request failed: " + res.status));
  return data;
}
const apiPost = (path, body) => api(path, {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify(body || {}),
});
// apiPoll is api() with a hard timeout, for the 1s build poll
// (v0.7.5): a request that never answers must not pile up behind
// the browser's per-host connection limit until the screen can
// never update again — it fails, and the next tick retries.
const apiPoll = async (path) => {
  const ctl = new AbortController();
  const timer = setTimeout(() => ctl.abort(), 8000);
  try { return await api(path, { signal: ctl.signal }); }
  finally { clearTimeout(timer); }
};
const profileById = (id) => profiles.find((p) => p.id === id);

// ---------- Screens ----------
let lastBuildStep = 1;
function showScreen(n) {
  if (typeof n === "number") {
    lastBuildStep = n;
    document.querySelectorAll(".nav-item").forEach((b) => b.classList.toggle("active", b.dataset.nav === "build"));
    $("stepper").style.display = "";
  }
  document.querySelectorAll(".screen").forEach((s) => s.classList.toggle("active", s.id === "screen-" + n));
  document.querySelectorAll("#stepper li").forEach((li) => {
    const step = parseInt(li.dataset.step, 10);
    li.classList.toggle("active", step === n);
    li.classList.toggle("done", step < n);
  });
  window.scrollTo({ top: 0 });
  // Live views (v0.9.18): the Progress screen refreshes
  // itself every 2 seconds while it is the screen on show.
  if (n === 3) startProgressAutoRefresh();
  else stopProgressAutoRefresh();
}

// Top-level navigation (v0.3.0 redesign): the wizard is one room
// of four — Build, History, Profiles, Settings — instead of one
// endless page with everything stacked under the results.
function goNav(name) {
  document.querySelectorAll(".nav-item").forEach((b) => b.classList.toggle("active", b.dataset.nav === name));
  $("stepper").style.display = name === "build" ? "" : "none";
  if (name === "build") showScreen(lastBuildStep);
  else showScreen(name);
  if (name === "cleanup") { loadCleanup(); loadSources(); loadCaches(); }
  if (name === "watches") loadWatches();
  if (name === "processes") startProcessesPolling();
  else stopProcessesPolling();
  if (name === "history") { refreshHistoryAll(); startHistoryAutoRefresh(); }
  else stopHistoryAutoRefresh();
}
document.querySelectorAll(".nav-item").forEach((b) => b.addEventListener("click", () => goNav(b.dataset.nav)));
$("to-settings").addEventListener("click", () => goNav("settings"));
$("h-run2").addEventListener("click", () => $("h-run").click());

// ---------- Drag & drop ----------
// The app never wants the browser's own file-drop behaviour: a
// file dropped outside a wired zone would navigate the page away
// from the app (or download the file) — the "where is my drag and
// drop?" failure. Swallow drops at the window level; wired zones
// still receive theirs first as the event bubbles from the
// target up.
window.addEventListener("dragover", (e) => e.preventDefault());
window.addEventListener("drop", (e) => e.preventDefault());

function wireDropzone(el, onDrop) {
  el.addEventListener("dragover", (e) => { e.preventDefault(); el.classList.add("dragover"); });
  el.addEventListener("dragleave", () => el.classList.remove("dragover"));
  el.addEventListener("drop", (e) => {
    e.preventDefault();
    el.classList.remove("dragover");
    onDrop(e.dataTransfer);
  });
}

// walkEntries recursively collects {file, relPath} from dropped
// directory entries, skipping generated trees.
async function walkEntries(entries, prefix, out) {
  for (const entry of entries) {
    const rel = prefix ? prefix + "/" + entry.name : entry.name;
    if (entry.isDirectory) {
      if ([".git", "build", ".dart_tool"].includes(entry.name)) continue;
      const reader = entry.createReader();
      const children = await new Promise((res, rej) => reader.readEntries(res, rej));
      await walkEntries(children, rel, out);
    } else if (entry.isFile) {
      const file = await new Promise((res, rej) => entry.file(res, rej));
      out.push({ file, rel });
    }
  }
}

// awaitIngestJob polls the server's source-ingest job (v0.7.3)
// and narrates it into the status element: extracting and
// staging are minutes of work on a slow disk, and a silent
// "Receiving…" was indistinguishable from a hang.
async function awaitIngestJob(statusEl, name) {
  const el = statusEl || $("drop-source-status");
  for (;;) {
    const j = await api("/api/source/job");
    if (j.phase === "done") return j.info;
    if (j.phase === "error") throw new Error(j.error || "Receiving the source failed.");
    const label = j.phase === "extracting" ? "Unpacking "
      : j.phase === "syncing" ? "Updating the project folder — "
      : "Staging ";
    el.textContent = label + name + "… " +
      (j.total > 1 ? Number(j.done).toLocaleString() + " / " + Number(j.total).toLocaleString() + " files" : "");
    await new Promise((r) => setTimeout(r, 700));
  }
}

let ingestInFlight = false;

async function uploadZipFile(zipFile, statusEl) {
  const el = statusEl || $("drop-source-status");
  if (ingestInFlight) throw new Error("Still receiving the previous source — wait for it to finish.");
  ingestInFlight = true;
  try {
    el.textContent = "Receiving " + zipFile.name + "…";
    const res = await fetch("/api/source/zip?name=" + encodeURIComponent(zipFile.name), {
      method: "POST", body: zipFile,
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || "Zip upload failed");
    return await awaitIngestJob(el, zipFile.name);
  } finally {
    ingestInFlight = false;
  }
}

// uploadFolderFiles sends [{file, rel}] through the folder-upload
// endpoints, reporting progress. Used by folder drops and by the
// folder chooser alike.
async function uploadFolderFiles(collected, rootName) {
  const status = $("drop-source-status");
  if (!collected.length) throw new Error("That folder looked empty.");
  if (ingestInFlight) throw new Error("Still receiving the previous source — wait for it to finish.");
  ingestInFlight = true;
  try {
    status.textContent = "Receiving " + collected.length + " files…";
    const start = await apiPost("/api/source/folder-start", { name: rootName });
    let sent = 0;
    for (const { file, rel } of collected) {
      const res = await fetch("/api/source/folder-file?id=" + encodeURIComponent(start.id), {
        method: "POST",
        headers: { "X-File-Path": rel },
        body: file,
      });
      if (!res.ok) {
        const data = await res.json().catch(() => ({}));
        throw new Error(data.error || "Upload failed at " + rel);
      }
      sent++;
      if (sent % 25 === 0) status.textContent = "Receiving… " + sent + " / " + collected.length + " files";
    }
    await apiPost("/api/source/folder-finish", { id: start.id });
    return await awaitIngestJob(status, rootName);
  } finally {
    ingestInFlight = false;
  }
}

function setSourceStatus(html) { $("drop-source-status").innerHTML = html; }

function acceptSourceInfo(info) {
  wiz.source = { kind: "drop", info };
  wiz.profileId = "";
  setSourceStatus(`<span class="good">✓ ${esc(info.name)} ${esc(info.versionName || "")}</span> — ready. ` +
    (info.skipped ? esc(info.skipped) + " generated item(s) skipped." : ""));
  refreshNext();
}

async function onSourceDrop(dt) {
  setSourceStatus('<span class="muted">Working…</span>');
  try {
    const files = [...(dt.files || [])];
    const zipFile = files.find((f) => f.name.toLowerCase().endsWith(".zip"));
    if (zipFile) {
      acceptSourceInfo(await uploadZipFile(zipFile));
      return;
    }
    const items = [...(dt.items || [])];
    const entries = items.map((i) => i.webkitGetAsEntry && i.webkitGetAsEntry()).filter(Boolean);
    const dirEntry = entries.find((e) => e.isDirectory);
    if (!dirEntry) throw new Error("Drop a project folder, or a .zip of one.");
    const collected = [];
    await walkEntries([dirEntry], "", collected);
    acceptSourceInfo(await uploadFolderFiles(collected, dirEntry.name));
  } catch (err) {
    setSourceStatus('<span class="bad">' + esc(err.message) + "</span>");
  }
}

// The source zone's chooser buttons (it is not itself a file input).
$("pick-zip").addEventListener("click", (e) => { e.stopPropagation(); $("source-zip-input").click(); });
$("pick-folder").addEventListener("click", (e) => { e.stopPropagation(); $("source-folder-input").click(); });
$("source-zip-input").addEventListener("change", async (e) => {
  const file = e.target.files[0];
  e.target.value = "";
  if (!file) return;
  setSourceStatus('<span class="muted">Working…</span>');
  try { acceptSourceInfo(await uploadZipFile(file)); }
  catch (err) { setSourceStatus('<span class="bad">' + esc(err.message) + "</span>"); }
});
$("source-folder-input").addEventListener("change", async (e) => {
  const files = [...e.target.files];
  e.target.value = "";
  if (!files.length) return;
  setSourceStatus('<span class="muted">Working…</span>');
  try {
    const collected = files
      .filter((f) => f.webkitRelativePath && !f.webkitRelativePath.split("/").some((seg) => [".git", "build", ".dart_tool"].includes(seg)))
      .map((f) => ({ file: f, rel: f.webkitRelativePath }));
    const rootName = files[0].webkitRelativePath.split("/")[0] || "project";
    acceptSourceInfo(await uploadFolderFiles(collected, rootName));
  } catch (err) {
    setSourceStatus('<span class="bad">' + esc(err.message) + "</span>");
  }
});

async function uploadKeyFile(file, slot, statusId) {
  const res = await fetch("/api/keys/upload?name=" + encodeURIComponent(file.name), {
    method: "POST", body: file,
  });
  const data = await res.json();
  if (!res.ok) throw new Error(data.error || "Key upload failed");
  wiz[slot] = { path: data.path, name: data.name };
  $(statusId).innerHTML = `<span class="good">✓ ${esc(data.name)}</span>`;
}

// wireKeySlot binds one key drop zone + its file input. The same
// slot exists on Step 1 (one-off for the wizard flow) and, since
// v0.7.2, on Step 2 (the project-card route lands there directly);
// `after` lets Step 2 refresh its signing summary + ready line
// the moment a file lands.
function wireKeySlot(zoneId, inputId, slot, statusId, after) {
  const zone = $(zoneId);
  wireDropzone(zone, async (dt) => {
    const file = [...(dt.files || [])][0];
    if (!file) return;
    try { await uploadKeyFile(file, slot, statusId); if (after) after(); } catch (err) {
      $(statusId).innerHTML = '<span class="bad">' + esc(err.message) + "</span>";
    }
  });
  zone.addEventListener("click", () => $(inputId).click());
  $(inputId).addEventListener("change", async (e) => {
    const file = e.target.files[0];
    if (file) {
      try { await uploadKeyFile(file, slot, statusId); if (after) after(); } catch (err) { alert(err.message); }
    }
    e.target.value = "";
  });
}

// ---------- GitHub picker ----------
let ghRepos = [];
let ghChosen = null;

// Quit (v0.7.5): the app is a local server — closing this tab
// never stopped it, and copies piled up in Task Manager. This is
// the real exit: the server cancels any running build and the
// process ends.
$("quit-app").addEventListener("click", async () => {
  if (lastBuildStatus === "running" &&
      !window.confirm("A build is running. Quit anyway? The build will be stopped.")) return;
  try { await apiPost("/api/quit", {}); } catch { /* the server may already be gone */ }
  stopBuildPolling();
  document.body.innerHTML = '<div style="padding:3rem;font-family:system-ui,sans-serif;color:#dbe4f0;background:#0b1220;min-height:100vh;box-sizing:border-box"><h1>APK Builder has closed</h1><p>The program is no longer running — you can close this tab.</p></div>';
});

async function loadTokenStatus() {
  try {
    const st = await api("/api/token");
    const has = st.hasStored || st.hasSession;
    $("gh-dot").classList.toggle("on", !!has);
    const ghState = $("gh-state");
    ghState.textContent = has ? "Connected" : "Not connected";
    ghState.classList.toggle("ok", !!has);
    $("gh-exp-text").textContent = has ? "Token stored on this PC" : "Connect from the Home screen";
    $("gh-disconnect").hidden = !has;
    $("gh-token-form").hidden = has;
    $("gh-picker").hidden = !has;
    if (has && !ghRepos.length) loadRepos();
    if (!has) {
      // A login may still be waiting from before a page refresh —
      // pick its card and polling back up.
      try {
        const flow = await api("/api/github/connect/status");
        if (flow.state === "awaiting") startGhLoginPoll();
      } catch { /* no flow to resume */ }
    }
    return st;
  } catch { return null; }
}

$("gh-disconnect").addEventListener("click", async () => {
  try {
    await api("/api/token", { method: "DELETE" });
    ghRepos = [];
    await loadTokenStatus();
  } catch (err) { alert(err.message); }
});

$("gh-save-token").addEventListener("click", async () => {
  const token = $("gh-token").value.trim();
  if (!token) return;
  try {
    await apiPost("/api/token", { token, remember: $("gh-remember").checked });
    $("gh-token").value = "";
    ghRepos = [];
    await loadTokenStatus();
  } catch (err) { alert(err.message); }
});

// --- GitHub login (device flow, v0.9.5) -------------------------
// Connect asks the server for a code, shows it here, and polls
// the flow status until GitHub's approval lands the token in
// the credential store — then the picker takes over exactly as
// if a token had been pasted.
let ghLoginTimer = null;
let ghLoginUri = "https://github.com/login/device";

function stopGhLoginPoll() {
  if (ghLoginTimer) { clearInterval(ghLoginTimer); ghLoginTimer = null; }
}

async function ghLoginPoll() {
  try {
    const st = await api("/api/github/connect/status");
    if (st.state === "done") {
      stopGhLoginPoll();
      $("gh-login-wait").hidden = true;
      const msg = $("gh-login-msg");
      msg.textContent = "✓ Connected to GitHub" + (st.login ? " as " + st.login : "") + ".";
      msg.className = "message ok";
      ghRepos = [];
      await loadTokenStatus();
    } else if (st.state === "error" || st.state === "denied" || st.state === "expired") {
      stopGhLoginPoll();
      $("gh-login-wait").hidden = true;
      const msg = $("gh-login-msg");
      msg.textContent = st.error || "The login did not finish.";
      msg.className = "message error";
    } else if (st.state === "awaiting" && st.userCode) {
      $("gh-login-code").textContent = st.userCode;
      if (st.verificationUri) ghLoginUri = st.verificationUri;
      $("gh-login-wait").hidden = false;
    }
  } catch { /* a failed poll is not a failed login */ }
}

function startGhLoginPoll() {
  stopGhLoginPoll();
  ghLoginTimer = setInterval(ghLoginPoll, 3000);
  ghLoginPoll();
}

$("gh-login").addEventListener("click", async () => {
  const msg = $("gh-login-msg");
  msg.textContent = "";
  msg.className = "message";
  try {
    const r = await apiPost("/api/github/connect/start", {});
    $("gh-login-code").textContent = r.userCode;
    if (r.verificationUri) ghLoginUri = r.verificationUri;
    $("gh-login-wait").hidden = false;
    window.open(ghLoginUri, "_blank");
    startGhLoginPoll();
  } catch (err) {
    msg.textContent = err.message;
    msg.className = "message error";
  }
});

$("gh-login-open").addEventListener("click", () => window.open(ghLoginUri, "_blank"));

$("gh-login-cancel").addEventListener("click", async () => {
  stopGhLoginPoll();
  try { await apiPost("/api/github/connect/cancel", {}); } catch { /* already gone */ }
  $("gh-login-wait").hidden = true;
});

async function loadRepos() {
  const wrap = $("gh-repos");
  wrap.innerHTML = '<p class="muted">Loading your repositories…</p>';
  try {
    const data = await api("/api/github/repos");
    ghRepos = data.repos || [];
    renderRepos("");
  } catch (err) {
    wrap.innerHTML = '<p class="message error">' + esc(err.message) + "</p>";
  }
}

function renderRepos(filter) {
  const wrap = $("gh-repos");
  wrap.innerHTML = "";
  const list = ghRepos.filter((r) => !filter || r.fullName.toLowerCase().includes(filter.toLowerCase()));
  if (!list.length) {
    wrap.innerHTML = '<p class="muted">No repositories match.</p>';
    return;
  }
  for (const repo of list.slice(0, 200)) {
    const div = document.createElement("div");
    div.className = "repo-row" + (ghChosen && ghChosen.fullName === repo.fullName ? " selected" : "");
    div.innerHTML = `<span>${esc(repo.fullName)}</span>${repo.private ? '<span class="pill warn">private</span>' : ""}`;
    div.addEventListener("click", () => chooseRepo(repo));
    wrap.appendChild(div);
  }
}

$("gh-filter").addEventListener("input", (e) => renderRepos(e.target.value));

async function chooseRepo(repo) {
  ghChosen = repo;
  renderRepos($("gh-filter").value);
  const sel = $("gh-branch");
  sel.innerHTML = "<option>Loading branches…</option>";
  try {
    const data = await api("/api/github/branches?repo=" + encodeURIComponent(repo.fullName));
    sel.innerHTML = "";
    for (const b of data.branches || []) sel.add(new Option(b, b));
    if (repo.defaultBranch) sel.value = repo.defaultBranch;
    setGitHubSource();
  } catch (err) {
    $("gh-chosen").textContent = err.message;
    $("gh-chosen").className = "message error";
  }
}

function setGitHubSource() {
  if (!ghChosen) return;
  const branch = $("gh-branch").value;
  if (!branch) return;
  wiz.source = { kind: "github", repo: ghChosen.fullName, branch, cloneUrl: ghChosen.cloneUrl };
  wiz.profileId = "";
  $("gh-chosen").textContent = "✓ " + ghChosen.fullName + " @ " + branch;
  $("gh-chosen").className = "message ok";
  refreshNext();
}

$("gh-branch").addEventListener("change", setGitHubSource);

// Manual URL fallback.
function manualSource() {
  const url = $("m-url").value.trim();
  const branch = $("m-branch").value.trim();
  if (url) {
    wiz.source = { kind: "manual", url, branch: branch || "main" };
    wiz.profileId = "";
  }
  refreshNext();
}
$("m-url").addEventListener("input", manualSource);
$("m-branch").addEventListener("input", manualSource);

// ---------- Step 1: projects + next ----------
// refreshNext also says WHY Next is disabled (v0.4.0 — a dead
// button with no explanation was this app's recurring complaint).
function refreshNext() {
  $("to-step2").disabled = !wiz.source;
  const reason = $("next-reason");
  if (!reason) return;
  if (wiz.source) {
    reason.textContent = "";
  } else if (wiz.rebuildOf) {
    reason.textContent = "Drop the new source for " + wiz.rebuildOf + " (zip, folder or GitHub) to continue — its setup and signing stay as saved.";
  } else {
    reason.textContent = "Choose a saved project above, drop a source, or connect GitHub to continue.";
  }
}

// The newest build status per profile, for the project
// cards' lit status dots (v1.0.2, mockup v2). historyRecords
// is kept by loadHistory; records arrive newest first, so the
// first sighting of a profile is its latest build.
let historyRecords = [];
function latestStatusByProfile() {
  const map = {};
  for (const rec of historyRecords) {
    if (rec.profileId && !(rec.profileId in map)) map[rec.profileId] = rec.status;
  }
  return map;
}
const DOT_CLASS = { succeeded: "ok", failed: "bad", cancelled: "warn", interrupted: "warn", running: "run" };

// Sidebar profile list (mockup v2): every profile, with a lit
// dot when a live watch targets it. Clicking a row opens the
// profile in the editor.
let sideWatches = [];
// sameRepoRef compares two repo references (URL or slug) the
// way the wizard's Go side does: host, .git and case ignored.
function sameRepoRef(a, b) {
  const norm = (s) => String(s || "").trim().toLowerCase()
    .replace(/^https?:\/\//, "").replace(/^git@github\.com:/, "github.com/")
    .replace(/\.git$/, "").replace(/\/$/, "");
  return norm(a) !== "" && norm(a) === norm(b);
}
function watchForProfile(p) {
  return sideWatches.find((w) => w.enabled &&
    ((w.mode === "bound" && w.profileId === p.id) ||
     (p.repoUrl && w.repo && sameRepoRef(w.repo, p.repoUrl))));
}
function renderSidebarProfiles() {
  const wrap = $("side-profiles");
  if (!wrap) return;
  wrap.innerHTML = "";
  for (const p of profiles) {
    const row = document.createElement("div");
    row.className = "side-prof";
    const lit = !!watchForProfile(p);
    row.innerHTML = `<span class="st${lit ? "" : " idle"}"></span><span class="sp-name">${esc(p.name)}</span>`;
    row.title = lit ? "Watched — builds on push" : "Not watched";
    row.addEventListener("click", () => { goNav("profiles"); editProfile(p.id); });
    wrap.appendChild(row);
  }
}
async function loadSideWatches() {
  try {
    const data = await api("/api/watches");
    sideWatches = data.watches || [];
  } catch { /* sidebar dots are best-effort */ }
  renderSidebarProfiles();
  renderProjectCards();
}

const ROUTE_LABEL = { flutter: "Flutter", gradle: "Gradle", go: "Go", "flutter-win": "Flutter · Windows" };

// shortRepo reduces a repo URL or slug to its repo name, the
// way the mockup's cards name what they watch ("plezy-fork").
function shortRepo(url) {
  if (!url) return "—";
  const m = String(url).match(/([^/:]+)\/([^/]+?)(?:\.git)?\/?$/);
  return m ? m[2] : url;
}

// The newest history RECORD per profile (version + publish
// state), for the project cards' "Last:" line.
function latestRecordByProfile() {
  const map = {};
  for (const rec of historyRecords) {
    if (rec.profileId && !(rec.profileId in map)) map[rec.profileId] = rec;
  }
  return map;
}

function renderProjectCards() {
  const wrap = $("project-cards");
  const card = $("your-projects");
  wrap.innerHTML = "";
  card.hidden = !profiles.length;
  const lastMap = latestRecordByProfile();
  for (const p of profiles) {
    const div = document.createElement("div");
    div.className = "project-card";
    const openProfile = () => {
      wiz.source = { kind: "profile", profile: p };
      wiz.profileId = p.id;
      wiz.rebuildOf = "";
      wiz.keystore = p.keystorePath ? { path: p.keystorePath, name: p.keystorePath.split(/[\\/]/).pop() } : null;
      wiz.keyfile = p.keyFilePath ? { path: p.keyFilePath, name: p.keyFilePath.split(/[\\/]/).pop() } : null;
      refreshNext();
      goStep2();
    };
    const local = p.sourceMode === "local";
    const tag = (ROUTE_LABEL[p.type] || p.type || "") + (local ? " · folder" : " · repo");
    const w = watchForProfile(p);
    let line1, line2;
    if (local) {
      line1 = "From " + (p.localFolder || "—");
      line2 = "No repo — builds the folder as it stands.";
    } else if (w) {
      line1 = "Watching " + shortRepo(p.repoUrl) + (w.branch ? " · " + w.branch : "");
      line2 = w.action === "build" ? "Builds and publishes on every push." : "Watches for new commits.";
    } else {
      line1 = shortRepo(p.repoUrl);
      line2 = "Builds on demand.";
    }
    const last = lastMap[p.id];
    let lastHTML = '<div class="last">No builds yet</div>';
    if (last) {
      const ver = last.versionName
        ? "v" + last.versionName + (last.versionCode ? " (" + last.versionCode + ")" : "")
        : (last.name || "");
      const tail = last.published
        ? ' · <span class="pub">Published</span>'
        : last.status === "succeeded" ? " · built, not published" : " · " + esc(last.status || "");
      lastHTML = `<div class="last">Last: ${esc(ver)}${tail}</div>`;
    }
    const head = document.createElement("div");
    head.innerHTML = `<h3><span class="pc-name">${esc(p.name)}</span> <span class="tag">${esc(tag)}</span></h3><p>${esc(line1)}<br>${esc(line2)}</p>${lastHTML}`;
    div.appendChild(head);
    const actions = document.createElement("div");
    actions.className = "pc-btns";
    const build = document.createElement("button");
    build.type = "button";
    build.className = "primary pc-build";
    build.textContent = "Build now";
    build.title = "Open " + p.name + " ready to build, with its saved setup";
    build.addEventListener("click", openProfile);
    const second = document.createElement("button");
    second.type = "button";
    second.textContent = local ? "Open folder" : "History";
    second.addEventListener("click", () => {
      if (local) {
        const dir = p.outputFolder || p.localFolder;
        if (dir) apiPost("/api/open-folder", { path: dir }).catch((e) => alert(e.message));
      } else {
        goNav("history");
      }
    });
    const del = document.createElement("button");
    del.type = "button";
    del.className = "project-delete";
    del.textContent = "Delete";
    del.title = "Delete this project";
    del.setAttribute("aria-label", "Delete project " + p.name);
    del.addEventListener("click", async () => {
      if (!confirm("Delete the project \"" + p.name + "\"? This removes its profile only — source, output and staged files are not touched.")) return;
      del.disabled = true;
      try {
        await api("/api/profiles/" + encodeURIComponent(p.id), { method: "DELETE" });
        if (wiz.profileId === p.id) {
          wiz.profileId = "";
          if (wiz.source && wiz.source.kind === "profile") wiz.source = null;
          refreshNext();
        }
        if ($("p-id").value === p.id) clearEditor();
        await loadProfiles();
      } catch (err) {
        alert(err.message);
        del.disabled = false;
      }
    });
    actions.appendChild(build);
    actions.appendChild(second);
    actions.appendChild(del);
    div.appendChild(actions);
    wrap.appendChild(div);
  }
}

$("to-step2").addEventListener("click", goStep2);
$("back-to-1").addEventListener("click", () => { refreshNext(); showScreen(1); });

// ---------- Step 2: set up ----------
// samePath compares two filesystem paths the way Windows sees
// them (case-insensitive, slash-agnostic, no trailing slash).
function samePath(a, b) {
  const norm = (s) => String(s || "").replace(/[\\/]+$/, "").replace(/\//g, "\\").toLowerCase();
  return norm(a) !== "" && norm(a) === norm(b);
}

function joinPath(base, name) {
  if (!base) return name;
  return base.replace(/[\\/]+$/, "") + SEP + name;
}

function renderS2ABIs(selected, offsets) {
  const chips = $("s2-abis");
  const offs = $("s2-offsets");
  chips.innerHTML = "";
  offs.innerHTML = "";
  for (const abi of KNOWN_ABIS) {
    const label = document.createElement("label");
    label.className = "inline-check";
    label.innerHTML = `<input type="checkbox" value="${esc(abi)}" ${selected.includes(abi) ? "checked" : ""}> ${esc(abi)}`;
    chips.appendChild(label);
    const row = document.createElement("div");
    row.className = "abi-row";
    row.innerHTML = `<span class="field-label">${esc(abi)} extra version-code offset (Flutter already adds its ABI code × 1000)</span>
      <input type="number" data-s2-offset="${esc(abi)}" value="${esc(offsets[abi] ?? "")}" placeholder="0">`;
    offs.appendChild(row);
  }
}

// refreshS2Signing renders Step 2's signing summary from the
// wizard state (session-picked files win over the profile's).
// Extracted in v0.7.2 so the Step 2 drop zones can refresh it
// the moment a keystore/keyfile lands — Step 2 gained its own
// key slots because the project-card route jumps straight here
// and Step 1's zones were unreachable from it.
function refreshS2Signing() {
  const p = wiz.s2profile || null;
  const isGradle = wiz.projectType === "gradle";
  const isGo = wiz.projectType === "go";
  const isWin = wiz.projectType === "flutter-win";
  const keyfile = wiz.keyfile || (p && p.keyFilePath ? { path: p.keyFilePath, name: p.keyFilePath.split(/[\\/]/).pop() } : null);
  const keystore = wiz.keystore || (p && p.keystorePath ? { path: p.keystorePath, name: p.keystorePath.split(/[\\/]/).pop() } : null);
  if (keyfile) {
    $("s2-signing-summary").innerHTML = "Keyfile <strong>" + esc(keyfile.name) + "</strong> — passwords and alias come from the file. Nothing to type.";
    $("s2-passwords").hidden = true;
  } else if (keystore) {
    $("s2-signing-summary").innerHTML = "Keystore <strong>" + esc(keystore.name) + "</strong> — type its passwords (asked every build, never stored).";
    $("s2-passwords").hidden = false;
  } else if (isGo || isWin) {
    $("s2-signing-summary").textContent = "Windows builds ship unsigned — no keystore needed for this project.";
    $("s2-passwords").hidden = true;
  } else if (isGradle) {
    $("s2-signing-summary").textContent = "No keystore — the project's own signing configuration signs this build. Drop a keystore or keyfile below only if you want APK Builder's key injected instead.";
    $("s2-passwords").hidden = true;
  } else {
    $("s2-signing-summary").innerHTML = '<span class="bad">No keystore yet.</span> Drop one right here below (or set it permanently in Profiles) — a signed build needs it.';
    $("s2-passwords").hidden = false;
  }
  $("s2-signing-inspect").textContent = "";
  if (keyfile) inspectKeyfileInto(keyfile.path, $("s2-signing-inspect"));
  // Keep the Step 2 drop zones' status lines honest about files
  // picked earlier (Step 1, or a previous Step 2 visit).
  if (wiz.keystore) $("s2-drop-keystore-status").innerHTML = `<span class="good">✓ ${esc(wiz.keystore.name)}</span>`;
  if (wiz.keyfile) $("s2-drop-keyfile-status").innerHTML = `<span class="good">✓ ${esc(wiz.keyfile.name)}</span>`;
}

function goStep2() {
  if (!wiz.source) return;
  const src = wiz.source;
  let p = null;
  if (src.kind === "profile") p = src.profile;
  // Choice persistence (2026-11-09, his ask): a dropped source
  // whose warm folder belongs to a saved profile IS that
  // profile — open it with its name, output folder, signing and
  // publish already filled in, instead of a fresh blank setup
  // he has to re-type every time.
  wiz.matchedProfile = null;
  if (!p && src.kind === "drop" && src.info && src.info.folder) {
    const match = profiles.find((pr) =>
      (!pr.sourceMode || pr.sourceMode === "local") && pr.localFolder && samePath(pr.localFolder, src.info.folder));
    if (match) {
      p = match;
      wiz.profileId = match.id;
      wiz.matchedProfile = match.name;
    }
  }

  // Build again with a different source (v0.4.0): the source is
  // new, but the profile being rebuilt supplies the setup — name,
  // output, signing, publish — so a code adjustment does not mean
  // re-typing the whole Step 2.
  if (!p && wiz.rebuildOf && wiz.profileId) {
    p = profileById(wiz.profileId) || null;
  }

  // Prefill from the existing profile, or sensible new-project values.
  $("s2-name").value = p ? p.name
    : src.kind === "drop" ? (src.info.name || "Project")
    : src.kind === "github" ? src.repo.split("/").pop()
    : "Project";
  $("s2-source-summary").textContent =
    src.kind === "drop" ? "Local source (dropped): " + src.info.folder + (wiz.matchedProfile ? " — matched your saved profile \u2018" + wiz.matchedProfile + "\u2019, so its name, output folder and signing below are the ones you saved." : wiz.rebuildOf ? " — rebuilding \u2018" + wiz.rebuildOf + "\u2019 with this new source; the setup below is its saved one." : "")
    : src.kind === "github" ? "GitHub: " + src.repo + " @ " + src.branch + " — cloned fresh, then kept up to date."
    : src.kind === "manual" ? "Git: " + src.url + " @ " + src.branch + " — cloned fresh, then kept up to date."
    : (p.sourceMode === "local" ? "Local source: " + p.localFolder : "Git: " + p.repoUrl + " @ " + (p.defaultBranch || ""));
  // Build route (v0.2.0): gradle projects hide the Flutter-only
  // fields — their own build decides APKs, defines don't exist.
  wiz.projectType = p ? (p.projectType || "flutter")
    : src.kind === "drop" ? (src.info.type || "flutter")
    : "flutter";
  const isGradle = wiz.projectType === "gradle";
  const isGo = wiz.projectType === "go";
  const isWin = wiz.projectType === "flutter-win";
  document.querySelectorAll(".flutter-only").forEach((el) => { el.style.display = isGradle || isGo ? "none" : ""; });
  document.querySelectorAll(".abi-only").forEach((el) => { el.style.display = isGradle || isGo || isWin ? "none" : ""; });
  $("s2-gradle-hint").hidden = !isGradle;
  $("s2-go-hint").hidden = !isGo;
  $("s2-win-hint").hidden = !isWin;
  $("s2-win-fields").hidden = !isWin;
  $("s2-signing").hidden = isWin;
  $("s2-win-exe").value = p ? (p.winExeName || "") : "";
  $("s2-win-bundle").value = p ? (p.winBundleName || "") : "";
  renderS2ABIs(p ? (p.abis || []) : ["armeabi-v7a", "arm64-v8a"], p ? (p.versionOffsets || {}) : {});
  $("s2-defines").value = p ? Object.entries(p.dartDefines || {}).map(([k, v]) => `${k}=${v}`).join("\n") : "";
  $("s2-codegen").value = p ? (p.codegenCommand || "")
    : (src.kind === "drop" && src.info.hasCodegen ? "bash scripts/codegen.sh" : "");
  $("s2-tests").value = p ? (p.testCommand || "") : "";
  $("s2-flutter").value = p ? (p.expectedFlutter || "") : "";
  $("s2-output").value = p ? (p.outputFolder || "") : joinPath(defaults.outputBase, $("s2-name").value);
  $("s2-publish").value = p ? (p.publishRepo || "") : "";
  $("s2-signer").value = p ? (p.expectedSigner || "") : "";
  $("s2-autopublish").checked = p ? !!p.autoPublish : false;
  $("s2-autoinstall").checked = p ? !!p.autoInstall : false;
  $("s2-tvaddress").value = p && p.tvAddress ? p.tvAddress : (localStorage.getItem("apkbuilder.tvAddress") || "");

  wiz.s2profile = p;
  refreshS2Signing();
  $("s2-store-password").value = "";
  $("s2-key-password").value = "";
  $("s2-message").textContent = "";
  showScreen(2);
  refreshReadyLine();
  updateDiskLine();
  loadS2Version(p);
}

// ---------- Step 2: version peek + set, disk line (v0.6.0) ----------
// The version row reads the version straight out of the project
// folder (pubspec / Gradle build file / VERSION) and can rewrite
// it before the build — the release-loop chore of hand-editing
// the version file, moved onto the build screen. Git projects
// are the exception: their version lives in the repo, because
// the builder keeps clones clean (a dirty tree stops a build),
// so for them the row reports the cloned version read-only.
let s2VersionFolder = "";

function s2VersionFolderFor(p) {
  const src = wiz.source;
  if (src && src.kind === "drop" && src.info) return src.info.folder || "";
  if (p) return p.sourceMode === "local" ? (p.localFolder || "") : (p.workFolder || "");
  return "";
}

async function loadS2Version(p) {
  const row = $("s2-version-row");
  const msg = $("s2-version-msg");
  msg.textContent = "";
  s2VersionFolder = s2VersionFolderFor(p);
  if (!s2VersionFolder) { row.hidden = true; return; }
  const gitMode = !!(p && p.sourceMode && p.sourceMode !== "local" && !(wiz.source && wiz.source.kind === "drop"));
  try {
    const pv = await apiPost("/api/version/peek", { folder: s2VersionFolder });
    row.hidden = false;
    $("s2-version-current").textContent = "Project version now: " + pv.versionName + (pv.versionCode ? " (build " + pv.versionCode + ")" : "") + (gitMode ? " — git project: bump the version in the repo; the builder keeps its clone clean." : " — set a new one here and this build uses it.");
    $("s2-version-name").value = pv.versionName || "";
    $("s2-version-code").value = pv.versionCode || "";
    $("s2-version-code-wrap").hidden = pv.type === "go";
    $("s2-version-name").disabled = gitMode;
    $("s2-version-code").disabled = gitMode;
    $("s2-version-set").disabled = gitMode;
  } catch {
    row.hidden = true; // uncloned git project or unreadable folder — nothing to show
  }
}

$("s2-version-set").addEventListener("click", async () => {
  const msg = $("s2-version-msg");
  msg.textContent = "";
  try {
    const pv = await apiPost("/api/version/set", {
      folder: s2VersionFolder,
      versionName: $("s2-version-name").value.trim(),
      versionCode: parseInt($("s2-version-code").value, 10) || 0,
    });
    $("s2-version-current").textContent = "Project version now: " + pv.versionName + (pv.versionCode ? " (build " + pv.versionCode + ")" : "") + " — this build will use it.";
    msg.textContent = "Version set.";
    msg.className = "message ok";
  } catch (err) {
    msg.textContent = err.message;
    msg.className = "message error";
  }
});

async function updateDiskLine() {
  const el = $("s2-disk");
  const out = $("s2-output").value.trim();
  if (!out) { el.textContent = ""; return; }
  try {
    const r = await api("/api/disk?path=" + encodeURIComponent(out));
    const gb = r.freeBytes / 1073741824;
    el.textContent = "Free space on the output drive: " + gb.toFixed(1) + " GB" +
      (gb < 5 ? " — low. Builds can need several GB; the Clean up room can free space before this becomes a failed build." :
       gb < 8 ? " — builds can need several GB; worth keeping an eye on." : "");
    el.className = gb < 5 ? "hint bad" : "hint";
  } catch { el.textContent = ""; }
}

$("s2-output").addEventListener("change", updateDiskLine);

// inspectKeyfileInto shows what a keyfile points at (v0.4.0):
// the alias it names and whether the keystore it references is
// really there — so a picked file can be checked by eye, not
// by hope. Passwords are never shown, only that they exist.
async function inspectKeyfileInto(path, el) {
  if (!path || !el) return;
  try {
    const r = await apiPost("/api/keys/inspect", { path });
    const storeName = r.storeFile ? r.storeFile.split(/[\\/]/).pop() : "";
    el.textContent = r.storeFile
      ? "Keyfile points at keystore " + storeName + (r.storeExists ? " ✓ found" : " — NOT FOUND at " + r.storePath) + (r.alias ? " · alias " + r.alias : "") + (r.hasPasswords ? " · passwords included" : " · no passwords in the file")
      : "This keyfile names no keystore file.";
  } catch {
    el.textContent = "";
  }
}

$("s2-same-password").addEventListener("change", (e) => {
  $("s2-keypw-wrap").style.display = e.target.checked ? "none" : "";
});
$("s2-same-password").dispatchEvent(new Event("change"));

function collectS2Profile() {
  const src = wiz.source;
  const existing = wiz.profileId ? profileById(wiz.profileId) : null;
  const name = $("s2-name").value.trim();
  const defines = {};
  for (const line of $("s2-defines").value.split("\n")) {
    const t = line.trim();
    const i = t.indexOf("=");
    if (t && i > 0) defines[t.slice(0, i).trim()] = t.slice(i + 1).trim();
  }
  const abis = [...document.querySelectorAll("#s2-abis input[type=checkbox]:checked")].map((c) => c.value);
  const offsets = {};
  document.querySelectorAll("[data-s2-offset]").forEach((input) => {
    if (input.value !== "") offsets[input.dataset.s2Offset] = parseInt(input.value, 10) || 0;
  });
  const gradleRoute = wiz.projectType === "gradle" || wiz.projectType === "go";
  const noAbiRoute = gradleRoute || wiz.projectType === "flutter-win";
  // Rebind (v0.4.0): "Build again with a different source" keeps
  // the profile's identity and setup, but the SOURCE bindings
  // come from what was just dropped/picked — not the old ones.
  const rebind = !!wiz.rebuildOf;
  const p = {
    id: wiz.profileId || "",
    name,
    projectType: wiz.projectType || "flutter",
    sourceMode: rebind ? (src.kind === "drop" ? "local" : "git") : existing ? (existing.sourceMode || "git") : (src.kind === "drop" ? "local" : "git"),
    repoUrl: rebind ? (src.kind === "github" ? src.cloneUrl : src.kind === "manual" ? src.url : "") : existing ? existing.repoUrl : src.kind === "github" ? src.cloneUrl : src.kind === "manual" ? src.url : "",
    defaultBranch: rebind ? (src.kind === "github" || src.kind === "manual" ? src.branch : "") : existing ? existing.defaultBranch : src.kind === "github" || src.kind === "manual" ? src.branch : "",
    workFolder: existing && !rebind ? existing.workFolder : joinPath(defaults.workBase, name),
    localFolder: rebind ? (src.kind === "drop" ? src.info.folder : "") : existing ? existing.localFolder : src.kind === "drop" ? src.info.folder : "",
    outputFolder: $("s2-output").value.trim(),
    expectedFlutter: gradleRoute ? "" : $("s2-flutter").value.trim(),
    codegenCommand: $("s2-codegen").value.trim(),
    testCommand: $("s2-tests").value.trim(),
    dartDefines: gradleRoute ? {} : defines,
    abis: noAbiRoute ? [] : abis,
    versionOffsets: noAbiRoute ? {} : offsets,
    winExeName: $("s2-win-exe").value.trim(),
    winBundleName: $("s2-win-bundle").value.trim(),
    namePattern: existing ? existing.namePattern : "",
    keystorePath: wiz.keystore ? wiz.keystore.path : existing ? existing.keystorePath : "",
    keyFilePath: wiz.keyfile ? wiz.keyfile.path : existing ? existing.keyFilePath : "",
    keyAlias: existing ? existing.keyAlias : "",
    expectedSigner: $("s2-signer").value.trim(),
    publishRepo: $("s2-publish").value.trim(),
    tagPattern: existing ? existing.tagPattern : "",
    autoPublish: $("s2-autopublish").checked,
    autoInstall: $("s2-autoinstall").checked,
    tvAddress: $("s2-tvaddress").value.trim(),
  };
  return p;
}

$("start-build").addEventListener("click", async () => {
  const msg = $("s2-message");
  msg.textContent = "";
  try {
    const profile = collectS2Profile();
    if (!profile.name) throw new Error("Give the project a name first.");
    const saved = await apiPost("/api/profiles", profile);
    wiz.profileId = saved.id;

    const src = wiz.source;
    const branch = saved.sourceMode === "local" ? ""
      : src.kind === "github" || src.kind === "manual" ? src.branch
      : saved.defaultBranch;
    const useKeyfile = !!(wiz.keyfile || saved.keyFilePath);
    const storePW = useKeyfile ? "" : $("s2-store-password").value;
    const keyPW = useKeyfile ? "" : ($("s2-same-password").checked ? storePW : $("s2-key-password").value);

    const res = await apiPost("/api/build", {
      profileId: saved.id,
      branch,
      abis: saved.abis,
      storePassword: storePW,
      keyPassword: keyPW,
      quick: $("s2-quick").checked,
      fastResume: $("s2-fast-resume").checked,
    });
    currentBuildId = res.buildId;
    wiz.rebuildOf = "";
    currentRecord = null;
    logLineCount = 0;
    buildLogLines = [];
    polledBuildId = "";
    resultShownFor = "";
    $("b-log").textContent = "";
    $("result-card").hidden = true;
    refreshEndPublish();
    $("b-publish-msg").textContent = res.queued
      ? "Your build is queued — it starts automatically when the current build finishes."
      : "Build running — publish unlocks when it succeeds.";
    showScreen(3);
    startBuildPolling();
    loadProfiles(); // the project now exists for next time
  } catch (err) {
    msg.textContent = err.message;
    msg.className = "message error";
  }
});

// ---------- Step 3: build progress + result ----------
// fmtStepDur renders a step duration the mockup's way ("41 s").
function fmtStepDur(ms) {
  if (!ms || ms < 0) return "";
  const s = Math.round(ms / 1000);
  if (s < 60) return s + " s";
  return Math.floor(s / 60) + "m " + String(s % 60).padStart(2, "0") + "s";
}

// renderSteps draws the build pane's step list (mockup v2):
// round state dots, step name, duration right-aligned.
function renderSteps(steps) {
  const ol = $("b-steps");
  ol.innerHTML = "";
  if (!steps || !steps.length) {
    ol.innerHTML = '<li class="muted">No build yet.</li>';
    return;
  }
  for (const s of steps) {
    const li = document.createElement("li");
    const cls = s.status === "ok" ? "done" : s.status === "running" ? "run" : s.status === "failed" ? "fail" : "";
    const glyph = s.status === "ok" ? "✓" : s.status === "running" ? "›" : s.status === "failed" ? "✕" : "·";
    const dur = s.status === "running" ? "running…" : fmtStepDur(s.durationMs);
    li.innerHTML = `<span class="sdot ${cls}">${glyph}</span><span class="sname">${esc(s.name)}</span>${dur ? `<span class="dur">${esc(dur)}</span>` : ""}`;
    ol.appendChild(li);
  }
}

// stepsTotal sums finished stage times plus the running stage's
// live elapsed — the build timer.
function stepsTotal(steps) {
  let total = 0;
  for (const s of steps || []) total += (s.durationMs || 0) + (s.status === "running" ? (s.elapsedMs || 0) : 0);
  return total;
}

// ---------- Build queue rendering (v0.6.0) ----------
function renderQueue(queue) {
  const card = $("b-queue-card");
  const list = $("b-queue-list");
  if (!queue || !queue.length) { card.hidden = true; list.innerHTML = ""; return; }
  card.hidden = false;
  $("b-queue-note").textContent = "These start automatically, in order, when the build ahead of them finishes. Passwords were checked when each was queued, so they run unattended.";
  list.innerHTML = "";
  queue.forEach((q, i) => {
    const row = document.createElement("div");
    row.className = "apk-row";
    const label = document.createElement("span");
    const parts = [(i + 1) + ". " + q.profileName];
    if (q.versionName) parts[0] += " — v" + q.versionName + (q.versionCode ? " (" + q.versionCode + ")" : "");
    if (q.commit) parts.push("commit " + q.commit.slice(0, 7));
    if (q.branch) parts.push(q.branch);
    parts.push("via " + (ORIGIN_PHRASE[q.origin] || "started here"));
    label.textContent = parts.join(" · ");
    const btn = document.createElement("button");
    btn.type = "button";
    btn.textContent = "Remove";
    btn.dataset.qcancel = q.id;
    row.appendChild(label);
    row.appendChild(btn);
    list.appendChild(row);
  });
}

$("b-queue-list").addEventListener("click", async (e) => {
  const btn = e.target.closest("[data-qcancel]");
  if (!btn) return;
  btn.disabled = true;
  try {
    await apiPost("/api/build/queue/cancel", { id: btn.dataset.qcancel });
  } catch { /* already started or gone — the next poll shows the truth */ }
  pollBuildOnce();
});

let polledBuildId = "";
let buildPollInFlight = false;
let resultShownFor = ""; // run id whose result card is already up (v0.8.1)

async function pollBuildOnce() {
  // One poll at a time (v0.7.5): on a loaded PC a slow answer
  // used to let the 1s interval stack overlapping requests
  // until every connection slot held a stale poll and the
  // build screen froze solid while the build itself finished.
  if (buildPollInFlight) return;
  buildPollInFlight = true;
  try {
    const snap = await apiPoll("/api/build?since=" + logLineCount);
    renderQueue(snap.queue);
    if (snap.status === "idle") {
      if (buildPoll && currentBuildId) {
        // v0.8.1 safety net: we were watching a build and its
        // run vanished without a final snapshot. Never sit on
        // the last running frame — the outcome is in History.
        // (The server now keeps the finished run as Current, so
        // this should not fire; if it ever does, the screen
        // still lands on the result instead of freezing.)
        stopBuildPolling();
        await showResult();
        loadHistory();
      }
      return;
    }
    if (snap.id && polledBuildId && snap.id !== polledBuildId) {
      // A queued build took over: its log starts from zero.
      logLineCount = 0;
      buildLogLines = [];
      $("b-log").textContent = "";
      $("result-card").hidden = true;
    }
    if (snap.id) { currentBuildId = snap.id; polledBuildId = snap.id; }
    const lines = snap.lines || [];
    if (lines.length) {
      buildLogLines.push(...lines);
      logLineCount += lines.length;
      renderBuildLogTail(lines);
    }
    renderSteps(snap.steps);
    $("b-title").textContent = snap.profileName ? buildNameOf(snap) : "Build";
    $("b-sub").textContent = snap.origin
      ? (snap.origin === "manual" ? "Started here" : "From " + (ORIGIN_PHRASE[snap.origin] || snap.origin)) +
        (snap.branch ? " · " + snap.branch : "") +
        (snap.commitSha ? " · commit " + snap.commitSha.slice(0, 7) : "")
      : "";
    const total = stepsTotal(snap.steps);
    $("b-total").textContent = total
      ? (snap.status === "running" ? "Total so far: " : "Total time: ") + fmtDur(total)
      : "";
    updateBanner(snap);
    const wasRunning = lastBuildStatus === "running";
    lastBuildStatus = snap.status;
    if (wasRunning && snap.status !== "running") alertBuildDone(snap.status);
    $("b-cancel").disabled = snap.status !== "running";
    if (snap.status !== "running" && (buildPoll || resultShownFor !== snap.id)) {
      // Also fires once when the page adopts an already-finished
      // run (refreshed after the build ended, v0.8.1) — the
      // result card appears instead of a stale running frame.
      const wasPolling = !!buildPoll;
      if (buildPoll) stopBuildPolling();
      resultShownFor = snap.id;
      await showResult();
      loadHistory();
      if (wasPolling && snap.queue && snap.queue.length) {
        // Queued builds remain: the next one starts on its own —
        // keep watching so this screen follows it.
        setTimeout(startBuildPolling, 1200);
      }
    }
  } catch { /* next poll retries */ }
  finally { buildPollInFlight = false; }
}

function startBuildPolling() {
  stopBuildPolling();
  pollBuildOnce();
  buildPoll = setInterval(pollBuildOnce, 1000);
}
function stopBuildPolling() {
  if (buildPoll) clearInterval(buildPoll);
  buildPoll = null;
}

// ---------- Global build watcher (v0.9.17) ----------
// Background builds (git watch, folder drops, the remote
// queue) used to run invisibly: nothing polled the build
// status unless the wizard had started the build, so a
// watcher's build only surfaced in History after it
// finished. This watcher polls the same endpoint globally
// and drives the now-building bar and the toasts; the Build
// room's own poll remains the detailed live view, and the
// bar's click adopts the running build into it.
const ORIGIN_PHRASE = { manual: "started here", watch: "git watch", folder: "folder drop", queue: "remote queue", demo: "the demo" };
let gwRunId = "", gwStatus = "", gwParked = -1, gwSnap = null;

function toast(title, body, kind) {
  const box = $("toasts");
  if (!box) return;
  while (box.children.length >= 3) box.removeChild(box.firstChild);
  const el = document.createElement("div");
  el.className = "toast toast-" + (kind || "info");
  const t = document.createElement("strong");
  t.textContent = title;
  const b = document.createElement("span");
  b.textContent = body || "";
  const x = document.createElement("button");
  x.type = "button";
  x.textContent = "✕";
  x.setAttribute("aria-label", "Dismiss");
  x.addEventListener("click", () => el.remove());
  el.appendChild(t);
  el.appendChild(b);
  el.appendChild(x);
  box.appendChild(el);
  setTimeout(() => { el.classList.add("toast-out"); setTimeout(() => el.remove(), 350); }, 12000);
}

function buildNameOf(snap) {
  let name = snap.profileName;
  if (!name) {
    const p = snap.profileId ? profileById(snap.profileId) : null;
    name = p ? p.name : "Build";
  }
  if (snap.versionName) name += " v" + snap.versionName + (snap.versionCode ? " (" + snap.versionCode + ")" : "");
  return name;
}

function renderBuildBar() {
  const bar = $("build-bar");
  if (!bar) return;
  const snap = gwSnap;
  const running = snap && snap.status === "running";
  const queue = (snap && snap.queue) || [];
  const parkedTotal = gwParked < 0 ? 0 : gwParked;
  if (!running && !queue.length && !parkedTotal) { bar.hidden = true; return; }
  bar.hidden = false;
  const text = $("build-bar-text");
  if (running) {
    const step = (snap.steps || []).find((x) => x.status === "running");
    const started = Date.parse(snap.startedAt);
    const elapsed = started ? fmtDur(Date.now() - started) : "";
    text.textContent = "Building " + buildNameOf(snap) +
      (step ? " — " + step.name : "") +
      (elapsed ? " · " + elapsed : "") +
      (snap.origin && snap.origin !== "manual" ? " · from " + (ORIGIN_PHRASE[snap.origin] || snap.origin) : " · started here") +
      (queue.length ? " · +" + queue.length + " queued: " + queue.map((q) => q.profileName + (q.commit ? " (" + q.commit.slice(0, 7) + ")" : "")).join(", ") : "");
    const bbSteps = snap.steps || [];
    const bbDone = bbSteps.filter((x) => x.status === "ok" || x.status === "failed" || x.status === "skipped").length;
    $("build-bar-fill").style.width = bbSteps.length ? Math.round((bbDone / bbSteps.length) * 100) + "%" : "42%";
  } else if (queue.length) {
    text.textContent = queue.length + " build" + (queue.length > 1 ? "s" : "") +
      " queued: " + queue.map((q) => q.profileName).join(", ");
  } else {
    text.textContent = "";
  }
  const chip = $("build-bar-parked");
  chip.hidden = !parkedTotal;
  if (parkedTotal) chip.textContent = "⚠ " + parkedTotal + " waiting for a password";
  bar.classList.toggle("bar-parked-only", !running && !queue.length && !!parkedTotal);
}

async function pollBuildGlobalOnce() {
  let snap;
  try { snap = await apiPoll("/api/build?since=2147483647"); } catch { return; }
  gwSnap = snap;
  const parkedTotal = snap.parked ? (snap.parked.watch || 0) + (snap.parked.queue || 0) : 0;
  const running = snap.status === "running" ? snap : null;
  if (running && gwRunId !== running.id && !(buildPoll && polledBuildId === running.id)) {
    toast("Build started", buildNameOf(running) + " — via " + (ORIGIN_PHRASE[running.origin] || "started here") + ".", "info");
  }
  if (running) {
    gwRunId = running.id;
    gwStatus = "running";
  } else if (gwRunId && gwStatus === "running" && snap.id === gwRunId && snap.status && snap.status !== "idle") {
    // The tracked run finished; the server keeps it as the
    // current run until the next build starts.
    if (!(buildPoll && polledBuildId === gwRunId)) {
      if (snap.status === "succeeded") toast("Build succeeded", buildNameOf(snap), "ok");
      else if (snap.status === "cancelled") toast("Build cancelled", buildNameOf(snap), "warn");
      else toast("Build " + snap.status, buildNameOf(snap) + " — see History for the log.", "bad");
    }
    gwStatus = snap.status;
  }
  if (gwParked >= 0 && parkedTotal > gwParked) {
    toast("Build waiting for its password", "Open the Watches room to release it.", "warn");
  }
  gwParked = parkedTotal;
  renderBuildBar();
}

function startGlobalBuildWatch() {
  pollBuildGlobalOnce();
  setInterval(pollBuildGlobalOnce, 2500);
  setInterval(renderBuildBar, 1000);
}

$("build-bar").addEventListener("click", () => {
  const snap = gwSnap;
  if (snap && (snap.status === "running" || (snap.queue || []).length)) {
    goNav("build");
    showScreen(3);
    startBuildPolling();
  } else {
    goNav("watches");
  }
});

// ---------- Refresh + history live view (v0.9.18) ----------
// The owner's asks: a Refresh button on the Progress screen
// and the History room, the History room shows the build
// running right now above the records, and both views
// auto-refresh every 2 seconds while open. The Progress
// screen's own 1s build poll already covers it while a build
// is being watched; the 2s timer fills the gaps (background
// builds adopted late, finished screens).
let progressAutoTimer = null;
function startProgressAutoRefresh() {
  stopProgressAutoRefresh();
  progressAutoTimer = setInterval(() => { if (!buildPoll) pollBuildOnce(); }, 2000);
}
function stopProgressAutoRefresh() {
  if (progressAutoTimer) clearInterval(progressAutoTimer);
  progressAutoTimer = null;
}
let histAutoTimer = null;
function startHistoryAutoRefresh() {
  stopHistoryAutoRefresh();
  histAutoTimer = setInterval(refreshHistoryAll, 2000);
}
function stopHistoryAutoRefresh() {
  if (histAutoTimer) clearInterval(histAutoTimer);
  histAutoTimer = null;
}
function refreshHistoryAll() {
  loadHistory();
  refreshCurrentCard();
}

// The History room's top card: the build in flight right now
// (running, queued, parked), from the same status snapshot
// the build bar uses. Hidden when nothing is in flight.
async function refreshCurrentCard() {
  const card = $("h-current");
  if (!card) return;
  let snap;
  try { snap = await apiPoll("/api/build?since=2147483647"); } catch { return; }
  const queue = snap.queue || [];
  const parkedTotal = snap.parked ? (snap.parked.watch || 0) + (snap.parked.queue || 0) : 0;
  if (snap.status !== "running" && !queue.length && !parkedTotal) { card.hidden = true; return; }
  card.hidden = false;
  let html = "";
  if (snap.status === "running") {
    const step = (snap.steps || []).find((x) => x.status === "running");
    const started = Date.parse(snap.startedAt);
    const elapsed = started ? fmtDur(Date.now() - started) : "";
    html += `<div class="hist-head"><span class="hname">${esc(buildNameOf(snap))}</span>
      <span class="pill running">building</span>
      <span class="hist-meta">${esc(step ? step.name : "")}${elapsed ? " · " + esc(elapsed) : ""} · via ${esc(ORIGIN_PHRASE[snap.origin] || "started here")}</span></div>`;
  }
  for (const q of queue) {
    html += `<div class="hist-meta">Queued: ${esc(q.profileName)} · via ${esc(ORIGIN_PHRASE[q.origin] || "started here")}</div>`;
  }
  if (parkedTotal) {
    html += `<div class="check-fix">${parkedTotal} build${parkedTotal > 1 ? "s" : ""} waiting for a signing password — release in the Watches room.</div>`;
  }
  card.innerHTML = html;
}

$("b-refresh").addEventListener("click", async () => {
  await pollBuildOnce();
  const msg = $("b-view-msg");
  if (msg) msg.textContent = "Refreshed — this is the latest state the app reports.";
});
$("h-refresh").addEventListener("click", () => refreshHistoryAll());

// ---------- Processes room (v0.8.0) ----------
// What is running right now: the manager's builds (however
// they were started), the child processes this app spawned,
// and the machine's other build-tool processes. The data is
// the server's, so a refreshed page shows the truth; the
// kill buttons are the zombie escape hatch.
let procPoll = null;

function fmtMem(bytes) {
  if (!bytes) return "";
  const mb = bytes / (1024 * 1024);
  return mb >= 1024 ? (mb / 1024).toFixed(1) + " GB" : Math.round(mb) + " MB";
}

// procRow builds one Processes row (restyled v0.8.2): a title
// line with a status pill, the facts as stat chips under it,
// an optional note, and an optional action button. Chips keep
// the row scannable instead of one long sentence.
function procRow(o) {
  const row = document.createElement("div");
  row.className = "proc-row" + (o.rowCls ? " " + o.rowCls : "");
  const grow = document.createElement("div");
  grow.className = "grow";
  const line = document.createElement("div");
  line.className = "proc-title-line";
  const title = document.createElement("span");
  title.className = "proc-title";
  title.textContent = o.title;
  title.title = o.title;
  line.appendChild(title);
  if (o.pillText) {
    const pill = document.createElement("span");
    pill.className = "pill " + (o.pillCls || "");
    pill.textContent = o.pillText;
    line.appendChild(pill);
  }
  grow.appendChild(line);
  if (o.chips && o.chips.length) {
    const chips = document.createElement("div");
    chips.className = "pchips";
    for (const c of o.chips) {
      const chip = document.createElement("span");
      chip.className = "pchip" + (c.cls ? " " + c.cls : "");
      chip.textContent = c.text;
      chips.appendChild(chip);
    }
    grow.appendChild(chips);
  }
  if (o.note) {
    const note = document.createElement("div");
    note.className = "hist-meta proc-note";
    note.textContent = o.note;
    grow.appendChild(note);
  }
  row.appendChild(grow);
  if (o.btnLabel) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.textContent = o.btnLabel;
    if (o.btnCls) btn.className = o.btnCls;
    for (const [k, v] of Object.entries(o.btnAttrs || {})) btn.dataset[k] = v;
    row.appendChild(btn);
  }
  return row;
}

function renderProcBuilds(builds) {
  const box = $("proc-builds");
  box.innerHTML = "";
  // Section summary badge (v0.8.2).
  const counts = { running: 0, queued: 0, finished: 0 };
  for (const b of builds) {
    if (b.status === "running") counts.running++;
    else if (b.status === "queued") counts.queued++;
    else counts.finished++;
  }
  const parts = [];
  if (counts.running) parts.push(counts.running + " running");
  if (counts.queued) parts.push(counts.queued + " queued");
  if (counts.finished) parts.push(counts.finished + " finished");
  $("proc-builds-count").textContent = parts.join(" · ");
  if (!builds.length) {
    box.innerHTML = '<p class="hint">No builds running, queued, or finished yet.</p>';
    return;
  }
  for (const b of builds) {
    if (b.status === "queued") {
      box.appendChild(procRow({
        title: b.profileName || "Build",
        pillText: "queued",
        chips: [{ text: "waiting " + (fmtDur(b.elapsedMs) || "0s") }],
        btnLabel: "Remove",
        btnAttrs: { procQcancel: b.id },
      }));
    } else if (b.status !== "running") {
      // A finished run stays listed until the next build starts
      // (v0.8.1) — labelled by its outcome, nothing to kill.
      box.appendChild(procRow({
        title: b.profileName || "Build",
        pillText: b.status,
        pillCls: b.status === "succeeded" ? "ok" : b.status === "failed" ? "fail" : "warn",
        rowCls: "st-" + b.status,
        chips: [{ text: "took " + (fmtDur(b.elapsedMs) || "0s") }],
      }));
    } else {
      const stale = b.lastLogAgoMs >= 30000;
      const chips = [];
      if (b.currentStep) chips.push({ text: "step: " + b.currentStep });
      chips.push({ text: fmtDur(b.elapsedMs) || "0s" });
      chips.push({ text: b.logLines + " log lines" });
      chips.push(b.lastLogAgoMs >= 0
        ? { text: stale ? "no output for " + (fmtDur(b.lastLogAgoMs) || "0s") : "last line " + (fmtDur(b.lastLogAgoMs) || "0s") + " ago", cls: stale ? "stale" : "" }
        : { text: "no lines yet" });
      box.appendChild(procRow({
        title: b.profileName || "Build",
        pillText: "running",
        pillCls: "running",
        rowCls: stale ? "zombie" : "st-running",
        chips,
        note: stale ? "No output for a while — if its tool process below is gone too, this build is wedged. Kill run ends it from outside." : "",
        btnLabel: "Kill run",
        btnCls: "danger",
        btnAttrs: { killRun: b.id },
      }));
    }
  }
}

function renderProcChildren(children) {
  const box = $("proc-children");
  box.innerHTML = "";
  $("proc-children-count").textContent = children.length ? children.length + " active" : "";
  if (!children.length) {
    box.innerHTML = '<p class="hint">Nothing running right now.</p>';
    return;
  }
  for (const c of children) {
    box.appendChild(procRow({
      title: c.label,
      chips: [
        { text: "pid " + c.pid },
        { text: c.kind },
        { text: "running " + (fmtDur(c.ageMs) || "0s") },
      ],
      btnLabel: "Kill",
      btnCls: "danger",
      btnAttrs: { killPid: String(c.pid) },
    }));
  }
}

function renderProcSystem(system) {
  const box = $("proc-system");
  box.innerHTML = "";
  $("proc-system-count").textContent = system.length ? system.length + " found" : "";
  if (!system.length) {
    box.innerHTML = '<p class="hint">None found — no leftover daemons.</p>';
    return;
  }
  for (const p of system) {
    const chips = [{ text: "pid " + p.pid }];
    if (p.memBytes) chips.push({ text: fmtMem(p.memBytes) + " memory" });
    box.appendChild(procRow({
      title: p.name,
      chips,
      btnLabel: "Kill",
      btnCls: "danger",
      btnAttrs: { killPid: String(p.pid) },
    }));
  }
}

async function loadProcesses() {
  try {
    const data = await api("/api/processes");
    renderProcBuilds(data.builds || []);
    renderProcChildren(data.children || []);
    renderProcSystem(data.system || []);
  } catch { /* next tick retries */ }
}

function startProcessesPolling() {
  stopProcessesPolling();
  loadProcesses();
  procPoll = setInterval(loadProcesses, 2000);
}
function stopProcessesPolling() {
  if (procPoll) clearInterval(procPoll);
  procPoll = null;
}

$("screen-processes").addEventListener("click", async (e) => {
  const runBtn = e.target.closest("[data-kill-run]");
  const pidBtn = e.target.closest("[data-kill-pid]");
  const qBtn = e.target.closest("[data-proc-qcancel]");
  const btn = runBtn || pidBtn || qBtn;
  if (!btn) return;
  btn.disabled = true;
  try {
    if (runBtn) {
      if (!window.confirm("End this build now? Its record will show as failed, and the next queued build will start.")) return;
      await apiPost("/api/build/kill", { id: runBtn.dataset.killRun });
    } else if (pidBtn) {
      if (!window.confirm("Kill process " + pidBtn.dataset.killPid + " and anything it started?")) return;
      await apiPost("/api/processes/kill", { pid: parseInt(pidBtn.dataset.killPid, 10) });
    } else if (qBtn) {
      await apiPost("/api/build/queue/cancel", { id: qBtn.dataset.procQcancel });
    }
  } catch { /* the next poll shows the truth */ }
  loadProcesses();
});

$("b-cancel").addEventListener("click", async () => {
  const msg = $("b-view-msg");
  try {
    const res = await apiPost("/api/build/cancel");
    if (msg) msg.textContent = res && res.cancelling
      ? "Cancelling — the build stops as soon as its current operation aborts."
      : "Nothing to cancel — no build is running right now.";
  } catch {
    if (msg) msg.textContent = "Cancel could not be sent — the app did not answer.";
  }
});

// ---------- Plain-English failure explanations (v0.4.0) ----------
// Build tools report failures in their own jargon. These guides
// translate the failures we have actually met into what happened
// and what to do next. First match wins; unmatched failures show
// no box (the raw error and log still carry the detail).
const FAILURE_GUIDES = [
  {
    match: /Out of memory|snapshotter/i,
    title: "The compiler ran out of memory (Dart AOT snapshot)",
    fix: "The Dart AOT compiler builds one snapshot per ABI and each wants gigabytes, next to Gradle's own 4 GB daemon. APK Builder already retries one ABI at a time when it spots this — if it STILL fails, the PC's memory ceiling (RAM + pagefile) is the wall: close other programs during builds, and check the system drive's free space — Windows grows the pagefile there, and a nearly full C: caps it. Moving the pagefile to a larger drive (System Properties → Advanced → Performance → Virtual memory) raises the ceiling for good.",
  },
  {
    match: /useAndroidX|mergeReleaseNativeLibs/i,
    title: "The project is missing an AndroidX settings line",
    fix: "Open the project's gradle.properties and add the line: android.useAndroidX=true — then build again. (Projects prepared before that setting existed hit exactly this.)",
  },
  {
    match: /incremental (cache|compilation)|Could not close|cache.*lock|locked.*cache/i,
    title: "Stale Kotlin compile caches jammed the build",
    fix: "Use Clean build outputs on the result screen (or Clean up), then build again. Leaving 'Keep Kotlin incremental compilation' off in Settings prevents it.",
  },
  {
    match: /Keystore was tampered with|password was incorrect|Failed to read key|keystore.*password/i,
    title: "The keystore password did not match",
    fix: "Re-type the store password (and key password, if it differs). Passwords are asked every build and never stored, so a typo costs nothing but this run.",
  },
  {
    match: /SDK location not found|sdk\.dir|Android SDK/i,
    title: "The Android SDK was not found",
    fix: "Set the Android SDK path in Settings (Toolchain & settings), or install the SDK where the app can find it, then run the checks on the Build screen.",
  },
  {
    match: /Unsupported class file|requires Java|invalid source release|JDK/i,
    title: "The Java version does not fit this project",
    fix: "Point Java home in Settings at a suitable JDK (17 or 21 for current Android projects) — the setup checklist on the Build screen shows what was found.",
  },
  {
    match: /Could not resolve host|Connection timed out|Network is unreachable|failed to clone|Repository not found/i,
    title: "The source could not be downloaded",
    fix: "Check the internet connection and the repository address/branch. For a private GitHub repo, make sure the token in Settings is connected and has access to it.",
  },
  {
    match: /No space left|not enough space|disk.*full/i,
    title: "The drive ran out of space",
    fix: "Free space on the drive, or move the app's storage folder in Settings to a bigger drive (Move buttons included), then build again.",
  },
  {
    match: /Gradle build daemon|daemon.*(disappear|stop|fail)/i,
    title: "Gradle's background worker died",
    fix: "Build again — daemons restart themselves. If it repeats, Clean build outputs and check for antivirus software locking the project's build folders.",
  },
  {
    match: /version code|VersionCode|already been used/i,
    title: "A version number problem",
    fix: "The build's version code clashes with an earlier one. Raise the project's version/build number in its source, then build again.",
  },
];

function explainFailure(rec) {
  if (!rec || rec.status !== "failed") return null;
  const hay = [rec.error || "", rec.failureSummary || "", rec.failedStep || ""].join("\n");
  for (const g of FAILURE_GUIDES) {
    if (g.match.test(hay)) return g;
  }
  return null;
}

function explainFailureHTML(rec) {
  if (rec.plainFailure) {
    return `<div class="explain pinned"><div class="explain-title">In plain English</div><div>${esc(rec.plainFailure)}</div></div>`;
  }
  const g = explainFailure(rec);
  if (!g) return "";
  return `<div class="explain"><div class="explain-title">In plain English: ${esc(g.title)}</div><div>${esc(g.fix)}</div></div>`;
}

async function showResult() {
  const records = await api("/api/history").catch(() => []);
  const rec = records.find((r) => r.id === currentBuildId) || records[0];
  if (!rec) return;
  currentRecord = rec;
  const body = $("result-body");
  let html = `<div class="hist-head"><span class="hname">${esc(rec.profileName)}</span>
    <span class="pill ${esc(rec.status)}">${esc(rec.status)}</span>
    <span class="hist-meta">${esc(rec.branch || "local")} · v${esc(rec.versionName || "?")}${rec.durationMs ? " · took " + fmtDur(rec.durationMs) : ""}</span></div>`;
  if (rec.error) html += `<div class="check-fix">Failed at ${esc(rec.failedStep || "?")}: ${esc(rec.error)}</div>`;
  html += explainFailureHTML(rec);
  if (rec.failureSummary) html += `<pre class="fail-summary">${esc(rec.failureSummary)}</pre>`;
  if (rec.status === "failed") {
    html += `<p class="hint">Progress is kept: everything Gradle finished stays in the project tree, and Build again reuses it. Clean build outputs (below) is the deliberate reset — it deletes only the generated build folders.</p>`;
  }
  if (rec.steps && rec.steps.length) {
    const max = Math.max(...rec.steps.map((s) => s.durationMs || 0), 1);
    html += `<div class="tbars">` + rec.steps.map((s) =>
      `<div class="tbar-row"><span class="tbar-name">${esc(s.name)}</span>` +
      `<span class="tbar-track"><span class="tbar-fill st-bg-${esc(s.status)}" style="width:${Math.max(2, Math.round((s.durationMs || 0) / max * 100))}%"></span></span>` +
      `<span class="tbar-time">${esc(fmtDur(s.durationMs) || "—")}</span></div>`).join("") + `</div>`;
  }
  for (const apk of rec.apks || []) {
    const signer = apk.problem
      ? `<span class="bad">${esc(apk.problem)}</span>`
      : `<span class="good">signer ✓ ${esc((apk.signerSha256 || "").slice(0, 12))}…</span>`;
    html += `<div class="apk-row"><span>${esc(apk.file)}</span><span>code ${apk.versionCode}</span>
      <span>${(apk.sizeBytes / 1048576).toFixed(1)} MB</span><span>sha256 ${esc((apk.sha256 || "").slice(0, 12))}…</span>${signer}</div>`;
  }
  body.innerHTML = html;
  const profile = profileById(rec.profileId);
  $("result-publish").hidden = !(rec.status === "succeeded" && !rec.published && profile && profile.publishRepo);
  if (rec.published) {
    $("result-message").innerHTML = 'Published: <a href="' + esc(rec.published) + '" target="_blank" rel="noopener">' + esc(rec.published) + "</a>";
  } else {
    $("result-message").textContent = "";
  }
  if (rec.chainNotes && rec.chainNotes.length) {
    $("result-message").innerHTML += (rec.published ? "<br>" : "") + rec.chainNotes.map((n) => esc(n)).join("<br>");
  }
  $("result-clean").hidden = rec.status !== "failed";
  const canInstall = rec.status === "succeeded" && (rec.apks || []).length > 0;
  $("result-install").hidden = !canInstall;
  if (canInstall) {
    const sel = $("tv-abi");
    sel.innerHTML = "";
    for (const apk of rec.apks) {
      const opt = document.createElement("option");
      opt.value = apk.abi;
      opt.textContent = apk.abi + " — " + apk.file;
      sel.appendChild(opt);
    }
    if (rec.apks.some((a) => a.abi === "armeabi-v7a")) sel.value = "armeabi-v7a";
    $("tv-address").value = localStorage.getItem("apkbuilder.tvAddress") || "";
    $("tv-message").textContent = "";
  }
  $("result-card").hidden = false;
  refreshEndPublish();
}

$("tv-install").addEventListener("click", async () => {
  if (!currentRecord) return;
  const address = $("tv-address").value.trim();
  const msg = $("tv-message");
  if (!address) { msg.textContent = "Enter the TV's address first."; return; }
  localStorage.setItem("apkbuilder.tvAddress", address);
  const btn = $("tv-install");
  btn.disabled = true;
  btn.textContent = "Installing…";
  msg.textContent = "";
  try {
    const res = await apiPost("/api/install-tv", { recordId: currentRecord.id, address, abi: $("tv-abi").value });
    msg.textContent = res.message || "Installed.";
  } catch (err) {
    msg.textContent = err.message;
  }
  btn.disabled = false;
  btn.textContent = "Install on TV";
});

$("result-open-folder").addEventListener("click", async () => {
  if (!currentRecord) return;
  const profile = profileById(currentRecord.profileId);
  if (profile) await apiPost("/api/open-folder", { path: profile.outputFolder }).catch((e) => alert(e.message));
});
// refreshEndPublish keeps the Publish button at the END of the
// build screen (v0.3.9, owner's ask — the old one lived only
// inside the result card and vanished entirely when the profile
// had no publish target, which read as "there is no publish
// button") in sync with the latest build: always visible,
// enabled only when the last build succeeded, is not yet
// published, and its profile has a publish target — the line
// beside it names whichever condition is missing.
function refreshEndPublish() {
  const btn = $("b-publish");
  const msg = $("b-publish-msg");
  const rec = currentRecord;
  btn.disabled = true;
  if (!rec) {
    msg.textContent = "Publish unlocks after a successful build.";
    return;
  }
  if (rec.published) {
    msg.innerHTML = 'Published: <a href="' + esc(rec.published) + '" target="_blank" rel="noopener">' + esc(rec.published) + "</a>";
    return;
  }
  if (rec.status !== "succeeded") {
    msg.textContent = "The last build did not succeed — nothing to publish.";
    return;
  }
  const profile = profileById(rec.profileId);
  if (!profile || !profile.publishRepo) {
    msg.textContent = "This project has no publish target — set one in Step 2 or Profiles to enable publishing.";
    return;
  }
  btn.disabled = false;
  msg.textContent = "Ready: publishes " + rec.profileName + (rec.versionName ? " v" + rec.versionName : "") + " to " + profile.publishRepo + ".";
}

// publishCurrentRecord is the one publish flow, shared by the
// result card's button and the end-of-screen button.
async function publishCurrentRecord() {
  if (!currentRecord) return;
  const notes = prompt("Release notes (optional):", "") ?? "";
  try {
    const result = await apiPost("/api/publish", { recordId: currentRecord.id, notes });
    currentRecord.published = result.releaseUrl;
    $("result-message").innerHTML = 'Published: <a href="' + esc(result.releaseUrl) + '" target="_blank" rel="noopener">' + esc(result.releaseUrl) + "</a>";
    $("result-publish").hidden = true;
    refreshEndPublish();
    loadHistory();
  } catch (err) { alert("Publish failed: " + err.message); }
}

$("result-publish").addEventListener("click", publishCurrentRecord);
$("b-publish").addEventListener("click", publishCurrentRecord);
$("b-export-log").addEventListener("click", () => downloadURL("/api/logs/live"));
$("result-export-log").addEventListener("click", () => {
  if (currentRecord) downloadURL("/api/logs/" + encodeURIComponent(currentRecord.id));
  else downloadURL("/api/logs/live");
});
$("result-clean").addEventListener("click", async () => {
  if (!currentRecord) return;
  if (!confirm("Delete this project's generated build outputs (build/ and .dart_tool/)? Sources are untouched; the next build re-creates them and runs longer.")) return;
  const btn = $("result-clean");
  btn.disabled = true;
  try {
    const res = await apiPost("/api/profiles/" + encodeURIComponent(currentRecord.profileId) + "/clean-outputs", {});
    btn.textContent = "Cleaned — freed " + fmtBytes(res.freedBytes || 0);
  } catch (err) { alert(err.message); btn.disabled = false; }
});
$("result-again").addEventListener("click", () => { if (wiz.source) goStep2(); else showScreen(1); });
// Build again with a different source (v0.4.0, owner's ask —
// the code-adjustment loop): back to Step 1 with the profile's
// context and signing carried over, so dropping a fresh zip
// rebuilds the SAME project setup with the new code.
$("result-newsource").addEventListener("click", () => {
  if (!currentRecord) return;
  const p = profileById(currentRecord.profileId);
  if (!p) { showScreen(1); return; }
  wiz.profileId = p.id;
  wiz.rebuildOf = p.name;
  wiz.source = null;
  wiz.keystore = p.keystorePath ? { path: p.keystorePath, name: p.keystorePath.split(/[\\/]/).pop() } : null;
  wiz.keyfile = p.keyFilePath ? { path: p.keyFilePath, name: p.keyFilePath.split(/[\\/]/).pop() } : null;
  $("drop-keystore-status").textContent = wiz.keystore ? wiz.keystore.name + " — carried over from " + p.name : "";
  $("drop-keyfile-status").textContent = wiz.keyfile ? wiz.keyfile.name + " — carried over from " + p.name : "";
  $("drop-source-status").textContent = "Building " + p.name + " again — drop the NEW source (zip or folder), or pick it from GitHub. Name, signing, output and publish stay as saved.";
  refreshNext();
  showScreen(1);
});
$("result-startover").addEventListener("click", () => showScreen(1));

// ---------- Health ----------
async function loadSettings() {
  const st = await api("/api/settings");
  $("s-git").value = st.gitPath || "";
  $("s-flutter").value = st.flutterPath || "";
  $("s-winflutter").value = st.winFlutterPath || "";
  $("s-gh-client").value = st.githubClientId || "";
  $("s-java").value = st.javaHome || "";
  $("s-sdk").value = st.androidSdk || "";
  $("s-go").value = st.goPath || "";
  $("s-storage").value = st.storageBase || defaults.storageBase || "";
  $("s-kotlin-inc").checked = !!st.keepKotlinIncremental;
  $("s-gradle-parallel").checked = !!st.gradleParallel;
  $("s-gradle-cache").checked = !!st.gradleBuildCache;
  $("s-beginner").checked = !!st.beginnerMode;
  document.body.classList.toggle("beginner", !!st.beginnerMode);
  $("s-watch-retention").value = st.watchRetention || "";
  $("s-max-concurrent").value = st.maxConcurrentBuilds || "";
  $("s-keep-outputs").value = st.keepOutputsPerProfile || "";
  $("s-queue-url").value = st.queueUrl || "";
  $("s-queue-enabled").checked = !!st.queueEnabled;
  $("s-ntfy").value = st.notifyNtfyTopic || "";
  $("s-discord").value = st.notifyDiscordWebhook || "";
  $("s-notify-muted").checked = !!st.notifyMuted;
  $("s-results-url").value = st.resultsUrl || "";
  $("s-results-enabled").checked = !!st.resultsEnabled;
  loadResultsStatus();
  $("s-notify-builds").checked = !st.muteNotifications;
  $("s-sound-builds").checked = !st.muteStartSound;
  $("s-tray-close").checked = !st.noCloseToTray;
  $("s-parallel-chain").checked = !!st.parallelChainBuilds;
  loadQueueStatus();
}

async function saveSettings() {
  await api("/api/settings", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      gitPath: $("s-git").value.trim(),
      flutterPath: $("s-flutter").value.trim(),
      winFlutterPath: $("s-winflutter").value.trim(),
      githubClientId: $("s-gh-client").value.trim(),
      javaHome: $("s-java").value.trim(),
      androidSdk: $("s-sdk").value.trim(),
      goPath: $("s-go").value.trim(),
      storageBase: $("s-storage").value.trim(),
      keepKotlinIncremental: $("s-kotlin-inc").checked,
      gradleParallel: $("s-gradle-parallel").checked,
      gradleBuildCache: $("s-gradle-cache").checked,
      beginnerMode: $("s-beginner").checked,
      watchRetention: parseInt($("s-watch-retention").value, 10) || 0,
      maxConcurrentBuilds: parseInt($("s-max-concurrent").value, 10) || 0,
      keepOutputsPerProfile: parseInt($("s-keep-outputs").value, 10) || 0,
      queueUrl: $("s-queue-url").value.trim(),
      queueEnabled: $("s-queue-enabled").checked,
      notifyNtfyTopic: $("s-ntfy").value.trim(),
      notifyDiscordWebhook: $("s-discord").value.trim(),
      notifyMuted: $("s-notify-muted").checked,
      resultsUrl: $("s-results-url").value.trim(),
      resultsEnabled: $("s-results-enabled").checked,
      muteNotifications: !$("s-notify-builds").checked,
      muteStartSound: !$("s-sound-builds").checked,
      noCloseToTray: !$("s-tray-close").checked,
      parallelChainBuilds: $("s-parallel-chain").checked,
    }),
  });
}

$("s-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const msg = $("s-save-msg");
  try {
    await saveSettings();
    if (msg) msg.textContent = "Settings saved.";
  } catch (err) {
    if (msg) msg.textContent = "Saving settings failed: " + err.message;
  }
});

// ---------- Remote build queue (v0.9.13) ----------
async function loadQueueStatus() {
  const el = $("q-status");
  let st;
  try { st = await api("/api/queue/status"); } catch (e) { if (el) el.textContent = ""; return; }
  if (el) {
    el.textContent = !st.hasToken ? "No token saved yet."
      : !st.enabled ? "Token saved. Tick \"Poll the remote build queue\" and save paths to start polling."
      : st.configured ? "Polling " + (st.url || "") + (st.lastEvent ? " — last: " + st.lastEvent : "")
      : "Not configured.";
  }
  const box = $("queue-parked");
  if (box) {
    const parked = st.parked || [];
    if (!parked.length) { box.innerHTML = '<p class="hint">No parked queue jobs.</p>'; }
    else {
      box.innerHTML = parked.map((p) =>
        '<div class="watch-row" data-qid="' + esc(p.jobId) + '"><div><strong>' + esc(p.profile) + '</strong> ' +
        '<span class="hint">parked ' + esc(p.parkedAt || "") + (p.note ? " — " + esc(p.note) : "") + '</span></div>' +
        '<div class="watch-release"><input type="password" data-qpw-store placeholder="Store password"> ' +
        '<input type="password" data-qpw-key placeholder="Key password (blank = same)"> ' +
        '<button type="button" data-qrelease>Release build</button> <span class="message" data-qmsg></span></div></div>'
      ).join("");
    }
  }
}

$("q-token-save").addEventListener("click", async () => {
  const token = $("q-token").value.trim();
  if (!token) { $("q-status").textContent = "Paste the builder token first."; return; }
  try {
    await apiPost("/api/queue/token", { token });
  } catch (err) {
    $("q-status").textContent = "Saving the token failed: " + err.message;
    return;
  }
  $("q-token").value = "";
  await loadQueueStatus();
});
$("q-token-clear").addEventListener("click", async () => {
  await api("/api/queue/token", { method: "DELETE" });
  await loadQueueStatus();
});
async function loadResultsStatus() {
  const el = $("r-status");
  let st;
  try { st = await api("/api/results/status"); } catch (e) { if (el) el.textContent = ""; return; }
  if (el) el.textContent = st.hasToken ? "Results token: set." : "Results token: not set.";
}
$("r-token-save").addEventListener("click", async () => {
  const token = $("r-token").value.trim();
  if (!token) { $("r-status").textContent = "Paste the builder token first."; return; }
  try {
    await apiPost("/api/results/token", { token });
  } catch (err) {
    $("r-status").textContent = "Saving the token failed: " + err.message;
    return;
  }
  $("r-token").value = "";
  await loadResultsStatus();
});

// Test buttons (v0.9.34): save what is on screen first,
// so the test exercises the values the owner just typed,
// then fire one test event and print the channel's own
// answer next to the button.
async function notifyTest(channel, msgId) {
  const el = $(msgId);
  if (el) el.textContent = "Saving settings, then sending a test…";
  try {
    await saveSettings();
    const res = await apiPost("/api/notify/test", { channel });
    if (el) el.textContent = res.detail || (res.ok ? "Test sent." : "Test failed.");
  } catch (err) {
    if (el) el.textContent = "Test failed: " + err.message;
  }
}
$("n-test").addEventListener("click", () => notifyTest("ntfy", "n-test-msg"));
$("d-test").addEventListener("click", () => notifyTest("discord", "d-test-msg"));
$("r-test").addEventListener("click", () => notifyTest("relay", "r-test-msg"));
$("r-token-clear").addEventListener("click", async () => {
  await api("/api/results/token", { method: "DELETE" });
  await loadResultsStatus();
});
$("queue-parked").addEventListener("click", async (e) => {
  const btn = e.target.closest("[data-qrelease]");
  if (!btn) return;
  const row = e.target.closest("[data-qid]");
  const msg = row.querySelector("[data-qmsg]");
  const store = row.querySelector("[data-qpw-store]").value;
  const key = row.querySelector("[data-qpw-key]").value;
  msg.textContent = "Releasing…";
  try {
    await apiPost("/api/queue/release", { jobId: row.dataset.qid, storePassword: store, keyPassword: key || store });
    msg.textContent = "Build started — the result reports back to the queue.";
    await loadQueueStatus();
  } catch (err) { msg.textContent = err.message; }
});

// --- Folder watches (v0.9.14) ----------------------------

async function loadFolderWatches() {
  const box = $("folder-watches");
  if (!box) return;
  let data;
  try { data = await api("/api/folder-watches"); } catch { return; }
  const sel = $("p-deliver");
  if (sel) {
    const cur = sel.value;
    sel.innerHTML = '<option value="">Nowhere — output folder only</option>' +
      (data.watches || []).map((w) => `<option value="${esc(w.id)}">${esc(w.name)}</option>`).join("");
    sel.value = cur;
  }
  if (!data.watches || !data.watches.length) {
    box.innerHTML = '<p class="hint">No folder watches yet. Add one above — a Google Drive folder is the classic.</p>';
  } else {
    box.innerHTML = data.watches.map((w) => {
      const st = data.status && data.status[w.id];
      const badge = !w.enabled ? "disabled" : st === "missing" ? "folder not found — waiting" : st === "ok" ? "watching" : "starting";
      return `<div class="row"><strong>${esc(w.name)}</strong> <span class="hint">${esc(w.folder)}</span> <span class="hint">[${esc(badge)}]</span> <button type="button" data-fwdel="${esc(w.id)}">Delete</button></div>`;
    }).join("");
  }
  const land = $("folder-landings");
  if (land) {
    if (!data.landings || !data.landings.length) {
      land.innerHTML = '<p class="hint">No landings recorded yet.</p>';
    } else {
      land.innerHTML = data.landings.map((l) => `<div class="row"><strong>${esc(l.file)}</strong> <span class="hint">${esc(l.package || "?")} ${esc(l.versionName || "")} — signer ${(l.signerSha256 || "").slice(0, 12)}… — ${esc(l.status)} — ${esc((l.firstSeen || "").replace("T", " ").slice(0, 16))}</span></div>`).join("");
    }
  }
}

$("fw-add").addEventListener("click", async () => {
  const name = $("fw-name").value.trim(), folder = $("fw-folder").value.trim();
  if (!name || !folder) { alert("Give the folder watch a name and a folder."); return; }
  await apiPost("/api/folder-watches", { name, folder, enabled: $("fw-enabled").checked });
  $("fw-name").value = ""; $("fw-folder").value = "";
  await loadFolderWatches();
});
$("folder-watches").addEventListener("click", async (ev) => {
  const btn = ev.target.closest("[data-fwdel]");
  if (!btn) return;
  await api("/api/folder-watches?id=" + encodeURIComponent(btn.dataset.fwdel), { method: "DELETE" });
  await loadFolderWatches();
});

// Beginner mode applies live, before the form is even saved.
$("s-beginner").addEventListener("change", (e) => {
  document.body.classList.toggle("beginner", e.target.checked);
});

$("s-move-sources").addEventListener("click", async () => {
  const msg = $("s-storage-msg");
  const target = $("s-storage").value.trim();
  if (!target) {
    msg.textContent = "Choose a storage folder first.";
    msg.className = "message error";
    return;
  }
  if (!confirm("Move the existing staged sources into " + target + "\\sources and update profiles that point at the old staged copies? Project work folders and outputs are not moved.")) return;
  msg.textContent = "Saving the storage folder…";
  msg.className = "message";
  try {
    // Persist first, so the server resolves the destination from
    // the same setting the rest of the app will use after restart.
    $("s-form").requestSubmit();
    await new Promise((resolve) => setTimeout(resolve, 250));
    const res = await apiPost("/api/storage/move-sources", {});
    await loadProfiles();
    try { defaults = await api("/api/defaults"); } catch { /* the saved setting still applies */ }
    msg.textContent = res.message || ("Moved " + (res.moved || 0) + " staged source folder(s); updated " + (res.profilesUpdated || 0) + " profile(s). New source drops and projects now use " + target + ".");
    msg.className = "message ok";
  } catch (err) {
    msg.textContent = err.message;
    msg.className = "message error";
  }
});

$("s-move-work").addEventListener("click", async () => {
  const msg = $("s-storage-msg");
  const target = $("s-storage").value.trim();
  if (!target) {
    msg.textContent = "Choose a storage folder first.";
    msg.className = "message error";
    return;
  }
  if (!confirm("Move every profile work folder that sits under the old storage location into " + target + "\\work? These are the Git clones the builds run in. Output folders are not moved.")) return;
  msg.textContent = "Saving the storage folder…";
  msg.className = "message";
  try {
    $("s-form").requestSubmit();
    await new Promise((resolve) => setTimeout(resolve, 250));
    const res = await apiPost("/api/storage/move-workfolders", {});
    await loadProfiles();
    try { defaults = await api("/api/defaults"); } catch { /* the saved setting still applies */ }
    msg.textContent = res.message || ("Moved " + (res.moved || 0) + " work folder(s); updated " + (res.profilesUpdated || 0) + " profile(s)" + (res.skipped ? "; " + res.skipped + " profile(s) point elsewhere and were left alone" : "") + ".");
    msg.className = "message ok";
  } catch (err) {
    msg.textContent = err.message;
    msg.className = "message error";
  }
});

$("health-toggle").addEventListener("click", () => {
  $("health-panel").hidden = !$("health-panel").hidden;
});

$("h-run").addEventListener("click", async () => {
  const wrap = $("h-results");
  $("health-panel").hidden = false;
  wrap.innerHTML = '<p class="muted">Running checks…</p>';
  try {
    const report = await api("/api/health?profileId=" + encodeURIComponent(wiz.profileId || ""));
    wrap.innerHTML = "";
    let fails = 0, warns = 0;
    for (const c of report.checks) {
      if (c.status === "fail") fails++;
      if (c.status === "warn") warns++;
      const row = document.createElement("div");
      row.className = "check-row";
      row.innerHTML = `<span class="pill ${esc(c.status)}">${esc(c.status)}</span>
        <div><div class="check-detail"><strong>${esc(c.label)}:</strong> ${esc(c.detail)}</div>
        ${c.fix ? `<div class="check-fix">${esc(c.fix)}</div>` : ""}</div>`;
      if (c.status === "fail" && (c.id === "flutter" || c.id === "java" || c.id === "go" || c.id === "winflutter" || c.id === "vctools")) {
        const btn = document.createElement("button");
        btn.className = "primary";
        if (c.id === "flutter") {
          const prof = wiz.profileId ? profileById(wiz.profileId) : null;
          const ver = (prof && prof.expectedFlutter) || "3.47.9";
          btn.textContent = "Download Flutter " + ver + " (≈1.9 GB)";
          btn.addEventListener("click", () => startToolInstall("flutter", ver, btn));
        } else if (c.id === "go") {
          btn.textContent = "Download Go 1.24.4 (≈87 MB)";
          btn.addEventListener("click", () => startToolInstall("go", "", btn));
        } else if (c.id === "winflutter") {
          btn.textContent = "Download Flutter 3.47.1 for Windows builds (≈1.3 GB)";
          btn.addEventListener("click", () => startToolInstall("flutter-win", "", btn));
        } else if (c.id === "vctools") {
          btn.textContent = "Install VS 2022 Build Tools (several GB, one UAC prompt)";
          btn.addEventListener("click", () => startToolInstall("vs", "", btn));
        } else {
          btn.textContent = "Download Java 21 (≈200 MB)";
          btn.addEventListener("click", () => startToolInstall("java", "", btn));
        }
        row.querySelector("div").appendChild(btn);
      }
      wrap.appendChild(row);
    }
    $("health-summary").textContent = fails
      ? fails + " problem(s) to fix before building — see Details."
      : warns ? "Ready, with " + warns + " warning(s)." : "All checks green.";
    loadSetupChecklist();

  } catch (err) {
    wrap.innerHTML = '<p class="message error">' + esc(err.message) + "</p>";
  }
});

// loadSetupChecklist renders the at-a-glance setup checklist on
// the Build home screen (v0.4.0): every health check as one row
// with its fix written out, plus the GitHub connection — no
// button press or Settings trip needed to learn whether this PC
// is ready to build. Runs at boot and after manual check runs.
async function loadSetupChecklist() {
  const wrap = $("setup-checklist");
  if (!wrap) return;
  try {
    const [report, token] = await Promise.all([
      api("/api/health"),
      api("/api/token").catch(() => ({ present: false })),
    ]);
    wrap.innerHTML = "";
    for (const c of report.checks || []) {
      const row = document.createElement("div");
      row.className = "check-row";
      row.innerHTML = `<span class="pill ${esc(c.status)}">${esc(c.status)}</span>
        <div><div class="check-detail"><strong>${esc(c.label)}:</strong> ${esc(c.detail)}</div>
        ${c.fix ? `<div class="check-fix">${esc(c.fix)}</div>` : ""}</div>`;
      wrap.appendChild(row);
    }
    const SHORT_TOOL = { flutter: "Flutter", java: "JDK", gradle: "Gradle", git: "Git", sdk: "Android SDK", android: "Android SDK", go: "Go", winflutter: "Flutter (Windows)", vctools: "VS Build Tools" };
    const parts = (report.checks || []).map((c) => {
      const ver = (c.detail || "").match(/\d+\.\d+(?:\.\d+)?/) || (c.detail || "").match(/\b\d+\b/);
      return (SHORT_TOOL[c.id] || c.label) + (ver ? " " + ver[0] : "") + (c.status === "fail" ? " ✗" : " ✓");
    });
    const sub = $("toolchain-sub");
    if (sub && parts.length) sub.textContent = "Toolchain checked just now — " + parts.join(" · ");
    const gh = document.createElement("div");
    gh.className = "check-row";
    gh.innerHTML = token.present
      ? `<span class="pill ok">ok</span><div><div class="check-detail"><strong>GitHub:</strong> connected — picking repos and publishing are available.</div></div>`
      : `<span class="pill warn">warn</span><div><div class="check-detail"><strong>GitHub:</strong> not connected — GitHub sources and publishing are unavailable until a token is pasted in the GitHub card above (local sources still build fine).</div></div>`;
    wrap.appendChild(gh);
  } catch {
    wrap.innerHTML = '<p class="muted">Setup checks could not run — use Run checks above for details.</p>';
  }
}

// Managed toolchain downloads: start, then poll progress into the
// health panel; on success the checks re-run themselves.
let installPoll = null;
async function startToolInstall(tool, version, btn) {
  btn.disabled = true;
  const progress = $("install-progress");
  try {
    await apiPost("/api/tools/install", { tool, version });
  } catch (err) {
    progress.textContent = err.message;
    progress.className = "message error";
    btn.disabled = false;
    return;
  }
  progress.className = "message";
  if (installPoll) clearInterval(installPoll);
  installPoll = setInterval(async () => {
    try {
      const st = await api("/api/tools/install");
      if (st.running) {
        const mb = (n) => (n / 1048576).toFixed(0);
        progress.textContent = st.stage === "downloading" && st.totalBytes > 0
          ? `Downloading ${st.tool}… ${mb(st.downloadedBytes)} / ${mb(st.totalBytes)} MB`
          : (st.tool + ": " + st.stage + "…");
      } else {
        clearInterval(installPoll);
        installPoll = null;
        if (st.error) {
          progress.textContent = "Download failed: " + st.error;
          progress.className = "message error";
          btn.disabled = false;
        } else {
          progress.textContent = "Installed. Re-running the checks…";
          progress.className = "message ok";
          $("h-run").click();
        }
      }
    } catch { /* next poll retries */ }
  }, 1000);
}

// flutter doctor runs on demand only (slow, diagnostic).
// alertBuildDone: two-tone beep + a flashing tab title until the
// window gets focus — builds take minutes and the owner walks away.
let titleFlash = null;
function alertBuildDone(status) {
  try {
    const ctx = new (window.AudioContext || window.webkitAudioContext)();
    const tone = (freq, at, dur) => {
      const o = ctx.createOscillator(), g = ctx.createGain();
      o.frequency.value = freq;
      g.gain.setValueAtTime(0.12, ctx.currentTime + at);
      g.gain.exponentialRampToValueAtTime(0.001, ctx.currentTime + at + dur);
      o.connect(g).connect(ctx.destination);
      o.start(ctx.currentTime + at); o.stop(ctx.currentTime + at + dur);
    };
    if (status === "succeeded") { tone(660, 0, 0.18); tone(880, 0.22, 0.3); }
    else { tone(392, 0, 0.2); tone(330, 0.24, 0.34); }
  } catch { /* sound is a nicety, never an error */ }
  const original = document.title;
  const flash = (status === "succeeded" ? "✔ Build finished" : "✖ Build " + status) + " — APK Builder";
  let on = false;
  clearInterval(titleFlash);
  titleFlash = setInterval(() => { document.title = (on = !on) ? flash : original; }, 900);
  const stop = () => { clearInterval(titleFlash); titleFlash = null; document.title = original; window.removeEventListener("focus", stop); };
  window.addEventListener("focus", stop);
  setTimeout(stop, 120000);
  // System notification too (v0.6.0), when the owner enabled it
  // in Settings and this tab is in the background.
  try {
    if (document.hidden && "Notification" in window && Notification.permission === "granted") {
      new Notification(status === "succeeded" ? "✔ Build finished" : "✖ Build " + status, { body: "APK Builder — open the tab for the result." });
    }
  } catch { /* notifications are a nicety, never an error */ }
}

// fmtBytes renders a cache size compactly.
function fmtBytes(n) {
  if (!n) return "0 MB";
  const gb = n / (1024 * 1024 * 1024);
  if (gb >= 1) return gb.toFixed(2) + " GB";
  return Math.round(n / (1024 * 1024)) + " MB";
}

async function loadCaches() {
  const el = $("caches-list");
  if (!el) return;
  try {
    const data = await api("/api/caches");
    el.innerHTML = (data.caches || []).map((c) =>
      `<div class="row-between"><span>${esc(c.label)} — ${esc(fmtBytes(c.bytes))}</span>` +
      `<button type="button" data-clean="${esc(c.id)}">Clear</button></div>`).join("") ||
      '<p class="hint">No caches found.</p>';
    el.querySelectorAll("[data-clean]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        if (!confirm("Clear this cache? The next build re-downloads what it needs and will be slower.")) return;
        btn.disabled = true;
        try { await apiPost("/api/caches/clean", { which: btn.dataset.clean }); }
        catch (err) { alert(err.message); }
        loadCaches();
      });
    });
  } catch { el.innerHTML = '<p class="hint">Cache sizes unavailable.</p>'; }
}

// ---------- Build log UX (v1.0.0): filter, copy, follow that pauses ----------
function renderBuildLogTail(newLines) {
  const log = $("b-log");
  const filter = ($("b-log-filter").value || "").toLowerCase();
  if (filter) {
    log.textContent = buildLogLines.filter((l) => l.toLowerCase().includes(filter)).map((l) => l + "\n").join("");
  } else if (newLines) {
    log.textContent += newLines.map((l) => l + "\n").join("");
  } else {
    log.textContent = buildLogLines.map((l) => l + "\n").join("");
  }
  if ($("b-autoscroll").checked) log.scrollTop = log.scrollHeight;
}
$("b-log-filter").addEventListener("input", () => renderBuildLogTail(null));
$("b-copy-log").addEventListener("click", async () => {
  const text = buildLogLines.length ? buildLogLines.join("\n") : $("b-log").textContent;
  try {
    await navigator.clipboard.writeText(text);
    $("b-copy-log").textContent = "Copied ✓";
    setTimeout(() => { $("b-copy-log").textContent = "Copy log"; }, 2000);
  } catch { $("b-copy-log").textContent = "Copy failed"; }
});
$("b-log").addEventListener("scroll", () => {
  const log = $("b-log");
  const fromBottom = log.scrollHeight - log.scrollTop - log.clientHeight;
  if (fromBottom > 40 && $("b-autoscroll").checked) {
    $("b-autoscroll").checked = false;
    $("b-jump-latest").hidden = false;
  }
});
$("b-jump-latest").addEventListener("click", () => {
  $("b-autoscroll").checked = true;
  $("b-jump-latest").hidden = true;
  const log = $("b-log");
  log.scrollTop = log.scrollHeight;
});

// ---------- Home inbox (v1.0.0): what is waiting on the owner ----------
async function loadInbox() {
  const card = $("inbox-card"), list = $("inbox-list");
  if (!card || !list) return;
  try {
    const records = await api("/api/history");
    const snap = await api("/api/build").catch(() => null);
    const items = [];
    for (const rec of records.slice(0, 10)) {
      if (rec.status === "interrupted") {
        items.push(`<div class="inbox-item"><span><strong>${esc(rec.profileName)}</strong> was interrupted when the app closed — nothing was published.</span><span class="button-row"><button data-retry="${esc(rec.id)}" class="primary">Retry build</button><span class="message" data-retry-msg="${esc(rec.id)}"></span></span></div>`);
      } else if (rec.status === "succeeded" && !rec.published) {
        items.push(`<div class="inbox-item"><span><strong>${esc(rec.profileName)}</strong> v${esc(rec.versionName || "?")} built and is <strong>not published</strong>.</span><span class="button-row"><button data-publish="${esc(rec.id)}">Publish to GitHub</button></span></div>`);
      }
    }
    const parked = snap && snap.parked ? (snap.parked.watch || 0) + (snap.parked.queue || 0) : 0;
    if (parked > 0) {
      items.push(`<div class="inbox-item"><span><strong>${parked} build${parked === 1 ? "" : "s"}</strong> parked, waiting for a signing password.</span><span class="button-row"><button type="button" id="inbox-watches">Open Watches</button></span></div>`);
    }
    try {
      const disc = await api("/api/discoveries");
      for (const d of (disc.discoveries || []).filter((x) => x.state === "pending")) {
        items.push(discoveryRow(d));
      }
    } catch { /* discoveries are an extra, never an inbox blocker */ }
    if (!items.length) { card.hidden = true; list.innerHTML = ""; return; }
    card.hidden = false;
    list.innerHTML = items.join("");
    wireRecordActions(list);
    wireDiscoveryActions(list);
    const w = list.querySelector("#inbox-watches");
    if (w) w.addEventListener("click", () => goNav("watches"));
  } catch { card.hidden = true; }
}

// ---------- Account watch discoveries (v1.1.0) ----------
let discoveryState = null;

function discoveryRow(d) {
  const prof = d.profile ? ` — its manifest names profile “${esc(d.profile)}”` : "";
  return `<div class="inbox-item"><span><strong>${esc(d.repo)}</strong> carries an APK Builder manifest${prof}.</span><span class="button-row"><button type="button" data-disc="watch" data-repo="${esc(d.repo)}" class="primary">Watch it</button><button type="button" data-disc="build" data-repo="${esc(d.repo)}">Build now</button><button type="button" data-disc="ignore" data-repo="${esc(d.repo)}">Ignore</button></span></div>`;
}

function wireDiscoveryActions(container) {
  for (const btn of container.querySelectorAll("[data-disc]")) {
    btn.addEventListener("click", async () => {
      const repo = btn.getAttribute("data-repo"), action = btn.getAttribute("data-disc");
      btn.disabled = true;
      try {
        discoveryState = await apiPost("/api/discoveries/act", { repo, action });
      } catch { /* the lists re-render from the server either way */ }
      renderDiscoveries();
      loadInbox();
      if (action !== "ignore") loadWatches();
    });
  }
}

async function loadDiscoveries() {
  try { discoveryState = await api("/api/discoveries"); } catch { return; }
  renderDiscoveries();
}

function renderDiscoveries() {
  const list = $("aw-list"), status = $("aw-status");
  if (!list || !status || !discoveryState) return;
  $("aw-enabled").checked = !!discoveryState.enabled;
  $("aw-auto").checked = !!discoveryState.auto;
  $("aw-auto").disabled = !discoveryState.enabled;
  const pending = discoveryState.discoveries.filter((d) => d.state === "pending");
  const watched = discoveryState.discoveries.filter((d) => d.state === "watched");
  if (!discoveryState.enabled) {
    status.textContent = "Off — turn it on and the app checks your account every few minutes.";
  } else if (discoveryState.lastError) {
    status.textContent = "The last check failed: " + discoveryState.lastError;
  } else if (discoveryState.lastRun) {
    status.textContent = `Last checked ${new Date(discoveryState.lastRun).toLocaleString()} — ${pending.length} waiting on you.`;
  } else {
    status.textContent = "On — the first check runs shortly.";
  }
  const rows = pending.map(discoveryRow);
  for (const d of watched.slice(0, 5)) {
    rows.push(`<div class="inbox-item"><span><strong>${esc(d.repo)}</strong> — watching it now.</span></div>`);
  }
  list.innerHTML = rows.join("");
  wireDiscoveryActions(list);
}

async function saveDiscoverySettings() {
  try {
    discoveryState = await apiPost("/api/discoveries/settings", { enabled: $("aw-enabled").checked, auto: $("aw-auto").checked });
  } catch { /* the re-render shows the stored state */ }
  renderDiscoveries();
}
$("aw-enabled").addEventListener("change", saveDiscoverySettings);
$("aw-auto").addEventListener("change", saveDiscoverySettings);

// ---------- Demo build + diagnostics zip (v1.0.0) ----------
$("demo-build").addEventListener("click", async () => {
  const msg = $("demo-msg");
  msg.textContent = "Starting the demo build…";
  try {
    await apiPost("/api/demo", {});
    msg.textContent = "";
    goNav("build");
    startBuildPolling();
  } catch (err) { msg.textContent = "The demo could not start: " + err.message; }
});
$("h-diagnostics-zip").addEventListener("click", () => downloadURL("/api/diagnostics?zip=1"));

$("h-diagnostics").addEventListener("click", async () => {
  try {
    const res = await fetch("/api/diagnostics");
    const text = await res.text();
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
      $("h-diagnostics").textContent = "Copied ✓";
      setTimeout(() => { $("h-diagnostics").textContent = "Copy diagnostics"; }, 2000);
    } else {
      prompt("Copy the diagnostics:", text);
    }
  } catch (err) { alert(err.message); }
});

// updateBanner keeps the slim status strip under the header in
// step with the current build, visible from every screen.
function updateBanner(snap) {
  const banner = $("status-banner");
  const text = $("status-banner-text");
  if (!snap || snap.status === "idle") { banner.hidden = true; return; }
  const name = buildNameOf(snap);
  banner.hidden = false;
  banner.className = "banner-" + snap.status;
  if (snap.status === "running") {
    const total = stepsTotal(snap.steps);
    text.textContent = "Building " + name + (total ? " — " + fmtDur(total) + " so far" : "…");
  } else if (snap.status === "succeeded") {
    text.textContent = "✔ Build succeeded — " + name;
  } else {
    text.textContent = "✖ Build " + snap.status + " — " + name;
  }
}
// ---------- Self-update (v0.5.0) ----------
let updateRetried = false;
async function loadUpdateStatus(force) {
  try {
    const info = await api("/api/update/check" + (force ? "?force=1" : ""));
    renderUpdateStatus(info);
    if (info.state === "not-checked" && !updateRetried) {
      updateRetried = true;
      setTimeout(() => loadUpdateStatus(false), 5000); // the startup check may still be running
    }
    return info;
  } catch { return null; }
}

function renderUpdateStatus(info) {
  const vchip = $("app-version-chip");
  if (vchip && info.current) { vchip.textContent = info.current; vchip.hidden = false; }
  const status = $("upd-status");
  const apply = $("upd-apply");
  const banner = $("update-banner");
  apply.disabled = info.state !== "update-available";
  if (info.state === "update-available") {
    status.textContent = "APK Builder " + info.latest + " is available — you run " + info.current + ".";
    $("update-banner-text").textContent = "Update available: APK Builder " + info.latest + " (you run " + info.current + ").";
    banner.hidden = false;
  } else if (info.state === "up-to-date") {
    status.textContent = "You run the latest version (" + info.current + ")." + (info.checkedAt ? " Last checked " + new Date(info.checkedAt).toLocaleString() + "." : "");
    banner.hidden = true;
  } else if (info.state === "check-failed") {
    status.textContent = info.detail || "The update check failed.";
    banner.hidden = true;
  } else {
    status.textContent = "Not checked yet — the app checks at startup, or use Check now.";
    banner.hidden = true;
  }
}

async function applyUpdate() {
  if (!confirm("Download and install the update now? APK Builder verifies the download, then restarts itself to finish.")) return;
  const msg = $("upd-msg");
  msg.textContent = "Downloading and verifying the update…";
  msg.className = "message";
  try {
    const res = await apiPost("/api/update/apply", {});
    msg.textContent = res.message || "Updating — the app will restart itself…";
    msg.className = "message ok";
    $("update-banner-text").textContent = "Updating — APK Builder will restart itself in a moment…";
  } catch (err) {
    msg.textContent = err.message;
    msg.className = "message error";
  }
}

$("upd-check").addEventListener("click", async () => {
  const msg = $("upd-msg");
  msg.textContent = "Checking…";
  msg.className = "message";
  const info = await loadUpdateStatus(true);
  msg.textContent = info ? "" : "The check failed — is this PC online?";
  msg.className = info ? "message" : "message error";
});
$("upd-apply").addEventListener("click", applyUpdate);
$("update-banner-apply").addEventListener("click", applyUpdate);
$("update-banner-x").addEventListener("click", () => { $("update-banner").hidden = true; });

// ---------- Git watches (v0.7.0) ----------
// The build-drop protocol's control room: the watch registry,
// the SHA ledger, and the owner's actions on parked entries
// (NEEDS PASSWORD release — passwords typed here go to one
// build request and are never stored; NEEDS PROFILE decisions).
let watchState = { watches: [], ledger: [] };

async function loadWatches() {
  loadQueueStatus();
  loadFolderWatches();
  loadWizardRepos();
  loadDiscoveries();
  try {
    watchState = await api("/api/watches");
  } catch { return; }
  renderWatches();
  renderLedger();
  const parked = watchState.ledger.filter((le) => le.state === "needs-password" || le.state === "needs-profile").length;
  const badge = $("nav-watch-badge");
  badge.hidden = parked === 0;
  badge.textContent = parked ? String(parked) : "";
  const sel = $("w-profile");
  sel.innerHTML = profiles.map((p) => `<option value="${esc(p.id)}">${esc(p.name)}</option>`).join("");
}

function renderWatches() {
  const box = $("w-list");
  if (!watchState.watches.length) { box.innerHTML = "<p class='hint'>No watches yet.</p>"; return; }
  box.innerHTML = watchState.watches.map((e) => {
    const what = e.mode === "bound"
      ? (e.refKind === "tags" ? `tags ${esc(e.tagPattern || "*")}` : "branch " + esc(e.branch || "main")) + " → " + esc(e.action || "notify")
      : "manifest on branch " + esc(e.branch || "main");
    const state = e.enabled ? (e.baselined ? "polling" : "waiting for first poll (baseline)") : "off";
    const every = pollLabel(e);
    const err = e.lastError ? `<div class="hist-meta bad">Last poll error: ${esc(e.lastError)}</div>` : "";
    return `<div class="profile-row">
      <div class="grow"><strong>${esc(e.repo)}</strong> <span class="hist-meta">${esc(e.mode)} · ${what} · every ${every} · ${state}${e.lastPoll ? " · last poll " + esc(new Date(e.lastPoll).toLocaleTimeString()) : ""}</span>${err}</div>
      <label class="inline-check"><input type="checkbox" data-wtoggle="${esc(e.id)}" ${e.enabled ? "checked" : ""}> on</label>
      <button type="button" data-wedit="${esc(e.id)}">Edit</button>
      <button type="button" class="danger" data-wdelete="${esc(e.id)}">Delete</button>
    </div>`;
  }).join("");
}

function watchStateLabel(state) {
  return {
    "skipped": "Skipped", "needs-password": "NEEDS PASSWORD", "needs-profile": "NEEDS PROFILE",
    "queued": "Queued / building", "notified": "Notified", "downloaded": "Downloaded",
    "succeeded": "Succeeded", "failed": "Failed", "failed-integrity": "Integrity failed", "dismissed": "Dismissed",
  }[state] || state;
}

function renderLedger() {
  const box = $("w-ledger");
  if (!watchState.ledger.length) { box.innerHTML = "<p class='hint'>Nothing evaluated yet — the ledger fills as watched repos move.</p>"; return; }
  box.innerHTML = watchState.ledger.slice(0, 30).map((le) => {
    const ref = le.ref && le.ref.length > 12 ? le.ref.slice(0, 10) + "…" : (le.ref || "");
    const trans = (le.transitions || []).map((t) => `${esc(t.state)} ${esc(new Date(t.at).toLocaleString())}${t.note ? " — " + esc(t.note) : ""}`).join("<br>");
    let actions = "";
    if (le.state === "needs-password") {
      actions = `<div class="button-row">
        <input type="password" data-lpw-store placeholder="Keystore password" autocomplete="off">
        <input type="password" data-lpw-key placeholder="Key password (blank = same)" autocomplete="off">
        <button type="button" class="primary" data-lrelease>Release build</button>
        <button type="button" data-ldismiss>Dismiss</button>
      </div><span class="message" data-lmsg></span>`;
    } else if (le.state === "needs-profile") {
      const opts = profiles.map((p) => `<option value="${esc(p.id)}">${esc(p.name)}</option>`).join("");
      actions = `<div class="button-row">
        <select data-lprofile>${opts}</select>
        <button type="button" data-lresolve="existing">Use this profile</button>
        <button type="button" data-lresolve="unsigned">Build unsigned</button>
        <button type="button" data-ldismiss>Dismiss</button>
      </div>
      <div class="button-row">
        <input data-lkeystore placeholder="Keystore path (from a dropped key file)">
        <input data-lkeyfile placeholder="Keyfile path (optional)">
        <input data-lkeyalias placeholder="Key alias">
        <button type="button" data-lresolve="key">Supply this key</button>
      </div><span class="message" data-lmsg></span>`;
    }
    const receipt = le.receipt ? `<div class="hist-meta">Receipt: ${esc(le.receipt.status)} · signed: ${le.receipt.signed ? "yes" : "no"}${le.receipt.published ? " · published " + esc(le.receipt.published) : ""}${le.receipt.file ? " · " + esc(le.receipt.file) : ""}</div>` : "";
    return `<div class="profile-row ledger-row" data-lid="${esc(le.id)}">
      <div class="grow"><strong>${esc(watchStateLabel(le.state))}</strong> <span class="hist-meta">${esc(le.repo)} @ ${esc(ref)}${le.profileName ? " · " + esc(le.profileName) : ""} · ${esc(le.sourceKind || "")}</span>
      ${le.reason ? `<div class="hist-meta">${esc(le.reason)}</div>` : ""}${receipt}
      <div class="hist-meta">${trans}</div>${actions}</div>
    </div>`;
  }).join("");
}

// pollLabel renders a watch's effective poll spacing the
// way the dropdown names it (v0.9.24; the row used to read
// the legacy minutes field and the old 5-minute default).
function pollLabel(e) {
  const s = e.pollSeconds > 0 ? e.pollSeconds : (e.pollMinutes > 0 ? e.pollMinutes * 60 : 120);
  return s < 60 ? s + " sec" : (s / 60) + " min";
}

// Watch editing (v0.9.24): the server has always upserted
// by id and preserved the poll state (baseline SHA, last
// poll) across a save; the form just never offered it.
// Edit fills the form from the row's entry; Save posts the
// same id back; Cancel returns the form to Add mode.
let editingWatchId = "";
function fillWatchForm(entry) {
  editingWatchId = entry.id;
  $("w-repo").value = entry.repo || "";
  $("w-mode").value = entry.mode === "bound" ? "bound" : "manifest";
  $("w-bound-fields").hidden = entry.mode !== "bound";
  $("w-refkind").value = entry.refKind === "tags" ? "tags" : "branch";
  $("w-tagpattern").value = entry.tagPattern || "";
  $("w-action").value = entry.action || "notify";
  if (entry.profileId) $("w-profile").value = entry.profileId;
  $("w-branch").value = entry.branch || "main";
  const secs = entry.pollSeconds > 0 ? entry.pollSeconds : (entry.pollMinutes > 0 ? entry.pollMinutes * 60 : 120);
  const opts = [...$("w-poll-every").options].map((o) => parseInt(o.value, 10));
  const snap = opts.reduce((a, b) => (Math.abs(b - secs) < Math.abs(a - secs) ? b : a), opts[0]);
  $("w-poll-every").value = String(snap);
  $("w-enabled").checked = !!entry.enabled;
  $("w-submit").textContent = "Save watch";
  $("w-cancel-edit").hidden = false;
  $("w-form-msg").textContent = "Editing this watch — its polling history is kept.";
  try { $("w-form").scrollIntoView({ behavior: "smooth", block: "start" }); } catch { /* no scroll in some webviews */ }
}
function resetWatchForm() {
  editingWatchId = "";
  $("w-repo").value = "";
  $("w-mode").value = "manifest";
  $("w-bound-fields").hidden = true;
  $("w-tagpattern").value = "";
  $("w-branch").value = "main";
  $("w-poll-every").value = "120";
  $("w-enabled").checked = true;
  $("w-submit").textContent = "Add watch";
  $("w-cancel-edit").hidden = true;
  $("w-form-msg").textContent = "";
}
$("w-cancel-edit").addEventListener("click", resetWatchForm);

$("w-mode").addEventListener("change", () => {
  $("w-bound-fields").hidden = $("w-mode").value !== "bound";
});
$("w-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const bound = $("w-mode").value === "bound";
  const body = {
    id: editingWatchId, repo: $("w-repo").value.trim(), mode: $("w-mode").value,
    branch: $("w-branch").value.trim(), enabled: $("w-enabled").checked,
    pollSeconds: parseInt($("w-poll-every").value, 10) || 120, pollMinutes: 0,
    refKind: bound ? $("w-refkind").value : "",
    tagPattern: bound ? $("w-tagpattern").value.trim() : "",
    action: bound ? $("w-action").value : "",
    profileId: bound ? $("w-profile").value : "",
  };
  try {
    await apiPost("/api/watches", body);
    if (editingWatchId) {
      resetWatchForm();
      $("w-form-msg").textContent = "Watch saved.";
    } else {
      $("w-form-msg").textContent = "Watch added — its first poll records a baseline; pushes after that are build requests.";
      $("w-repo").value = "";
    }
    await loadWatches();
  } catch (err) { $("w-form-msg").textContent = err.message; }
});
// New watched project wizard (v1.0.1): one form creates the
// profile and its bound build watch together. The repo picker
// reuses the signed-in account's repository list; when GitHub
// is unreachable or not connected it simply stays empty and
// the typed field carries the form.
let wizardReposLoaded = false;
let wizardProfileId = "";
async function loadWizardRepos() {
  if (wizardReposLoaded) return;
  try {
    const data = await api("/api/github/repos");
    const repos = data.repos || [];
    $("wz-repos").innerHTML = `<option value="">Your repositories…</option>` + repos.map((r) => `<option value="${esc(r.fullName)}" data-branch="${esc(r.defaultBranch || "main")}">${esc(r.fullName)}${r.private ? " (private)" : ""}</option>`).join("");
    wizardReposLoaded = true;
  } catch { /* not signed in — the typed repo field still works */ }
}
$("wz-repos").addEventListener("change", () => {
  const sel = $("wz-repos");
  if (!sel.value) return;
  $("wz-repo").value = sel.value;
  if (!$("wz-name").value.trim()) $("wz-name").value = sel.value.split("/").pop();
  const opt = sel.options[sel.selectedIndex];
  if (opt && opt.dataset.branch) $("wz-branch").value = opt.dataset.branch;
});
$("wz-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  $("wz-submit").disabled = true;
  const body = {
    repo: $("wz-repo").value.trim(),
    name: $("wz-name").value.trim(),
    branch: $("wz-branch").value.trim(),
    route: $("wz-route").value,
  };
  try {
    const res = await apiPost("/api/watches/new-project", body);
    wizardProfileId = res.profile.id;
    $("wz-open-profile").hidden = false;
    $("wz-msg").textContent = (res.created ? `Profile "${res.profile.name}" created` : `Using the existing profile "${res.profile.name}"`) + ` — now watching ${res.watch.repo} (${res.watch.branch}). Its first poll records a baseline; pushes after that build. Add the keystore, publish target and delivery on the profile.`;
    await loadProfiles();
    await loadWatches();
  } catch (err) { $("wz-msg").textContent = err.message; }
  $("wz-submit").disabled = false;
});
$("wz-open-profile").addEventListener("click", () => {
  if (!wizardProfileId) return;
  goNav("profiles");
  editProfile(wizardProfileId);
});
$("w-poll").addEventListener("click", async () => {
  await apiPost("/api/watches/poll", {});
  $("w-poll-msg").textContent = "Checking…";
  setTimeout(async () => { await loadWatches(); $("w-poll-msg").textContent = ""; }, 2500);
});
$("w-list").addEventListener("click", async (e) => {
  const ed = e.target.closest("[data-wedit]");
  if (ed) {
    const entry = watchState.watches.find((x) => x.id === ed.dataset.wedit);
    if (entry) fillWatchForm(entry);
    return;
  }
  const del = e.target.closest("[data-wdelete]");
  if (del) {
    if (!confirm("Delete this watch? Its ledger entries stay as the record.")) return;
    await api("/api/watches/" + encodeURIComponent(del.dataset.wdelete), { method: "DELETE" });
    await loadWatches();
  }
});
$("w-list").addEventListener("change", async (e) => {
  const tgl = e.target.closest("[data-wtoggle]");
  if (!tgl) return;
  const entry = watchState.watches.find((x) => x.id === tgl.dataset.wtoggle);
  if (!entry) return;
  await apiPost("/api/watches", { ...entry, enabled: tgl.checked });
  await loadWatches();
});
$("w-ledger").addEventListener("click", async (e) => {
  const row = e.target.closest("[data-lid]");
  if (!row) return;
  const id = row.dataset.lid;
  const msg = row.querySelector("[data-lmsg]");
  const say = (t) => { if (msg) msg.textContent = t; };
  if (e.target.closest("[data-ldismiss]")) {
    try { await apiPost("/api/watches/dismiss", { ledgerId: id }); await loadWatches(); } catch (err) { say(err.message); }
    return;
  }
  if (e.target.closest("[data-lrelease]")) {
    const store = row.querySelector("[data-lpw-store]").value;
    const key = row.querySelector("[data-lpw-key]").value;
    say("Releasing…");
    try {
      await apiPost("/api/watches/release", { ledgerId: id, storePassword: store, keyPassword: key || store });
      say("Build queued — watch the Build screen.");
      await loadWatches();
    } catch (err) { say(err.message); }
    return;
  }
  const res = e.target.closest("[data-lresolve]");
  if (res) {
    const mode = res.dataset.lresolve;
    const body = { ledgerId: id, mode };
    if (mode === "existing") body.profileId = row.querySelector("[data-lprofile]").value;
    if (mode === "key") {
      body.keystorePath = row.querySelector("[data-lkeystore]").value.trim();
      body.keyfilePath = row.querySelector("[data-lkeyfile]").value.trim();
      body.keyAlias = row.querySelector("[data-lkeyalias]").value.trim();
    }
    say("Working…");
    try { await apiPost("/api/watches/resolve", body); await loadWatches(); } catch (err) { say(err.message); }
  }
});

// ---------- Settings: notifications + backup (v0.6.0) ----------
function refreshNotifyButton() {
  const btn = $("s-notify");
  if (!("Notification" in window)) { btn.disabled = true; btn.textContent = "Notifications are not supported in this browser"; return; }
  if (Notification.permission === "granted") { btn.disabled = true; btn.textContent = "Build-finish notifications are on"; }
}

$("s-notify").addEventListener("click", async () => {
  const msg = $("s-notify-msg");
  if (!("Notification" in window)) { msg.textContent = "This browser does not support notifications."; return; }
  try {
    const perm = await Notification.requestPermission();
    msg.textContent = perm === "granted"
      ? "Notifications on — you will be told when a build finishes while this tab is in the background."
      : "Permission was not granted — the beep and the flashing tab title still work.";
    msg.className = perm === "granted" ? "message ok" : "message";
  } catch (err) {
    msg.textContent = err.message;
    msg.className = "message error";
  }
  refreshNotifyButton();
});

$("s-backup-download").addEventListener("click", () => { window.location = "/api/backup/export"; });
$("s-backup-restore").addEventListener("click", () => $("s-backup-file").click());
$("s-backup-file").addEventListener("change", async (e) => {
  const f = e.target.files[0];
  e.target.value = "";
  if (!f) return;
  const msg = $("s-backup-msg");
  if (!confirm("Restore this backup? It replaces the current profiles, settings and history. The current setup is saved inside the app first (pre-import-backup.zip), so this can be undone.")) return;
  msg.textContent = "Restoring…";
  msg.className = "message";
  try {
    const data = await api("/api/backup/import", { method: "POST", body: f });
    msg.textContent = "Restored " + (data.counts ? data.counts.profiles + " profiles and " + data.counts.history + " history entries. " : "") + (data.note || "");
    msg.className = "message ok";
    await loadProfiles();
    loadHistory();
    await loadSettings();
  } catch (err) {
    msg.textContent = err.message;
    msg.className = "message error";
  }
});

$("status-banner").addEventListener("click", () => showScreen(3));
$("status-banner-x").addEventListener("click", (e) => { e.stopPropagation(); $("status-banner").hidden = true; });

// loadSources renders the staged-source manager on step 1.
async function loadSources() {
  const el = $("sources-list");
  if (!el) return;
  try {
    const data = await api("/api/sources");
    const list = data.sources || [];
    if (!list.length) { el.innerHTML = '<p class="hint">No staged sources right now.</p>'; return; }
    el.innerHTML = list.map((s) =>
      `<div class="row-between src-row"><span><strong>${esc(s.name)}</strong> — ${esc(fmtBytes(s.bytes))}` +
      (s.profile ? ` · used by ${esc(s.profile)}` : ` · unused`) + `</span>` +
      `<button type="button" data-delsrc="${esc(s.name)}">Remove</button></div>`).join("");
    el.querySelectorAll("[data-delsrc]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        const name = btn.dataset.delsrc;
        if (!confirm("Remove the staged source \"" + name + "\" and all its build outputs? This frees its disk space for good.")) return;
        btn.disabled = true;
        try {
          await api("/api/sources/" + encodeURIComponent(name), { method: "DELETE" });
        } catch (err) { alert(err.message); }
        loadSources();
      });
    });
  } catch { el.innerHTML = '<p class="hint">Could not list staged sources.</p>'; }
}
$("sources-refresh").addEventListener("click", loadSources);
// ---------- Clean up room (v0.3.0) ----------
async function loadCleanup() {
  const outEl = $("cleanup-outputs"), artEl = $("cleanup-artifacts"), staleEl = $("cleanup-stale");
  try {
    const data = await api("/api/cleanup");
    outEl.innerHTML = (data.outputs || []).length ? "" : '<p class="hint">No project trees yet.</p>';
    (data.outputs || []).forEach((o) => {
      const row = document.createElement("div");
      row.className = "row-between src-row";
      row.innerHTML = `<span><strong>${esc(o.name)}</strong> — ${esc(fmtBytes(o.bytes))}<br><span class="hint">${esc(o.root)}</span></span>`;
      const btn = document.createElement("button");
      btn.type = "button"; btn.textContent = "Clean outputs";
      btn.disabled = !o.bytes;
      btn.addEventListener("click", async () => {
        if (!confirm("Delete this project's generated build outputs (build/ and .dart_tool/)? Sources are untouched; the next build re-creates them and runs longer.")) return;
        btn.disabled = true;
        try {
          const res = await apiPost("/api/profiles/" + encodeURIComponent(o.profileId) + "/clean-outputs", {});
          btn.textContent = "Cleaned — freed " + fmtBytes(res.freedBytes || 0);
          loadCleanup();
        } catch (err) { alert(err.message); btn.disabled = false; }
      });
      row.appendChild(btn);
      outEl.appendChild(row);
    });
    artEl.innerHTML = "";
    let anyFiles = false;
    (data.folders || []).forEach((f) => {
      if (!f.files || !f.files.length) return;
      anyFiles = true;
      const head = document.createElement("p");
      head.className = "ready-line";
      head.innerHTML = `<strong>${esc(f.profile)}</strong> — ${esc(fmtBytes(f.bytes))} <span class="hint">${esc(f.folder)}</span>`;
      artEl.appendChild(head);
      f.files.forEach((file) => {
        const row = document.createElement("div");
        row.className = "row-between src-row";
        const when = file.modTime ? new Date(file.modTime).toLocaleDateString() : "";
        row.innerHTML = `<span>${esc(file.name)} <span class="hint">${esc(fmtBytes(file.bytes))}${when ? " · " + esc(when) : ""} · ${esc(file.kind)}</span></span>`;
        const btn = document.createElement("button");
        btn.type = "button"; btn.textContent = "Delete";
        btn.addEventListener("click", async () => {
          if (!confirm("Delete " + file.name + "? This frees " + fmtBytes(file.bytes) + " for good.")) return;
          btn.disabled = true;
          try { await apiPost("/api/cleanup/delete-file", { path: file.path }); row.remove(); }
          catch (err) { alert(err.message); btn.disabled = false; }
        });
        row.appendChild(btn);
        artEl.appendChild(row);
      });
    });
    if (!anyFiles) artEl.innerHTML = '<p class="hint">No built files or logs in the output folders.</p>';
    staleEl.innerHTML = (data.stale || []).length ? "" : '<p class="hint">No stale profiles — every local profile still has its folder.</p>';
    (data.stale || []).forEach((sp) => {
      const row = document.createElement("div");
      row.className = "row-between src-row";
      row.innerHTML = `<span><strong>${esc(sp.name)}</strong><br><span class="hint">${esc(sp.folder)} — missing</span></span>`;
      const btn = document.createElement("button");
      btn.type = "button"; btn.className = "danger"; btn.textContent = "Remove profile";
      btn.addEventListener("click", async () => {
        if (!confirm("Remove the stale profile \"" + sp.name + "\"? No files are touched.")) return;
        btn.disabled = true;
        try { await api("/api/profiles/" + encodeURIComponent(sp.id), { method: "DELETE" }); row.remove(); loadProfiles(); }
        catch (err) { alert(err.message); btn.disabled = false; }
      });
      row.appendChild(btn);
      staleEl.appendChild(row);
    });
  } catch (err) {
    outEl.innerHTML = '<p class="message error">' + esc(err.message) + "</p>";
  }
}
$("cleanup-refresh").addEventListener("click", loadCleanup);
$("cleanup-prune-logs").addEventListener("click", async () => {
  const msg = $("cleanup-prune-msg");
  try {
    const res = await apiPost("/api/cleanup/prune-logs", { days: 30 });
    msg.textContent = res.removed ? `Deleted ${res.removed} log(s) — freed ${fmtBytes(res.freedBytes || 0)}.` : "No logs older than 30 days.";
    loadCleanup();
  } catch (err) { msg.textContent = err.message; }
});


// refreshReadyLine puts the one-line verdict at the top of step 2.
async function refreshReadyLine() {
  const el = $("s2-ready");
  if (!el) return;
  el.textContent = "Checking…";
  try {
    const report = await api("/api/health" + (wiz.profileId ? "?profileId=" + encodeURIComponent(wiz.profileId) : ""));
    // The health endpoint checks the SAVED profile. When the
    // wizard holds signing files picked in this session, Build
    // saves those over the profile's first — so a keystore verdict
    // about the saved profile is stale and must not contradict
    // the signing summary above it (the seeded-TavV screenshot:
    // "keystore not found" over a working keyfile).
    const signingPicked = !!(wiz.keyfile || wiz.keystore);
    const checks = (report.checks || []).filter((c) => !(signingPicked && c.id === "keystore"));
    const fail = checks.find((c) => c.status === "fail");
    const warn = checks.find((c) => c.status === "warn");
    if (fail) { el.textContent = "Not ready — " + fail.label + ": " + (fail.detail || ""); el.className = "ready-line bad"; }
    else if (warn) { el.textContent = "Ready, with a warning — " + warn.label + ": " + (warn.detail || ""); el.className = "ready-line warn"; }
    else { el.textContent = "Ready to build."; el.className = "ready-line good"; }
  } catch { el.textContent = ""; }
}

$("h-doctor-run").addEventListener("click", async () => {
  const pre = $("h-doctor");
  pre.textContent = "Running flutter doctor… (a first run can take a minute)";
  try {
    const data = await api("/api/doctor");
    pre.textContent = data.output || "(no output)";
  } catch (err) {
    pre.textContent = err.message;
  }
});

// ---------- History ----------
let lastHistJSON = "";
// Record action buttons (publish / retry / log / open folder),
// shared by History and the Home inbox (v1.0.0).
function wireRecordActions(wrap) {
  wrap.querySelectorAll("[data-publish]").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const notes = prompt("Release notes (optional):", "") ?? "";
      btn.disabled = true;
      try {
        const result = await apiPost("/api/publish", { recordId: btn.dataset.publish, notes });
        alert("Published: " + result.releaseUrl);
        loadHistory();
      } catch (err) { alert("Publish failed: " + err.message); btn.disabled = false; }
    });
  });
  wrap.querySelectorAll("[data-retry]").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const rec = (await api("/api/history")).find((x) => x.id === btn.dataset.retry);
      const msg = wrap.querySelector(`[data-retry-msg="${btn.dataset.retry}"]`);
      if (!rec) { if (msg) msg.textContent = "That build is no longer in History."; return; }
      const p = profileById(rec.profileId);
      if (!p) { if (msg) msg.textContent = "The profile this build used no longer exists."; return; }
      if (p.keystorePath && !p.keyFilePath && !p.unsigned) {
        if (msg) msg.textContent = "This profile signs with a typed password, which is never stored — retry it from the Build screen, where the password fields are.";
        return;
      }
      btn.disabled = true;
      try {
        await apiPost("/api/build", { profileId: rec.profileId, branch: rec.branch || "", commitSha: rec.commitSha || "", origin: rec.origin || "", fromRecordId: rec.id });
        if (msg) msg.textContent = "Retry started — watch it in the Build room.";
        goNav("build");
      } catch (err) {
        if (msg) msg.textContent = "Retry failed: " + err.message;
        btn.disabled = false;
      }
    });
  });
  wrap.querySelectorAll("[data-log]").forEach((btn) => {
    btn.addEventListener("click", () => downloadURL("/api/logs/" + encodeURIComponent(btn.dataset.log)));
  });
  wrap.querySelectorAll("[data-open]").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const msg = btn.parentElement.querySelector("[data-open-msg]");
      const profile = profileById(btn.dataset.open);
      if (!profile) { if (msg) msg.textContent = "The profile this build used no longer exists."; return; }
      try {
        await apiPost("/api/open-folder", { path: profile.outputFolder });
        if (msg) msg.textContent = "Opened " + profile.outputFolder;
      } catch (e) { if (msg) msg.textContent = e.message; }
    });
  });
}

async function loadHistory() {
  const wrap = $("hist-list");
  try {
    const records = await api("/api/history");
    historyRecords = records;
    renderProjectCards();
    const key = JSON.stringify(records);
    // Unchanged records: skip the rebuild (the History room
    // refreshes every 2s while open — rebuilding under the
    // owner's cursor would eat clicks and scroll).
    if (key === lastHistJSON && wrap.childElementCount) return;
    lastHistJSON = key;
    if (!records.length) {
      wrap.innerHTML = '<div class="empty-state"><p>No builds yet — your finished builds will land here with their APKs, logs and publish state.</p><button type="button" class="primary" id="hist-empty-go">Go to the Build screen</button></div>';
      const go = wrap.querySelector("#hist-empty-go");
      if (go) go.addEventListener("click", () => goNav("build"));
      return;
    }
    wrap.innerHTML = "";
    for (const rec of records.slice(0, 10)) {
      const div = document.createElement("div");
      div.className = "hist-record";
      const when = new Date(rec.startedAt).toLocaleString();
      let html = `<div class="hist-head"><span class="hname">${esc(rec.profileName)}</span>
        <span class="pill ${esc(rec.status)}">${esc(rec.status)}</span>
        <span class="hist-meta">${esc(rec.branch || "local")} · v${esc(rec.versionName || "?")} · ${esc(when)}${rec.durationMs ? " · took " + fmtDur(rec.durationMs) : ""}</span></div>`;
      const prof = profiles.find((x) => x.id === rec.profileId);
      const srcLabel = prof ? (prof.sourceMode === "local" ? "Local folder" : (prof.repoUrl || "").replace(/^https?:\/\//, "").replace(/\.git$/, "")) : "";
      html += `<div class="hist-source">Source: ${esc(srcLabel || "—")} · via ${esc(ORIGIN_PHRASE[rec.origin] || "started here")}</div>`;
      if (rec.error) html += `<div class="check-fix">Failed at ${esc(rec.failedStep || "?")}: ${esc(rec.error)}</div>`;
  html += explainFailureHTML(rec);
  if (rec.failureSummary) html += `<pre class="fail-summary">${esc(rec.failureSummary)}</pre>`;
  if (rec.status === "failed") {
    html += `<p class="hint">Progress is kept: everything Gradle finished stays in the project tree, and Build again reuses it. Clean build outputs (below) is the deliberate reset — it deletes only the generated build folders.</p>`;
  }
  if (rec.steps && rec.steps.length) {
    const max = Math.max(...rec.steps.map((s) => s.durationMs || 0), 1);
    html += `<div class="tbars">` + rec.steps.map((s) =>
      `<div class="tbar-row"><span class="tbar-name">${esc(s.name)}</span>` +
      `<span class="tbar-track"><span class="tbar-fill st-bg-${esc(s.status)}" style="width:${Math.max(2, Math.round((s.durationMs || 0) / max * 100))}%"></span></span>` +
      `<span class="tbar-time">${esc(fmtDur(s.durationMs) || "—")}</span></div>`).join("") + `</div>`;
  }
      for (const apk of rec.apks || []) {
        const signer = apk.problem
          ? `<span class="bad">${esc(apk.problem)}</span>`
          : `<span class="good">signer ✓ ${esc((apk.signerSha256 || "").slice(0, 12))}…</span>`;
        html += `<div class="apk-row"><span>${esc(apk.file)}</span><span>code ${apk.versionCode}</span>
          <span>${(apk.sizeBytes / 1048576).toFixed(1)} MB</span>${signer}</div>`;
      }
      if (rec.published) {
        html += `<div class="hist-meta">Published: <a href="${esc(rec.published)}" target="_blank" rel="noopener">${esc(rec.published)}</a></div>`;
      } else if (rec.status === "succeeded") {
        html += `<div class="button-row"><button data-publish="${esc(rec.id)}">Publish to GitHub</button></div>`;
      }
      // Every card can open its output folder (v0.9.35) —
      // published, failed, and cancelled records included,
      // not just unpublished successes.
      html += `<div class="button-row"><button data-open="${esc(rec.profileId)}">Open output folder</button><span class="message" data-open-msg="${esc(rec.id)}"></span></div>`;
      if (rec.chainNotes && rec.chainNotes.length) {
        html += `<div class="hist-meta">${rec.chainNotes.map((n) => esc(n)).join("<br>")}</div>`;
      }
      if (rec.logFile) {
        html += `<div class="button-row"><button data-log="${esc(rec.id)}">Export log</button></div>`;
      }
      if (rec.status === "failed" || rec.status === "cancelled" || rec.status === "interrupted") {
        html += `<div class="button-row"><button data-retry="${esc(rec.id)}" class="primary">Retry build</button><span class="message" data-retry-msg="${esc(rec.id)}"></span></div>`;
      }
      div.innerHTML = html;
      wrap.appendChild(div);
    }
    wireRecordActions(wrap);
  } catch (err) {
    wrap.innerHTML = '<p class="message error">' + esc(err.message) + "</p>";
  }
}

// ---------- Advanced profile editor ----------
async function loadProfiles() {
  profiles = await api("/api/profiles");
  renderProfileList();
  renderProjectCards();
  const wc = $("welcome-card");
  if (wc) wc.hidden = profiles.length > 0;
  loadInbox();
}

function renderProfileList() {
  const list = $("p-list");
  list.innerHTML = "";
  if (!profiles.length) {
    list.innerHTML = '<li class="empty-state"><p>No projects yet — a project is a saved recipe for building one app.</p><button type="button" class="primary" onclick="goNav(\'build\')">Add your first project</button></li>';
    return;
  }
  for (const p of profiles) {
    const li = document.createElement("li");
    li.dataset.id = p.id;
    li.innerHTML = `<div class="pname">${esc(p.name)}</div>
      <div class="pmeta">${esc(p.sourceMode === "local" ? p.localFolder : p.repoUrl)} · ${esc(p.defaultBranch || "")}</div>`;
    li.addEventListener("click", () => editProfile(p.id));
    list.appendChild(li);
  }
}

function renderABIEditor(selected) {
  const wrap = $("p-abis");
  wrap.innerHTML = "";
  for (const abi of KNOWN_ABIS) {
    const row = document.createElement("div");
    row.className = "abi-row";
    const checked = selected && selected.abis && selected.abis.includes(abi) ? "checked" : "";
    const offset = selected && selected.versionOffsets ? (selected.versionOffsets[abi] ?? "") : "";
    row.innerHTML = `<label><input type="checkbox" data-abi="${abi}" ${checked}> ${abi}</label>
      <span class="field-label">extra offset (Flutter adds ABI × 1000 itself)</span>
      <input type="number" data-offset="${abi}" value="${esc(offset)}" placeholder="0">`;
    wrap.appendChild(row);
  }
}

function syncModeFields() {
  const local = $("p-mode").value === "local";
  document.querySelectorAll(".mode-git").forEach((el) => { el.style.display = local ? "none" : ""; });
  document.querySelectorAll(".mode-local").forEach((el) => { el.style.display = local ? "" : "none"; });
}
$("p-mode").addEventListener("change", syncModeFields);

// fillAlsoBuildOptions lists every OTHER profile as a
// chain target (v0.9.25). A profile never chains to itself.
function fillAlsoBuildOptions(selfId, selected) {
  const sel = $("p-also-build");
  sel.innerHTML = '<option value="">— nothing —</option>' + profiles.filter((x) => x.id !== selfId).map((x) => `<option value="${esc(x.id)}">${esc(x.name)}</option>`).join("");
  sel.value = selected || "";
}

function clearEditor() {
  $("p-form").reset();
  $("p-id").value = "";
  $("p-mode").value = "git";
  $("p-type").value = "flutter";
  syncModeFields();
  renderABIEditor(null);
  $("p-message").textContent = "";
  fillAlsoBuildOptions("", "");
}

function editProfile(id) {
  const p = profileById(id);
  if (!p) return;
  $("p-id").value = p.id;
  $("p-name").value = p.name || "";
  $("p-mode").value = p.sourceMode === "local" ? "local" : "git";
  $("p-type").value = ["gradle", "go", "flutter-win"].includes(p.projectType) ? p.projectType : "flutter";
  syncModeFields();
  $("p-repo").value = p.repoUrl || "";
  $("p-branch").value = p.defaultBranch || "";
  $("p-work").value = p.workFolder || "";
  $("p-local").value = p.localFolder || "";
  $("p-output").value = p.outputFolder || "";
  const deliverSel = $("p-deliver");
  if (p.deliverFolderId && ![...deliverSel.options].some((o) => o.value === p.deliverFolderId)) {
    const opt = document.createElement("option");
    opt.value = p.deliverFolderId; opt.textContent = "(folder watch)";
    deliverSel.appendChild(opt);
  }
  deliverSel.value = p.deliverFolderId || "";
  $("p-flutter").value = p.expectedFlutter || "";
  $("p-codegen").value = p.codegenCommand || "";
  $("p-tests").value = p.testCommand || "";
  $("p-defines").value = Object.entries(p.dartDefines || {}).map(([k, v]) => `${k}=${v}`).join("\n");
  renderABIEditor(p);
  $("p-pattern").value = p.namePattern || "";
  $("p-win-exe").value = p.winExeName || "";
  $("p-win-bundle").value = p.winBundleName || "";
  $("p-keystore").value = p.keystorePath || "";
  $("p-keyfile").value = p.keyFilePath || "";
  $("p-signing-inspect").textContent = "";
  if (p.keyFilePath) inspectKeyfileInto(p.keyFilePath, $("p-signing-inspect"));
  $("p-alias").value = p.keyAlias || "";
  $("p-signer").value = p.expectedSigner || "";
  $("p-publish").value = p.publishRepo || "";
  fillAlsoBuildOptions(p.id, p.alsoBuildId || "");
  $("p-tag").value = p.tagPattern || "";
  $("p-autopublish").checked = !!p.autoPublish;
  $("p-autoinstall").checked = !!p.autoInstall;
  $("p-tvaddress").value = p.tvAddress || "";
  $("p-watchpaused").checked = !!p.watchPaused;
  $("p-message").textContent = "";
}

$("p-new").addEventListener("click", clearEditor);

// Duplicate (v0.6.0): copies the SAVED profile into the editor
// under a fresh identity — the starting point for a variant
// project (a second flavor, a different publish target).
$("p-duplicate").addEventListener("click", () => {
  const p = profileById($("p-id").value);
  if (!p) {
    $("p-message").textContent = "Open a saved project first, then duplicate it.";
    $("p-message").className = "message error";
    return;
  }
  editProfile(p.id);
  $("p-id").value = "";
  $("p-name").value = (p.name || "Project") + " copy";
  $("p-message").textContent = "Copy of " + p.name + " — adjust anything, then Save profile.";
  $("p-message").className = "message ok";
});

// storeDroppedKeyFile uploads a dropped key file through the same
// endpoint the wizard uses and returns the stored path. Browsers
// never reveal a dropped file's real path, so the app keeps its
// own copy in its data folder and the profile points at that.
async function storeDroppedKeyFile(file) {
  const res = await fetch("/api/keys/upload?name=" + encodeURIComponent(file.name), {
    method: "POST", body: file,
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || "Key upload failed");
  return data;
}

// Every file field in the app accepts drag-and-drop, not just
// Browse (owner's rule, v0.3.6). v0.3.7 widens the target after
// the owner's live report: the WHOLE Signing box is the drop
// zone, not the thin field row — a drop anywhere in it routes
// each file by kind (.jks/.keystore → keystore, .properties →
// keyfile), both files can arrive in one drop, and the verdict
// shows inside the box instead of at the far end of the form.
// Files of any other kind are refused by name.
async function acceptProfileKeyDrop(dt) {
  const files = [...(dt.files || [])];
  if (!files.length) return;
  const status = $("p-signing-status");
  const notes = [];
  for (const file of files) {
    const lower = file.name.toLowerCase();
    const kind = lower.endsWith(".properties") ? "keyfile"
      : (lower.endsWith(".jks") || lower.endsWith(".keystore")) ? "keystore" : "";
    if (!kind) {
      notes.push("✗ " + file.name + " is not a keystore (.jks / .keystore) or a keyfile (.properties) — not used.");
      continue;
    }
    try {
      const data = await storeDroppedKeyFile(file);
      $(kind === "keyfile" ? "p-keyfile" : "p-keystore").value = data.path;
      if (kind === "keyfile") inspectKeyfileInto(data.path, $("p-signing-inspect"));
      notes.push("✓ " + data.name + " set as the " + kind + " (stored on this PC).");
    } catch (err) {
      notes.push("✗ " + file.name + ": " + err.message);
    }
  }
  if (notes.length) {
    status.textContent = notes.join(" ") + " Save profile to keep it.";
    status.className = "hint good";
  }
}
wireDropzone($("p-signing"), acceptProfileKeyDrop);
$("p-keyfile").addEventListener("change", () => {
  const v = $("p-keyfile").value.trim();
  if (v) inspectKeyfileInto(v, $("p-signing-inspect"));
});

// The profile editor's own ZIP intake: the same staged-source
// upload as Step 1's drop zone, but the result fills this form
// instead of the wizard — the profile points at the unpacked
// staged folder, and Save keeps it. The button accepts dropped
// zips too.
async function useProfileZip(file) {
  const status = $("p-zip-status");
  status.className = "hint";
  try {
    const info = await uploadZipFile(file, status);
    $("p-mode").value = "local";
    syncModeFields();
    $("p-local").value = info.folder || "";
    if (["flutter", "gradle", "go", "flutter-win"].includes(info.type)) $("p-type").value = info.type;
    if (!$("p-name").value.trim() && info.name) $("p-name").value = info.name;
    status.className = "hint good";
    status.textContent = "✓ " + (info.name || "Project") + (info.versionName ? " " + info.versionName : "") +
      " unpacked to " + (info.folder || "the staged sources folder") + ". Save profile to keep it.";
  } catch (err) {
    status.className = "hint bad";
    status.textContent = err.message;
  }
}
$("p-pick-zip").addEventListener("click", () => $("p-source-zip-input").click());
wireDropzone($("p-mode-local"), async (dt) => {
  const file = [...(dt.files || [])].find((f) => f.name.toLowerCase().endsWith(".zip"));
  if (file) useProfileZip(file);
});
$("p-source-zip-input").addEventListener("change", async (e) => {
  const file = e.target.files[0];
  e.target.value = "";
  if (file) useProfileZip(file);
});
$("p-delete").addEventListener("click", async () => {
  const id = $("p-id").value;
  if (!id) return;
  if (!confirm("Delete this profile? Source and output folders are not touched.")) return;
  await api("/api/profiles/" + encodeURIComponent(id), { method: "DELETE" });
  clearEditor();
  await loadProfiles();
});

$("p-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const defines = {};
  for (const line of $("p-defines").value.split("\n")) {
    const t = line.trim();
    const i = t.indexOf("=");
    if (t && i > 0) defines[t.slice(0, i).trim()] = t.slice(i + 1).trim();
  }
  const abis = [];
  const offsets = {};
  document.querySelectorAll("#p-abis [data-abi]").forEach((box) => { if (box.checked) abis.push(box.dataset.abi); });
  document.querySelectorAll("#p-abis [data-offset]").forEach((input) => {
    if (input.value !== "") offsets[input.dataset.offset] = parseInt(input.value, 10) || 0;
  });
  const p = {
    id: $("p-id").value,
    name: $("p-name").value.trim(),
    sourceMode: $("p-mode").value,
    projectType: $("p-type").value,
    repoUrl: $("p-repo").value.trim(),
    defaultBranch: $("p-branch").value.trim(),
    workFolder: $("p-work").value.trim(),
    localFolder: $("p-local").value.trim(),
    outputFolder: $("p-output").value.trim(),
    deliverFolderId: $("p-deliver").value,
    expectedFlutter: $("p-flutter").value.trim(),
    codegenCommand: $("p-codegen").value.trim(),
    testCommand: $("p-tests").value.trim(),
    dartDefines: defines,
    abis, versionOffsets: offsets,
    namePattern: $("p-pattern").value.trim(),
    winExeName: $("p-win-exe").value.trim(),
    winBundleName: $("p-win-bundle").value.trim(),
    keystorePath: $("p-keystore").value.trim(),
    keyFilePath: $("p-keyfile").value.trim(),
    keyAlias: $("p-alias").value.trim(),
    expectedSigner: $("p-signer").value.trim(),
    publishRepo: $("p-publish").value.trim(),
    alsoBuildId: $("p-also-build").value,
    tagPattern: $("p-tag").value.trim(),
    autoPublish: $("p-autopublish").checked,
    autoInstall: $("p-autoinstall").checked,
    tvAddress: $("p-tvaddress").value.trim(),
    watchPaused: $("p-watchpaused").checked,
  };
  try {
    const saved = await apiPost("/api/profiles", p);
    $("p-message").textContent = "Saved.";
    $("p-message").className = "message ok";
    await loadProfiles();
    editProfile(saved.id);
  } catch (err) {
    $("p-message").textContent = err.message;
    $("p-message").className = "message error";
  }
});

// Browse buttons (native pickers in the Windows build). While a
// dialog is open the button says so and cannot be clicked again —
// a picker that opens behind other windows must never stack.
document.querySelectorAll("[data-pick]").forEach((btn) => {
  btn.addEventListener("click", async () => {
    if (btn.disabled) return;
    const kind = btn.dataset.pick;
    const target = $(btn.dataset.target);
    const qs = kind === "folder" ? "kind=folder"
      : "kind=file&label=" + encodeURIComponent(btn.dataset.label || "File") + "&exts=" + encodeURIComponent(btn.dataset.exts || "");
    const label = btn.textContent;
    btn.disabled = true;
    btn.textContent = "Dialog open…";
    try {
      const data = await api("/api/pick?" + qs);
      if (data.path) target.value = data.path;
    } catch (err) { alert(err.message); }
    finally { btn.disabled = false; btn.textContent = label; }
  });
});

// Open buttons beside folder fields: open the typed path in the
// platform's file browser.
document.querySelectorAll("[data-openpath]").forEach((btn) => {
  btn.addEventListener("click", async () => {
    const path = $(btn.dataset.openpath).value.trim();
    if (!path) { alert("Type or browse to a folder first."); return; }
    try { await apiPost("/api/open-folder", { path }); }
    catch (err) { alert(err.message); }
  });
});

// ---------- Boot ----------
(async function boot() {
  wireDropzone($("drop-source"), onSourceDrop);
  wireKeySlot("drop-keystore", "keystore-file-input", "keystore", "drop-keystore-status");
  wireKeySlot("drop-keyfile", "keyfile-file-input", "keyfile", "drop-keyfile-status");
  const s2After = () => { refreshS2Signing(); refreshReadyLine(); };
  wireKeySlot("s2-drop-keystore", "s2-keystore-file-input", "keystore", "s2-drop-keystore-status", s2After);
  wireKeySlot("s2-drop-keyfile", "s2-keyfile-file-input", "keyfile", "s2-drop-keyfile-status", s2After);

  // --- Generate a keystore (v0.9.7) -------------------------------------
  // One dialog, two doors: Step 2's signing box and the Profiles
  // editor's signing fieldset. On success the paths land wherever
  // the dialog was opened from, exactly as a dropped pair would.
  let gkSource = "wiz";
  let gkResult = null;
  let gkDirTouched = false;
  async function gkPrefillDir() {
    try {
      const d = await api("/api/keys/default-dir?name=" + encodeURIComponent($("gk-name").value.trim() || "release"));
      if (!gkDirTouched && d && d.dir) $("gk-dir").value = d.dir;
    } catch (e) { /* blank field = managed default */ }
  }
  const gkShow = (id, on) => { $(id).hidden = !on; };
  function openKeygen(source) {
    gkSource = source;
    gkResult = null;
    gkShow("gk-form", true);
    gkShow("gk-result", false);
    $("gk-status").textContent = "";
    const name = source === "profile" ? $("p-name").value : $("s2-name").value;
    if (name) $("gk-name").value = name;
    gkDirTouched = false;
    $("gk-dir").value = "";
    gkPrefillDir();
    $("gk-overlay").hidden = false;
  }
  function closeKeygen() { $("gk-overlay").hidden = true; }
  $("s2-gen-keystore").addEventListener("click", () => openKeygen("wiz"));
  $("p-gen-keystore").addEventListener("click", () => openKeygen("profile"));
  $("gk-cancel").addEventListener("click", closeKeygen);
  $("gk-overlay").addEventListener("click", (e) => { if (e.target === $("gk-overlay")) closeKeygen(); });
  // Strong-password generators beside both password fields.
  // 20 characters from an alphabet with the look-alikes removed
  // (no 0/O, 1/l/I), drawn with rejection sampling so every
  // character is equally likely. A generated password is shown
  // in plain text — one he can't read back is one he can't keep.
  const GK_ALPHABET = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKMNPQRSTUVWXYZ23456789";
  function strongPassword() {
    const rand = new Uint8Array(20);
    if (window.crypto && window.crypto.getRandomValues) {
      let filled = 0;
      while (filled < 20) {
        const batch = new Uint8Array(24);
        window.crypto.getRandomValues(batch);
        for (const b of batch) {
          if (b < 224 && filled < 20) { rand[filled] = b; filled++; }
        }
      }
    } else {
      for (let i = 0; i < 20; i++) rand[i] = Math.floor(Math.random() * 224);
    }
    return Array.from(rand, (b) => GK_ALPHABET[b % GK_ALPHABET.length]).join("");
  }
  const genInto = (id) => { const el = $(id); el.value = strongPassword(); el.type = "text"; };
  $("gk-gen-storepass").addEventListener("click", () => genInto("gk-storepass"));
  $("gk-gen-keypass").addEventListener("click", () => genInto("gk-keypass"));
  $("gk-same").addEventListener("change", () => {
    $("gk-keypw-wrap").style.display = $("gk-same").checked ? "none" : "";
  });
  $("gk-keypw-wrap").style.display = "none";
  $("gk-go").addEventListener("click", async () => {
    const body = {
      name: $("gk-name").value,
      destDir: $("gk-dir").value.trim(),
      alias: $("gk-alias").value,
      certName: $("gk-cn").value,
      validityYears: parseInt($("gk-years").value, 10) || 0,
      storePassword: $("gk-storepass").value,
      keyPassword: $("gk-same").checked ? "" : $("gk-keypass").value,
    };
    $("gk-go").disabled = true;
    $("gk-status").textContent = "Generating…";
    try {
      const r = await apiPost("/api/keys/generate", body);
      gkResult = r;
      $("gk-fingerprint").textContent = r.sha256;
      $("gk-paths").textContent = "Keystore: " + r.keystorePath + " · Keyfile: " + r.keyfilePath;
      $("gk-applied").textContent = await applyKeygenResult(r);
      gkShow("gk-form", false);
      gkShow("gk-result", true);
    } catch (e) {
      $("gk-status").textContent = e.message;
    } finally {
      $("gk-go").disabled = false;
    }
  });
  // v0.9.10: generation applies the pair IMMEDIATELY — into the
  // surface that asked, and (wizard door with a saved profile
  // loaded) into that profile on the server too. No extra click,
  // no hunting for the files afterwards.
  async function applyKeygenResult(r) {
    if (!r) return "";
    if (gkSource === "wiz") {
      wiz.keystore = { path: r.keystorePath, name: r.keystoreName };
      wiz.keyfile = { path: r.keyfilePath, name: r.keyfileName };
      $("s2-drop-keystore-status").innerHTML = `<span class="good">✓ ${esc(r.keystoreName)}</span>`;
      $("s2-drop-keyfile-status").innerHTML = `<span class="good">✓ ${esc(r.keyfileName)}</span>`;
      if (!$("s2-signer").value) $("s2-signer").value = r.sha256;
      s2After();
      if (wiz.profileId) {
        try {
          const profiles = await api("/api/profiles");
          const p = (profiles || []).find((x) => x.id === wiz.profileId);
          if (p) {
            p.keystorePath = r.keystorePath;
            p.keyFilePath = r.keyfilePath;
            p.keyAlias = r.alias;
            if (!p.expectedSigner) p.expectedSigner = r.sha256;
            await apiPost("/api/profiles", p);
            return "Filled into this setup and saved to the “" + p.name + "” profile.";
          }
        } catch (e) { /* the setup fill above already happened */ }
      }
      return "Filled into this setup.";
    }
    $("p-keystore").value = r.keystorePath;
    $("p-keyfile").value = r.keyfilePath;
    $("p-alias").value = r.alias;
    if (!$("p-signer").value) $("p-signer").value = r.sha256;
    $("p-signing-status").textContent = "Generated " + r.keystoreName + " and its keyfile on this PC — press Save profile to keep them on this profile.";
    return "Filled into the profile editor.";
  }
  $("gk-done").addEventListener("click", closeKeygen);
  $("gk-dir").addEventListener("input", () => { gkDirTouched = true; });
  $("gk-name").addEventListener("input", () => { if (!gkDirTouched) gkPrefillDir(); });
  $("gk-dir-browse").addEventListener("click", async () => {
    try {
      const data = await api("/api/pick?kind=folder");
      if (data && data.path) { $("gk-dir").value = data.path; gkDirTouched = true; }
    } catch (e) { $("gk-status").textContent = e.message; }
  });
  renderABIEditor(null);
  syncModeFields();
  try { defaults = await api("/api/defaults"); } catch { /* prefills just stay blank */ }
  await loadProfiles();
  await loadSettings();
  await loadTokenStatus();
  loadSetupChecklist();
  loadUpdateStatus(false);
  refreshNotifyButton();
  loadWatches(); // nav badge for parked watch entries
  loadSideWatches(); // sidebar profile dots + card watch lines
  await loadHistory();
  loadCaches();
  loadSources();
  pollBuildOnce();
  if (lastBuildStatus === "running") {
    showScreen(3);
    startBuildPolling();
  }
  startGlobalBuildWatch();
})();
