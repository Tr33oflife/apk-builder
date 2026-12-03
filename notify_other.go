//go:build !windows

package main

// No system notifications off Windows: the app ships for
// Windows, and the Linux build is the dev/test harness. The
// event wiring (Server.notify and its callers) is identical
// everywhere; only the last mile is missing here.

func platformNotify(title, body string) {}
func platformNotifyStart()              {}
func platformNotifyStop()               {}
func platformStartSound()               {}
