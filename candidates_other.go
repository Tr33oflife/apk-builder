//go:build !windows

package main

// No well-known locations off Windows (build VM only).

func flutterCandidates() []string    { return nil }
func javaHomeCandidates() []string   { return nil }
func sdkCandidates() []string        { return nil }
func gitCandidates() []string        { return nil }
func goCandidates() []string         { return nil }
func winFlutterCandidates() []string { return nil }

// essentialSystemDirs is Windows-only.
func essentialSystemDirs() []string { return nil }
