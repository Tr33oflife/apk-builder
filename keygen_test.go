package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestValidateKeygen: defaults land, keytool's own refusals are
// caught first in plainer words.
func TestValidateKeygen(t *testing.T) {
	r, err := validateKeygen(keygenRequest{StorePassword: "secret1"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "release" || r.Alias != "release" || r.ValidityYears != 27 || r.CertName != "Android" {
		t.Errorf("defaults wrong: %+v", r)
	}
	if r.KeyPassword != "secret1" {
		t.Errorf("empty key password should fall back to the store password, got %q", r.KeyPassword)
	}
	if _, err := validateKeygen(keygenRequest{StorePassword: "short"}); err == nil {
		t.Error("a 5-char store password must be refused")
	}
	if _, err := validateKeygen(keygenRequest{StorePassword: "secret1", Alias: "my key"}); err == nil {
		t.Error("an alias with a space must be refused")
	}
	if _, err := validateKeygen(keygenRequest{StorePassword: "secret1", ValidityYears: 101}); err == nil {
		t.Error("validity over 100 years must be refused")
	}
}

// TestGenerateKeystoreReal runs the real keytool (when a JDK is
// on this machine) and checks the pair it leaves behind: the
// keystore exists, the keyfile parses and points at it, and
// the fingerprint is a 64-char hex string.
func TestGenerateKeystoreReal(t *testing.T) {
	tools := resolveTools(Settings{})
	if keytoolPath(tools) == "" {
		t.Skip("no keytool on this machine")
	}
	t.Setenv("APKBUILDER_DATA_DIR", t.TempDir())
	req, err := validateKeygen(keygenRequest{
		Name: "My App", Alias: "release",
		StorePassword: "secret1", KeyPassword: "secret2",
		ValidityYears: 30, CertName: "My App",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := generateKeystore(context.Background(), tools, req)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if _, err := os.Stat(res.KeystorePath); err != nil {
		t.Fatalf("keystore missing: %v", err)
	}
	if filepath.Base(res.KeystorePath) != "My-App.jks" && filepath.Base(res.KeystorePath) != "my-app.jks" && !strings.HasSuffix(res.KeystorePath, ".jks") {
		t.Errorf("unexpected keystore name %q", res.KeystorePath)
	}
	kf, err := LoadKeyFile(res.KeyfilePath)
	if err != nil {
		t.Fatalf("keyfile unreadable: %v", err)
	}
	if kf.KeyAlias != "release" || kf.StorePassword != "secret1" || kf.KeyPassword != "secret2" {
		t.Errorf("keyfile contents wrong: %+v", kf)
	}
	if kf.StoreFile != filepath.Base(res.KeystorePath) {
		t.Errorf("keyfile storeFile = %q, want %q", kf.StoreFile, filepath.Base(res.KeystorePath))
	}
	if len(res.SHA256) != 64 {
		t.Errorf("fingerprint = %q (len %d), want 64 hex chars", res.SHA256, len(res.SHA256))
	}
	// And the keystore really opens with those passwords.
	out, err := runCapture(context.Background(), nil, keytoolPath(tools),
		"-list", "-keystore", res.KeystorePath, "-alias", "release", "-storepass", "secret1")
	if err != nil || !strings.Contains(out, "release") {
		t.Errorf("reopen check failed: %v / %q", err, out)
	}
}

// TestGenerateKeystoreDestDir (v0.9.10) runs the same real
// keytool flow with an explicit destination folder: the pair
// lands there directly, a second run into the same folder is
// refused (never overwrites), and a relative destination is
// rejected up front.
func TestGenerateKeystoreDestDir(t *testing.T) {
	jdk := os.Getenv("JAVA_HOME")
	if jdk == "" {
		t.Skip("JAVA_HOME unset")
	}
	kt := filepath.Join(jdk, "bin", exeName("keytool"))
	if !fileExists(kt) {
		t.Skip("no keytool in JAVA_HOME")
	}
	dest := filepath.Join(t.TempDir(), "chosen", "keys")
	req := keygenRequest{
		Name: "DestDemo", Alias: "release", StorePassword: "secret1",
		KeyPassword: "secret1", ValidityYears: 27, CertName: "Android",
		DestDir: dest,
	}
	res, err := generateKeystore(context.Background(), Tools{JavaHome: jdk}, req)
	if err != nil {
		t.Fatalf("generate into chosen folder: %v", err)
	}
	if filepath.Dir(res.KeystorePath) != dest {
		t.Errorf("keystore landed in %q, want the chosen folder %q", filepath.Dir(res.KeystorePath), dest)
	}
	if !fileExists(res.KeystorePath) || !fileExists(res.KeyfilePath) {
		t.Errorf("pair missing from the chosen folder")
	}
	if _, err := generateKeystore(context.Background(), Tools{JavaHome: jdk}, req); err == nil {
		t.Errorf("second generation into the same folder must be refused")
	}
	req.DestDir = "relative/folder"
	if _, err := generateKeystore(context.Background(), Tools{JavaHome: jdk}, req); err == nil {
		t.Errorf("a relative destination must be rejected")
	}
}
