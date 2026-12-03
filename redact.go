package main

// Secret redaction for build logs (SPEC section 8). The keystore
// passwords exist only in memory and in the key.properties file the
// build itself needs; every log line — live stream and saved file —
// passes through a Redactor first so a tool that echoes its inputs
// cannot leak them.

import "strings"

// Redactor replaces known secret strings with a fixed marker. It is
// safe for concurrent use by the log writer and the SSE broadcaster
// because the secret set is fixed at construction.
type Redactor struct {
	secrets []string
}

// NewRedactor builds a Redactor from the given secrets. Empty strings
// and one-character values are ignored (replacing them would mangle
// ordinary output).
func NewRedactor(secrets ...string) *Redactor {
	r := &Redactor{}
	for _, s := range secrets {
		if len(s) >= 2 {
			r.secrets = append(r.secrets, s)
		}
	}
	return r
}

// Clean returns s with every known secret replaced by "***".
func (r *Redactor) Clean(s string) string {
	if r == nil {
		return s
	}
	for _, secret := range r.secrets {
		s = strings.ReplaceAll(s, secret, "***")
	}
	return s
}
