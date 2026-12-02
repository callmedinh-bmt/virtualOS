// Package qemu implements model.Backend on top of QEMU (qemu-system-* / qemu-img).
package qemu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

var _ model.Backend = (*Backend)(nil)

// Sentinel errors callers can test with errors.Is.
var (
	ErrAlreadyRunning = errors.New("vm is already running")
	ErrShuttingDown   = errors.New("backend is shutting down")
	ErrNotRunning     = errors.New("vm is not running")
)

const (
	readyTimeout = 30 * time.Second
	readyPoll    = 200 * time.Millisecond
	opTimeout    = 15 * time.Second
	maxSocketLen = 100 // sun_path is ~104 bytes on macOS, 108 on Linux
)

// Options configures a Backend. Zero values pick production defaults.
type Options struct {
	DataDir string
	QEMUDir string
	Logger  *slog.Logger
	Runner  Runner

	GOOS       string              // default runtime.GOOS
	Now        func() time.Time    // default time.Now
	HTTPClient *http.Client        // default: plain client (timeouts come from contexts)
	FreePort   func() (int, error) // default: ask the OS for a free loopback port
	// PortFree reports whether a loopback TCP port can be bound; default: try to listen on it.
	PortFree func(port int) bool
}

// vmEntry is the runtime record of one VM process; all fields are guarded by Backend.mu
// except done/exitErr, which are published by closing done.
type vmEntry struct {
	state         model.State
	proc          Process
	pid           int
	started       time.Time
	errMsg        string
	qmp           QMPEndpoint
	stopRequested bool
	vnc           string // loopback "127.0.0.1:port" of the VNC display; empty if none or exited
	done          chan struct{}
	exitErr       error
}

// vmView is a copy of an entry taken under lock.
type vmView struct {
	e     *vmEntry
	state model.State
	proc  Process
	qmp   QMPEndpoint
}

// Backend is the QEMU implementation of model.Backend. Safe for concurrent use.
type Backend struct {
	dataDir string
	qemuDir string
	log     *slog.Logger
	runner  Runner
	loc     locator
	goos    string
	now     func() time.Time
	http    *http.Client
	port    func() (int, error)
	portOK  func(port int) bool

	mu     sync.Mutex
	vms    map[int]*vmEntry
	closed bool           // set by Shutdown: no new VM may start afterwards
	starts sync.WaitGroup // Starts in flight; Shutdown waits for them
}

// New creates a Backend.
func New(opts Options) *Backend {
	b := &Backend{dataDir: opts.DataDir, qemuDir: opts.QEMUDir, runner: opts.Runner, goos: opts.GOOS,
		now: opts.Now, http: opts.HTTPClient, port: opts.FreePort, portOK: opts.PortFree, vms: map[int]*vmEntry{}}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	b.log = opts.Logger.With("module", "qemu")
	if b.runner == nil {
		b.runner = ExecRunner{}
	}
	if b.goos == "" {
		b.goos = runtime.GOOS
	}
	if b.now == nil {
		b.now = time.Now
	}
	if b.http == nil {
		b.http = &http.Client{}
	}
	if b.port == nil {
		b.port = freeLoopbackPort
	}
	if b.portOK == nil {
		b.portOK = loopbackPortFree
	}
	b.loc = newLocator(b.goos, b.qemuDir)
	return b
}

func freeLoopbackPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("find free port: %w", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// loopbackPortFree probes by binding then releasing, the same check QEMU's own bind will face.
func loopbackPortFree(port int) bool {
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// pickVNCPort claims a free port in vncBasePort..vncMaxPort for e. It runs under b.mu so two
// concurrent Starts cannot choose the same port before QEMU has bound it.
func (b *Backend) pickVNCPort(e *vmEntry) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	taken := map[string]bool{}
	for _, o := range b.vms {
		if o.vnc != "" {
			taken[o.vnc] = true
		}
	}
	for p := vncBasePort; p <= vncMaxPort; p++ {
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(p))
		if !taken[addr] && b.portOK(p) {
			e.vnc = addr
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free VNC port in %d-%d on 127.0.0.1", vncBasePort, vncMaxPort)
}

func isActive(s model.State) bool {
	return s == model.StateStarting || s == model.StateRunning || s == model.StatePaused || s == model.StateStopping
}

// Installed reports whether qemu-system-x86_64 and qemu-img can be found.
func (b *Backend) Installed() bool {
	if _, err := b.loc.find("qemu-system-x86_64"); err != nil {
		return false
	}
	_, err := b.loc.find("qemu-img")
	return err == nil
}

// Info reports where the QEMU binaries were resolved from. Source follows the
// qemu-system binary; qemu-img missing counts as not installed.
func (b *Backend) Info() model.QEMUInfo {
	info := model.QEMUInfo{Source: "missing", Dir: b.qemuDir}
	sys, src, err := b.loc.findWithSource("qemu-system-x86_64")
	if err != nil {
		info.ImgPath, _, _ = b.loc.findWithSource("qemu-img")
		return info
	}
	info.SystemPath = sys
	img, _, imgErr := b.loc.findWithSource("qemu-img")
	if imgErr != nil {
		return info
	}
	info.ImgPath, info.Installed, info.Source = img, true, src
	return info
}

// Version returns the first line of "qemu-system-x86_64 --version".
func (b *Backend) Version(ctx context.Context) (string, error) {
	bin, err := b.loc.find("qemu-system-x86_64")
	if err != nil {
		return "", err
	}
	out, err := b.runner.Output(ctx, bin, "--version")
	if err != nil {
		return "", fmt.Errorf("query qemu version: %w", err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(line), nil
}

// CreateDisk creates a qcow2 image; it refuses to overwrite an existing file.
func (b *Backend) CreateDisk(ctx context.Context, path string, sizeGB int) error {
	if err := validateName("disk path", path); err != nil {
		return err
	}
	if sizeGB < 1 || sizeGB > 1<<20 {
		return fmt.Errorf("invalid disk size %d GB", sizeGB)
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("disk %s already exists", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create disk dir: %w", err)
	}
	img, err := b.loc.find("qemu-img")
	if err != nil {
		return err
	}
	b.log.Info("create disk", "path", path, "sizeGb", sizeGB)
	if _, err := b.runner.Output(ctx, img, "create", "-f", "qcow2", path, strconv.Itoa(sizeGB)+"G"); err != nil {
		return fmt.Errorf("create disk %s: %w", path, err)
	}
	return nil
}

// --- lifecycle ---

// Start spawns QEMU and returns once its QMP socket is ready.
func (b *Backend) Start(ctx context.Context, vm model.VM) error {
	if err := ValidateVM(vm); err != nil {
		return fmt.Errorf("start vm %d: %w", vm.ID, err)
	}
	e, err := b.reserve(vm.ID)
	if err != nil {
		return err
	}
	defer b.starts.Done()
	b.log.Info("starting vm", "vm", vm.ID, "name", vm.Name)
	if err := b.launch(ctx, vm, e); err != nil {
		b.fail(e, err)
		b.log.Error("start vm failed", "vm", vm.ID, "err", err)
		return fmt.Errorf("start vm %d: %w", vm.ID, err)
	}
	b.log.Info("vm running", "vm", vm.ID)
	return nil
}

// reserve atomically claims the VM slot so two concurrent Starts cannot both spawn.
func (b *Backend) reserve(id int) (*vmEntry, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, fmt.Errorf("vm %d: %w", id, ErrShuttingDown)
	}
	if old, ok := b.vms[id]; ok && isActive(old.state) {
		return nil, fmt.Errorf("vm %d: %w", id, ErrAlreadyRunning)
	}
	e := &vmEntry{state: model.StateStarting, done: make(chan struct{})}
	b.vms[id] = e
	b.starts.Add(1) // under mu with the closed check, so Shutdown's Wait cannot race Add
	return e, nil
}

func (b *Backend) launch(ctx context.Context, vm model.VM, e *vmEntry) error {
	bin, err := b.loc.find(mustBinary(vm.Arch))
	if err != nil {
		return err
	}
	vmDir := filepath.Join(b.dataDir, "vms", strconv.Itoa(vm.ID))
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		return fmt.Errorf("create vm dir: %w", err)
	}
	ep, err := b.endpoint(vm.ID)
	if err != nil {
		return err
	}
	in := ArgsInput{VM: vm, GOOS: b.goos, QMP: ep, PidFile: filepath.Join(vmDir, "qemu.pid")}
	switch vm.Display {
	case "embedded":
		if in.VNCPort, err = b.pickVNCPort(e); err != nil {
			return err
		}
	case "vnc":
		b.mu.Lock()
		e.vnc = net.JoinHostPort("127.0.0.1", strconv.Itoa(vm.VNCPort))
		b.mu.Unlock()
	}
	if vm.BIOS == "uefi" {
		if in.FirmwareCode, in.FirmwareVars, err = b.prepareFirmware(bin, vm.Arch, vmDir); err != nil {
			return err
		}
	}
	// Publish the endpoint before spawning so watch() can clean the socket up.
	b.mu.Lock()
	e.qmp = ep
	b.mu.Unlock()
	proc, err := b.runner.Start(bin, BuildArgs(in)...)
	if err != nil {
		return err
	}
	b.mu.Lock()
	e.proc, e.pid, e.started = proc, proc.PID(), b.now()
	closed := b.closed
	if closed {
		e.stopRequested = true
	}
	b.mu.Unlock()
	go b.watch(vm.ID, e, proc)
	if closed {
		// Shutdown ran while we were spawning and may have missed this process.
		_ = proc.Kill()
		return fmt.Errorf("vm %d: %w", vm.ID, ErrShuttingDown)
	}
	if err := b.waitReady(ctx, e, ep); err != nil {
		return err
	}
	b.mu.Lock()
	if e.state == model.StateStarting {
		e.state = model.StateRunning
	}
	b.mu.Unlock()
	return nil
}

func mustBinary(arch string) string {
	n, _ := systemBinaryName(arch) // arch already validated by ValidateVM
	return n
}

// endpoint picks the QMP transport: unix socket, or loopback TCP on Windows.
func (b *Backend) endpoint(id int) (QMPEndpoint, error) {
	if b.goos == "windows" {
		p, err := b.port()
		if err != nil {
			return QMPEndpoint{}, err
		}
		return QMPEndpoint{Network: "tcp", Addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(p))}, nil
	}
	dir := filepath.Join(b.dataDir, "run")
	if len(dir) > maxSocketLen-20 {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return QMPEndpoint{}, fmt.Errorf("create run dir: %w", err)
	}
	sock := filepath.Join(dir, fmt.Sprintf("virtualos-%d.qmp", id))
	if err := os.Remove(sock); err != nil && !os.IsNotExist(err) {
		return QMPEndpoint{}, fmt.Errorf("remove stale socket: %w", err)
	}
	return QMPEndpoint{Network: "unix", Addr: sock}, nil
}

// prepareFirmware locates UEFI images and gives the VM its own writable vars copy,
// so NVRAM settings persist per VM and never modify the shared template.
func (b *Backend) prepareFirmware(bin, arch, vmDir string) (code, vars string, err error) {
	code, tmpl, err := b.loc.firmware(filepath.Dir(bin), arch)
	if err != nil {
		return "", "", err
	}
	vars = filepath.Join(vmDir, "uefi-vars.fd")
	if _, statErr := os.Stat(vars); statErr == nil {
		return code, vars, nil
	}
	if err := copyFile(tmpl, vars); err != nil {
		return "", "", fmt.Errorf("init uefi vars: %w", err)
	}
	return code, vars, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	if closeErr := out.Close(); copyErr == nil {
		copyErr = closeErr
	}
	return copyErr
}

// watch records the process exit; it is the only place a VM becomes Stopped/Error after launch.
func (b *Backend) watch(id int, e *vmEntry, proc Process) {
	err := proc.Wait()
	b.mu.Lock()
	e.exitErr = err
	e.vnc = "" // the port is free again once QEMU is gone
	switch {
	case e.state == model.StateError:
	case err != nil && !e.stopRequested:
		e.state, e.errMsg = model.StateError, err.Error()
	default:
		e.state = model.StateStopped
	}
	state, ep := e.state, e.qmp
	// A restarted VM reuses the same socket path; only the current start may delete it.
	current := b.vms[id] == e
	b.mu.Unlock()
	close(e.done)
	if ep.Network == "unix" && current {
		if rmErr := os.Remove(ep.Addr); rmErr != nil && !os.IsNotExist(rmErr) {
			b.log.Warn("remove qmp socket", "vm", id, "err", rmErr)
		}
	}
	b.log.Info("vm process exited", "vm", id, "state", state, "err", err)
}

// fail marks the entry failed and kills any process that was spawned.
func (b *Backend) fail(e *vmEntry, cause error) {
	b.mu.Lock()
	e.state, e.errMsg, e.stopRequested = model.StateError, cause.Error(), true
	e.vnc = ""
	proc := e.proc
	b.mu.Unlock()
	if proc != nil {
		if err := proc.Kill(); err != nil {
			b.log.Debug("kill after failed start", "err", err)
		}
	}
}

func (b *Backend) waitReady(ctx context.Context, e *vmEntry, ep QMPEndpoint) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	t := time.NewTicker(readyPoll)
	defer t.Stop()
	for {
		actx, acancel := context.WithTimeout(ctx, dialTimeout)
		c, err := dialQMP(actx, ep, b.log)
		acancel()
		if err == nil {
			return c.Close()
		}
		select {
		case <-e.done:
			return fmt.Errorf("qemu exited before QMP was ready: %v", e.exitErr)
		case <-ctx.Done():
			return fmt.Errorf("wait for QMP: %w (last error: %v)", ctx.Err(), err)
		case <-t.C:
		}
	}
}

func (b *Backend) view(id int) (vmView, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.vms[id]
	if !ok {
		return vmView{}, false
	}
	return vmView{e: e, state: e.state, proc: e.proc, qmp: e.qmp}, true
}

func (b *Backend) withQMP(ctx context.Context, ep QMPEndpoint, fn func(*qmpClient) error) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	c, err := dialQMP(ctx, ep, b.log)
	if err != nil {
		return err
	}
	defer c.Close()
	return fn(c)
}

func (b *Backend) command(ctx context.Context, v vmView, cmd string) error {
	return b.withQMP(ctx, v.qmp, func(c *qmpClient) error {
		_, err := c.Execute(ctx, cmd, nil)
		return err
	})
}

func (b *Backend) setState(e *vmEntry, to model.State, from ...model.State) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, f := range from {
		if e.state == f {
			e.state = to
			return
		}
	}
}

// require returns the VM's view if its state is one of want.
func (b *Backend) require(id int, want ...model.State) (vmView, error) {
	v, ok := b.view(id)
	if ok {
		for _, w := range want {
			if v.state == w {
				return v, nil
			}
		}
	}
	return vmView{}, fmt.Errorf("vm %d: %w", id, ErrNotRunning)
}

// ConsoleAddr returns the loopback "host:port" of the VM's VNC server (Display embedded or vnc).
func (b *Backend) ConsoleAddr(id int) (string, error) {
	if _, err := b.require(id, model.StateRunning, model.StatePaused, model.StateStopping); err != nil {
		return "", err
	}
	b.mu.Lock()
	addr := b.vms[id].vnc
	b.mu.Unlock()
	if addr == "" {
		return "", fmt.Errorf("vm %d: VM has no VNC display", id)
	}
	return addr, nil
}

// Stop requests ACPI shutdown, or kills the process when force is set.
func (b *Backend) Stop(ctx context.Context, id int, force bool) error {
	v, err := b.require(id, model.StateStarting, model.StateRunning, model.StatePaused, model.StateStopping)
	if err != nil {
		return err
	}
	b.log.Info("stop vm", "vm", id, "force", force)
	if force {
		return b.kill(id, v)
	}
	if v.state == model.StatePaused {
		// A paused guest cannot process the ACPI event.
		if err := b.command(ctx, v, "cont"); err != nil {
			return fmt.Errorf("resume vm %d before shutdown: %w", id, err)
		}
	}
	// Set before the command: the process may exit right after powerdown, before we return.
	b.mu.Lock()
	prev := v.e.stopRequested
	v.e.stopRequested = true
	b.mu.Unlock()
	if err := b.command(ctx, v, "system_powerdown"); err != nil {
		b.mu.Lock()
		v.e.stopRequested = prev
		b.mu.Unlock()
		return fmt.Errorf("shutdown vm %d: %w", id, err)
	}
	b.setState(v.e, model.StateStopping, model.StateRunning, model.StatePaused)
	return nil
}

func (b *Backend) kill(id int, v vmView) error {
	b.mu.Lock()
	v.e.stopRequested = true
	proc := v.e.proc
	b.mu.Unlock()
	if proc == nil {
		return fmt.Errorf("vm %d has no process yet", id)
	}
	if err := proc.Kill(); err != nil {
		return fmt.Errorf("kill vm %d: %w", id, err)
	}
	return nil
}

// Shutdown force-kills every QEMU process this Backend started and waits (up to ctx) for them
// to exit, so closing the app never leaves orphan VMs holding disks and ports. It is idempotent.
func (b *Backend) Shutdown(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	var errs []error
	errs = append(errs, b.killActive()...)
	// A Start between reserve and spawn has no proc yet; it kills itself once it sees closed.
	// Wait for those so the final sweep below cannot miss a process.
	idle := make(chan struct{})
	go func() { b.starts.Wait(); close(idle) }()
	select {
	case <-idle:
	case <-ctx.Done():
		errs = append(errs, fmt.Errorf("wait for starting vms: %w", ctx.Err()))
	}
	live := b.activeEntries()
	errs = append(errs, b.killActive()...)
	for _, e := range live {
		select {
		case <-e.done:
		case <-ctx.Done():
			errs = append(errs, fmt.Errorf("wait for pid %d to exit: %w", e.pid, ctx.Err()))
		}
	}
	return errors.Join(errs...)
}

// activeEntries returns entries that have a spawned process and are not yet stopped.
func (b *Backend) activeEntries() []*vmEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	var live []*vmEntry
	for _, e := range b.vms {
		if e.proc != nil && isActive(e.state) {
			live = append(live, e)
		}
	}
	return live
}

// killActive kills every spawned, still-active process; already-exited ones are not errors.
func (b *Backend) killActive() []error {
	var errs []error
	for _, e := range b.activeEntries() {
		b.mu.Lock()
		e.stopRequested = true
		b.mu.Unlock()
		b.log.Info("shutdown: killing vm", "pid", e.pid)
		if err := e.proc.Kill(); err != nil {
			select {
			case <-e.done:
			default:
				errs = append(errs, fmt.Errorf("kill pid %d: %w", e.pid, err))
			}
		}
	}
	return errs
}

// Pause freezes the guest (QMP stop).
func (b *Backend) Pause(ctx context.Context, id int) error {
	v, err := b.require(id, model.StateRunning)
	if err != nil {
		return err
	}
	if err := b.command(ctx, v, "stop"); err != nil {
		return fmt.Errorf("pause vm %d: %w", id, err)
	}
	b.setState(v.e, model.StatePaused, model.StateRunning)
	return nil
}

// Resume continues a paused guest (QMP cont).
func (b *Backend) Resume(ctx context.Context, id int) error {
	v, err := b.require(id, model.StatePaused)
	if err != nil {
		return err
	}
	if err := b.command(ctx, v, "cont"); err != nil {
		return fmt.Errorf("resume vm %d: %w", id, err)
	}
	b.setState(v.e, model.StateRunning, model.StatePaused)
	return nil
}

// Reset performs a hard guest reset (QMP system_reset).
func (b *Backend) Reset(ctx context.Context, id int) error {
	v, err := b.require(id, model.StateRunning, model.StatePaused)
	if err != nil {
		return err
	}
	if err := b.command(ctx, v, "system_reset"); err != nil {
		return fmt.Errorf("reset vm %d: %w", id, err)
	}
	return nil
}

// Status returns the live status of a VM; unknown VMs are reported as stopped.
func (b *Backend) Status(id int) model.Status {
	b.mu.Lock()
	e, ok := b.vms[id]
	if !ok {
		b.mu.Unlock()
		return model.Status{State: model.StateStopped}
	}
	st := model.Status{State: e.state, PID: e.pid, Err: e.errMsg}
	if e.state == model.StateRunning || e.state == model.StatePaused || e.state == model.StateStopping {
		st.Uptime = b.now().Sub(e.started)
	}
	b.mu.Unlock()
	if isActive(st.State) {
		st.MemUsedMB = rssMB(b.goos, st.PID)
	}
	return st
}

// rssMB reads resident memory from /proc on Linux; other OSes report 0 (stdlib-only).
func rssMB(goos string, pid int) int {
	if goos != "linux" || pid <= 0 {
		return 0
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			f := strings.Fields(rest)
			if len(f) > 0 {
				if kb, err := strconv.Atoi(f[0]); err == nil {
					return kb / 1024
				}
			}
		}
	}
	return 0
}
