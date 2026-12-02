package service

import (
	"context"
	"errors"
	"testing"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
	"github.com/callmedinh-bmt/virtualOS/internal/qemu"
)

func TestValidateAcceptsEmbeddedWithoutVNCPort(t *testing.T) {
	vm := okVM()
	vm.Display, vm.VNCPort = "embedded", 0
	if err := ValidateVM(vm); err != nil {
		t.Fatalf("embedded display must not need a VNC port: %v", err)
	}
}

func TestApplyDefaultsEmptyDisplayIsEmbedded(t *testing.T) {
	vm := model.VM{Name: "x"}
	applyDefaults(&vm)
	if vm.Display != "embedded" {
		t.Fatalf("default display = %q, want embedded", vm.Display)
	}
	vm = model.VM{Name: "x", Display: "sdl"}
	applyDefaults(&vm)
	if vm.Display != "sdl" {
		t.Fatalf("explicit display overwritten: %q", vm.Display)
	}
}

func TestCreateVMEmptyDisplayBecomesEmbedded(t *testing.T) {
	e := newEnv(t)
	in := validNewVM()
	in.Display = ""
	vm, err := e.svc.CreateVM(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if vm.Display != "embedded" {
		t.Fatalf("display = %q", vm.Display)
	}
}

// Whatever the service accepts for embedded/vnc/other displays, the backend must also start.
func TestServiceEmbeddedConsistentWithBackend(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		vm := okVM()
		vm.ID = 100
		vm.Disks[0].Path = "/data/disks/x.qcow2"
		vm.Display = rapid.SampledFrom([]string{"embedded", "sdl", "gtk", "vnc", "none", ""}).Draw(rt, "display")
		vm.VNCPort = rapid.SampledFrom([]int{0, 1, 5900, 5901, 65535, 70000, -1}).Draw(rt, "vnc")
		if ValidateVM(vm) != nil {
			return
		}
		if err := qemu.ValidateVM(vm); err != nil {
			rt.Fatalf("service accepted display=%q vnc=%d but backend refuses: %v", vm.Display, vm.VNCPort, err)
		}
	})
}

func TestValidateRejectsUnknownDisplay(t *testing.T) {
	for _, d := range []string{"Embedded", "spice", "embedded ", "vnc2"} {
		vm := okVM()
		vm.Display, vm.VNCPort = d, 5901
		if err := ValidateVM(vm); err == nil {
			t.Errorf("display %q accepted", d)
		}
	}
}

func TestConsoleAddrDelegatesWithoutTask(t *testing.T) {
	e := newEnv(t)
	e.be.consoleAddr = "127.0.0.1:5901"
	before := len(e.svc.Tasks(100))
	addr, err := e.svc.ConsoleAddr(100)
	if err != nil || addr != "127.0.0.1:5901" {
		t.Fatalf("addr=%q err=%v", addr, err)
	}
	if got := e.be.callList(); len(got) != 1 || got[0] != "consoleaddr 100" {
		t.Fatalf("backend calls = %v", got)
	}
	if after := len(e.svc.Tasks(100)); after != before {
		t.Fatalf("ConsoleAddr recorded a task (%d -> %d)", before, after)
	}
}

func TestConsoleAddrPropagatesErrorUnchanged(t *testing.T) {
	e := newEnv(t)
	sentinel := errors.New("vm is not running")
	e.be.consoleErr = sentinel
	addr, err := e.svc.ConsoleAddr(7)
	if !errors.Is(err, sentinel) || addr != "" {
		t.Fatalf("addr=%q err=%v", addr, err)
	}
	if n := len(e.svc.Tasks(100)); n != 0 {
		t.Fatalf("failed ConsoleAddr recorded %d tasks", n)
	}
}
