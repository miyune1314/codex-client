//go:build !windows

package codex

import "syscall"

func pidAlive(pid int) bool {
	// Signal 0 performs error checking without delivering a signal.
	// EPERM means the process exists but is owned by someone else.
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
