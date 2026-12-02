package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

var errNotFound = errors.New("fake store: not found")

// fakeStore is an in-memory model.Store with failure injection.
type fakeStore struct {
	mu       sync.Mutex
	vms      map[int]model.VM
	next     int
	saves    int
	failSave map[int]error // nth Save call (1-based) -> error
	failDel  error
}

func newFakeStore() *fakeStore {
	return &fakeStore{vms: map[int]model.VM{}, next: 100, failSave: map[int]error{}}
}

func (s *fakeStore) List() ([]model.VM, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.VM
	for _, v := range s.vms {
		out = append(out, v)
	}
	return out, nil
}

func (s *fakeStore) Get(id int) (model.VM, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.vms[id]
	if !ok {
		return model.VM{}, fmt.Errorf("get %d: %w", id, errNotFound)
	}
	return v, nil
}

func (s *fakeStore) Save(vm model.VM) (model.VM, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saves++
	if err := s.failSave[s.saves]; err != nil {
		return model.VM{}, err
	}
	if vm.ID == 0 {
		vm.ID = s.next
		s.next++
	}
	if vm.ID >= s.next { // like the real store: never hand out an ID that already exists
		s.next = vm.ID + 1
	}
	s.vms[vm.ID] = vm
	return vm, nil
}

func (s *fakeStore) Delete(id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failDel != nil {
		return s.failDel
	}
	if _, ok := s.vms[id]; !ok {
		return fmt.Errorf("delete %d: %w", id, errNotFound)
	}
	delete(s.vms, id)
	return nil
}

func (s *fakeStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.vms)
}

// fakeBackend records calls and simulates VM state; CreateDisk creates a real empty file.
type fakeBackend struct {
	mu          sync.Mutex
	installed   bool
	states      map[int]model.State
	calls       []string
	diskCalls   int
	failDiskAt  int // 1-based CreateDisk call that fails (0 = never)
	startErr    error
	inflight    map[int]int
	maxInflight map[int]int
	onStart     func(ctx context.Context, vm model.VM)
	lastCtx     context.Context
	snapErr     error
	info        *model.QEMUInfo // overrides the Info() derived from installed
	consoleAddr string          // returned by ConsoleAddr
	consoleErr  error           // when set, ConsoleAddr fails with it

	usage       map[string]model.DiskUsage // DiskUsage result by base file name
	usageErr    map[string]error           // DiskUsage failure by base file name
	compactErr  map[string]error           // CompactDisk failure by base file name
	onCompact   func(path string)          // runs inside CompactDisk (widens race windows)
	compactNow  int
	compactPeak int
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{installed: true, states: map[int]model.State{}, inflight: map[int]int{}, maxInflight: map[int]int{}}
}

func (b *fakeBackend) rec(s string) {
	b.mu.Lock()
	b.calls = append(b.calls, s)
	b.mu.Unlock()
}

func (b *fakeBackend) callList() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.calls...)
}

func (b *fakeBackend) setState(id int, s model.State) {
	b.mu.Lock()
	b.states[id] = s
	b.mu.Unlock()
}

func (b *fakeBackend) Installed() bool { return b.installed }
func (b *fakeBackend) Info() model.QEMUInfo {
	if b.info != nil {
		return *b.info
	}
	if !b.installed {
		return model.QEMUInfo{Source: "missing", Dir: "/qemu"}
	}
	return model.QEMUInfo{Installed: true, Source: "app", Dir: "/qemu", SystemPath: "/qemu/sys", ImgPath: "/qemu/img"}
}
func (b *fakeBackend) Version(context.Context) (string, error)     { return "v", nil }
func (b *fakeBackend) Install(context.Context, func(string)) error { return nil }

func (b *fakeBackend) Start(ctx context.Context, vm model.VM) error {
	b.mu.Lock()
	b.lastCtx = ctx
	b.inflight[vm.ID]++
	if b.inflight[vm.ID] > b.maxInflight[vm.ID] {
		b.maxInflight[vm.ID] = b.inflight[vm.ID]
	}
	hook, err := b.onStart, b.startErr
	b.mu.Unlock()
	b.rec(fmt.Sprintf("start %d", vm.ID))
	if hook != nil {
		hook(ctx, vm)
	}
	b.mu.Lock()
	b.inflight[vm.ID]--
	if err == nil {
		b.states[vm.ID] = model.StateRunning
	}
	b.mu.Unlock()
	return err
}

func (b *fakeBackend) Stop(_ context.Context, id int, force bool) error {
	b.rec(fmt.Sprintf("stop %d force=%v", id, force))
	b.setState(id, model.StateStopped)
	return nil
}
func (b *fakeBackend) Pause(_ context.Context, id int) error {
	b.rec(fmt.Sprintf("pause %d", id))
	b.setState(id, model.StatePaused)
	return nil
}
func (b *fakeBackend) Resume(_ context.Context, id int) error {
	b.rec(fmt.Sprintf("resume %d", id))
	b.setState(id, model.StateRunning)
	return nil
}
func (b *fakeBackend) Reset(_ context.Context, id int) error {
	b.rec(fmt.Sprintf("reset %d", id))
	return nil
}

func (b *fakeBackend) ConsoleAddr(id int) (string, error) {
	b.rec(fmt.Sprintf("consoleaddr %d", id))
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.consoleAddr, b.consoleErr
}

func (b *fakeBackend) Status(id int) model.Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	return model.Status{State: b.states[id]}
}

func (b *fakeBackend) CreateDisk(_ context.Context, path string, sizeGB int) error {
	b.mu.Lock()
	b.diskCalls++
	fail := b.failDiskAt != 0 && b.diskCalls == b.failDiskAt
	b.mu.Unlock()
	b.rec("createdisk " + filepath.Base(path))
	if fail {
		return errors.New("qemu-img failed")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte("qcow"), 0o600)
}

func (b *fakeBackend) DiskUsage(_ context.Context, path string) (model.DiskUsage, error) {
	b.rec("diskusage " + filepath.Base(path))
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.usageErr[filepath.Base(path)]; err != nil {
		return model.DiskUsage{}, err
	}
	return b.usage[filepath.Base(path)], nil
}
func (b *fakeBackend) CompactDisk(_ context.Context, path string) error {
	b.rec("compact " + filepath.Base(path))
	b.mu.Lock()
	b.compactNow++
	b.compactPeak = max(b.compactPeak, b.compactNow)
	hook, err := b.onCompact, b.compactErr[filepath.Base(path)]
	b.mu.Unlock()
	if hook != nil {
		hook(path)
	}
	b.mu.Lock()
	b.compactNow--
	b.mu.Unlock()
	return err
}

func (b *fakeBackend) ListSnapshots(context.Context, model.VM) ([]model.Snapshot, error) {
	return nil, nil
}
func (b *fakeBackend) CreateSnapshot(_ context.Context, vm model.VM, n string) error {
	b.rec(fmt.Sprintf("snap-create %d %s", vm.ID, n))
	return b.snapErr
}
func (b *fakeBackend) RestoreSnapshot(_ context.Context, vm model.VM, n string) error {
	b.rec(fmt.Sprintf("snap-restore %d %s", vm.ID, n))
	return b.snapErr
}
func (b *fakeBackend) DeleteSnapshot(_ context.Context, vm model.VM, n string) error {
	b.rec(fmt.Sprintf("snap-delete %d %s", vm.ID, n))
	return b.snapErr
}

type fakeHost struct{ err error }

func (h fakeHost) Sample() (model.HostInfo, error) { return model.HostInfo{Hostname: "h"}, h.err }

// counterReader yields 1,2,3,... so generated MACs are deterministic and distinct.
type counterReader struct {
	mu sync.Mutex
	n  byte
}

func (c *counterReader) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range p {
		c.n++
		p[i] = c.n
	}
	return len(p), nil
}

type failReader struct{}

func (failReader) Read([]byte) (int, error) { return 0, errors.New("entropy exhausted") }

type env struct {
	svc   *Service
	store *fakeStore
	be    *fakeBackend
	data  string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{store: newFakeStore(), be: newFakeBackend(), data: t.TempDir()}
	svc, err := New(Deps{Store: e.store, Backend: e.be, Host: fakeHost{}, DataDir: e.data, Rand: &counterReader{}})
	if err != nil {
		t.Fatal(err)
	}
	e.svc = svc
	return e
}

// seed stores a stopped VM directly (bypassing CreateVM) and returns it.
func (e *env) seed(t *testing.T, vm model.VM) model.VM {
	t.Helper()
	saved, err := e.store.Save(vm)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func validNewVM() model.VM {
	return model.VM{
		Name: "web", Sockets: 1, Cores: 2, MemoryMB: 512,
		Disks: []model.Disk{{SizeGB: 4}}, NICs: []model.NIC{{}},
	}
}

func lastTask(t *testing.T, s *Service) model.Task {
	t.Helper()
	tasks := s.Tasks(1)
	if len(tasks) != 1 {
		t.Fatal("no task recorded")
	}
	return tasks[0]
}
