//go:build !windows

package qemu

import "os/exec"

// hideWindow is a no-op: only Windows allocates a console per child process.
func hideWindow(*exec.Cmd) {}

// noConsole is a no-op on non-Windows platforms.
func noConsole(*exec.Cmd) {}
