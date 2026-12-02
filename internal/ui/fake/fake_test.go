package fake

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

var ctx = context.Background()

func newEmpty() *Service { return New(WithoutSeed()) }

func okVM(name string) model.VM {
	return model.VM{Name: name, Sockets: 1, Cores: 1, MemoryMB: 512,
		Disks: []model.Disk{{SizeGB: 4}}, NICs: []model.NIC{{}}}
}

func TestSeedData(t *testing.T) {
	s := New()
	vms, err := s.ListVMs()
	if err != nil || len(vms) != 3 {
		t.Fatalf("vms=%d err=%v", len(vms), err)
	}
	for i, vm := range vms {
		if vm.ID != 100+i || len(vm.Disks) != 1 || vm.Disks[0].Path == "" || vm.NICs[0].MAC == "" {
			t.Fatalf("seed vm %d = %+v", i, vm)
		}
	}
	if st := s.VMStatus(100).State; st != model.StateRunning {
		t.Fatalf("vm100 state %v", st)
	}
	if got := New(WithoutSeed()); func() int { v, _ := got.ListVMs(); return len(v) }() != 0 {
		t.Fatal("WithoutSeed must be empty")
	}
}

func TestCreateValidation(t *testing.T) {
	s := newEmpty()
	for name, mut := range map[string]func(*model.VM){
		"empty name": func(v *model.VM) { v.Name = "" }, "mem": func(v *model.VM) { v.MemoryMB = 63 },
		"cores": func(v *model.VM) { v.Cores = 0 }, "sockets": func(v *model.VM) { v.Sockets = 0 },
	} {
		vm := okVM("a")
		mut(&vm)
		if _, err := s.CreateVM(ctx, vm); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if vms, _ := s.ListVMs(); len(vms) != 0 {
		t.Fatal("invalid VM stored")
	}
}

func TestCreateIgnoresCallerID(t *testing.T) {
	s := newEmpty()
	in := okVM("a")
	in.ID = 7
	vm, err := s.CreateVM(ctx, in)
	if err != nil || vm.ID != 100 {
		t.Fatalf("vm=%+v err=%v", vm, err)
	}
}

func TestReturnedValuesAreCopies(t *testing.T) {
	s := New()
	vm, _ := s.GetVM(100)
	vm.Disks[0].SizeGB = 9999
	vm.NICs[0].HostFwd[0] = "mutated"
	vm.Name = "mutated"
	again, _ := s.GetVM(100)
	if again.Disks[0].SizeGB == 9999 || again.NICs[0].HostFwd[0] == "mutated" || again.Name == "mutated" {
		t.Fatal("GetVM leaks internal state; UI edits would mutate the store")
	}
	list, _ := s.ListVMs()
	list[0].Disks[0].SizeGB = 1
	if again2, _ := s.GetVM(100); again2.Disks[0].SizeGB == 1 {
		t.Fatal("ListVMs leaks internal state")
	}
	in := okVM("x")
	created, _ := s.CreateVM(ctx, in)
	in.Disks[0].SizeGB = 777
	if got, _ := s.GetVM(created.ID); got.Disks[0].SizeGB == 777 {
		t.Fatal("CreateVM keeps the caller's slices")
	}
	snaps, _ := s.ListSnapshots(ctx, 100)
	snaps[0].Name = "mutated"
	if again3, _ := s.ListSnapshots(ctx, 100); again3[0].Name == "mutated" {
		t.Fatal("ListSnapshots leaks internal state")
	}
}

func TestLifecycleRules(t *testing.T) {
	s := newEmpty()
	vm, _ := s.CreateVM(ctx, okVM("a"))
	id := vm.ID
	mustErr := func(what string, err error, target error) {
		t.Helper()
		if !errors.Is(err, target) {
			t.Fatalf("%s: err = %v, want %v", what, err, target)
		}
	}
	mustErr("stop stopped", s.StopVM(ctx, id, false), ErrState)
	mustErr("pause stopped", s.PauseVM(ctx, id), ErrState)
	mustErr("resume stopped", s.ResumeVM(ctx, id), ErrState)
	mustErr("reset stopped", s.ResetVM(ctx, id), ErrState)
	if err := s.StartVM(ctx, id); err != nil {
		t.Fatal(err)
	}
	mustErr("double start", s.StartVM(ctx, id), ErrState)
	mustErr("delete running", s.DeleteVM(ctx, id, false), ErrState)
	if err := s.PauseVM(ctx, id); err != nil {
		t.Fatal(err)
	}
	mustErr("double pause", s.PauseVM(ctx, id), ErrState)
	if err := s.ResumeVM(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := s.StopVM(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteVM(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	mustErr("get deleted", func() error { _, e := s.GetVM(id); return e }(), ErrNotFound)
	mustErr("start deleted", s.StartVM(ctx, id), ErrNotFound)
	if st := s.VMStatus(id); st.State != model.StateStopped || st.PID != 0 {
		t.Fatalf("status of unknown id = %+v", st)
	}
}

func TestTransitionStatesAndTimerRace(t *testing.T) {
	s := New(WithoutSeed(), WithTransition(30*time.Millisecond))
	vm, _ := s.CreateVM(ctx, okVM("a"))
	if err := s.StartVM(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	if st := s.VMStatus(vm.ID).State; st != model.StateStarting {
		t.Fatalf("state = %v, want starting", st)
	}
	time.Sleep(120 * time.Millisecond)
	if st := s.VMStatus(vm.ID).State; st != model.StateRunning {
		t.Fatalf("state = %v, want running", st)
	}
	if err := s.StopVM(ctx, vm.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteVM(ctx, vm.ID, false); !errors.Is(err, ErrState) {
		t.Fatalf("delete while stopping: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	if st := s.VMStatus(vm.ID).State; st != model.StateStopped {
		t.Fatalf("state = %v, want stopped", st)
	}
}

func TestTaskBookkeeping(t *testing.T) {
	s := newEmpty()
	vm, _ := s.CreateVM(ctx, okVM("a"))
	_ = s.StopVM(ctx, vm.ID, false) // fails: stopped
	_ = s.StartVM(ctx, vm.ID)
	tasks := s.Tasks(0)
	if len(tasks) != 3 || tasks[0].Action != "Start" || tasks[0].Status != "ok" ||
		tasks[1].Status != "error" || tasks[1].Message == "" || tasks[2].Action != "Create VM" {
		t.Fatalf("tasks = %+v", tasks)
	}
	for i := 1; i < len(tasks); i++ {
		if tasks[i-1].ID <= tasks[i].ID {
			t.Fatal("tasks not newest first")
		}
	}
	if got := s.Tasks(2); len(got) != 2 {
		t.Fatalf("limit ignored: %d", len(got))
	}
	for _, tk := range tasks {
		if tk.Status == "running" {
			t.Fatalf("task left running: %+v", tk)
		}
	}
}

func TestFaultInjection(t *testing.T) {
	s := New()
	boom := errors.New("boom")
	for _, m := range []string{"ListVMs", "GetVM", "ListSnapshots", "Host", "StartVM"} {
		s.SetFault(m, boom)
	}
	if _, err := s.ListVMs(); !errors.Is(err, boom) {
		t.Fatal("ListVMs fault")
	}
	if _, err := s.GetVM(100); !errors.Is(err, boom) {
		t.Fatal("GetVM fault")
	}
	if _, err := s.Host(); !errors.Is(err, boom) {
		t.Fatal("Host fault")
	}
	if err := s.StartVM(ctx, 102); !errors.Is(err, boom) {
		t.Fatalf("StartVM fault: %v", err)
	}
	if tk := s.Tasks(1)[0]; tk.Status != "error" || tk.Message != "boom" {
		t.Fatalf("faulted call must record an error task, got %+v", tk)
	}
	if st := s.VMStatus(102).State; st != model.StateStopped && st != model.StatePaused {
		t.Fatalf("faulted start changed state to %v", st)
	}
	s.SetFault("ListVMs", nil)
	if _, err := s.ListVMs(); err != nil {
		t.Fatal("fault not cleared")
	}
}

func TestQEMUNotInstalledBlocksLifecycleOnly(t *testing.T) {
	s := New(WithQEMUInstalled(false))
	if err := s.StartVM(ctx, 101); !errors.Is(err, ErrNoQEMU) {
		t.Fatalf("err = %v", err)
	}
	if _, err := s.QEMUVersion(ctx); !errors.Is(err, ErrNoQEMU) {
		t.Fatalf("version err = %v", err)
	}
	if _, err := s.CreateVM(ctx, okVM("still works")); err != nil {
		t.Fatalf("create must work without qemu: %v", err)
	}
	s2 := New(WithQEMUInstalled(false), WithInstallStepDelay(time.Millisecond))
	var lines []string
	if err := s2.InstallQEMU(ctx, func(l string) { lines = append(lines, l) }); err != nil || len(lines) == 0 || !s2.QEMUInstalled() {
		t.Fatalf("install: err=%v lines=%d installed=%v", err, len(lines), s2.QEMUInstalled())
	}
	if err := s2.InstallQEMU(ctx, nil); err != nil {
		t.Fatalf("nil progress callback must be tolerated: %v", err)
	}
}

func TestInstallQEMUCancelAndFault(t *testing.T) {
	s := New(WithQEMUInstalled(false), WithInstallStepDelay(time.Hour))
	c, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := s.InstallQEMU(c, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if s.QEMUInstalled() {
		t.Fatal("cancelled install must not mark installed")
	}
	s2 := New(WithQEMUInstalled(false), WithInstallStepDelay(time.Millisecond))
	s2.SetFault("InstallQEMU", errors.New("net down"))
	if err := s2.InstallQEMU(ctx, nil); err == nil || s2.QEMUInstalled() {
		t.Fatalf("fault ignored: %v", err)
	}
}

func TestLatencyHonoursContext(t *testing.T) {
	s := New(WithoutSeed(), WithLatency(time.Hour))
	c, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	begin := time.Now()
	if _, err := s.CreateVM(c, okVM("a")); !errors.Is(err, context.DeadlineExceeded) || time.Since(begin) > 5*time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(begin))
	}
}

func TestSnapshots(t *testing.T) {
	s := newEmpty()
	vm, _ := s.CreateVM(ctx, okVM("a"))
	if err := s.CreateSnapshot(ctx, vm.ID, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSnapshot(ctx, vm.ID, "s1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate: %v", err)
	}
	if err := s.CreateSnapshot(ctx, vm.ID, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty: %v", err)
	}
	if err := s.RestoreSnapshot(ctx, vm.ID, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restore missing: %v", err)
	}
	if err := s.DeleteSnapshot(ctx, vm.ID, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing: %v", err)
	}
	if err := s.CreateSnapshot(ctx, 9999, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown vm: %v", err)
	}
	_ = s.StartVM(ctx, vm.ID)
	if err := s.RestoreSnapshot(ctx, vm.ID, "s1"); !errors.Is(err, ErrState) {
		t.Fatalf("restore while running: %v", err)
	}
	_ = s.StopVM(ctx, vm.ID, true)
	if err := s.DeleteSnapshot(ctx, vm.ID, "s1"); err != nil {
		t.Fatal(err)
	}
	if snaps, _ := s.ListSnapshots(ctx, vm.ID); len(snaps) != 0 {
		t.Fatalf("snaps = %v", snaps)
	}
}

func TestCloneRegeneratesMACAndPath(t *testing.T) {
	s := New()
	// Clone needs a stopped source (parity with the real service).
	if err := s.StopVM(ctx, 100, true); err != nil {
		t.Fatal(err)
	}
	cl, err := s.CloneVM(ctx, 100, "copy")
	if err != nil {
		t.Fatal(err)
	}
	src, _ := s.GetVM(100)
	if cl.ID == src.ID || cl.NICs[0].MAC == src.NICs[0].MAC || cl.Disks[0].Path == src.Disks[0].Path || cl.Name != "copy" {
		t.Fatalf("clone=%+v src=%+v", cl, src)
	}
	if _, err := s.CloneVM(ctx, 100, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty name: %v", err)
	}
	if _, err := s.CloneVM(ctx, 555, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
}

func TestConcurrentUseNoRace(t *testing.T) {
	s := New(WithTransition(time.Millisecond), WithInstallStepDelay(time.Millisecond))
	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				id := 100 + (g+i)%3
				switch (g + i) % 8 {
				case 0:
					_ = s.StartVM(ctx, id)
				case 1:
					_ = s.StopVM(ctx, id, i%2 == 0)
				case 2:
					_ = s.PauseVM(ctx, id)
				case 3:
					_ = s.ResumeVM(ctx, id)
				case 4:
					_, _ = s.CreateVM(ctx, okVM("c"))
				case 5:
					_, _ = s.ListVMs()
					_ = s.VMStatus(id)
				case 6:
					_, _ = s.Host()
					_ = s.Tasks(10)
				case 7:
					_ = s.CreateSnapshot(ctx, id, "s"+string(rune('a'+i%5)))
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestHostBounds(t *testing.T) {
	s := New()
	for i := 0; i < 2000; i++ {
		h, err := s.Host()
		if err != nil || h.CPUPct < 0 || h.CPUPct > 100 || h.MemUsedMB > h.MemTotalMB || h.MemUsedMB < 0 {
			t.Fatalf("host = %+v err=%v", h, err)
		}
	}
}

// Random operation sequences must preserve the fake's invariants.
func TestRandomOperationSequencesKeepInvariants(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		s := New(WithoutSeed())
		var ids []int
		pick := func() int {
			if len(ids) == 0 || rapid.Bool().Draw(rt, "unknown") {
				return 9999
			}
			return rapid.SampledFrom(ids).Draw(rt, "id")
		}
		rt.Repeat(map[string]func(*rapid.T){
			"create": func(rt *rapid.T) {
				vm, err := s.CreateVM(ctx, okVM(rapid.StringMatching(`[a-z]{1,8}`).Draw(rt, "n")))
				if err != nil || vm.ID < 100 {
					rt.Fatalf("create: %+v %v", vm, err)
				}
				ids = append(ids, vm.ID)
			},
			"start":  func(rt *rapid.T) { _ = s.StartVM(ctx, pick()) },
			"stop":   func(rt *rapid.T) { _ = s.StopVM(ctx, pick(), rapid.Bool().Draw(rt, "f")) },
			"pause":  func(rt *rapid.T) { _ = s.PauseVM(ctx, pick()) },
			"resume": func(rt *rapid.T) { _ = s.ResumeVM(ctx, pick()) },
			"delete": func(rt *rapid.T) { _ = s.DeleteVM(ctx, pick(), true) },
			"clone":  func(rt *rapid.T) { _, _ = s.CloneVM(ctx, pick(), "c") },
			"": func(rt *rapid.T) {
				vms, _ := s.ListVMs()
				seen := map[int]bool{}
				macs := map[string]bool{}
				for _, vm := range vms {
					if seen[vm.ID] || vm.ID < 100 {
						rt.Fatalf("duplicate or low id %d", vm.ID)
					}
					seen[vm.ID] = true
					for _, n := range vm.NICs {
						if macs[n.MAC] {
							rt.Fatalf("duplicate MAC %s", n.MAC)
						}
						macs[n.MAC] = true
					}
					st := s.VMStatus(vm.ID)
					switch st.State {
					case model.StateStopped, model.StateRunning, model.StatePaused:
					default:
						rt.Fatalf("unexpected state %v with zero transition", st.State)
					}
					if (st.State == model.StateStopped) != (st.PID == 0) {
						rt.Fatalf("state %v with pid %d", st.State, st.PID)
					}
				}
				tasks := s.Tasks(0)
				for i, tk := range tasks {
					if tk.Status == "running" {
						rt.Fatalf("running task left over: %+v", tk)
					}
					if i > 0 && tasks[i-1].ID <= tk.ID {
						rt.Fatal("tasks not strictly newest first")
					}
				}
			},
		})
	})
}

// Parity with the real service (internal/service): the fake must reject what the real one rejects,
// otherwise the UI is developed against behaviour that does not exist in production.
func TestParityWithRealServiceStateRules(t *testing.T) {
	s := New() // vm 102 is paused, vm 100 running
	if err := s.StopVM(ctx, 102, false); err == nil {
		t.Error("graceful stop of a PAUSED vm: real service rejects (ErrBadState), fake accepts")
	}
	if err := s.CreateSnapshot(ctx, 100, "while-running"); err == nil {
		t.Error("snapshot-create on a RUNNING vm: real service rejects (ErrBadState), fake accepts")
	}
	if err := s.DeleteSnapshot(ctx, 100, "clean-install"); err == nil {
		t.Error("snapshot-delete on a RUNNING vm: real service rejects (ErrBadState), fake accepts")
	}
	if _, err := s.UpdateVM(ctx, mustGet(t, s, 100)); err == nil {
		t.Error("update of a RUNNING vm: real service rejects (ErrBadState), fake accepts")
	}
	if _, err := s.CloneVM(ctx, 100, "c"); err == nil {
		t.Error("clone of a RUNNING vm: real service rejects (ErrBadState), fake accepts")
	}
}

func TestParityTaskLogIsBounded(t *testing.T) {
	s := newEmpty()
	vm, _ := s.CreateVM(ctx, okVM("a"))
	for i := 0; i < 700; i++ {
		_ = s.StopVM(ctx, vm.ID, false)
	}
	if n := len(s.Tasks(0)); n > 500 {
		t.Errorf("fake keeps %d tasks; real service caps the log at 500", n)
	}
}

func mustGet(t *testing.T, s *Service, id int) model.VM {
	t.Helper()
	vm, err := s.GetVM(id)
	if err != nil {
		t.Fatal(err)
	}
	return vm
}
