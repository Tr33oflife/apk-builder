package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// keygen.go — generate a signing keystore on this PC (v0.9.7).
//
// For an app that doesn't have one yet: keytool (which ships
// with the JDK the app already locates for its health checks)
// creates the keystore in the app's managed keys folder — the
// same place dropped keystores live — and a matching
// key.properties is written beside it, so the profile can
// point at the pair and every later build just works. The
// new certificate's SHA-256 fingerprint is returned so the UI
// can show it and offer it as the expected signer.
//
// Passwords travel in the request body over the app's own
// loopback interface, exactly like the token paste and the
// per-build password prompts; they are never logged.

type keygenRequest struct {
	Name          string `json:"name"`
	DestDir       string `json:"destDir"` // folder the pair lands in; blank = the managed keys folder
	Alias         string `json:"alias"`
	StorePassword string `json:"storePassword"`
	KeyPassword   string `json:"keyPassword"`
	ValidityYears int    `json:"validityYears"`
	CertName      string `json:"certName"`
}

type keygenResult struct {
	KeystorePath string `json:"keystorePath"`
	KeystoreName string `json:"keystoreName"`
	KeyfilePath  string `json:"keyfilePath"`
	KeyfileName  string `json:"keyfileName"`
	Alias        string `json:"alias"`
	SHA256       string `json:"sha256"`
}

// validateKeygen applies the defaults and refuses what keytool
// would refuse anyway, in plainer words. It returns the
// cleaned request.
func validateKeygen(req keygenRequest) (keygenRequest, error) {
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		req.Name = "release"
	}
	if sanitizeName(req.Name) == "" {
		return req, fmt.Errorf("Give the keystore a name with at least one letter or number in it.")
	}
	req.Alias = strings.TrimSpace(req.Alias)
	if req.Alias == "" {
		req.Alias = "release"
	}
	if strings.ContainsAny(req.Alias, " \t\"'") {
		return req, fmt.Errorf("The key alias can't contain spaces or quotes.")
	}
	if len(req.StorePassword) < 6 {
		return req, fmt.Errorf("The store password needs at least 6 characters (keytool's own minimum).")
	}
	if req.KeyPassword == "" {
		req.KeyPassword = req.StorePassword
	}
	if len(req.KeyPassword) < 6 {
		return req, fmt.Errorf("The key password needs at least 6 characters (keytool's own minimum).")
	}
	if req.ValidityYears <= 0 {
		req.ValidityYears = 27
	}
	if req.ValidityYears > 100 {
		return req, fmt.Errorf("Validity can't be more than 100 years.")
	}
	req.CertName = strings.TrimSpace(req.CertName)
	if req.CertName == "" {
		req.CertName = "Android"
	}
	// A DN value can't carry these without escaping; strip them
	// rather than fail — the name is cosmetic.
	req.CertName = strings.Map(func(r rune) rune {
		if strings.ContainsRune(",\"\\<>+;=", r) {
			return -1
		}
		return r
	}, req.CertName)
	if req.CertName == "" {
		req.CertName = "Android"
	}
	return req, nil
}

// keytoolPath finds keytool beside the resolved Java home.
func keytoolPath(t Tools) string {
	if t.JavaHome != "" {
		p := filepath.Join(t.JavaHome, "bin", exeName("keytool"))
		if fileExists(p) {
			return p
		}
	}
	if p, err := lookPath("keytool"); err == nil {
		return p
	}
	return ""
}

var sha256LineRe = regexp.MustCompile(`(?i)SHA256:\s*([0-9A-F:]+)`)

// generateKeystore runs keytool to create the keystore and its
// keyfile in the request's destination folder (or a fresh
// managed subfolder). It never overwrites an existing pair.
func generateKeystore(ctx context.Context, t Tools, req keygenRequest) (*keygenResult, error) {
	keytool := keytoolPath(t)
	if keytool == "" {
		return nil, fmt.Errorf("keytool was not found — it ships with the JDK. Run the health check in Settings; it can install Java for you.")
	}
	// Destination (v0.9.10): the dialog shows the folder before
	// generating and the user can change it. A user-chosen folder
	// is used as-is and never cleared on failure — only the two
	// files written here are removed. The managed default keeps
	// its fresh subfolder, removed whole on failure.
	dir := ""
	managed := false
	if strings.TrimSpace(req.DestDir) != "" {
		dir = filepath.Clean(strings.TrimSpace(req.DestDir))
		if !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("the destination must be a full folder path")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("the destination folder could not be created: %s", firstLine(err.Error()))
		}
	} else {
		var err error
		dir, err = stagingDir("keys", req.Name)
		if err != nil {
			return nil, err
		}
		managed = true
	}
	cleanup := func() {
		if managed {
			_ = os.RemoveAll(dir)
			return
		}
		_ = os.Remove(filepath.Join(dir, sanitizeName(req.Name)+".jks"))
		_ = os.Remove(filepath.Join(dir, "key.properties"))
	}
	ksName := sanitizeName(req.Name) + ".jks"
	ksPath := filepath.Join(dir, ksName)
	if fileExists(ksPath) || fileExists(filepath.Join(dir, "key.properties")) {
		return nil, fmt.Errorf("That folder already contains %s or key.properties — generation never overwrites. Pick another folder or name.", ksName)
	}
	dname := "CN=" + req.CertName
	_, err := runCapture(ctx, nil, keytool,
		"-genkeypair", "-v",
		"-keystore", ksPath,
		"-alias", req.Alias,
		"-keyalg", "RSA", "-keysize", "2048",
		"-validity", fmt.Sprint(req.ValidityYears*365),
		"-storepass", req.StorePassword,
		"-keypass", req.KeyPassword,
		"-dname", dname)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("keytool could not create the keystore: %s", firstLine(err.Error()))
	}
	// Read the fingerprint back off the new certificate.
	out, err := runCapture(ctx, nil, keytool,
		"-list", "-v",
		"-keystore", ksPath,
		"-alias", req.Alias,
		"-storepass", req.StorePassword)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("The keystore was created but its fingerprint could not be read back: %s", firstLine(err.Error()))
	}
	m := sha256LineRe.FindStringSubmatch(out)
	if m == nil {
		cleanup()
		return nil, fmt.Errorf("The keystore was created but its fingerprint could not be read back.")
	}
	sha := strings.ToLower(strings.ReplaceAll(m[1], ":", ""))
	// The matching keyfile, in the same format the build itself
	// writes when it stages signing material (build.go).
	kfName := "key.properties"
	kfPath := filepath.Join(dir, kfName)
	content := fmt.Sprintf("storePassword=%s\nkeyPassword=%s\nkeyAlias=%s\nstoreFile=%s\n",
		req.StorePassword, req.KeyPassword, req.Alias, ksName)
	if err := os.WriteFile(kfPath, []byte(content), 0o600); err != nil {
		cleanup()
		return nil, err
	}
	return &keygenResult{
		KeystorePath: ksPath, KeystoreName: ksName,
		KeyfilePath: kfPath, KeyfileName: kfName,
		Alias: req.Alias, SHA256: sha,
	}, nil
}

// handleGenerateKeystore serves POST /api/keys/generate.
func (s *Server) handleGenerateKeystore(w http.ResponseWriter, r *http.Request) {
	var req keygenRequest
	if err := decodeBody(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "That request could not be read.")
		return
	}
	clean, err := validateKeygen(req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := generateKeystore(r.Context(), resolveTools(s.store.Settings), clean)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleKeygenDefaultDir serves GET /api/keys/default-dir?name=X
// with the folder a generation would use when the user does not
// choose one, so the dialog can show the destination before
// anything is created. The folder itself is NOT created here.
func (s *Server) handleKeygenDefaultDir(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if strings.TrimSpace(name) == "" {
		name = "release"
	}
	dir := filepath.Join(DataDir(), "keys", sanitizeName(name)+"-"+NewID())
	writeJSON(w, http.StatusOK, map[string]any{"dir": dir})
}
