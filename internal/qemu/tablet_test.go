package qemu

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

const (
	xhciArg   = "qemu-xhci,id=xhci"
	tabletArg = "usb-tablet,bus=xhci.0"
)

// indexOfDevice returns the index of the "-device <spec>" pair's value, or -1.
func indexOfDevice(args []string, spec string) int {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-device" && args[i+1] == spec {
			return i + 1
		}
	}
	return -1
}

// assertTablet checks the regression: the xHCI controller must be declared before the tablet
// that attaches to it, otherwise QEMU fails with "No 'usb-bus' bus found" on q35.
func assertTablet(t interface{ Fatalf(string, ...any) }, vm model.VM, args []string) {
	x, tab := indexOfDevice(args, xhciArg), indexOfDevice(args, tabletArg)
	if vm.Display == "none" {
		if x != -1 || tab != -1 {
			t.Fatalf("display=none must not add usb devices: %v", args)
		}
		return
	}
	if x == -1 || tab == -1 || x >= tab {
		t.Fatalf("machine=%q display=%q: want %q before %q, got xhci=%d tablet=%d in %v",
			vm.Machine, vm.Display, xhciArg, tabletArg, x, tab, args)
	}
}

func TestBuildArgsTabletBusRegression(t *testing.T) {
	for _, machine := range []string{"q35", "pc", ""} {
		for _, display := range []string{"sdl", "gtk", "vnc", "none"} {
			t.Run(machine+"/"+display, func(t *testing.T) {
				vm := baseVM()
				vm.Machine, vm.Display, vm.VNCPort = machine, display, 5901
				if err := ValidateVM(vm); err != nil {
					t.Fatal(err)
				}
				assertTablet(t, vm, BuildArgs(baseInput(vm)))
			})
		}
	}
}

func TestBuildArgsTabletProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		vm := baseVM()
		vm.Machine = rapid.SampledFrom([]string{"", "q35", "pc"}).Draw(t, "machine")
		vm.Display = rapid.SampledFrom([]string{"", "sdl", "gtk", "vnc", "none"}).Draw(t, "display")
		vm.VNCPort = rapid.IntRange(5900, 65535).Draw(t, "vnc")
		vm.Accel = rapid.SampledFrom([]string{"", "auto", "tcg", "whpx", "kvm", "hvf"}).Draw(t, "accel")
		vm.BIOS = rapid.SampledFrom([]string{"", "seabios", "uefi"}).Draw(t, "bios")
		vm.Sockets = rapid.IntRange(1, 4).Draw(t, "sockets")
		vm.Cores = rapid.IntRange(1, 8).Draw(t, "cores")
		vm.MemoryMB = rapid.IntRange(64, 8192).Draw(t, "mem")
		if rapid.Bool().Draw(t, "iso") {
			vm.ISO = "/iso/a.iso"
		}
		goos := rapid.SampledFrom([]string{"windows", "linux", "darwin"}).Draw(t, "goos")
		if err := ValidateVM(vm); err != nil {
			t.Fatalf("generated VM must be valid: %v", err)
		}
		in := baseInput(vm)
		in.GOOS = goos
		if vm.Display == "" {
			// Empty display falls back to sdl in displayArgs.
			vm.Display = "sdl"
		}
		assertTablet(t, vm, BuildArgs(in))
	})
}

// --- Smoke test against a real QEMU ---------------------------------------------------

var errNoQEMU = fmt.Errorf("qemu not found")

// findRealQEMU resolves qemu-system-x86_64 and qemu-img from VIRTUALOS_QEMU_DIR,
// %APPDATA%\VirtualOS\qemu (Windows) or PATH/default dirs.
func findRealQEMU() (system, img string, err error) {
	dir := os.Getenv("VIRTUALOS_QEMU_DIR")
	if dir == "" && runtime.GOOS == "windows" {
		if appData := os.Getenv("APPDATA"); appData != "" {
			dir = filepath.Join(appData, "VirtualOS", "qemu")
		}
	}
	l := newLocator(runtime.GOOS, dir)
	if system, err = l.find("qemu-system-x86_64"); err != nil {
		return "", "", fmt.Errorf("%w: %v", errNoQEMU, err)
	}
	if img, err = l.find("qemu-img"); err != nil {
		return "", "", fmt.Errorf("%w: %v", errNoQEMU, err)
	}
	return system, img, nil
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// lockedBuffer lets the test read process output while exec's copier goroutine writes it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// smokeArgs rewrites BuildArgs output so no window opens (-display sdl|gtk -> none)
// and the CPU stays halted (-S). Everything else, including the USB devices, is kept.
func smokeArgs(args []string) []string {
	out := append([]string(nil), args...)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "-display" && (out[i+1] == "sdl" || out[i+1] == "gtk") {
			out[i+1] = "none"
		}
	}
	return append(out, "-S")
}

func TestSmokeRealQEMUStartsWithTablet(t *testing.T) {
	system, img, err := findRealQEMU()
	if err != nil {
		t.Skipf("real QEMU not available: %v", err)
	}
	disk := filepath.Join(t.TempDir(), "smoke.qcow2")
	if out, err := exec.Command(img, "create", "-f", "qcow2", disk, "64M").CombinedOutput(); err != nil {
		t.Fatalf("qemu-img create: %v: %s", err, out)
	}
	for _, machine := range []string{"q35", "pc"} {
		for _, display := range []string{"sdl", "gtk", "vnc"} {
			t.Run(machine+"/"+display, func(t *testing.T) {
				vm := baseVM()
				vm.Machine, vm.Display = machine, display
				vm.Disks = []model.Disk{{ID: "disk0", Path: disk, SizeGB: 1, Bus: "virtio"}}
				vm.NICs = []model.NIC{{Model: "virtio-net-pci"}}
				vm.MemoryMB = 128
				if display == "vnc" {
					vm.VNCPort = 5900 + freeVNCOffset(t)
				}
				runSmoke(t, system, vm)
			})
		}
	}
}

// freeVNCOffset picks a VNC display number whose TCP port (5900+n) is free.
func freeVNCOffset(t *testing.T) int {
	t.Helper()
	for n := 50; n < 150; n++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", 5900+n))
		if err == nil {
			ln.Close()
			return n
		}
	}
	t.Fatal("no free VNC port")
	return 0
}

func runSmoke(t *testing.T, system string, vm model.VM) {
	t.Helper()
	if err := ValidateVM(vm); err != nil {
		t.Fatal(err)
	}
	in := ArgsInput{
		VM: vm, GOOS: runtime.GOOS,
		QMP:     QMPEndpoint{Network: "tcp", Addr: fmt.Sprintf("127.0.0.1:%d", freeTCPPort(t))},
		PidFile: filepath.Join(t.TempDir(), "qemu.pid"),
	}
	args := smokeArgs(BuildArgs(in))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, system, args...)
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start qemu: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// Always reap the process, even when an assertion fails.
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })

	select {
	case err := <-done:
		t.Fatalf("qemu exited early (err=%v) with args %v:\n%s", err, args, out.String())
	case <-time.After(2 * time.Second):
	}
	text := out.String()
	for _, bad := range []string{"bus found", "invalid", "Invalid", "Parameter", "could not", "Could not"} {
		if strings.Contains(text, bad) {
			t.Fatalf("qemu output contains %q:\n%s", bad, text)
		}
	}
}
