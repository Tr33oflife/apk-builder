//go:build !windows

package main

import "fmt"

// launchSwapper is Windows-only: the self-update apply path is
// refused earlier on other platforms, so this is unreachable in
// practice and exists so the package builds everywhere.
func launchSwapper(scriptPath string) error {
	return fmt.Errorf("self-update is only supported on Windows")
}
