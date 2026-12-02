//go:build windows

package qemu

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

func TestNoConsoleKeepsDisplayWindowVisible(t *testing.T) {
	cmd := exec.Command("cmd")
	noConsole(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil")
	}
	if cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Errorf("CreationFlags %#x lacks CREATE_NO_WINDOW", cmd.SysProcAttr.CreationFlags)
	}
	// HideWindow would pass SW_HIDE and hide QEMU's own SDL/GTK window.
	if cmd.SysProcAttr.HideWindow {
		t.Error("noConsole must not set HideWindow")
	}
}

func TestHideWindowHidesEverything(t *testing.T) {
	cmd := exec.Command("cmd")
	hideWindow(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil")
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("hideWindow must set HideWindow")
	}
	if cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Errorf("CreationFlags %#x lacks CREATE_NO_WINDOW", cmd.SysProcAttr.CreationFlags)
	}
}

func TestCreateNoWindowValue(t *testing.T) {
	if createNoWindow != 0x08000000 {
		t.Errorf("createNoWindow = %#x, want 0x08000000", createNoWindow)
	}
}

var (
	user32                       = syscall.NewLazyDLL("user32.dll")
	procEnumWindows              = user32.NewProc("EnumWindows")
	procGetWindowThreadProcessID = user32.NewProc("GetWindowThreadProcessId")
	procIsWindowVisible          = user32.NewProc("IsWindowVisible")
)

// visibleWindows counts visible top-level windows owned by pid.
func visibleWindows(pid int) int {
	count := 0
	cb := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		var owner uint32
		procGetWindowThreadProcessID.Call(hwnd, uintptr(unsafe.Pointer(&owner)))
		if int(owner) == pid {
			if vis, _, _ := procIsWindowVisible.Call(hwnd); vis != 0 {
				count++
			}
		}
		return 1 // continue enumeration
	})
	procEnumWindows.Call(cb, 0)
	return count
}

// TestSmokeSDLWindowIsVisible starts real QEMU through ExecRunner.Start (so it gets the
// production startup attributes) and checks its SDL window is not hidden by SW_HIDE.
// The window flashes on screen for a few seconds; that is accepted.
func TestSmokeSDLWindowIsVisible(t *testing.T) {
	system, img, err := findRealQEMU()
	if err != nil {
		t.Skipf("real QEMU not available: %v", err)
	}
	disk := filepath.Join(t.TempDir(), "win.qcow2")
	if out, err := exec.Command(img, "create", "-f", "qcow2", disk, "64M").CombinedOutput(); err != nil {
		t.Fatalf("qemu-img create: %v: %s", err, out)
	}
	vm := baseVM()
	vm.Machine, vm.Display = "q35", "sdl"
	vm.Disks = []model.Disk{{ID: "disk0", Path: disk, SizeGB: 1, Bus: "virtio"}}
	vm.NICs = []model.NIC{{Model: "virtio-net-pci"}}
	vm.MemoryMB = 128
	if err := ValidateVM(vm); err != nil {
		t.Fatal(err)
	}
	args := BuildArgs(ArgsInput{
		VM: vm, GOOS: runtime.GOOS,
		QMP:     QMPEndpoint{Network: "tcp", Addr: "127.0.0.1:" + strconv.Itoa(freeTCPPort(t))},
		PidFile: filepath.Join(t.TempDir(), "qemu.pid"),
	})
	args = append(args, "-S") // keep the CPU halted; the window still opens

	proc, err := ExecRunner{}.Start(system, args...)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- proc.Wait() }()
	t.Cleanup(func() { _ = proc.Kill(); <-waitErr })

	select {
	case err := <-waitErr:
		t.Skipf("qemu exited early (no desktop/SDL?): %v", err)
	case <-time.After(3 * time.Second):
	}
	n := visibleWindows(proc.PID())
	t.Logf("visible top-level windows for PID %d: %d", proc.PID(), n)
	if n < 1 {
		t.Errorf("no visible top-level window for QEMU PID %d", proc.PID())
	}
}
