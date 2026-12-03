//go:build unix && !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd

package console

// waitExit has no non-reaping exit notification on this platform, so it
// waits for stop instead; the pty slave then closes only at session end.
func waitExit(_ int, done <-chan struct{}) { <-done }
