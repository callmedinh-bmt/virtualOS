package qemu

import (
	"context"
	"image"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
	"github.com/callmedinh-bmt/virtualOS/internal/vnc"
)

// processExists reports whether pid is still alive (best effort, cross-platform).
func processExists(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false // Windows: OpenProcess fails once the process is gone
	}
	if runtime.GOOS == "windows" {
		_ = p.Release()
		return true
	}
	return p.Signal(syscall.Signal(0)) == nil
}

func lit(img *image.RGBA) int {
	n := 0
	for i := 0; i+3 < len(img.Pix); i += 4 {
		if img.Pix[i]|img.Pix[i+1]|img.Pix[i+2] != 0 {
			n++
		}
	}
	return n
}

// TestE2EEmbeddedConsoleRealQEMU boots a disk-less VM under TCG with Display=embedded and drives it
// through the real backend and the in-app VNC client. Skipped when QEMU is not installed.
func TestE2EEmbeddedConsoleRealQEMU(t *testing.T) {
	system, _, err := findRealQEMU()
	if err != nil {
		t.Skipf("real QEMU not available: %v", err)
	}
	qdir := filepath.Dir(system)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := New(Options{DataDir: t.TempDir(), QEMUDir: qdir, Logger: log})
	if !b.Installed() {
		t.Skipf("backend does not recognise QEMU in %s", qdir)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	disk := filepath.Join(t.TempDir(), "e2e.qcow2")
	if err := b.CreateDisk(ctx, disk, 1); err != nil {
		t.Fatalf("CreateDisk: %v", err)
	}
	vm := baseVM()
	vm.ID, vm.Name, vm.Display, vm.Accel, vm.MemoryMB = 7701, "e2e-embedded", "embedded", "tcg", 128
	vm.Disks = []model.Disk{{ID: "disk0", Path: disk, SizeGB: 1, Bus: "virtio"}}
	vm.NICs = []model.NIC{{Model: "virtio-net-pci", MAC: "52:54:00:aa:bb:cc"}} // no host forwards: nothing to bind
	vm.ISO = ""

	if err := b.Start(ctx, vm); err != nil {
		t.Fatalf("Start: %v", err)
	}
	pid := b.Status(vm.ID).PID
	t.Cleanup(func() { _ = b.Stop(context.Background(), vm.ID, true) })

	var addr string
	waitUntil(t, 20*time.Second, "ConsoleAddr", func() bool {
		addr, err = b.ConsoleAddr(vm.ID)
		return err == nil
	})
	t.Logf("console address %s (qemu pid %d)", addr, pid)

	var cl *vnc.Client
	waitUntil(t, 20*time.Second, "vnc.Dial", func() bool {
		cl, err = vnc.Dial(ctx, addr, vnc.Options{Logger: log})
		return err == nil
	})
	defer cl.Close()

	var w, h, pixels int
	waitUntil(t, 15*time.Second, "a non-black SeaBIOS screen", func() bool {
		w, h = cl.Size()
		if w <= 0 || h <= 0 {
			return false
		}
		pixels = lit(cl.Snapshot())
		return pixels > 0
	})
	t.Logf("screen %dx%d, %d non-black pixels", w, h, pixels)

	for _, sym := range []uint32{vnc.KeyEscape, vnc.KeysymFromRune('a'), vnc.KeyReturn} {
		if err := cl.Key(sym, true); err != nil {
			t.Fatalf("Key down %#x: %v", sym, err)
		}
		if err := cl.Key(sym, false); err != nil {
			t.Fatalf("Key up %#x: %v", sym, err)
		}
	}
	for _, buttons := range []uint8{0, 1, 0} {
		if err := cl.Pointer(w/2, h/2, buttons); err != nil {
			t.Fatalf("Pointer: %v", err)
		}
	}
	select {
	case <-cl.Done():
		t.Fatalf("VNC session died while idle: %v", cl.Err())
	case <-time.After(500 * time.Millisecond):
	}

	if err := b.Stop(ctx, vm.ID, true); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitUntil(t, 10*time.Second, "ConsoleAddr to fail after Stop", func() bool {
		_, err := b.ConsoleAddr(vm.ID)
		return err != nil
	})
	select {
	case <-cl.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("VNC client did not notice that QEMU was killed")
	}
	waitUntil(t, 10*time.Second, "qemu process to exit", func() bool { return !processExists(pid) })
	if st := b.Status(vm.ID).State; st != model.StateStopped {
		t.Fatalf("state after force stop = %v", st)
	}
}

func waitUntil(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", d, what)
}
