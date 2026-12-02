//go:build windows

package qemu

import (
	"os/exec"
	"syscall"
)

// createNoWindow stops Windows from allocating a console for the child.
// The app is built as a GUI program (no console), so without this every
// qemu-img/winget call would flash a terminal window.
const createNoWindow = 0x08000000

// noConsole is for the VM process itself: it suppresses the console but must NOT set
// HideWindow. HideWindow passes SW_HIDE in STARTUPINFO, and Windows applies that to the
// first ShowWindow call of the child, which would hide QEMU's own SDL/GTK display window.
func noConsole(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
}

// hideWindow is for helper commands (qemu-img, powershell) that must never show any window.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}
