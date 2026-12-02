package service

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

func TestAddDefaultSSHForwardAddsLoopbackRuleToFirstNIC(t *testing.T) {
	vm := model.VM{ID: 100, NICs: []model.NIC{{Model: "virtio-net-pci"}}}
	addDefaultSSHForward(&vm)
	want := []string{"tcp:127.0.0.1:2300-:22"}
	if got := vm.NICs[0].HostFwd; !slices.Equal(got, want) {
		t.Fatalf("HostFwd = %v, want %v", got, want)
	}
}

func TestAddDefaultSSHForwardKeepsExistingFirstNICRules(t *testing.T) {
	tests := []struct {
		name string
		fwd  []string
	}{
		{"user ssh rule", []string{"tcp::2222-:22"}},
		{"user rules without ssh", []string{"tcp::3389-:3389", "udp::53-:53"}},
		{"ssh rule on other port", []string{"tcp:127.0.0.1:2250-:22"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vm := model.VM{ID: 100, NICs: []model.NIC{{HostFwd: slices.Clone(tt.fwd)}}}
			addDefaultSSHForward(&vm)
			if got := vm.NICs[0].HostFwd; !slices.Equal(got, tt.fwd) {
				t.Fatalf("HostFwd = %v, want unchanged %v", got, tt.fwd)
			}
		})
	}
}

func TestAddDefaultSSHForwardEmptyNonNilSliceGetsRule(t *testing.T) {
	vm := model.VM{ID: 101, NICs: []model.NIC{{HostFwd: []string{}}}}
	addDefaultSSHForward(&vm)
	if got := vm.NICs[0].HostFwd; !slices.Equal(got, []string{"tcp:127.0.0.1:2301-:22"}) {
		t.Fatalf("HostFwd = %v", got)
	}
}

func TestAddDefaultSSHForwardNoNICDoesNotPanic(t *testing.T) {
	for _, nics := range [][]model.NIC{nil, {}} {
		vm := model.VM{ID: 100, NICs: nics}
		addDefaultSSHForward(&vm)
		if len(vm.NICs) != 0 {
			t.Fatalf("NICs gained entries: %+v", vm.NICs)
		}
	}
}

func TestAddDefaultSSHForwardTouchesOnlyFirstNIC(t *testing.T) {
	vm := model.VM{ID: 100, NICs: []model.NIC{{}, {}}}
	addDefaultSSHForward(&vm)
	if len(vm.NICs[0].HostFwd) != 1 {
		t.Fatalf("first NIC HostFwd = %v", vm.NICs[0].HostFwd)
	}
	if vm.NICs[1].HostFwd != nil {
		t.Fatalf("second NIC got a forward: %v", vm.NICs[1].HostFwd)
	}
}

// Property: a VM without a user forward gets exactly the loopback SSH rule for its ID,
// and that rule is valid for the service validator. A VM with any forward keeps it.
// IDs are limited so that sshPortBase+ID stays within 65535 (see the report for the overflow case).
func TestAddDefaultSSHForwardProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		id := rapid.IntRange(0, 65535-sshPortBase).Draw(rt, "id")
		existing := rapid.SliceOfN(rapid.SampledFrom([]string{"tcp::2222-:22", "udp::53-:53"}), 0, 2).Draw(rt, "fwd")
		vm := model.VM{ID: id, NICs: []model.NIC{{HostFwd: existing}}}
		addDefaultSSHForward(&vm)
		got := vm.NICs[0].HostFwd
		if len(existing) > 0 {
			if !slices.Equal(got, existing) {
				rt.Fatalf("id=%d: user forward %v changed to %v", id, existing, got)
			}
			return
		}
		want := fmt.Sprintf("tcp:127.0.0.1:%d-:22", sshPortBase+id)
		if len(got) != 1 || got[0] != want {
			rt.Fatalf("id=%d: HostFwd = %v, want [%s]", id, got, want)
		}
		if err := validateHostFwd(got[0]); err != nil {
			rt.Fatalf("id=%d: generated rule %q rejected by validator: %v", id, got[0], err)
		}
	})
}

// Property: two different VM IDs never receive the same SSH host port.
func TestAddDefaultSSHForwardPortsDistinctPerID(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		a := rapid.IntRange(0, 65535-sshPortBase).Draw(rt, "a")
		b := rapid.IntRange(0, 65535-sshPortBase).Draw(rt, "b")
		if a == b {
			return
		}
		va, vb := model.VM{ID: a, NICs: []model.NIC{{}}}, model.VM{ID: b, NICs: []model.NIC{{}}}
		addDefaultSSHForward(&va)
		addDefaultSSHForward(&vb)
		if va.NICs[0].HostFwd[0] == vb.NICs[0].HostFwd[0] {
			rt.Fatalf("ids %d and %d share rule %q", a, b, va.NICs[0].HostFwd[0])
		}
	})
}

func TestCreateVMAddsDefaultSSHForward(t *testing.T) {
	e := newEnv(t)
	vm, err := e.svc.CreateVM(context.Background(), validNewVM())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tcp:127.0.0.1:2300-:22"}
	if got := vm.NICs[0].HostFwd; !slices.Equal(got, want) {
		t.Fatalf("returned HostFwd = %v, want %v", got, want)
	}
	stored, err := e.store.Get(vm.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := stored.NICs[0].HostFwd; !slices.Equal(got, want) {
		t.Fatalf("stored HostFwd = %v, want %v", got, want)
	}
}

func TestCreateVMKeepsUserForward(t *testing.T) {
	e := newEnv(t)
	in := validNewVM()
	in.NICs[0].HostFwd = []string{"tcp::2222-:22"}
	vm, err := e.svc.CreateVM(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if got := vm.NICs[0].HostFwd; !slices.Equal(got, []string{"tcp::2222-:22"}) {
		t.Fatalf("HostFwd = %v, want user rule kept", got)
	}
}

func TestCreateVMTwoVMsGetDifferentSSHPorts(t *testing.T) {
	e := newEnv(t)
	first, err := e.svc.CreateVM(context.Background(), validNewVM())
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.svc.CreateVM(context.Background(), validNewVM())
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == second.ID {
		t.Fatalf("same VM ID %d", first.ID)
	}
	if first.NICs[0].HostFwd[0] == second.NICs[0].HostFwd[0] {
		t.Fatalf("both VMs got %q", first.NICs[0].HostFwd[0])
	}
}

// Concurrent creates must still yield unique IDs and therefore unique SSH ports.
func TestCreateVMConcurrentSSHPortsUnique(t *testing.T) {
	e := newEnv(t)
	const n = 8
	var wg sync.WaitGroup
	results := make([]model.VM, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = e.svc.CreateVM(context.Background(), validNewVM())
		}()
	}
	wg.Wait()
	ports := map[string]int{}
	for i, vm := range results {
		if errs[i] != nil {
			t.Fatalf("CreateVM %d: %v", i, errs[i])
		}
		want := fmt.Sprintf("tcp:127.0.0.1:%d-:22", sshPortBase+vm.ID)
		if vm.NICs[0].HostFwd[0] != want {
			t.Fatalf("vm %d HostFwd = %v, want %s", vm.ID, vm.NICs[0].HostFwd, want)
		}
		if prev, dup := ports[want]; dup {
			t.Fatalf("vm %d and vm %d share %s", prev, vm.ID, want)
		}
		ports[want] = vm.ID
	}
}

// Property: every VM created through the real Service gets a forward that matches its ID
// when the caller set none, and keeps the caller's forward otherwise.
func TestCreateVMSSHForwardProperty(t *testing.T) {
	e := newEnv(t)
	rapid.Check(t, func(rt *rapid.T) {
		in := validNewVM()
		userFwd := rapid.Bool().Draw(rt, "userFwd")
		if userFwd {
			in.NICs[0].HostFwd = []string{"tcp::2222-:22"}
		}
		vm, err := e.svc.CreateVM(context.Background(), in)
		if err != nil {
			rt.Fatalf("CreateVM: %v", err)
		}
		if userFwd {
			if !slices.Equal(vm.NICs[0].HostFwd, []string{"tcp::2222-:22"}) {
				rt.Fatalf("user forward lost: %v", vm.NICs[0].HostFwd)
			}
			return
		}
		want := fmt.Sprintf("tcp:127.0.0.1:%d-:22", sshPortBase+vm.ID)
		if !slices.Equal(vm.NICs[0].HostFwd, []string{want}) {
			rt.Fatalf("vm %d HostFwd = %v, want %s", vm.ID, vm.NICs[0].HostFwd, want)
		}
	})
}
