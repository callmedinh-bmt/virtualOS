// Package service implements model.Service: validation, task logging and
// orchestration of Store + Backend + HostMonitor. It depends only on model.
package service

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// Sentinel errors for the UI to branch on with errors.Is.
var (
	ErrBadState      = errors.New("operation not allowed in current VM state")
	ErrQEMUMissing   = errors.New("QEMU is not installed")
	errMissingDep    = errors.New("service: missing dependency")
	defaultOpTimeout = 30 * time.Second
)

const (
	defaultSlowTimeout    = 10 * time.Minute
	defaultInstallTimeout = 30 * time.Minute
)

var _ model.Service = (*Service)(nil)

// Deps are the injected collaborators. Zero timeouts/Now/Rand get defaults.
type Deps struct {
	Store   model.Store
	Backend model.Backend
	Host    model.HostMonitor
	Logger  *slog.Logger
	DataDir string

	Now  func() time.Time
	Rand io.Reader // source for MAC addresses

	OpTimeout      time.Duration // quick backend calls (start/stop/status...)
	SlowTimeout    time.Duration // disk create/copy, snapshots
	InstallTimeout time.Duration
}

// vmLock is a refcounted mutex so the lock map does not grow forever.
type vmLock struct {
	mu   sync.Mutex
	refs int
}

// Service implements model.Service.
type Service struct {
	d     Deps
	tasks *taskLog

	mu    sync.Mutex // guards locks only; never held during IO
	locks map[int]*vmLock
}

// New validates deps and applies defaults.
func New(d Deps) (*Service, error) {
	if d.Store == nil || d.Backend == nil || d.Host == nil || d.DataDir == "" {
		return nil, fmt.Errorf("%w: Store, Backend, Host and DataDir are required", errMissingDep)
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Rand == nil {
		d.Rand = rand.Reader
	}
	if d.OpTimeout <= 0 {
		d.OpTimeout = defaultOpTimeout
	}
	if d.SlowTimeout <= 0 {
		d.SlowTimeout = defaultSlowTimeout
	}
	if d.InstallTimeout <= 0 {
		d.InstallTimeout = defaultInstallTimeout
	}
	return &Service{d: d, tasks: newTaskLog(d.Now), locks: map[int]*vmLock{}}, nil
}

// lockVM serialises operations on one VM and returns the unlock func.
func (s *Service) lockVM(id int) func() {
	s.mu.Lock()
	l := s.locks[id]
	if l == nil {
		l = &vmLock{}
		s.locks[id] = l
	}
	l.refs++
	s.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(s.locks, id)
		}
		s.mu.Unlock()
	}
}

// track records a Task around fn and logs start/end with the outcome.
func (s *Service) track(vmID int, action string, fn func(taskID int) error) error {
	tid := s.tasks.begin(vmID, action)
	s.d.Logger.Info("task started", "task", tid, "vmid", vmID, "action", action)
	err := fn(tid)
	s.tasks.finish(tid, err)
	if err != nil {
		s.d.Logger.Error("task failed", "task", tid, "vmid", vmID, "action", action, "error", err)
	} else {
		s.d.Logger.Info("task finished", "task", tid, "vmid", vmID, "action", action)
	}
	return err
}

func (s *Service) disksDir() string { return filepath.Join(s.d.DataDir, "disks") }

// --- read-only ---

// ListVMs returns all VMs.
func (s *Service) ListVMs() ([]model.VM, error) {
	vms, err := s.d.Store.List()
	if err != nil {
		return nil, fmt.Errorf("list vms: %w", err)
	}
	return vms, nil
}

// GetVM returns one VM.
func (s *Service) GetVM(id int) (model.VM, error) {
	vm, err := s.d.Store.Get(id)
	if err != nil {
		return model.VM{}, fmt.Errorf("get vm %d: %w", id, err)
	}
	return vm, nil
}

// VMStatus returns live status.
func (s *Service) VMStatus(id int) model.Status { return s.d.Backend.Status(id) }

// ConsoleAddr is read-only: it asks the backend for the loopback VNC address and records no Task.
func (s *Service) ConsoleAddr(id int) (string, error) { return s.d.Backend.ConsoleAddr(id) }

// Host samples the host.
func (s *Service) Host() (model.HostInfo, error) {
	info, err := s.d.Host.Sample()
	if err != nil {
		return model.HostInfo{}, fmt.Errorf("host sample: %w", err)
	}
	return info, nil
}

// Tasks returns recent tasks, newest first.
func (s *Service) Tasks(limit int) []model.Task { return s.tasks.list(limit) }

// --- QEMU ---

// QEMUInfo reports where QEMU was found.
func (s *Service) QEMUInfo() model.QEMUInfo { return s.d.Backend.Info() }

// AppPaths lists app directories; layout matches internal/config.
func (s *Service) AppPaths() model.AppPaths {
	return model.AppPaths{
		DataDir:  s.d.DataDir,
		DisksDir: s.disksDir(),
		VMsDir:   filepath.Join(s.d.DataDir, "vms"),
		LogFile:  filepath.Join(s.d.DataDir, "logs", "virtualos.log"),
	}
}

// QEMUInstalled reports whether QEMU is usable.
func (s *Service) QEMUInstalled() bool { return s.d.Backend.Installed() }

// QEMUVersion returns the QEMU version string.
func (s *Service) QEMUVersion(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.d.OpTimeout)
	defer cancel()
	v, err := s.d.Backend.Version(ctx)
	if err != nil {
		return "", fmt.Errorf("qemu version: %w", err)
	}
	return v, nil
}

// InstallQEMU installs QEMU and records a task.
func (s *Service) InstallQEMU(ctx context.Context, progress func(string)) error {
	return s.track(0, "install-qemu", func(int) error {
		ctx, cancel := context.WithTimeout(ctx, s.d.InstallTimeout)
		defer cancel()
		if progress == nil {
			progress = func(string) {}
		}
		if err := s.d.Backend.Install(ctx, progress); err != nil {
			return fmt.Errorf("install qemu: %w", err)
		}
		return nil
	})
}

// --- lifecycle ---

func normState(st model.Status) model.State {
	if st.State == "" {
		return model.StateStopped
	}
	return st.State
}

func isActive(st model.State) bool {
	return st == model.StateRunning || st == model.StatePaused ||
		st == model.StateStarting || st == model.StateStopping
}

func requireState(action string, st model.Status, allowed ...model.State) error {
	cur := normState(st)
	for _, a := range allowed {
		if a == cur {
			return nil
		}
	}
	return fmt.Errorf("%w: cannot %s a VM in state %q", ErrBadState, action, cur)
}

// lifecycle runs one backend action under the VM lock after a state check.
func (s *Service) lifecycle(ctx context.Context, id int, action string, timeout time.Duration,
	check func(model.Status) error, do func(context.Context, model.VM) error) error {
	return s.track(id, action, func(int) error {
		defer s.lockVM(id)()
		vm, err := s.d.Store.Get(id)
		if err != nil {
			return fmt.Errorf("%s vm %d: %w", action, id, err)
		}
		if err := check(s.d.Backend.Status(id)); err != nil {
			return fmt.Errorf("%s vm %d: %w", action, id, err)
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if err := do(ctx, vm); err != nil {
			return fmt.Errorf("%s vm %d: %w", action, id, err)
		}
		return nil
	})
}

// StartVM starts a stopped VM.
func (s *Service) StartVM(ctx context.Context, id int) error {
	check := func(st model.Status) error {
		if !s.d.Backend.Installed() {
			return ErrQEMUMissing
		}
		return requireState("start", st, model.StateStopped, model.StateError)
	}
	return s.lifecycle(ctx, id, "start", s.d.OpTimeout, check,
		func(c context.Context, vm model.VM) error { return s.d.Backend.Start(c, vm) })
}

// StopVM requests ACPI shutdown, or kills the process when force is set.
func (s *Service) StopVM(ctx context.Context, id int, force bool) error {
	action, allowed := "stop", []model.State{model.StateRunning}
	if force {
		action = "force-stop"
		allowed = []model.State{model.StateRunning, model.StatePaused, model.StateStarting, model.StateStopping}
	}
	check := func(st model.Status) error { return requireState(action, st, allowed...) }
	return s.lifecycle(ctx, id, action, s.d.OpTimeout, check,
		func(c context.Context, _ model.VM) error { return s.d.Backend.Stop(c, id, force) })
}

// PauseVM pauses a running VM.
func (s *Service) PauseVM(ctx context.Context, id int) error {
	check := func(st model.Status) error { return requireState("pause", st, model.StateRunning) }
	return s.lifecycle(ctx, id, "pause", s.d.OpTimeout, check,
		func(c context.Context, _ model.VM) error { return s.d.Backend.Pause(c, id) })
}

// ResumeVM resumes a paused VM.
func (s *Service) ResumeVM(ctx context.Context, id int) error {
	check := func(st model.Status) error { return requireState("resume", st, model.StatePaused) }
	return s.lifecycle(ctx, id, "resume", s.d.OpTimeout, check,
		func(c context.Context, _ model.VM) error { return s.d.Backend.Resume(c, id) })
}

// ResetVM hard-resets a running VM.
func (s *Service) ResetVM(ctx context.Context, id int) error {
	check := func(st model.Status) error { return requireState("reset", st, model.StateRunning) }
	return s.lifecycle(ctx, id, "reset", s.d.OpTimeout, check,
		func(c context.Context, _ model.VM) error { return s.d.Backend.Reset(c, id) })
}

// --- snapshots ---

// ListSnapshots lists qcow2 snapshots.
func (s *Service) ListSnapshots(ctx context.Context, id int) ([]model.Snapshot, error) {
	vm, err := s.GetVM(id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.d.SlowTimeout)
	defer cancel()
	snaps, err := s.d.Backend.ListSnapshots(ctx, vm)
	if err != nil {
		return nil, fmt.Errorf("list snapshots of vm %d: %w", id, err)
	}
	return snaps, nil
}

// snapshotOp validates the name and runs op on a stopped VM (qemu-img cannot
// safely modify an image that a running QEMU holds open).
func (s *Service) snapshotOp(ctx context.Context, id int, action, name string,
	op func(context.Context, model.VM, string) error) error {
	if err := ValidateSnapshotName(name); err != nil {
		s.tasks.finish(s.tasks.begin(id, action), err)
		return err
	}
	check := func(st model.Status) error { return requireState(action, st, model.StateStopped, model.StateError) }
	return s.lifecycle(ctx, id, action, s.d.SlowTimeout, check,
		func(c context.Context, vm model.VM) error { return op(c, vm, name) })
}

// CreateSnapshot creates a snapshot.
func (s *Service) CreateSnapshot(ctx context.Context, id int, name string) error {
	return s.snapshotOp(ctx, id, "snapshot-create", name, s.d.Backend.CreateSnapshot)
}

// RestoreSnapshot rolls back to a snapshot.
func (s *Service) RestoreSnapshot(ctx context.Context, id int, name string) error {
	return s.snapshotOp(ctx, id, "snapshot-restore", name, s.d.Backend.RestoreSnapshot)
}

// DeleteSnapshot deletes a snapshot.
func (s *Service) DeleteSnapshot(ctx context.Context, id int, name string) error {
	return s.snapshotOp(ctx, id, "snapshot-delete", name, s.d.Backend.DeleteSnapshot)
}

// --- create / update / clone / delete ---

// CreateVM validates, saves, creates disks and rolls back on failure.
func (s *Service) CreateVM(ctx context.Context, vm model.VM) (model.VM, error) {
	var out model.VM
	err := s.track(0, "create-vm", func(tid int) error {
		var err error
		out, err = s.createVM(ctx, vm, tid)
		return err
	})
	if err != nil {
		return model.VM{}, err
	}
	return out, nil
}

func (s *Service) createVM(ctx context.Context, vm model.VM, tid int) (model.VM, error) {
	applyDefaults(&vm)
	if err := ValidateVM(vm); err != nil {
		return model.VM{}, err
	}
	if err := s.fillMACs(vm.NICs); err != nil {
		return model.VM{}, err
	}
	wanted := vm.Disks
	vm.ID, vm.Disks, vm.CreatedAt = 0, nil, s.d.Now()
	// Save first: the assigned ID is part of the disk file names.
	saved, err := s.d.Store.Save(vm)
	if err != nil {
		return model.VM{}, fmt.Errorf("create vm: save config: %w", err)
	}
	s.tasks.attach(tid, saved.ID)
	defer s.lockVM(saved.ID)()

	dctx, cancel := context.WithTimeout(ctx, s.d.SlowTimeout)
	defer cancel()
	disks, created, err := s.createDisks(dctx, saved.ID, wanted)
	if err == nil {
		saved.Disks = disks
		addDefaultSSHForward(&saved)
		// Separate variable: a failed Save returns a zero VM and would lose the ID to roll back.
		var final model.VM
		if final, err = s.d.Store.Save(saved); err == nil {
			return final, nil
		}
	}
	s.rollbackCreate(saved.ID, created)
	return model.VM{}, fmt.Errorf("create vm %d: %w", saved.ID, err)
}

// sshPortBase + VM ID gives each new VM its own host port, so two VMs never fight over one.
const sshPortBase = 2200

// addDefaultSSHForward gives the first NIC a loopback-only SSH forward when the user set none.
// Loopback keeps the guest's sshd off the LAN; the port is derived from the unique VM ID.
func addDefaultSSHForward(vm *model.VM) {
	port := sshPortBase + vm.ID
	if len(vm.NICs) == 0 || len(vm.NICs[0].HostFwd) > 0 || port > 65535 {
		return
	}
	vm.NICs[0].HostFwd = []string{fmt.Sprintf("tcp:127.0.0.1:%d-:22", port)}
}

// rollbackCreate removes only files this operation created plus the config.
func (s *Service) rollbackCreate(id int, created []string) {
	s.removeFiles(created)
	if err := s.d.Store.Delete(id); err != nil {
		s.d.Logger.Error("rollback: delete config failed", "vmid", id, "error", err)
	}
}

func (s *Service) removeFiles(paths []string) {
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.d.Logger.Error("remove file failed", "path", p, "error", err)
		}
	}
}

// createDisks creates qcow2 images for disks without a Path and checks that
// existing paths are present. It always returns the files it created so the
// caller can roll back, even on error.
func (s *Service) createDisks(ctx context.Context, id int, in []model.Disk) ([]model.Disk, []string, error) {
	out := make([]model.Disk, 0, len(in))
	var created []string
	for i, d := range in {
		if d.ID == "" {
			d.ID = fmt.Sprintf("disk%d", i)
		}
		if d.Path != "" {
			if _, err := os.Stat(d.Path); err != nil {
				return out, created, fmt.Errorf("%w: disk %q: %v", ErrInvalid, d.Path, err)
			}
			out = append(out, d)
			continue
		}
		d.Path = s.freeDiskPath(id, out)
		if err := s.d.Backend.CreateDisk(ctx, d.Path, d.SizeGB); err != nil {
			return out, created, fmt.Errorf("create disk %q: %w", d.Path, err)
		}
		created = append(created, d.Path)
		out = append(out, d)
	}
	return out, created, nil
}

// freeDiskPath returns vm-<id>-disk-N.qcow2 with the smallest unused N.
func (s *Service) freeDiskPath(id int, used []model.Disk) string {
	for n := 0; ; n++ {
		p := filepath.Join(s.disksDir(), fmt.Sprintf("vm-%d-disk-%d.qcow2", id, n))
		if _, err := os.Stat(p); err != nil && !pathUsed(p, used) {
			return p
		}
	}
}

func pathUsed(p string, disks []model.Disk) bool {
	for _, d := range disks {
		if d.Path == p {
			return true
		}
	}
	return false
}

// fillMACs gives every NIC without a MAC a random QEMU-OUI (52:54:00) address.
func (s *Service) fillMACs(nics []model.NIC) error {
	for i := range nics {
		if nics[i].MAC != "" {
			continue
		}
		var b [3]byte
		if _, err := io.ReadFull(s.d.Rand, b[:]); err != nil {
			return fmt.Errorf("generate MAC: %w", err)
		}
		nics[i].MAC = fmt.Sprintf("52:54:00:%02x:%02x:%02x", b[0], b[1], b[2])
	}
	return nil
}

// UpdateVM replaces a stopped VM's config, creating disks that have no Path.
func (s *Service) UpdateVM(ctx context.Context, vm model.VM) (model.VM, error) {
	var out model.VM
	err := s.track(vm.ID, "update-vm", func(int) error {
		var err error
		out, err = s.updateVM(ctx, vm)
		return err
	})
	if err != nil {
		return model.VM{}, err
	}
	return out, nil
}

func (s *Service) updateVM(ctx context.Context, vm model.VM) (model.VM, error) {
	defer s.lockVM(vm.ID)()
	old, err := s.d.Store.Get(vm.ID)
	if err != nil {
		return model.VM{}, fmt.Errorf("update vm %d: %w", vm.ID, err)
	}
	if err := requireState("update", s.d.Backend.Status(vm.ID), model.StateStopped, model.StateError); err != nil {
		return model.VM{}, fmt.Errorf("update vm %d: %w", vm.ID, err)
	}
	vm.CreatedAt = old.CreatedAt
	applyDefaults(&vm)
	if err := ValidateVM(vm); err != nil {
		return model.VM{}, err
	}
	if err := s.fillMACs(vm.NICs); err != nil {
		return model.VM{}, err
	}
	dctx, cancel := context.WithTimeout(ctx, s.d.SlowTimeout)
	defer cancel()
	disks, created, err := s.createDisks(dctx, vm.ID, vm.Disks)
	if err == nil {
		vm.Disks = disks
		vm, err = s.d.Store.Save(vm)
	}
	if err != nil {
		s.removeFiles(created)
		return model.VM{}, fmt.Errorf("update vm %d: %w", old.ID, err)
	}
	return vm, nil
}

// CloneVM copies config and disk files of a stopped VM under a new ID.
func (s *Service) CloneVM(ctx context.Context, id int, newName string) (model.VM, error) {
	var out model.VM
	err := s.track(id, "clone-vm", func(tid int) error {
		var err error
		out, err = s.cloneVM(ctx, id, newName, tid)
		return err
	})
	if err != nil {
		return model.VM{}, err
	}
	return out, nil
}

func (s *Service) cloneVM(ctx context.Context, id int, newName string, tid int) (model.VM, error) {
	if err := ValidateName(newName); err != nil {
		return model.VM{}, err
	}
	defer s.lockVM(id)()
	src, err := s.d.Store.Get(id)
	if err != nil {
		return model.VM{}, fmt.Errorf("clone vm %d: %w", id, err)
	}
	if err := requireState("clone", s.d.Backend.Status(id), model.StateStopped, model.StateError); err != nil {
		return model.VM{}, fmt.Errorf("clone vm %d: %w", id, err)
	}
	dup := src
	dup.ID, dup.Name, dup.Disks, dup.CreatedAt = 0, newName, nil, s.d.Now()
	dup.NICs = make([]model.NIC, len(src.NICs))
	for i, n := range src.NICs {
		n.MAC = "" // a duplicate MAC would clash on the same virtual network
		dup.NICs[i] = n
	}
	if err := s.fillMACs(dup.NICs); err != nil {
		return model.VM{}, err
	}
	saved, err := s.d.Store.Save(dup)
	if err != nil {
		return model.VM{}, fmt.Errorf("clone vm %d: save config: %w", id, err)
	}
	s.tasks.attach(tid, saved.ID)
	defer s.lockVM(saved.ID)()

	dctx, cancel := context.WithTimeout(ctx, s.d.SlowTimeout)
	defer cancel()
	disks, copied, err := s.copyDisks(dctx, saved.ID, src.Disks)
	if err == nil {
		saved.Disks = disks
		// Separate variable: a failed Save returns a zero VM and would lose the ID to roll back.
		var final model.VM
		if final, err = s.d.Store.Save(saved); err == nil {
			return final, nil
		}
	}
	s.rollbackCreate(saved.ID, copied)
	return model.VM{}, fmt.Errorf("clone vm %d: %w", id, err)
}

func (s *Service) copyDisks(ctx context.Context, newID int, src []model.Disk) ([]model.Disk, []string, error) {
	out := make([]model.Disk, 0, len(src))
	var copied []string
	for _, d := range src {
		dst := s.freeDiskPath(newID, out)
		// Register dst before copying so a partial file is rolled back too.
		copied = append(copied, dst)
		if err := copyFile(ctx, d.Path, dst); err != nil {
			return out, copied, fmt.Errorf("copy disk %q: %w", d.Path, err)
		}
		d.Path = dst
		out = append(out, d)
	}
	return out, copied, nil
}

// copyFile streams src to dst, honouring ctx cancellation between chunks.
func copyFile(ctx context.Context, src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}()
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// DeleteVM refuses to delete an active VM. The config goes first so a failed
// disk purge never leaves a VM pointing at missing disks.
func (s *Service) DeleteVM(ctx context.Context, id int, purgeDisks bool) error {
	return s.track(id, "delete-vm", func(int) error {
		defer s.lockVM(id)()
		vm, err := s.d.Store.Get(id)
		if err != nil {
			return fmt.Errorf("delete vm %d: %w", id, err)
		}
		if st := normState(s.d.Backend.Status(id)); isActive(st) {
			return fmt.Errorf("%w: cannot delete a VM in state %q", ErrBadState, st)
		}
		if err := s.d.Store.Delete(id); err != nil {
			return fmt.Errorf("delete vm %d: %w", id, err)
		}
		if purgeDisks {
			s.purgeDisks(vm)
		}
		return nil
	})
}

// purgeDisks deletes only files inside <data>/disks; attached external images
// belong to the user and are left alone.
func (s *Service) purgeDisks(vm model.VM) {
	for _, d := range vm.Disks {
		rel, err := filepath.Rel(s.disksDir(), d.Path)
		if err != nil || rel == "." || rel == ".." || len(rel) >= 3 && rel[:3] == ".."+string(filepath.Separator) {
			s.d.Logger.Warn("not purging disk outside data dir", "vmid", vm.ID, "path", d.Path)
			continue
		}
		s.removeFiles([]string{d.Path})
	}
}
