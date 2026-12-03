//go:build !windows

package main

// Free-disk check for non-Windows smoke runs via statfs.

import "syscall"

// FreeDiskBytes returns the bytes free to the current user on the
// filesystem holding path.
func FreeDiskBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
