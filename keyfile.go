package main

// Keyfile support (v0.1.1): a profile may point at a standard Android
// key.properties-style file, and the app reads the signing passwords,
// alias, and keystore location from it at build time instead of
// asking for typed passwords. The file belongs to the owner: the app
// only reads it, never modifies it, and its values are treated as
// secrets everywhere (memory-only use, redacted from logs).

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// KeyFile is the parsed content of a key.properties-style file.
type KeyFile struct {
	StorePassword string
	KeyPassword   string
	KeyAlias      string
	StoreFile     string // as written in the file; may be relative
}

// ParseKeyProperties parses key=value lines. Blank lines and comments
// (# or !) are skipped; unknown keys are ignored, so a project's real
// key.properties can be used as-is.
func ParseKeyProperties(content string) KeyFile {
	var kf KeyFile
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		switch key {
		case "storePassword":
			kf.StorePassword = value
		case "keyPassword":
			kf.KeyPassword = value
		case "keyAlias":
			kf.KeyAlias = value
		case "storeFile":
			kf.StoreFile = value
		}
	}
	return kf
}

// LoadKeyFile reads and parses the keyfile at path.
func LoadKeyFile(path string) (KeyFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return KeyFile{}, fmt.Errorf("reading the keyfile: %w", err)
	}
	return ParseKeyProperties(string(b)), nil
}

// SigningCreds is everything the signing step needs, resolved from
// either a keyfile or the profile + typed passwords.
type SigningCreds struct {
	StorePassword string
	KeyPassword   string
	KeyAlias      string
	KeystorePath  string // absolute path of the keystore on this PC
	FromKeyFile   bool
}

// ResolveSigning determines the signing credentials for one build.
// With a keyfile, passwords come from the file (typed passwords are
// ignored); the keystore comes from the file's storeFile (relative
// entries resolve against the keyfile's folder) or falls back to the
// profile's keystore path; the alias comes from the file or falls
// back to the profile's. Without a keyfile, the typed passwords and
// the profile's keystore/alias are used.
func ResolveSigning(profile Profile, typedStorePW, typedKeyPW string) (SigningCreds, error) {
	if strings.TrimSpace(profile.KeyFilePath) == "" {
		if typedStorePW == "" || typedKeyPW == "" {
			return SigningCreds{}, fmt.Errorf("both keystore passwords are required to build (or give the profile a keyfile)")
		}
		return SigningCreds{
			StorePassword: typedStorePW,
			KeyPassword:   typedKeyPW,
			KeyAlias:      profile.KeyAlias,
			KeystorePath:  profile.KeystorePath,
		}, nil
	}

	kf, err := LoadKeyFile(profile.KeyFilePath)
	if err != nil {
		return SigningCreds{}, err
	}
	if kf.StorePassword == "" {
		return SigningCreds{}, fmt.Errorf("the keyfile %s has no storePassword", profile.KeyFilePath)
	}
	keyPW := kf.KeyPassword
	if keyPW == "" {
		keyPW = kf.StorePassword // many keystores (PKCS12) use one password for both
	}
	alias := kf.KeyAlias
	if alias == "" {
		alias = profile.KeyAlias
	}
	if alias == "" {
		return SigningCreds{}, fmt.Errorf("no key alias: the keyfile has no keyAlias and the profile has none either")
	}
	keystore := kf.StoreFile
	if keystore != "" && !filepath.IsAbs(keystore) {
		keystore = filepath.Join(filepath.Dir(profile.KeyFilePath), keystore)
	}
	// A storeFile that resolves to nothing on disk (the classic
	// case: keyfile and keystore were dropped separately, so the
	// keyfile's folder does not hold the keystore) falls back to
	// the profile's own keystore when that one exists.
	if keystore != "" && !fileExists(keystore) && profile.KeystorePath != "" {
		keystore = profile.KeystorePath
	}
	if keystore == "" {
		keystore = profile.KeystorePath
	}
	if keystore == "" {
		return SigningCreds{}, fmt.Errorf("no keystore: the keyfile names no storeFile and the profile has no keystore path")
	}
	return SigningCreds{
		StorePassword: kf.StorePassword,
		KeyPassword:   keyPW,
		KeyAlias:      alias,
		KeystorePath:  keystore,
		FromKeyFile:   true,
	}, nil
}
