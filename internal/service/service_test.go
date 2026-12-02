package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

func TestNewRequiresDeps(t *testing.T) {
	ok := Deps{Store: newFakeStore(), Backend: newFakeBackend(), Host: fakeHost{}, DataDir: t.TempDir()}
	for name, mut := range map[string]func(*Deps){
		"store": func(d *Deps) { d.Store = nil }, "backend": func(d *Deps) { d.Backend = nil },
		"host": func(d *Deps) { d.Host = nil }, "datadir": func(d *Deps) { d.DataDir = "" },
	} {
		d := ok
		mut(&d)
		if _, err := New(d); !errors.Is(err, errMissingDep) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := New(ok); err != nil {
		t.Fatal(err)
	}
}

// ---- CreateVM ----

func TestCreateVMHappyPath(t *testing.T) {
	e := newEnv(t)
	vm, err := e.svc.CreateVM(context.Background(), validNewVM())
	if err != nil {
		t.Fatal(err)
	}
	if vm.ID != 100 || len(vm.Disks) != 1 || vm.CreatedAt.IsZero() {
		t.Fatalf("vm = %+v", vm)
	}
	want := filepath.Join(e.data, "disks", "vm-100-disk-0.qcow2")
	if vm.Disks[0].Path != want || vm.Disks[0].ID != "disk0" || vm.Disks[0].Bus != "virtio" {
		t.Fatalf("disk = %+v", vm.Disks[0])
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("disk file missing: %v", err)
	}
	if mac := vm.NICs[0].MAC; !strings.HasPrefix(mac, "52:54:00:") || !macRe.MatchString(mac) {
		t.Fatalf("mac = %q", mac)
	}
	if stored, _ := e.store.Get(100); len(stored.Disks) != 1 {
		t.Fatal("stored VM lacks disks")
	}
	if tk := lastTask(t, e.svc); tk.Status != "ok" || tk.VMID != 100 || tk.Action != "create-vm" {
		t.Fatalf("task = %+v", tk)
	}
}

func TestCreateVMGeneratesDistinctMACsPerNIC(t *testing.T) {
	e := newEnv(t)
	in := validNewVM()
	in.NICs = []model.NIC{{}, {}, {MAC: "aa:bb:cc:dd:ee:ff"}}
	vm, err := e.svc.CreateVM(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if vm.NICs[0].MAC == vm.NICs[1].MAC || vm.NICs[2].MAC != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("macs = %v %v %v", vm.NICs[0].MAC, vm.NICs[1].MAC, vm.NICs[2].MAC)
	}
}

func TestCreateVMInvalidTouchesNothing(t *testing.T) {
	e := newEnv(t)
	bad := validNewVM()
	bad.Name = "bad/name"
	_, err := e.svc.CreateVM(context.Background(), bad)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
	if e.store.count() != 0 || len(e.be.callList()) != 0 {
		t.Fatal("invalid VM must not reach store or backend")
	}
	if tk := lastTask(t, e.svc); tk.Status != "error" || tk.Message == "" {
		t.Fatalf("task = %+v", tk)
	}
}

func TestCreateVMRollsBackWhenSecondDiskFails(t *testing.T) {
	e := newEnv(t)
	e.be.failDiskAt = 2
	in := validNewVM()
	in.Disks = []model.Disk{{SizeGB: 1}, {SizeGB: 1}, {SizeGB: 1}}
	if _, err := e.svc.CreateVM(context.Background(), in); err == nil {
		t.Fatal("expected error")
	}
	if e.store.count() != 0 {
		t.Fatalf("config not rolled back: %d records", e.store.count())
	}
	entries, _ := os.ReadDir(filepath.Join(e.data, "disks"))
	if len(entries) != 0 {
		t.Fatalf("orphan disk files: %v", entries)
	}
	if tk := lastTask(t, e.svc); tk.Status != "error" || !strings.Contains(tk.Message, "qemu-img failed") {
		t.Fatalf("task = %+v", tk)
	}
}

func TestCreateVMRollsBackWhenFinalSaveFails(t *testing.T) {
	e := newEnv(t)
	e.store.failSave[2] = errors.New("disk full")
	if _, err := e.svc.CreateVM(context.Background(), validNewVM()); err == nil {
		t.Fatal("expected error")
	}
	if e.store.count() != 0 {
		t.Fatal("config left behind")
	}
	if entries, _ := os.ReadDir(filepath.Join(e.data, "disks")); len(entries) != 0 {
		t.Fatalf("orphan disk files: %v", entries)
	}
}

func TestCreateVMRollbackNeverDeletesUserSuppliedDisk(t *testing.T) {
	e := newEnv(t)
	existing := filepath.Join(t.TempDir(), "mine.qcow2")
	if err := os.WriteFile(existing, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.be.failDiskAt = 1
	in := validNewVM()
	in.Disks = []model.Disk{{Path: existing, SizeGB: 1}, {SizeGB: 1}}
	if _, err := e.svc.CreateVM(context.Background(), in); err == nil {
		t.Fatal("expected error")
	}
	if b, err := os.ReadFile(existing); err != nil || string(b) != "precious" {
		t.Fatalf("user disk damaged: %q %v", b, err)
	}
}

func TestCreateVMMissingUserDiskIsInvalid(t *testing.T) {
	e := newEnv(t)
	in := validNewVM()
	in.Disks = []model.Disk{{Path: filepath.Join(t.TempDir(), "nope.qcow2"), SizeGB: 1}}
	_, err := e.svc.CreateVM(context.Background(), in)
	if !errors.Is(err, ErrInvalid) || e.store.count() != 0 {
		t.Fatalf("err=%v count=%d", err, e.store.count())
	}
}

func TestCreateVMEntropyFailureBeforeSave(t *testing.T) {
	e := newEnv(t)
	svc, _ := New(Deps{Store: e.store, Backend: e.be, Host: fakeHost{}, DataDir: e.data, Rand: failReader{}})
	if _, err := svc.CreateVM(context.Background(), validNewVM()); err == nil || e.store.count() != 0 {
		t.Fatalf("err=%v count=%d", err, e.store.count())
	}
}

func TestConcurrentCreateVMGivesDistinctDiskFiles(t *testing.T) {
	e := newEnv(t)
	const n = 20
	var wg sync.WaitGroup
	paths := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vm, err := e.svc.CreateVM(context.Background(), validNewVM())
			if err != nil {
				t.Errorf("create: %v", err)
				return
			}
			paths <- vm.Disks[0].Path
		}()
	}
	wg.Wait()
	close(paths)
	seen := map[string]bool{}
	for p := range paths {
		if seen[p] {
			t.Fatalf("two VMs share disk %s", p)
		}
		seen[p] = true
	}
	if e.store.count() != n {
		t.Fatalf("stored %d, want %d", e.store.count(), n)
	}
}

// ---- state machine ----

func TestLifecycleStateMatrix(t *testing.T) {
	all := []model.State{"", model.StateStopped, model.StateStarting, model.StateRunning,
		model.StatePaused, model.StateStopping, model.StateError}
	ops := map[string]struct {
		run     func(*Service) error
		allowed map[model.State]bool
	}{
		"start": {func(s *Service) error { return s.StartVM(context.Background(), 100) },
			map[model.State]bool{"": true, model.StateStopped: true, model.StateError: true}},
		"stop": {func(s *Service) error { return s.StopVM(context.Background(), 100, false) },
			map[model.State]bool{model.StateRunning: true}},
		"force-stop": {func(s *Service) error { return s.StopVM(context.Background(), 100, true) },
			map[model.State]bool{model.StateRunning: true, model.StatePaused: true, model.StateStarting: true, model.StateStopping: true}},
		"pause": {func(s *Service) error { return s.PauseVM(context.Background(), 100) },
			map[model.State]bool{model.StateRunning: true}},
		"resume": {func(s *Service) error { return s.ResumeVM(context.Background(), 100) },
			map[model.State]bool{model.StatePaused: true}},
		"reset": {func(s *Service) error { return s.ResetVM(context.Background(), 100) },
			map[model.State]bool{model.StateRunning: true}},
		"snapshot-create": {func(s *Service) error { return s.CreateSnapshot(context.Background(), 100, "s1") },
			map[model.State]bool{"": true, model.StateStopped: true, model.StateError: true}},
		"snapshot-restore": {func(s *Service) error { return s.RestoreSnapshot(context.Background(), 100, "s1") },
			map[model.State]bool{"": true, model.StateStopped: true, model.StateError: true}},
		"snapshot-delete": {func(s *Service) error { return s.DeleteSnapshot(context.Background(), 100, "s1") },
			map[model.State]bool{"": true, model.StateStopped: true, model.StateError: true}},
		"delete": {func(s *Service) error { return s.DeleteVM(context.Background(), 100, false) },
			map[model.State]bool{"": true, model.StateStopped: true, model.StateError: true}},
		"update": {func(s *Service) error {
			vm := validNewVM()
			vm.ID = 100
			vm.Disks = nil
			_, err := s.UpdateVM(context.Background(), vm)
			return err
		}, map[model.State]bool{"": true, model.StateStopped: true, model.StateError: true}},
		"clone": {func(s *Service) error { _, err := s.CloneVM(context.Background(), 100, "copy"); return err },
			map[model.State]bool{"": true, model.StateStopped: true, model.StateError: true}},
	}
	for name, op := range ops {
		for _, st := range all {
			t.Run(name+"/"+string(st), func(t *testing.T) {
				e := newEnv(t)
				e.seed(t, model.VM{ID: 100, Name: "seed", Sockets: 1, Cores: 1, MemoryMB: 64, OS: "other", Arch: "x86_64",
					BIOS: "seabios", Machine: "q35", Accel: "auto", Display: "sdl"})
				e.be.setState(100, st)
				before := len(e.be.callList())
				err := op.run(e.svc)
				if op.allowed[st] {
					if err != nil {
						t.Fatalf("state %q should allow %s: %v", st, name, err)
					}
					return
				}
				if !errors.Is(err, ErrBadState) {
					t.Fatalf("state %q must reject %s with ErrBadState, got %v", st, name, err)
				}
				if len(e.be.callList()) != before {
					t.Fatalf("backend was called despite rejected state: %v", e.be.callList())
				}
				if e.store.count() != 1 {
					t.Fatalf("store changed on rejected %s", name)
				}
			})
		}
	}
}

func TestStartVMQEMUMissing(t *testing.T) {
	e := newEnv(t)
	e.be.installed = false
	e.seed(t, model.VM{ID: 100, Name: "x"})
	if err := e.svc.StartVM(context.Background(), 100); !errors.Is(err, ErrQEMUMissing) {
		t.Fatalf("err = %v", err)
	}
	if len(e.be.callList()) != 0 {
		t.Fatal("backend must not start without QEMU")
	}
}

func TestStartVMUnknownID(t *testing.T) {
	e := newEnv(t)
	if err := e.svc.StartVM(context.Background(), 4242); !errors.Is(err, errNotFound) {
		t.Fatalf("err = %v", err)
	}
	if tk := lastTask(t, e.svc); tk.Status != "error" || tk.VMID != 4242 {
		t.Fatalf("task = %+v", tk)
	}
}

func TestStartVMBackendErrorRecorded(t *testing.T) {
	e := newEnv(t)
	e.seed(t, model.VM{ID: 100, Name: "x"})
	e.be.startErr = errors.New("kaboom")
	err := e.svc.StartVM(context.Background(), 100)
	if err == nil || !strings.Contains(err.Error(), "kaboom") {
		t.Fatalf("err = %v", err)
	}
	if tk := lastTask(t, e.svc); tk.Status != "error" || !strings.Contains(tk.Message, "kaboom") {
		t.Fatalf("task = %+v", tk)
	}
}

func TestStartVMGivesBackendADeadline(t *testing.T) {
	e := newEnv(t)
	e.seed(t, model.VM{ID: 100, Name: "x"})
	if err := e.svc.StartVM(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.be.lastCtx.Deadline(); !ok {
		t.Fatal("backend ctx has no timeout")
	}
}

func TestPerVMOperationsAreSerialised(t *testing.T) {
	e := newEnv(t)
	e.seed(t, model.VM{ID: 100, Name: "x"})
	e.be.onStart = func(context.Context, model.VM) { time.Sleep(20 * time.Millisecond) }
	var ok, bad atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch err := e.svc.StartVM(context.Background(), 100); {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrBadState):
				bad.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || bad.Load() != 11 {
		t.Fatalf("ok=%d badState=%d", ok.Load(), bad.Load())
	}
	if m := e.be.maxInflight[100]; m != 1 {
		t.Fatalf("backend.Start ran %d at once for the same VM", m)
	}
	e.svc.mu.Lock()
	leaked := len(e.svc.locks)
	e.svc.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("%d VM locks leaked", leaked)
	}
}

func TestDifferentVMsRunInParallel(t *testing.T) {
	e := newEnv(t)
	e.seed(t, model.VM{ID: 100, Name: "a"})
	e.seed(t, model.VM{ID: 101, Name: "b"})
	var arrived sync.WaitGroup
	arrived.Add(2)
	both := make(chan struct{})
	go func() { arrived.Wait(); close(both) }()
	e.be.onStart = func(ctx context.Context, _ model.VM) {
		arrived.Done()
		select {
		case <-both:
		case <-time.After(3 * time.Second):
		}
	}
	var wg sync.WaitGroup
	for _, id := range []int{100, 101} {
		wg.Add(1)
		go func() { defer wg.Done(); _ = e.svc.StartVM(context.Background(), id) }()
	}
	wg.Wait()
	select {
	case <-both:
	default:
		t.Fatal("operations on different VMs were serialised")
	}
}

func TestConcurrentMixedLifecycleNoRace(t *testing.T) {
	e := newEnv(t)
	e.seed(t, model.VM{ID: 100, Name: "x"})
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 5 {
			case 0:
				_ = e.svc.StartVM(ctx, 100)
			case 1:
				_ = e.svc.PauseVM(ctx, 100)
			case 2:
				_ = e.svc.ResumeVM(ctx, 100)
			case 3:
				_ = e.svc.StopVM(ctx, 100, true)
			case 4:
				_ = e.svc.DeleteVM(ctx, 100, false)
			}
			_ = e.svc.Tasks(10)
		}(i)
	}
	wg.Wait()
}

// ---- snapshots ----

func TestSnapshotInvalidNamesNeverReachBackend(t *testing.T) {
	e := newEnv(t)
	e.seed(t, model.VM{ID: 100, Name: "x"})
	for _, n := range []string{"", "a b", "a;b", "a/b", "x\n", strings.Repeat("a", 41), "é", "../x"} {
		if err := e.svc.CreateSnapshot(context.Background(), 100, n); !errors.Is(err, ErrInvalid) {
			t.Errorf("name %q: err = %v", n, err)
		}
	}
	if len(e.be.callList()) != 0 {
		t.Fatalf("backend called: %v", e.be.callList())
	}
	if tk := lastTask(t, e.svc); tk.Status != "error" {
		t.Fatalf("invalid snapshot name must leave an error task, got %+v", tk)
	}
}

func TestSnapshotBackendErrorSurfaces(t *testing.T) {
	e := newEnv(t)
	e.seed(t, model.VM{ID: 100, Name: "x"})
	e.be.snapErr = errors.New("img busy")
	if err := e.svc.CreateSnapshot(context.Background(), 100, "ok_1"); err == nil || !strings.Contains(err.Error(), "img busy") {
		t.Fatalf("err = %v", err)
	}
}

// ---- Delete ----

func diskVM(paths ...string) model.VM {
	vm := model.VM{ID: 100, Name: "x"}
	for _, p := range paths {
		vm.Disks = append(vm.Disks, model.Disk{Path: p})
	}
	return vm
}

func TestDeleteVMPurgeOnlyInsideDisksDir(t *testing.T) {
	e := newEnv(t)
	disks := filepath.Join(e.data, "disks")
	evil := filepath.Join(e.data, "disks-evil")
	for _, d := range []string{disks, evil} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	touch := func(p string) string {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	inside := touch(filepath.Join(disks, "vm-100-disk-0.qcow2"))
	outsideAbs := touch(filepath.Join(t.TempDir(), "user.qcow2"))
	sibling := touch(filepath.Join(evil, "x.qcow2"))
	parentFile := touch(filepath.Join(e.data, "important.db"))
	dotdot := disks + string(filepath.Separator) + ".." + string(filepath.Separator) + "important.db"
	dotPrefixed := touch(filepath.Join(disks, "..hidden.qcow2")) // legal file name inside disks

	e.seed(t, diskVM(inside, outsideAbs, sibling, dotdot, dotPrefixed))
	if err := e.svc.DeleteVM(context.Background(), 100, true); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{outsideAbs, sibling, parentFile} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("file outside <data>/disks was deleted: %s", p)
		}
	}
	for _, p := range []string{inside, dotPrefixed} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("file inside <data>/disks was not purged: %s", p)
		}
	}
	if e.store.count() != 0 {
		t.Fatal("config not deleted")
	}
}

func TestDeleteVMNoPurgeKeepsDisks(t *testing.T) {
	e := newEnv(t)
	disks := filepath.Join(e.data, "disks")
	_ = os.MkdirAll(disks, 0o755)
	p := filepath.Join(disks, "a.qcow2")
	_ = os.WriteFile(p, []byte("x"), 0o600)
	e.seed(t, diskVM(p))
	if err := e.svc.DeleteVM(context.Background(), 100, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal("purge=false deleted the disk")
	}
}

func TestDeleteVMActiveKeepsEverything(t *testing.T) {
	for _, st := range []model.State{model.StateRunning, model.StatePaused, model.StateStarting, model.StateStopping} {
		e := newEnv(t)
		disks := filepath.Join(e.data, "disks")
		_ = os.MkdirAll(disks, 0o755)
		p := filepath.Join(disks, "a.qcow2")
		_ = os.WriteFile(p, []byte("x"), 0o600)
		e.seed(t, diskVM(p))
		e.be.setState(100, st)
		if err := e.svc.DeleteVM(context.Background(), 100, true); !errors.Is(err, ErrBadState) {
			t.Fatalf("%s: err = %v", st, err)
		}
		if _, err := os.Stat(p); err != nil || e.store.count() != 1 {
			t.Fatalf("%s: delete of active VM removed data", st)
		}
	}
}

func TestDeleteVMUnknown(t *testing.T) {
	e := newEnv(t)
	if err := e.svc.DeleteVM(context.Background(), 5, true); !errors.Is(err, errNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestDeleteVMStoreFailureKeepsDisks(t *testing.T) {
	e := newEnv(t)
	disks := filepath.Join(e.data, "disks")
	_ = os.MkdirAll(disks, 0o755)
	p := filepath.Join(disks, "a.qcow2")
	_ = os.WriteFile(p, []byte("x"), 0o600)
	e.seed(t, diskVM(p))
	e.store.failDel = errors.New("io error")
	if err := e.svc.DeleteVM(context.Background(), 100, true); err == nil {
		t.Fatal("expected error")
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal("disk purged although config delete failed")
	}
}

// Counterexample: a disk whose Path is the disks directory itself passes the "inside disks dir"
// check (Rel == ".") and os.Remove deletes the (empty) directory.
func TestCounterexamplePurgeNeverRemovesDisksDirItself(t *testing.T) {
	e := newEnv(t)
	disks := filepath.Join(e.data, "disks")
	if err := os.MkdirAll(disks, 0o755); err != nil {
		t.Fatal(err)
	}
	e.seed(t, diskVM(disks))
	if err := e.svc.DeleteVM(context.Background(), 100, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(disks); err != nil {
		t.Fatalf("disks directory itself was removed: %v", err)
	}
}

// ---- Update / Clone ----

func TestUpdateVMPersistsAndKeepsCreatedAt(t *testing.T) {
	e := newEnv(t)
	created, err := e.svc.CreateVM(context.Background(), validNewVM())
	if err != nil {
		t.Fatal(err)
	}
	upd := created
	upd.Name, upd.CreatedAt, upd.MemoryMB = "renamed", time.Time{}, 1024
	got, err := e.svc.UpdateVM(context.Background(), upd)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "renamed" || got.MemoryMB != 1024 || !got.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("got %+v", got)
	}
}

func TestUpdateVMUnknownAndInvalid(t *testing.T) {
	e := newEnv(t)
	vm := validNewVM()
	vm.ID = 777
	if _, err := e.svc.UpdateVM(context.Background(), vm); !errors.Is(err, errNotFound) {
		t.Fatalf("err = %v", err)
	}
	created, _ := e.svc.CreateVM(context.Background(), validNewVM())
	created.Name = "bad;name"
	if _, err := e.svc.UpdateVM(context.Background(), created); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
	if stored, _ := e.store.Get(created.ID); stored.Name != "web" {
		t.Fatal("invalid update modified the stored VM")
	}
}

func TestUpdateVMRemovesNewDisksOnSaveFailure(t *testing.T) {
	e := newEnv(t)
	created, _ := e.svc.CreateVM(context.Background(), validNewVM())
	upd := created
	upd.Disks = append(append([]model.Disk(nil), created.Disks...), model.Disk{SizeGB: 2})
	e.store.failSave[e.store.saves+1] = errors.New("disk full")
	if _, err := e.svc.UpdateVM(context.Background(), upd); err == nil {
		t.Fatal("expected error")
	}
	entries, _ := os.ReadDir(filepath.Join(e.data, "disks"))
	if len(entries) != 1 {
		t.Fatalf("want only the original disk, got %v", entries)
	}
}

func TestCloneVMCopiesDisksAndRegeneratesMACs(t *testing.T) {
	e := newEnv(t)
	src, err := e.svc.CreateVM(context.Background(), validNewVM())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src.Disks[0].Path, []byte("DISKDATA"), 0o600); err != nil {
		t.Fatal(err)
	}
	cl, err := e.svc.CloneVM(context.Background(), src.ID, "copy of web")
	if err != nil {
		t.Fatal(err)
	}
	if cl.ID == src.ID || cl.Name != "copy of web" || cl.NICs[0].MAC == src.NICs[0].MAC || cl.NICs[0].MAC == "" {
		t.Fatalf("clone = %+v", cl)
	}
	if cl.Disks[0].Path == src.Disks[0].Path {
		t.Fatal("clone shares the source disk file")
	}
	if b, _ := os.ReadFile(cl.Disks[0].Path); string(b) != "DISKDATA" {
		t.Fatalf("disk content = %q", b)
	}
	if strings.Contains(cl.Disks[0].Path, "vm-"+strconv.Itoa(src.ID)+"-") {
		t.Fatalf("clone disk named after the source: %s", cl.Disks[0].Path)
	}
}

func TestCloneVMRollsBackWhenSourceDiskMissing(t *testing.T) {
	e := newEnv(t)
	in := validNewVM()
	in.Disks = []model.Disk{{SizeGB: 1}, {SizeGB: 1}}
	src, _ := e.svc.CreateVM(context.Background(), in)
	if err := os.Remove(src.Disks[1].Path); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadDir(filepath.Join(e.data, "disks"))
	if _, err := e.svc.CloneVM(context.Background(), src.ID, "c"); err == nil {
		t.Fatal("expected error")
	}
	if e.store.count() != 1 {
		t.Fatalf("clone config left behind (%d records)", e.store.count())
	}
	after, _ := os.ReadDir(filepath.Join(e.data, "disks"))
	if len(after) != len(before) {
		t.Fatalf("partial clone files left: before=%d after=%d", len(before), len(after))
	}
}

func TestCloneVMRejectsBadNameAndCancel(t *testing.T) {
	e := newEnv(t)
	src, _ := e.svc.CreateVM(context.Background(), validNewVM())
	if _, err := e.svc.CloneVM(context.Background(), src.ID, "-x;y"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.svc.CloneVM(ctx, src.ID, "ok"); err == nil {
		t.Fatal("cancelled ctx must abort the disk copy")
	}
	if e.store.count() != 1 {
		t.Fatal("cancelled clone left a config behind")
	}
}

func TestHostAndQEMUPassThrough(t *testing.T) {
	e := newEnv(t)
	if info, err := e.svc.Host(); err != nil || info.Hostname != "h" {
		t.Fatalf("%+v %v", info, err)
	}
	svc, _ := New(Deps{Store: e.store, Backend: e.be, Host: fakeHost{err: errors.New("no perf")}, DataDir: e.data})
	if _, err := svc.Host(); err == nil {
		t.Fatal("host error swallowed")
	}
	if !e.svc.QEMUInstalled() {
		t.Fatal("QEMUInstalled")
	}
	if err := e.svc.InstallQEMU(context.Background(), nil); err != nil {
		t.Fatalf("nil progress must be tolerated: %v", err)
	}
	if tk := lastTask(t, e.svc); tk.Action != "install-qemu" || tk.Status != "ok" {
		t.Fatalf("task = %+v", tk)
	}
}
