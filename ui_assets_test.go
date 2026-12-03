package main

// Static guards for the embedded UI. The v0.1.2 incident: a refactor
// deleted a helper's definition while keeping its call sites — the
// page loaded, every source interaction threw, and node --check
// could not see it (runtime name resolution, not syntax). These
// checks read the real embedded assets and fail loudly instead.

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// criticalJSFunctions must all be DEFINED in app.js; every one is
// called from the wizard's interaction paths.
var criticalJSFunctions = []string{
	"setSourceStatus", "acceptSourceInfo", "onSourceDrop",
	"uploadZipFile", "uploadFolderFiles", "uploadKeyFile",
	"refreshNext", "goStep2", "startToolInstall",
	"loadProfiles", "loadHistory", "renderSteps", "pollBuildOnce",
	"refreshEndPublish", "publishCurrentRecord", "loadUpdateStatus", "renderUpdateStatus", "applyUpdate",
	"renderQueue", "loadS2Version", "updateDiskLine", "refreshNotifyButton",
	"loadWatches", "renderWatches", "renderLedger", // v0.7.0
}

func TestUIFunctionsDefined(t *testing.T) {
	js, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	defined := map[string]bool{}
	for _, m := range regexp.MustCompile(`function\s+([A-Za-z_$][\w$]*)`).FindAllStringSubmatch(string(js), -1) {
		defined[m[1]] = true
	}
	for _, m := range regexp.MustCompile(`(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=`).FindAllStringSubmatch(string(js), -1) {
		defined[m[1]] = true
	}
	for _, name := range criticalJSFunctions {
		if !defined[name] {
			t.Errorf("app.js calls %s but never defines it", name)
		}
	}
}

// TestUIElementIDsExist asserts every $("id") the JS looks up exists
// in index.html — a missing element kills listeners at load time.
func TestUIElementIDsExist(t *testing.T) {
	js, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, m := range regexp.MustCompile(`\$\("([\w-]+)"\)`).FindAllStringSubmatch(string(js), -1) {
		ids[m[1]] = true
	}
	for id := range ids {
		if !strings.Contains(string(html), `id="`+id+`"`) {
			t.Errorf("app.js looks up #%s but index.html has no such element", id)
		}
	}
}

// TestUIScreensAreSiblings guards the v0.3.0 redesign's room
// structure. CSS hides inactive .screen elements, so a screen
// accidentally nested inside another screen can never appear even
// when it has the active class — exactly the blank Profiles,
// Clean up and Settings failure reported on v0.3.0's first live
// run. Every screen section must be a top-level sibling.
func TestUIScreensAreSiblings(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlBytes)
	tagRe := regexp.MustCompile(`</?section\b[^>]*>`)
	depth := 0
	opens := 0
	for _, loc := range tagRe.FindAllStringIndex(html, -1) {
		tag := html[loc[0]:loc[1]]
		if strings.HasPrefix(tag, "</") {
			depth--
			if depth < 0 {
				t.Fatalf("section close without a matching open at byte %d", loc[0])
			}
			continue
		}
		if depth != 0 {
			t.Errorf("nested screen section %s at byte %d — screens must be siblings or inactive ancestors hide them", tag, loc[0])
		}
		opens++
		depth++
	}
	if depth != 0 {
		t.Errorf("unbalanced section tags: final depth %d", depth)
	}
	for _, id := range []string{"screen-1", "screen-history", "screen-profiles", "screen-cleanup", "screen-watches", "screen-processes", "screen-settings", "screen-2", "screen-3"} {
		if !strings.Contains(html, `id="`+id+`"`) {
			t.Errorf("missing UI screen #%s", id)
		}
	}
	if opens != 9 {
		t.Errorf("found %d section elements, want the nine UI screens", opens)
	}
}

// TestProjectCardsCanDeleteProfiles pins the Step 1 project-card
// delete control to the existing profile DELETE endpoint and its
// files-untouched confirmation.
func TestProjectCardsCanDeleteProfiles(t *testing.T) {
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(jsBytes)
	for _, want := range []string{
		`del.className = "project-delete"`,
		`Delete the project`,
		`source, output and staged files are not touched`,
		`api("/api/profiles/" + encodeURIComponent(p.id), { method: "DELETE" })`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("project-card deletion wiring missing %q", want)
		}
	}
}

// TestProfileEditorZipChoice pins the Profiles editor's ZIP
// source intake (v0.3.2): before it, the editor's local-source
// field offered only a folder picker, while ZIP intake existed
// solely on Step 1 — the owner's "why can I not choose a project
// source zip?" report.
func TestProfileEditorZipChoice(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, js := string(htmlBytes), string(jsBytes)
	for _, want := range []string{`id="p-pick-zip"`, `id="p-source-zip-input" accept=".zip"`} {
		if !strings.Contains(html, want) {
			t.Errorf("profile editor markup missing %q", want)
		}
	}
	for _, want := range []string{
		`$("p-pick-zip").addEventListener("click", () => $("p-source-zip-input").click())`,
		`uploadZipFile(file, status)`,
		`$("p-local").value = info.folder || ""`,
		`if (["flutter", "gradle", "go", "flutter-win"].includes(info.type)) $("p-type").value = info.type`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("profile editor ZIP wiring missing %q", want)
		}
	}
}

// TestProjectSelectionKeepsNextEnabled pins the Step 1 Next
// button's state: selecting a project card must refresh it, or
// going Back from Step 2 leaves Next disabled over a live
// selection — a dead button, as reported on v0.3.1.
func TestProjectSelectionKeepsNextEnabled(t *testing.T) {
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(jsBytes)
	if !strings.Contains(js, "refreshNext();\n      goStep2();") {
		t.Error("project-card selection does not refresh the Next button before going to Step 2")
	}
	if !strings.Contains(js, `$("back-to-1").addEventListener("click", () => { refreshNext(); showScreen(1); });`) {
		t.Error("Back to Step 1 does not refresh the Next button state")
	}
}

// TestGoStep2DropMatchUsesLoadedProfiles pins the dropped-source
// profile match in goStep2 (v0.3.4): it read an undefined `state`
// variable, so clicking Next → with a dropped source threw a
// ReferenceError and the wizard stayed on Step 1 — the owner's
// "adding source, adding keyfiles, clicking next — next is still
// broken" report, reproduced in a DOM harness before the fix.
// The loaded list is the top-level `profiles` array.
func TestGoStep2DropMatchUsesLoadedProfiles(t *testing.T) {
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(jsBytes)
	if strings.Contains(js, "state.profiles") {
		t.Error("app.js references undefined state.profiles (goStep2 crashes for dropped sources)")
	}
	if !strings.Contains(js, "const match = profiles.find((pr) =>") {
		t.Error("goStep2 dropped-source match does not read the loaded profiles array")
	}
}

// TestReadyLineIgnoresStaleSigningCheck pins the Step 2 ready
// line's signing rule (v0.3.4): when the wizard holds signing
// files picked this session, the health verdict about the SAVED
// profile's keystore is stale (Build saves the picked files
// first) and must not be shown — it contradicted the signing
// summary on the owner's seeded-TavV screenshot.
func TestReadyLineIgnoresStaleSigningCheck(t *testing.T) {
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(jsBytes)
	if !strings.Contains(js, `const signingPicked = !!(wiz.keyfile || wiz.keystore);`) {
		t.Error("refreshReadyLine does not detect wizard-picked signing files")
	}
	if !strings.Contains(js, `!(signingPicked && c.id === "keystore")`) {
		t.Error("refreshReadyLine does not filter the stale saved-profile keystore check")
	}
}

// TestFileFieldsAcceptDragAndDrop pins the owner's rule:
// every file field accepts drag-and-drop, not just Browse.
// v0.3.7 shape (after his live "wheres my drag and drop?" — the
// thin field row was too small a target, missed drops fell to
// the browser, and the verdict sat at the end of the form): the
// whole Signing box routes drops by kind, the whole local-source
// area takes zips, feedback renders inside the Signing box, and
// window-level guards keep any missed drop from navigating the
// page away from the app.
func TestFileFieldsAcceptDragAndDrop(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, js := string(htmlBytes), string(jsBytes)
	for _, want := range []string{`id="p-signing"`, `id="p-signing-status"`, `id="p-mode-local"`} {
		if !strings.Contains(html, want) {
			t.Errorf("drop-target markup missing %q", want)
		}
	}
	for _, want := range []string{
		`window.addEventListener("drop", (e) => e.preventDefault());`,
		`wireDropzone($("p-signing"), acceptProfileKeyDrop);`,
		`async function acceptProfileKeyDrop(dt)`,
		`storeDroppedKeyFile(file)`,
		`wireDropzone($("p-mode-local")`,
		`if (file) useProfileZip(file);`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("drag-and-drop file wiring missing %q", want)
		}
	}
}

// TestBuildScreenEndPublishButton pins the v0.3.9 publish button
// at the END of the build screen: always present in the markup
// (after the result card's own button in document order), with a
// state line beside it, one shared publish flow behind both
// buttons, and showResult keeping its state in sync.
func TestBuildScreenEndPublishButton(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, js := string(htmlBytes), string(jsBytes)
	if !strings.Contains(html, `id="b-publish"`) || !strings.Contains(html, `id="b-publish-msg"`) {
		t.Fatal("build screen is missing the end-of-screen publish button or its state line")
	}
	if strings.Index(html, `id="b-publish"`) < strings.Index(html, `id="result-publish"`) {
		t.Error("b-publish must sit at the end of the build screen, after the result card")
	}
	for _, want := range []string{
		"function refreshEndPublish(",
		"function publishCurrentRecord(",
		`$("b-publish").addEventListener("click", publishCurrentRecord)`,
		`$("result-publish").addEventListener("click", publishCurrentRecord)`,
		"refreshEndPublish();",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("end-of-screen publish wiring missing %q", want)
		}
	}
}

// TestUserFriendlyPack pins the v0.4.0 user-friendly pack: the
// setup checklist and Next-reason on the home screen, the
// different-source rebuild button, beginner mode wiring,
// glossary hints, advanced-field marks, and the JS helpers
// (failure explainer, checklist loader, keyfile inspector,
// rebuild state) plus the backend route it needs.
func TestUserFriendlyPack(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	cssBytes, err := os.ReadFile("ui/style.css")
	if err != nil {
		t.Fatal(err)
	}
	mainBytes, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	html, js, css, main := string(htmlBytes), string(jsBytes), string(cssBytes), string(mainBytes)
	for _, id := range []string{"setup-checklist", "next-reason", "result-newsource", "s-beginner", "s2-signing-inspect", "p-signing-inspect"} {
		if !strings.Contains(html, `id="`+id+`"`) {
			t.Errorf("user-friendly pack markup missing #%s", id)
		}
	}
	if n := strings.Count(html, `class="qhelp"`); n < 6 {
		t.Errorf("glossary ? hints = %d, want at least 6", n)
	}
	if n := strings.Count(html, "advanced-opt"); n < 6 {
		t.Errorf("advanced-opt marks = %d, want at least 6", n)
	}
	if !strings.Contains(css, "body.beginner .advanced-opt") {
		t.Error("style.css lost the beginner-mode hiding rule")
	}
	for _, want := range []string{
		"const FAILURE_GUIDES", "function explainFailure(", "function explainFailureHTML(",
		"function loadSetupChecklist(", "function inspectKeyfileInto(",
		"rebuildOf", `$("result-newsource").addEventListener("click"`,
		"beginnerMode: $(\"s-beginner\").checked",
		`apiPost("/api/keys/inspect"`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("user-friendly pack JS missing %q", want)
		}
	}
	if !strings.Contains(main, "POST /api/keys/inspect") {
		t.Error("main.go does not route /api/keys/inspect")
	}
}

// TestSelfUpdateWiring pins the v0.5.0 updater UI: banner,
// Settings card, status loader and apply flow.
func TestSelfUpdateWiring(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, js := string(htmlBytes), string(jsBytes)
	for _, id := range []string{"update-banner", "update-banner-text", "update-banner-apply", "upd-status", "upd-check", "upd-apply", "upd-msg"} {
		if !strings.Contains(html, `id="`+id+`"`) {
			t.Errorf("updater markup missing #%s", id)
		}
	}
	for _, want := range []string{
		"function loadUpdateStatus(", "function renderUpdateStatus(", "function applyUpdate(",
		`api("/api/update/check"`, `apiPost("/api/update/apply"`,
		`$("upd-check").addEventListener("click"`, `$("update-banner-apply").addEventListener("click", applyUpdate)`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("updater JS missing %q", want)
		}
	}
}

// TestPickTargetsExist extends the wiring audit: every data-pick /
// data-openpath button in the markup must point at an input that
// exists, and every static button id must be referenced by the
// script (a button nothing references is a dead button).
func TestPickTargetsExist(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	html, js := string(htmlBytes), string(jsBytes)
	targetRe := regexp.MustCompile(`data-(?:pick|openpath)[^>]*data-target="([^"]+)"|data-openpath="([^"]+)"`)
	for _, m := range targetRe.FindAllStringSubmatch(html, -1) {
		id := m[1]
		if id == "" {
			id = m[2]
		}
		if !strings.Contains(html, `id="`+id+`"`) {
			t.Errorf("pick/open target %q has no matching input in index.html", id)
		}
	}
	btnRe := regexp.MustCompile(`<button[^>]*\bid="([^"]+)"`)
	for _, m := range btnRe.FindAllStringSubmatch(html, -1) {
		if !strings.Contains(js, `"`+m[1]+`"`) {
			t.Errorf("button #%s exists in index.html but app.js never references it — dead button", m[1])
		}
	}
	if !strings.Contains(js, `querySelectorAll("[data-pick]")`) {
		t.Error("app.js lost the data-pick wiring")
	}
	if !strings.Contains(js, `querySelectorAll("[data-openpath]")`) {
		t.Error("app.js lost the data-openpath wiring")
	}
}

// TestKeygenDialogPrecedesScript (v0.9.9): the keystore dialog
// markup must sit BEFORE the app.js script tag. The script's
// boot pass wires controls synchronously the moment it loads —
// before the parser reaches anything after the tag — so a
// dialog placed after it has no buttons at all (the v0.9.7
// dead-dialog bug, reproduced from the shipped bytes).
func TestKeygenDialogPrecedesScript(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlBytes)
	dlg := strings.Index(html, `id="gk-overlay"`)
	scr := strings.Index(html, `<script src="app.js">`)
	if dlg < 0 || scr < 0 {
		t.Fatalf("dialog or script tag missing (dialog %d, script %d)", dlg, scr)
	}
	if dlg > scr {
		t.Errorf("keygen dialog markup sits AFTER the app.js script tag — its buttons will never be wired")
	}
}

// TestDisconnectButtonWired (v0.9.42): the Disconnect
// GitHub button must exist in the page and its handler
// must call DELETE /api/token. The endpoint existed for
// months with no control reaching it; this guard keeps
// the door from disappearing again.
func TestDisconnectButtonWired(t *testing.T) {
	htmlBytes, err := os.ReadFile("ui/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(htmlBytes), `id="gh-disconnect"`) {
		t.Errorf("index.html has no gh-disconnect button")
	}
	jsBytes, err := os.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(jsBytes)
	if !strings.Contains(js, `$("gh-disconnect").addEventListener`) {
		t.Errorf("app.js never wires the gh-disconnect button")
	}
	if !strings.Contains(js, `api("/api/token", { method: "DELETE" })`) {
		t.Errorf("the disconnect handler does not call DELETE /api/token")
	}
	if !strings.Contains(js, `$("gh-disconnect").hidden = !has`) {
		t.Errorf("loadTokenStatus does not toggle the disconnect button with the token state")
	}
}
