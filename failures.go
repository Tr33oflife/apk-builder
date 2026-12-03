package main

// Plain-English failure summaries + transient/fatal
// classification (v1.0.0). A failed build used to mean
// "read the log"; the record now also carries ONE sentence
// saying what failed and what to try, for the failures a
// new user actually hits. The same classification drives
// retry semantics: transient failures (network weather)
// earn one quiet automatic retry at the network steps;
// everything else stops immediately — retrying a wrong
// keystore password helps no one.

import "strings"

// plainFailure maps an error + the build's log lines to a
// one-or-two-sentence human summary. Returns "" when no
// known pattern matches (the UI then shows the raw error).
func plainFailure(errText string, lines []string) string {
	hay := strings.ToLower(errText + "\n" + strings.Join(tailLines(lines, 60), "\n"))
	switch {
	case strings.Contains(hay, "no space left") || strings.Contains(hay, "disk full") || strings.Contains(hay, "not enough space"):
		return "The disk ran out of space during the build. Free some space on the drive that holds the build folders, then build again."
	case strings.Contains(hay, "keystore password was incorrect") || strings.Contains(hay, "keystore was tampered") || strings.Contains(hay, "failed to read keystore") || strings.Contains(hay, "key password") && strings.Contains(hay, "incorrect"):
		return "The signing keystore password looks wrong. Check the password saved for this profile, then build again."
	case strings.Contains(hay, "java home") || strings.Contains(hay, "no jdk") || strings.Contains(hay, "jdk not found") || strings.Contains(hay, "invalid jdk"):
		return "No usable JDK was found. Install a JDK (17 or newer) or point Settings → Toolchain at one, then build again."
	case strings.Contains(hay, "flutter") && (strings.Contains(hay, "version solving failed") || strings.Contains(hay, "requires flutter sdk version")):
		return "This project needs a different Flutter version than the one configured. Check the project's pubspec, or point the profile at the Flutter SDK it asks for."
	case strings.Contains(hay, "could not resolve host") || strings.Contains(hay, "connection timed out") || strings.Contains(hay, "i/o timeout") || strings.Contains(hay, "tls handshake") || strings.Contains(hay, "connection reset") || strings.Contains(hay, "temporary failure in name resolution"):
		return "A network step failed — the connection timed out or could not be made. Check the connection and build again; nothing in the project itself is implicated."
	case strings.Contains(hay, "401") || strings.Contains(hay, "bad credentials") || strings.Contains(hay, "token expired"):
		return "GitHub rejected the saved login — the token has likely expired. Reconnect GitHub from the sidebar, then build again."
	case strings.Contains(hay, "403") && strings.Contains(hay, "github"):
		return "GitHub refused the request (403). If the login is fresh, this is usually rate limiting or a permission the token does not carry — wait a few minutes and check the token's access."
	case strings.Contains(hay, "daemon") && (strings.Contains(hay, "disappeared") || strings.Contains(hay, "could not") || strings.Contains(hay, "stopped")):
		return "The Gradle daemon died mid-build. This is usually memory pressure — close other heavy programs and build again."
	case strings.Contains(hay, "merge") && strings.Contains(hay, "conflict") || strings.Contains(hay, "would be overwritten by checkout") || strings.Contains(hay, "local changes"):
		return "The work folder has local changes or a conflict from an earlier run. Use the profile's Clean up room to reset the work folder, then build again."
	}
	return ""
}

// transientFailure reports whether a failure text reads as
// network weather worth ONE retry: timeouts, DNS, resets,
// and GitHub 5xx. Auth, permission and project errors are
// never transient.
func transientFailure(text string) bool {
	hay := strings.ToLower(text)
	if strings.Contains(hay, "401") || strings.Contains(hay, "403") || strings.Contains(hay, "bad credentials") || strings.Contains(hay, "not found") && strings.Contains(hay, "repository") {
		return false
	}
	for _, pat := range []string{
		"could not resolve host", "connection timed out", "i/o timeout",
		"tls handshake", "connection reset", "connection refused",
		"temporary failure in name resolution", "network is unreachable",
		"502 bad gateway", "503 service", "504 gateway", "internal server error",
		"unexpected eof", "broken pipe",
	} {
		if strings.Contains(hay, pat) {
			return true
		}
	}
	return false
}

func tailLines(lines []string, n int) []string {
	if len(lines) <= n {
		return lines
	}
	return lines[len(lines)-n:]
}
