package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
	"github.com/callmedinh-bmt/virtualOS/internal/qemu"
)

func okVM() model.VM {
	vm := validNewVM()
	applyDefaults(&vm)
	return vm
}

func TestValidateNameTable(t *testing.T) {
	for name, ok := range map[string]bool{
		"a": true, "web server-1_x.y": true, "": false, strings.Repeat("a", 63): true, strings.Repeat("a", 64): false,
		"a/b": false, "a,b": false, "a=b": false, "a\n": false, "é": false, "a;b": false, "a\tb": false,
	} {
		if (ValidateName(name) == nil) != ok {
			t.Errorf("ValidateName(%q) ok want %v", name, ok)
		}
	}
}

func TestValidateVMBoundaries(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*model.VM)
		ok   bool
	}{
		{"valid", func(v *model.VM) {}, true},
		{"cpu 256", func(v *model.VM) { v.Sockets, v.Cores = 16, 16 }, true},
		{"cpu 257", func(v *model.VM) { v.Sockets, v.Cores = 257, 1 }, false},
		{"cpu negative", func(v *model.VM) { v.Cores = -1 }, false},
		{"cpu zero sockets", func(v *model.VM) { v.Sockets = 0 }, false},
		{"mem 15", func(v *model.VM) { v.MemoryMB = 15 }, false},
		{"mem 16", func(v *model.VM) { v.MemoryMB = 16 }, true},
		{"mem max", func(v *model.VM) { v.MemoryMB = 4 * 1024 * 1024 }, true},
		{"mem max+1", func(v *model.VM) { v.MemoryMB = 4*1024*1024 + 1 }, false},
		{"disk 0", func(v *model.VM) { v.Disks[0].SizeGB = 0 }, false},
		{"disk 1", func(v *model.VM) { v.Disks[0].SizeGB = 1 }, true},
		{"disk max", func(v *model.VM) { v.Disks[0].SizeGB = 65536 }, true},
		{"disk max+1", func(v *model.VM) { v.Disks[0].SizeGB = 65537 }, false},
		{"bad bus", func(v *model.VM) { v.Disks[0].Bus = "scsi" }, false},
		{"bad os", func(v *model.VM) { v.OS = "plan9" }, false},
		{"bad arch", func(v *model.VM) { v.Arch = "arm" }, false},
		{"bad nic", func(v *model.VM) { v.NICs[0].Model = "ne2k" }, false},
		{"bad mac", func(v *model.VM) { v.NICs[0].MAC = "zz:54:00:00:00:00" }, false},
		{"mac newline", func(v *model.VM) { v.NICs[0].MAC = "52:54:00:00:00:00\n" }, false},
		{"fwd ok", func(v *model.VM) { v.NICs[0].HostFwd = []string{"tcp::2222-:22"} }, true},
		{"fwd addr ok", func(v *model.VM) { v.NICs[0].HostFwd = []string{"udp:127.0.0.1:53-10.0.2.15:53"} }, true},
		{"fwd port 0", func(v *model.VM) { v.NICs[0].HostFwd = []string{"tcp::0-:22"} }, false},
		{"fwd port 65536", func(v *model.VM) { v.NICs[0].HostFwd = []string{"tcp::65536-:22"} }, false},
		{"fwd port 65535", func(v *model.VM) { v.NICs[0].HostFwd = []string{"tcp::65535-:22"} }, true},
		{"fwd bad addr", func(v *model.VM) { v.NICs[0].HostFwd = []string{"tcp:999.1.1.1:22-:22"} }, false},
		{"fwd ipv6-ish", func(v *model.VM) { v.NICs[0].HostFwd = []string{"tcp:::1:22-:22"} }, false},
		{"fwd comma", func(v *model.VM) { v.NICs[0].HostFwd = []string{"tcp::22-:22,restrict=off"} }, false},
		{"fwd no proto", func(v *model.VM) { v.NICs[0].HostFwd = []string{"::22-:22"} }, false},
		{"fwd huge digits", func(v *model.VM) { v.NICs[0].HostFwd = []string{"tcp::999999-:22"} }, false},
		{"iso missing", func(v *model.VM) { v.ISO = filepath.Join(os.TempDir(), "definitely-not-here.iso") }, false},
		{"iso is dir", func(v *model.VM) { v.ISO = os.TempDir() }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vm := okVM()
			c.mut(&vm)
			err := ValidateVM(vm)
			if (err == nil) != c.ok {
				t.Fatalf("ok=%v err=%v", c.ok, err)
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Fatalf("error not wrapped in ErrInvalid: %v", err)
			}
		})
	}
}

// Counterexample: product sockets*cores overflows int64 and slips past the 1..256 CPU limit.
func TestCounterexampleCPUOverflowBypassesLimit(t *testing.T) {
	vm := okVM()
	vm.Sockets, vm.Cores = 1<<62+1, 4 // product wraps to 4
	if err := ValidateVM(vm); err == nil {
		t.Fatalf("sockets=%d cores=%d accepted", vm.Sockets, vm.Cores)
	}
}

func TestValidateVMNeverPanicsAndAcceptedImpliesLimits(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		vm := okVM()
		vm.Name = rapid.OneOf(rapid.String(), rapid.SampledFrom([]string{"ok", "a b", "-x"})).Draw(rt, "name")
		vm.Sockets = rapid.IntRange(-3, 300).Draw(rt, "sockets")
		vm.Cores = rapid.IntRange(-3, 300).Draw(rt, "cores")
		vm.MemoryMB = rapid.IntRange(-5, 5*1024*1024).Draw(rt, "mem")
		vm.Disks[0].SizeGB = rapid.IntRange(-5, 70000).Draw(rt, "gb")
		vm.NICs[0].HostFwd = []string{rapid.OneOf(rapid.String(), rapid.StringMatching(`(tcp|udp):[0-9.]{0,9}:[0-9]{1,6}-[0-9.]{0,9}:[0-9]{1,6}`)).Draw(rt, "fwd")}
		if ValidateVM(vm) != nil {
			return
		}
		if n := vm.Sockets * vm.Cores; n < 1 || n > 256 {
			rt.Fatalf("cpu %d accepted", n)
		}
		if vm.MemoryMB < 16 || vm.Disks[0].SizeGB < 1 || vm.Disks[0].SizeGB > 65536 {
			rt.Fatalf("limits violated: %+v", vm)
		}
		if ValidateName(vm.Name) != nil {
			rt.Fatalf("invalid name accepted: %q", vm.Name)
		}
	})
}

// The service validator is the first gate; whatever it accepts the QEMU backend must also accept,
// otherwise a VM can be created that can never start.
func TestServiceAcceptsOnlyWhatBackendCanStart(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		vm := okVM()
		vm.ID = 100
		vm.Name = rapid.StringMatching(`[a-zA-Z0-9\-_. ]{1,10}`).Draw(rt, "name")
		vm.Display = rapid.SampledFrom([]string{"sdl", "gtk", "vnc", "none"}).Draw(rt, "display")
		vm.VNCPort = rapid.SampledFrom([]int{0, 1, 5900, 5901, 70000}).Draw(rt, "vnc")
		vm.Disks[0].Path = "/data/disks/x.qcow2"
		if ValidateVM(vm) != nil {
			return
		}
		if err := qemu.ValidateVM(vm); err != nil {
			rt.Fatalf("service accepted a VM the backend refuses to start: %v\nvm name=%q display=%q vnc=%d", err, vm.Name, vm.Display, vm.VNCPort)
		}
	})
}

// Counterexamples (shortest forms of the property above).
func TestCounterexampleNameStartingWithDashAccepted(t *testing.T) {
	vm := okVM()
	vm.ID, vm.Name, vm.Disks[0].Path = 100, "-x", "/d/x.qcow2"
	if ValidateVM(vm) == nil && qemu.ValidateVM(vm) != nil {
		t.Fatal(`service accepts name "-x" but qemu.ValidateVM rejects it: VM can be created but never started`)
	}
}

func TestCounterexampleVNCWithoutPortAccepted(t *testing.T) {
	vm := okVM()
	vm.ID, vm.Display, vm.VNCPort, vm.Disks[0].Path = 100, "vnc", 0, "/d/x.qcow2"
	if ValidateVM(vm) == nil && qemu.ValidateVM(vm) != nil {
		t.Fatal("service accepts display=vnc with vncPort=0 but backend refuses to start it")
	}
}

func TestSnapshotNameConsistentWithBackend(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.OneOf(rapid.StringMatching(`[A-Za-z0-9_\-]{0,45}`), rapid.String()).Draw(rt, "name")
		if ValidateSnapshotName(n) == nil && qemu.ValidateSnapshotName(n) != nil {
			rt.Fatalf("service accepts snapshot name %q that qemu rejects", n)
		}
	})
}

func TestApplyDefaultsIdempotent(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		vm := model.VM{Name: "x", Disks: make([]model.Disk, rapid.IntRange(0, 3).Draw(rt, "d"))}
		applyDefaults(&vm)
		once := vm
		once.Disks, once.NICs = append([]model.Disk(nil), vm.Disks...), append([]model.NIC(nil), vm.NICs...)
		applyDefaults(&vm)
		if vm.OS != once.OS || vm.Sockets != once.Sockets || len(vm.NICs) != len(once.NICs) || len(vm.Disks) != len(once.Disks) {
			rt.Fatal("applyDefaults is not idempotent")
		}
	})
}
