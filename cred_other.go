//go:build !windows

package main

// Non-Windows stand-in for the credential store. The shipped app is
// the Windows build (cred_windows.go, real Credential Manager). This
// file exists so the module compiles and can be smoke-tested on the
// build VM: it keeps the token only in process memory, which means
// "remember my token" silently does not persist here — exactly what
// the status endpoint reports via CredentialStoreAvailable.

var sessionToken string

// StoreGitHubToken keeps the token in memory only on this platform.
func StoreGitHubToken(token string) error {
	sessionToken = token
	return nil
}

// LoadGitHubToken returns the in-memory token, or "".
func LoadGitHubToken() (string, error) {
	return sessionToken, nil
}

// DeleteGitHubToken clears the in-memory token.
func DeleteGitHubToken() error {
	sessionToken = ""
	return nil
}

var sessionRefreshToken string

// StoreGitHubRefreshToken keeps the refresh token in memory
// only on this platform (v0.9.30).
func StoreGitHubRefreshToken(token string) error {
	sessionRefreshToken = token
	return nil
}

// LoadGitHubRefreshToken returns the in-memory refresh token.
func LoadGitHubRefreshToken() (string, error) {
	return sessionRefreshToken, nil
}

// DeleteGitHubRefreshToken clears the in-memory refresh token.
func DeleteGitHubRefreshToken() error {
	sessionRefreshToken = ""
	return nil
}

// CredentialStoreAvailable is false off Windows: there is no OS
// credential store wired up in this build.
func CredentialStoreAvailable() bool { return false }

var sessionQueueToken string

// StoreQueueToken keeps the build-queue token in memory only
// on this platform (v0.9.13).
func StoreQueueToken(token string) error { sessionQueueToken = token; return nil }

var sessionResultsToken string

// StoreResultsToken keeps the results-relay token in memory
// only on this platform (v0.9.31).
func StoreResultsToken(token string) error { sessionResultsToken = token; return nil }

// LoadResultsToken returns the in-memory results token.
func LoadResultsToken() (string, error) { return sessionResultsToken, nil }

// DeleteResultsToken clears the in-memory results token.
func DeleteResultsToken() error { sessionResultsToken = ""; return nil }

// LoadQueueToken returns the in-memory build-queue token.
func LoadQueueToken() (string, error) { return sessionQueueToken, nil }

// DeleteQueueToken clears the in-memory build-queue token.
func DeleteQueueToken() error { sessionQueueToken = ""; return nil }
