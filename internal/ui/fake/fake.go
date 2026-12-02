// Package fake provides an in-memory model.Service for running the UI without
// QEMU and for tests. It simulates VM lifecycle, snapshots, tasks and host load.
package fake

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// Compile-time proof that Service satisfies the facade the UI depends on.
var _ model.Service = (*Service)(nil)

// Errors returned by the fake for invalid requests; tests can match them with errors.Is.
var (
	ErrNotFound = errors.New("vm not found")
	ErrInvalid  = errors.New("invalid argument")
	ErrState    = errors.New("invalid vm state")
	ErrNoQEMU   = errors.New("qemu is not installed")
)

// Option customises a Service.
type Option func(*Service)

// WithQEMUInstalled sets the initial value reported by QEMUInstalled.
func WithQEMUInstalled(installed bool) Option {
	return func(s *Service) { s.installed = installed }
}

// WithClock injects the time source (deterministic tests).
func WithClock(now func() time.Time) Option {
	return func(s *Service) { s.now = now }
}

// WithoutSeed starts with no VMs (empty-state testing).
func WithoutSeed() Option {
	return func(s *Service) { s.seed = false }
}

// WithLatency delays every mutating call, so loading states become visible.
func WithLatency(d time.Duration) Option {
	return func(s *Service) { s.latency = d }
}

// WithTransition makes start/stop pass through starting/stopping for d.
// Zero (default) switches state immediately, which keeps tests deterministic.
func WithTransition(d time.Duration) Option {
	return func(s *Service) { s.transition = d }
}

// WithInstallStepDelay sets the pause between InstallQEMU progress lines.
func WithInstallStepDelay(d time.Duration) Option {
	return func(s *Service) { s.installStep = d }
}

// maxTasks bounds the task log, as the real service does.
const maxTasks = 500

type record struct {
	vm        model.VM
	state     model.State
	startedAt time.Time
	snaps     []model.Snapshot
	actual    []int64 // on-host bytes per disk; filled lazily by diskActualLocked
}

// Service is a thread-safe in-memory model.Service.
type Service struct {
	mu          sync.Mutex
	vms         map[int]*record
	tasks       []model.Task
	nextTask    int
	installed   bool
	seed        bool
	faults      map[string]error
	cpu         float64
	rng         *rand.Rand
	bootedAt    time.Time
	now         func() time.Time
	latency     time.Duration
	transition  time.Duration
	installStep time.Duration
	consoles    map[int]*rfbServer // loopback test-pattern VNC servers, started lazily
}

// New builds a fake service pre-filled with three demo VMs unless WithoutSeed is given.
func New(opts ...Option) *Service {
	s := &Service{
		vms:         map[int]*record{},
		installed:   true,
		seed:        true,
		faults:      map[string]error{},
		consoles:    map[int]*rfbServer{},
		cpu:         20,
		rng:         rand.New(rand.NewPCG(1, 2)),
		now:         time.Now,
		installStep: 250 * time.Millisecond,
	}
	for _, o := range opts {
		o(s)
	}
	s.bootedAt = s.now().Add(-36 * time.Hour)
	if s.seed {
		s.seedData()
	}
	return s
}

// SetFault makes the named Service method (e.g. "StartVM") fail with err; nil clears it.
func (s *Service) SetFault(method string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.faults, method)
		return
	}
	s.faults[method] = err
}

func (s *Service) seedData() {
	mk := func(name, osName string, mem, cores int, display string, vnc int, gb int) model.VM {
		return model.VM{
			Name: name, OS: osName, Arch: "x86_64", Sockets: 1, Cores: cores, MemoryMB: mem,
			BIOS: "seabios", Machine: "q35", Accel: "auto", Display: display, VNCPort: vnc,
			Disks: []model.Disk{{ID: "disk0", SizeGB: gb, Bus: "virtio"}},
			NICs:  []model.NIC{{Model: "virtio-net-pci", HostFwd: []string{"tcp::2222-:22"}}},
		}
	}
	a, _ := s.insert(mk("ubuntu-server", "linux", 4096, 4, "vnc", 5901, 32))
	b, _ := s.insert(mk("win11-dev", "windows", 8192, 4, "embedded", 0, 64))
	c, _ := s.insert(mk("debian-test", "linux", 2048, 2, "none", 0, 16))
	// Distinct host ports so the Network tab does not show colliding forwards.
	s.vms[b.ID].vm.NICs[0].HostFwd = []string{"tcp::2223-:22", "tcp::3389-:3389"}
	s.vms[c.ID].vm.NICs[0].HostFwd = []string{"tcp::2224-:22"}
	s.vms[a.ID].state, s.vms[a.ID].startedAt = model.StateRunning, s.now().Add(-95*time.Minute)
	s.vms[c.ID].state, s.vms[c.ID].startedAt = model.StatePaused, s.now().Add(-10*time.Minute)
	s.vms[a.ID].snaps = []model.Snapshot{{Name: "clean-install", CreatedAt: s.now().Add(-72 * time.Hour), SizeBytes: 1 << 30}}
	_ = b
}

// insert assigns an ID (>=100), fills defaults and stores the VM. Caller holds mu (or is New).
func (s *Service) insert(vm model.VM) (model.VM, error) {
	id := 100
	for {
		if _, used := s.vms[id]; !used {
			break
		}
		id++
	}
	vm.ID = id
	for i := range vm.Disks {
		if vm.Disks[i].ID == "" {
			vm.Disks[i].ID = fmt.Sprintf("disk%d", i)
		}
		if vm.Disks[i].Path == "" {
			vm.Disks[i].Path = fmt.Sprintf("/fake/data/vm-%d-disk-%d.qcow2", id, i)
		}
	}
	for i := range vm.NICs {
		if vm.NICs[i].MAC == "" {
			vm.NICs[i].MAC = fmt.Sprintf("52:54:00:%02x:%02x:%02x", id&0xff, i, s.rng.IntN(256))
		}
	}
	if vm.CreatedAt.IsZero() {
		vm.CreatedAt = s.now()
	}
	s.vms[id] = &record{vm: vm, state: model.StateStopped}
	return vm, nil
}

func validate(vm model.VM) error {
	switch {
	case vm.Name == "":
		return fmt.Errorf("%w: name is required", ErrInvalid)
	case vm.MemoryMB < 64:
		return fmt.Errorf("%w: memory must be at least 64 MB", ErrInvalid)
	case vm.Cores < 1 || vm.Sockets < 1:
		return fmt.Errorf("%w: need at least 1 socket and 1 core", ErrInvalid)
	}
	return nil
}

// begin applies the injected fault and latency, and records a running task.
func (s *Service) begin(ctx context.Context, method string, vmid int, action string) (int, error) {
	if s.latency > 0 {
		select {
		case <-time.After(s.latency):
		case <-ctx.Done():
			return 0, fmt.Errorf("%s: %w", method, ctx.Err())
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextTask++
	t := model.Task{ID: s.nextTask, Time: s.now(), VMID: vmid, Action: action, Status: "running"}
	s.tasks = append(s.tasks, t)
	if len(s.tasks) > maxTasks {
		s.tasks = append([]model.Task(nil), s.tasks[len(s.tasks)-maxTasks:]...)
	}
	if err := s.faults[method]; err != nil {
		s.finishLocked(t.ID, err)
		return 0, err
	}
	return t.ID, nil
}

func (s *Service) finishLocked(taskID int, err error) {
	for i := range s.tasks {
		if s.tasks[i].ID != taskID {
			continue
		}
		if err != nil {
			s.tasks[i].Status, s.tasks[i].Message = "error", err.Error()
		} else {
			s.tasks[i].Status, s.tasks[i].Message = "ok", "OK"
		}
	}
}

// do runs fn under the lock between begin and finish so every call leaves a task.
func (s *Service) do(ctx context.Context, method string, vmid int, action string, fn func() error) error {
	if !s.QEMUInstalledFlag() && method != "CreateVM" && method != "UpdateVM" && method != "DeleteVM" && method != "CloneVM" {
		return fmt.Errorf("%s: %w", method, ErrNoQEMU)
	}
	id, err := s.begin(ctx, method, vmid, action)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = fn()
	s.finishLocked(id, err)
	return err
}

// QEMUInstalledFlag is the lock-taking accessor used internally and by tests.
func (s *Service) QEMUInstalledFlag() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.installed
}

func (s *Service) get(id int) (*record, error) {
	r, ok := s.vms[id]
	if !ok {
		return nil, fmt.Errorf("%w: %d", ErrNotFound, id)
	}
	return r, nil
}

// ListVMs returns all VMs ordered by ID.
func (s *Service) ListVMs() ([]model.VM, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.faults["ListVMs"]; err != nil {
		return nil, err
	}
	out := make([]model.VM, 0, len(s.vms))
	for _, r := range s.vms {
		out = append(out, cloneVM(r.vm))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// GetVM returns one VM.
func (s *Service) GetVM(id int) (model.VM, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.faults["GetVM"]; err != nil {
		return model.VM{}, err
	}
	r, err := s.get(id)
	if err != nil {
		return model.VM{}, err
	}
	return cloneVM(r.vm), nil
}

// CreateVM validates and stores a new VM.
func (s *Service) CreateVM(ctx context.Context, vm model.VM) (model.VM, error) {
	var out model.VM
	err := s.do(ctx, "CreateVM", 0, "Create VM", func() error {
		if err := validate(vm); err != nil {
			return err
		}
		vm.ID = 0
		var err error
		out, err = s.insert(cloneVM(vm))
		return err
	})
	return out, err
}

// UpdateVM replaces the configuration of an existing VM.
func (s *Service) UpdateVM(ctx context.Context, vm model.VM) (model.VM, error) {
	var out model.VM
	err := s.do(ctx, "UpdateVM", vm.ID, "Update VM", func() error {
		r, err := s.get(vm.ID)
		if err != nil {
			return err
		}
		if err := requireOff(r, "edit"); err != nil {
			return err
		}
		if err := validate(vm); err != nil {
			return err
		}
		vm.CreatedAt = r.vm.CreatedAt
		r.vm = cloneVM(vm)
		out = cloneVM(r.vm)
		return nil
	})
	return out, err
}

// CloneVM copies a VM under a new ID and name.
func (s *Service) CloneVM(ctx context.Context, id int, newName string) (model.VM, error) {
	var out model.VM
	err := s.do(ctx, "CloneVM", id, "Clone VM", func() error {
		r, err := s.get(id)
		if err != nil {
			return err
		}
		if err := requireOff(r, "clone"); err != nil {
			return err
		}
		if newName == "" {
			return fmt.Errorf("%w: new name is required", ErrInvalid)
		}
		c := cloneVM(r.vm)
		c.Name = newName
		for i := range c.Disks {
			c.Disks[i].Path = ""
		}
		for i := range c.NICs {
			c.NICs[i].MAC = ""
		}
		out, err = s.insert(c)
		return err
	})
	return out, err
}

// DeleteVM removes a stopped VM.
func (s *Service) DeleteVM(ctx context.Context, id int, purgeDisks bool) error {
	return s.do(ctx, "DeleteVM", id, "Delete VM", func() error {
		r, err := s.get(id)
		if err != nil {
			return err
		}
		if r.state != model.StateStopped && r.state != model.StateError {
			return fmt.Errorf("%w: stop VM %d before deleting it", ErrState, id)
		}
		delete(s.vms, id)
		return nil
	})
}

// ConsoleAddr returns the address of a local test-pattern VNC server for a
// running VM with an embedded or vnc display, mimicking the real backend.
func (s *Service) ConsoleAddr(id int) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.faults["ConsoleAddr"]; err != nil {
		return "", err
	}
	r, err := s.get(id)
	if err != nil {
		return "", err
	}
	if r.state != model.StateRunning && r.state != model.StatePaused {
		s.closeConsoleLocked(id)
		return "", fmt.Errorf("%w: VM %d is not running", ErrState, id)
	}
	if r.vm.Display != "embedded" && r.vm.Display != "vnc" {
		return "", fmt.Errorf("%w: VM %d has no VNC display (display is %q)", ErrInvalid, id, r.vm.Display)
	}
	if srv, ok := s.consoles[id]; ok {
		return srv.Addr(), nil
	}
	srv, err := newRFBServer(r.vm.Name)
	if err != nil {
		return "", err
	}
	s.consoles[id] = srv
	return srv.Addr(), nil
}

func (s *Service) closeConsoleLocked(id int) {
	if srv, ok := s.consoles[id]; ok {
		_ = srv.Close()
		delete(s.consoles, id)
	}
}

// Close stops every test VNC server started by ConsoleAddr.
func (s *Service) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.consoles {
		s.closeConsoleLocked(id)
	}
}

// StartVM boots a stopped VM.
func (s *Service) StartVM(ctx context.Context, id int) error {
	return s.do(ctx, "StartVM", id, "Start", func() error {
		r, err := s.get(id)
		if err != nil {
			return err
		}
		if r.state != model.StateStopped && r.state != model.StateError {
			return fmt.Errorf("%w: VM %d is already %s", ErrState, id, r.state)
		}
		r.startedAt = s.now()
		s.moveLocked(r, model.StateStarting, model.StateRunning)
		return nil
	})
}

// StopVM requests an ACPI shutdown, or kills the VM when force is set.
func (s *Service) StopVM(ctx context.Context, id int, force bool) error {
	action := "Shutdown"
	if force {
		action = "Stop"
	}
	return s.do(ctx, "StopVM", id, action, func() error {
		r, err := s.get(id)
		if err != nil {
			return err
		}
		if r.state != model.StateRunning && !(force && r.state == model.StatePaused) {
			return fmt.Errorf("%w: VM %d is %s", ErrState, id, r.state)
		}
		s.moveLocked(r, model.StateStopping, model.StateStopped)
		return nil
	})
}

// moveLocked goes to the transient state, then to final after the transition delay.
func (s *Service) moveLocked(r *record, transient, final model.State) {
	if s.transition <= 0 {
		r.state = final
		return
	}
	r.state = transient
	time.AfterFunc(s.transition, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.state == transient {
			r.state = final
		}
	})
}

// PauseVM suspends a running VM.
func (s *Service) PauseVM(ctx context.Context, id int) error {
	return s.transitionState(ctx, "PauseVM", id, "Pause", model.StateRunning, model.StatePaused)
}

// ResumeVM resumes a paused VM.
func (s *Service) ResumeVM(ctx context.Context, id int) error {
	return s.transitionState(ctx, "ResumeVM", id, "Resume", model.StatePaused, model.StateRunning)
}

func (s *Service) transitionState(ctx context.Context, method string, id int, action string, from, to model.State) error {
	return s.do(ctx, method, id, action, func() error {
		r, err := s.get(id)
		if err != nil {
			return err
		}
		if r.state != from {
			return fmt.Errorf("%w: VM %d is %s, expected %s", ErrState, id, r.state, from)
		}
		r.state = to
		return nil
	})
}

// ResetVM hard-resets a running VM (uptime restarts).
func (s *Service) ResetVM(ctx context.Context, id int) error {
	return s.do(ctx, "ResetVM", id, "Reset", func() error {
		r, err := s.get(id)
		if err != nil {
			return err
		}
		if r.state != model.StateRunning {
			return fmt.Errorf("%w: VM %d is not running", ErrState, id)
		}
		r.startedAt = s.now()
		return nil
	})
}

// VMStatus reports the live status of a VM; unknown IDs read as stopped.
func (s *Service) VMStatus(id int) model.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.vms[id]
	if !ok {
		return model.Status{State: model.StateStopped}
	}
	st := model.Status{State: r.state}
	if r.state == model.StateRunning || r.state == model.StatePaused {
		st.PID = 4000 + id
		st.Uptime = s.now().Sub(r.startedAt)
		st.MemUsedMB = r.vm.MemoryMB * 6 / 10
		if r.state == model.StateRunning {
			st.CPUPct = float64(5 + (id*7+int(s.now().Unix()))%40)
		}
	}
	return st
}

// ListSnapshots returns snapshots of a VM, oldest first.
func (s *Service) ListSnapshots(ctx context.Context, id int) ([]model.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.faults["ListSnapshots"]; err != nil {
		return nil, err
	}
	r, err := s.get(id)
	if err != nil {
		return nil, err
	}
	return append([]model.Snapshot(nil), r.snaps...), nil
}

// CreateSnapshot adds a snapshot with a unique, non-empty name.
func (s *Service) CreateSnapshot(ctx context.Context, id int, name string) error {
	return s.do(ctx, "CreateSnapshot", id, "Snapshot "+name, func() error {
		r, err := s.get(id)
		if err != nil {
			return err
		}
		if err := requireOff(r, "snapshot"); err != nil {
			return err
		}
		if name == "" {
			return fmt.Errorf("%w: snapshot name is required", ErrInvalid)
		}
		if indexSnap(r.snaps, name) >= 0 {
			return fmt.Errorf("%w: snapshot %q already exists", ErrInvalid, name)
		}
		size := int64(256+len(r.snaps)*128) << 20
		r.snaps = append(r.snaps, model.Snapshot{Name: name, CreatedAt: s.now(), SizeBytes: size})
		return nil
	})
}

// RestoreSnapshot rolls a stopped VM back to a snapshot.
func (s *Service) RestoreSnapshot(ctx context.Context, id int, name string) error {
	return s.do(ctx, "RestoreSnapshot", id, "Rollback "+name, func() error {
		r, err := s.get(id)
		if err != nil {
			return err
		}
		if indexSnap(r.snaps, name) < 0 {
			return fmt.Errorf("%w: snapshot %q", ErrNotFound, name)
		}
		if err := requireOff(r, "roll back"); err != nil {
			return err
		}
		return nil
	})
}

// DeleteSnapshot removes a snapshot.
func (s *Service) DeleteSnapshot(ctx context.Context, id int, name string) error {
	return s.do(ctx, "DeleteSnapshot", id, "Delete snapshot "+name, func() error {
		r, err := s.get(id)
		if err != nil {
			return err
		}
		if err := requireOff(r, "delete a snapshot of"); err != nil {
			return err
		}
		i := indexSnap(r.snaps, name)
		if i < 0 {
			return fmt.Errorf("%w: snapshot %q", ErrNotFound, name)
		}
		r.snaps = append(r.snaps[:i], r.snaps[i+1:]...)
		return nil
	})
}

// requireOff mirrors the real service: config/snapshot changes need a stopped VM.
func requireOff(r *record, what string) error {
	if r.state != model.StateStopped && r.state != model.StateError {
		return fmt.Errorf("%w: stop VM %d before trying to %s it", ErrState, r.vm.ID, what)
	}
	return nil
}

func indexSnap(snaps []model.Snapshot, name string) int {
	for i, sn := range snaps {
		if sn.Name == name {
			return i
		}
	}
	return -1
}

// Host samples a random-walk CPU load and memory derived from running VMs.
func (s *Service) Host() (model.HostInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.faults["Host"]; err != nil {
		return model.HostInfo{}, err
	}
	s.cpu += (s.rng.Float64()*2-1)*8 + (35-s.cpu)*0.05
	s.cpu = min(max(s.cpu, 2), 98)
	used := 3072
	for _, r := range s.vms {
		if r.state == model.StateRunning || r.state == model.StatePaused {
			used += r.vm.MemoryMB
		}
	}
	return model.HostInfo{
		Hostname: "virtualos-dev", OS: "fake/amd64", CPUModel: "Fake CPU @ 3.40GHz", CPUCores: 8,
		CPUPct: s.cpu, MemTotalMB: 32768, MemUsedMB: min(used, 32768),
		DiskTotalGB: 1000, DiskUsedGB: 420, Uptime: s.now().Sub(s.bootedAt),
	}, nil
}

// Tasks returns the newest tasks first, at most limit (all when limit <= 0).
func (s *Service) Tasks(limit int) []model.Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.tasks)
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]model.Task, 0, n)
	for i := len(s.tasks) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, s.tasks[i])
	}
	return out
}

// QEMUInstalled reports the simulated install state.
func (s *Service) QEMUInstalled() bool { return s.QEMUInstalledFlag() }

// QEMUInfo reports a simulated QEMU location consistent with the installed flag.
func (s *Service) QEMUInfo() model.QEMUInfo {
	dir := filepath.Join(os.TempDir(), "virtualos-fake", "qemu")
	if !s.QEMUInstalledFlag() {
		return model.QEMUInfo{Source: "missing", Dir: dir}
	}
	return model.QEMUInfo{
		Installed: true, Source: "app", Dir: dir,
		SystemPath: filepath.Join(dir, "qemu-system-x86_64"), ImgPath: filepath.Join(dir, "qemu-img"),
	}
}

// AppPaths reports simulated application folders under the OS temp dir.
func (s *Service) AppPaths() model.AppPaths {
	root := filepath.Join(os.TempDir(), "virtualos-fake")
	return model.AppPaths{
		DataDir: root, DisksDir: filepath.Join(root, "disks"), VMsDir: filepath.Join(root, "vms"),
		LogFile: filepath.Join(root, "logs", "virtualos.log"),
	}
}

// QEMUVersion returns a fixed version, or ErrNoQEMU when not installed.
func (s *Service) QEMUVersion(ctx context.Context) (string, error) {
	if !s.QEMUInstalledFlag() {
		return "", ErrNoQEMU
	}
	return "QEMU emulator version 9.2.0 (fake)", nil
}

// InstallQEMU simulates a download/install, streaming progress lines.
func (s *Service) InstallQEMU(ctx context.Context, progress func(string)) error {
	s.mu.Lock()
	fault := s.faults["InstallQEMU"]
	s.mu.Unlock()
	steps := []string{
		"Resolving download location...", "Downloading qemu-w64-setup.exe 0%", "Downloading qemu-w64-setup.exe 25%",
		"Downloading qemu-w64-setup.exe 50%", "Downloading qemu-w64-setup.exe 75%", "Downloading qemu-w64-setup.exe 100%",
		"Verifying checksum...", "Extracting files...", "Installed qemu-system-x86_64 and qemu-img",
	}
	for _, line := range steps {
		select {
		case <-time.After(s.installStep):
		case <-ctx.Done():
			return fmt.Errorf("install qemu: %w", ctx.Err())
		}
		if fault != nil {
			return fault
		}
		if progress != nil {
			progress(line)
		}
	}
	s.mu.Lock()
	s.installed = true
	s.mu.Unlock()
	return nil
}

// diskActualLocked returns the simulated on-host size of each disk, seeding it at 13% of the
// virtual size so the UI shows actual < virtual. Caller holds mu.
func diskActualLocked(r *record) []int64 {
	if len(r.actual) != len(r.vm.Disks) {
		r.actual = make([]int64, len(r.vm.Disks))
		for i, d := range r.vm.Disks {
			r.actual[i] = int64(d.SizeGB) << 30 * 13 / 100
		}
	}
	return r.actual
}

// DiskUsages returns the simulated real and virtual size of each disk of the VM.
func (s *Service) DiskUsages(ctx context.Context, id int) ([]model.DiskUsage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.faults["DiskUsages"]; err != nil {
		return nil, err
	}
	r, err := s.get(id)
	if err != nil {
		return nil, fmt.Errorf("disk usages: %w", err)
	}
	actual := diskActualLocked(r)
	out := make([]model.DiskUsage, len(r.vm.Disks))
	for i, d := range r.vm.Disks {
		out[i] = model.DiskUsage{ActualBytes: actual[i], VirtualBytes: int64(d.SizeGB) << 30}
	}
	return out, nil
}

// CompactDisks shrinks the simulated on-host size of every disk; only allowed while the VM is off.
func (s *Service) CompactDisks(ctx context.Context, id int) error {
	return s.do(ctx, "CompactDisks", id, "Compact disks", func() error {
		r, err := s.get(id)
		if err != nil {
			return err
		}
		if err := requireOff(r, "compact the disks of"); err != nil {
			return err
		}
		actual := diskActualLocked(r)
		for i := range actual {
			actual[i] = max(actual[i]*6/10, 1<<20)
		}
		return nil
	})
}

func cloneVM(vm model.VM) model.VM {
	vm.Disks = append([]model.Disk(nil), vm.Disks...)
	nics := make([]model.NIC, len(vm.NICs))
	for i, n := range vm.NICs {
		n.HostFwd = append([]string(nil), n.HostFwd...)
		nics[i] = n
	}
	vm.NICs = nics
	return vm
}
