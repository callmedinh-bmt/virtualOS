package qemu

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// ---- fakes ----

type fakeProc struct {
	pid    int
	done   chan struct{}
	once   sync.Once
	err    error
	killed atomic.Bool
}

func newFakeProc(pid int) *fakeProc { return &fakeProc{pid: pid, done: make(chan struct{})} }

func (p *fakeProc) PID() int { return p.pid }
func (p *fakeProc) Wait() error {
	<-p.done
	return p.err
}
func (p *fakeProc) exit(err error) {
	p.once.Do(func() { p.err = err; close(p.done) })
}
func (p *fakeProc) Kill() error {
	p.killed.Store(true)
	p.exit(errors.New("killed"))
	return nil
}

// fakeQMP is a minimal QMP server: greeting, capabilities, then canned replies.
type fakeQMP struct {
	ln     net.Listener
	mu     sync.Mutex
	cmds   []string
	hmpOut string
	fail   map[string]string
	stall  map[string]bool
	noisy  bool
	status string
}

func newFakeQMP(t *testing.T, network, addr string) *fakeQMP {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatalf("listen %s %s: %v", network, addr, err)
	}
	q := &fakeQMP{ln: ln, fail: map[string]string{}, stall: map[string]bool{}, status: "running"}
	t.Cleanup(func() { _ = ln.Close() })
	go q.serve()
	return q
}

func (q *fakeQMP) serve() {
	for {
		c, err := q.ln.Accept()
		if err != nil {
			return
		}
		go q.handle(c)
	}
}

func (q *fakeQMP) handle(c net.Conn) {
	defer c.Close()
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if enc.Encode(map[string]any{"QMP": map[string]any{"version": map[string]any{}}}) != nil {
		return
	}
	for {
		var req struct {
			Execute   string         `json:"execute"`
			Arguments map[string]any `json:"arguments"`
		}
		if dec.Decode(&req) != nil {
			return
		}
		q.mu.Lock()
		entry := req.Execute
		if line, ok := req.Arguments["command-line"].(string); ok {
			entry = "hmp:" + line
		}
		q.cmds = append(q.cmds, entry)
		desc, failing := q.fail[req.Execute]
		stall, noisy, hmp, status := q.stall[req.Execute], q.noisy, q.hmpOut, q.status
		q.mu.Unlock()
		if stall {
			time.Sleep(time.Hour)
			return
		}
		if noisy {
			_ = enc.Encode(map[string]any{"event": "RESUME"})
		}
		switch {
		case failing:
			_ = enc.Encode(map[string]any{"error": map[string]any{"class": "GenericError", "desc": desc}})
		case req.Execute == "query-status":
			_ = enc.Encode(map[string]any{"return": map[string]any{"status": status}})
		case req.Execute == "human-monitor-command":
			_ = enc.Encode(map[string]any{"return": hmp})
		default:
			_ = enc.Encode(map[string]any{"return": map[string]any{}})
		}
	}
}

func (q *fakeQMP) commands() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []string
	for _, c := range q.cmds {
		if c != "qmp_capabilities" { // handshake noise, one per connection
			out = append(out, c)
		}
	}
	return out
}

type fakeRunner struct {
	t *testing.T

	mu        sync.Mutex
	starts    [][]string
	procs     []*fakeProc
	qmps      []*fakeQMP
	outs      [][]string
	startErr  error
	noListen  bool
	outputFn  func(name string, args []string) ([]byte, error)
	nextPID   int
	startGate chan struct{} // when set, Start blocks until closed (widens race windows)
}

func (r *fakeRunner) Output(_ context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	r.outs = append(r.outs, append([]string{name}, args...))
	fn := r.outputFn
	r.mu.Unlock()
	if fn != nil {
		return fn(name, args)
	}
	return nil, nil
}

func (r *fakeRunner) Start(_ string, args ...string) (Process, error) {
	if r.startGate != nil {
		<-r.startGate
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.startErr != nil {
		return nil, r.startErr
	}
	r.starts = append(r.starts, args)
	r.nextPID++
	p := newFakeProc(1000 + r.nextPID)
	r.procs = append(r.procs, p)
	if !r.noListen {
		for i, a := range args {
			if a == "-qmp" {
				spec, _, _ := strings.Cut(args[i+1], ",server")
				network, addr, _ := strings.Cut(spec, ":")
				r.qmps = append(r.qmps, newFakeQMP(r.t, network, addr))
			}
		}
	}
	return p, nil
}

func (r *fakeRunner) startCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.starts)
}

func (r *fakeRunner) lastProc() *fakeProc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.procs[len(r.procs)-1]
}

func (r *fakeRunner) lastQMP() *fakeQMP {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.qmps[len(r.qmps)-1]
}

func (r *fakeRunner) outputCalls() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string(nil), r.outs...)
}

func exeName(n string) string {
	if runtime.GOOS == "windows" {
		return n + ".exe"
	}
	return n
}

func newTestBackend(t *testing.T) (*Backend, *fakeRunner) {
	t.Helper()
	qdir := t.TempDir()
	for _, n := range []string{"qemu-system-x86_64", "qemu-system-aarch64", "qemu-img"} {
		if err := os.WriteFile(filepath.Join(qdir, exeName(n)), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := &fakeRunner{t: t}
	b := New(Options{DataDir: t.TempDir(), QEMUDir: qdir, Runner: r})
	return b, r
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func startedVM(t *testing.T) (*Backend, *fakeRunner, model.VM) {
	t.Helper()
	b, r := newTestBackend(t)
	vm := baseVM()
	vm.Display = "none"
	if err := b.Start(context.Background(), vm); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return b, r, vm
}

// ---- lifecycle ----

func TestStartTwiceSameIDRejected(t *testing.T) {
	b, r, vm := startedVM(t)
	err := b.Start(context.Background(), vm)
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Start err = %v, want ErrAlreadyRunning", err)
	}
	if r.startCount() != 1 {
		t.Fatalf("runner.Start called %d times", r.startCount())
	}
	if st := b.Status(vm.ID); st.State != model.StateRunning || st.PID == 0 {
		t.Fatalf("status = %+v", st)
	}
}

func TestConcurrentStartExactlyOneWins(t *testing.T) {
	b, r := newTestBackend(t)
	vm := baseVM()
	vm.Display = "none"
	const n = 16
	var wins, dup atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch err := b.Start(context.Background(), vm); {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, ErrAlreadyRunning):
				dup.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || dup.Load() != n-1 || r.startCount() != 1 {
		t.Fatalf("wins=%d dup=%d starts=%d", wins.Load(), dup.Load(), r.startCount())
	}
}

func TestStartRejectsInvalidVMWithoutSpawning(t *testing.T) {
	b, r := newTestBackend(t)
	for _, name := range []string{"-evil", "", "a\nb"} {
		vm := baseVM()
		vm.Name = name
		if err := b.Start(context.Background(), vm); err == nil {
			t.Fatalf("Start accepted name %q", name)
		}
	}
	if r.startCount() != 0 {
		t.Fatal("runner started a process for an invalid VM")
	}
	if b.Status(100).State != model.StateStopped {
		t.Fatal("invalid start must leave VM stopped")
	}
}

func TestStartPassesEscapedNameToRunner(t *testing.T) {
	b, r := newTestBackend(t)
	vm := baseVM()
	vm.Name, vm.Display = "x,y", "none"
	if err := b.Start(context.Background(), vm); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	args := r.starts[0]
	r.mu.Unlock()
	checkStructure(t, args)
}

func TestStartRunnerErrorThenRetry(t *testing.T) {
	b, r := newTestBackend(t)
	vm := baseVM()
	vm.Display = "none"
	r.mu.Lock()
	r.startErr = errors.New("boom")
	r.mu.Unlock()
	if err := b.Start(context.Background(), vm); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	if st := b.Status(vm.ID); st.State != model.StateError || !strings.Contains(st.Err, "boom") {
		t.Fatalf("status = %+v", st)
	}
	r.mu.Lock()
	r.startErr = nil
	r.mu.Unlock()
	if err := b.Start(context.Background(), vm); err != nil {
		t.Fatalf("retry after error must be allowed: %v", err)
	}
}

func TestStartFailsWhenProcessExitsBeforeQMP(t *testing.T) {
	b, r := newTestBackend(t)
	r.noListen = true
	vm := baseVM()
	vm.Display = "none"
	go func() {
		eventually(t, "proc", func() bool { return r.startCount() == 1 })
		r.lastProc().exit(errors.New("bad machine type"))
	}()
	err := b.Start(context.Background(), vm)
	if err == nil || !strings.Contains(err.Error(), "bad machine type") {
		t.Fatalf("err = %v", err)
	}
	if b.Status(vm.ID).State != model.StateError {
		t.Fatalf("state = %v", b.Status(vm.ID).State)
	}
}

func TestStartHonoursContextCancel(t *testing.T) {
	b, r := newTestBackend(t)
	r.noListen = true // QMP never comes up
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	vm := baseVM()
	vm.Display = "none"
	begin := time.Now()
	err := b.Start(ctx, vm)
	if err == nil || time.Since(begin) > 5*time.Second {
		t.Fatalf("err=%v elapsed=%v", err, time.Since(begin))
	}
	if !r.lastProc().killed.Load() {
		t.Fatal("process must be killed when Start fails")
	}
}

func TestPauseResumeStopFlow(t *testing.T) {
	b, r, vm := startedVM(t)
	ctx := context.Background()
	if err := b.Pause(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	if b.Status(vm.ID).State != model.StatePaused {
		t.Fatal("want paused")
	}
	if err := b.Pause(ctx, vm.ID); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("double pause err = %v", err)
	}
	if err := b.Resume(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.Reset(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.Stop(ctx, vm.ID, false); err != nil {
		t.Fatal(err)
	}
	if b.Status(vm.ID).State != model.StateStopping {
		t.Fatalf("after graceful stop state = %v", b.Status(vm.ID).State)
	}
	r.lastProc().exit(nil)
	eventually(t, "stopped", func() bool { return b.Status(vm.ID).State == model.StateStopped })
	want := []string{"stop", "cont", "system_reset", "system_powerdown"}
	got := r.lastQMP().commands()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("qmp commands = %v, want %v", got, want)
	}
}

func TestStopPausedResumesFirst(t *testing.T) {
	b, r, vm := startedVM(t)
	ctx := context.Background()
	if err := b.Pause(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.Stop(ctx, vm.ID, false); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(r.lastQMP().commands(), ",")
	if got != "stop,cont,system_powerdown" {
		t.Fatalf("commands = %s", got)
	}
}

func TestForceStopKillsAndEndsStopped(t *testing.T) {
	b, r, vm := startedVM(t)
	if err := b.Stop(context.Background(), vm.ID, true); err != nil {
		t.Fatal(err)
	}
	eventually(t, "stopped", func() bool { return b.Status(vm.ID).State == model.StateStopped })
	if !r.lastProc().killed.Load() {
		t.Fatal("force stop did not kill")
	}
	if st := b.Status(vm.ID); st.Err != "" {
		t.Fatalf("forced stop must not look like a crash: %+v", st)
	}
	if err := b.Start(context.Background(), vm); err != nil {
		t.Fatalf("restart after stop: %v", err)
	}
}

func TestProcessCrashReportsError(t *testing.T) {
	b, r, vm := startedVM(t)
	r.lastProc().exit(errors.New("segfault"))
	eventually(t, "error state", func() bool { return b.Status(vm.ID).State == model.StateError })
	if st := b.Status(vm.ID); !strings.Contains(st.Err, "segfault") {
		t.Fatalf("status = %+v", st)
	}
	if err := b.Stop(context.Background(), vm.ID, false); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Stop on crashed vm err = %v", err)
	}
}

func TestCleanExitIsStopped(t *testing.T) {
	b, r, vm := startedVM(t)
	r.lastProc().exit(nil)
	eventually(t, "stopped", func() bool { return b.Status(vm.ID).State == model.StateStopped })
}

func TestOperationsOnUnknownVM(t *testing.T) {
	b, _ := newTestBackend(t)
	ctx := context.Background()
	for name, err := range map[string]error{
		"stop": b.Stop(ctx, 999, false), "fstop": b.Stop(ctx, 999, true), "pause": b.Pause(ctx, 999),
		"resume": b.Resume(ctx, 999), "reset": b.Reset(ctx, 999),
	} {
		if !errors.Is(err, ErrNotRunning) {
			t.Errorf("%s: err = %v, want ErrNotRunning", name, err)
		}
	}
	if st := b.Status(999); st.State != model.StateStopped || st.PID != 0 {
		t.Fatalf("status = %+v", st)
	}
}

func TestQMPErrorReplyPropagatesAndKeepsState(t *testing.T) {
	b, r, vm := startedVM(t)
	q := r.lastQMP()
	q.mu.Lock()
	q.fail["stop"] = "boom desc"
	q.mu.Unlock()
	err := b.Pause(context.Background(), vm.ID)
	if err == nil || !strings.Contains(err.Error(), "boom desc") {
		t.Fatalf("err = %v", err)
	}
	if b.Status(vm.ID).State != model.StateRunning {
		t.Fatal("failed pause must not change state")
	}
}

func TestQMPEventsAreSkipped(t *testing.T) {
	b, r, vm := startedVM(t)
	q := r.lastQMP()
	q.mu.Lock()
	q.noisy = true
	q.mu.Unlock()
	if err := b.Pause(context.Background(), vm.ID); err != nil {
		t.Fatalf("event before reply broke the client: %v", err)
	}
}

func TestStalledQMPHonoursDeadline(t *testing.T) {
	b, r, vm := startedVM(t)
	q := r.lastQMP()
	q.mu.Lock()
	q.stall["stop"] = true
	q.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	begin := time.Now()
	err := b.Pause(ctx, vm.ID)
	if err == nil || time.Since(begin) > 5*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(begin))
	}
	if b.Status(vm.ID).State != model.StateRunning {
		t.Fatal("timed-out pause must not change state")
	}
}

func TestConcurrentOperationsRace(t *testing.T) {
	b, r, vm := startedVM(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 6 {
			case 0:
				_ = b.Pause(ctx, vm.ID)
			case 1:
				_ = b.Resume(ctx, vm.ID)
			case 2:
				_ = b.Reset(ctx, vm.ID)
			case 3:
				_ = b.Status(vm.ID)
			case 4:
				_ = b.Start(ctx, vm)
			case 5:
				_, _ = b.ListSnapshots(ctx, vm)
			}
		}(i)
	}
	wg.Wait()
	if r.startCount() != 1 {
		t.Fatalf("Start spawned %d processes", r.startCount())
	}
	if err := b.Stop(ctx, vm.ID, true); err != nil {
		t.Fatal(err)
	}
	eventually(t, "stopped", func() bool { return b.Status(vm.ID).State == model.StateStopped })
}

// ---- disks / version / snapshots with a fake qemu-img ----

func TestCreateDisk(t *testing.T) {
	b, r := newTestBackend(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "sub", "d.qcow2")
	if err := b.CreateDisk(context.Background(), target, 5); err != nil {
		t.Fatal(err)
	}
	calls := r.outputCalls()
	if len(calls) != 1 || strings.Join(calls[0][1:], " ") != "create -f qcow2 "+target+" 5G" {
		t.Fatalf("calls = %v", calls)
	}
	if _, err := os.Stat(filepath.Dir(target)); err != nil {
		t.Fatalf("parent dir not created: %v", err)
	}
}

func TestCreateDiskRejects(t *testing.T) {
	b, r := newTestBackend(t)
	existing := filepath.Join(t.TempDir(), "x.qcow2")
	if err := os.WriteFile(existing, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		path string
		gb   int
	}{
		"dash":     {"-evil", 5},
		"empty":    {"", 5},
		"zero":     {filepath.Join(t.TempDir(), "a"), 0},
		"negative": {filepath.Join(t.TempDir(), "a"), -1},
		"huge":     {filepath.Join(t.TempDir(), "a"), 1<<20 + 1},
		"exists":   {existing, 5},
	} {
		if err := b.CreateDisk(context.Background(), c.path, c.gb); err == nil {
			t.Errorf("%s: CreateDisk accepted %q %d", name, c.path, c.gb)
		}
	}
	if len(r.outputCalls()) != 0 {
		t.Fatalf("qemu-img ran for rejected input: %v", r.outputCalls())
	}
}

func TestCreateDiskRunnerFailure(t *testing.T) {
	b, r := newTestBackend(t)
	r.outputFn = func(string, []string) ([]byte, error) { return nil, errors.New("qemu-img exploded") }
	err := b.CreateDisk(context.Background(), filepath.Join(t.TempDir(), "d.qcow2"), 1)
	if err == nil || !strings.Contains(err.Error(), "exploded") {
		t.Fatalf("err = %v", err)
	}
}

func TestVersionFirstLine(t *testing.T) {
	b, r := newTestBackend(t)
	r.outputFn = func(string, []string) ([]byte, error) {
		return []byte("QEMU emulator version 9.2.0\nCopyright (c) Fabrice\n"), nil
	}
	v, err := b.Version(context.Background())
	if err != nil || v != "QEMU emulator version 9.2.0" {
		t.Fatalf("v=%q err=%v", v, err)
	}
}

func TestInstalledWhenBinariesPresent(t *testing.T) {
	b, _ := newTestBackend(t)
	if !b.Installed() {
		t.Fatal("Installed() = false although binaries are in QEMUDir")
	}
}

func TestSnapshotNamesRejectedBeforeRunning(t *testing.T) {
	b, r := newTestBackend(t)
	vm := baseVM()
	for _, bad := range []string{"-a", "a b", "", "a;b", "x\n", strings.Repeat("z", 65)} {
		for name, fn := range map[string]func(context.Context, model.VM, string) error{
			"create": b.CreateSnapshot, "restore": b.RestoreSnapshot, "delete": b.DeleteSnapshot,
		} {
			if err := fn(context.Background(), vm, bad); err == nil {
				t.Errorf("%s accepted snapshot name %q", name, bad)
			}
		}
	}
	if len(r.outputCalls()) != 0 {
		t.Fatalf("qemu-img ran: %v", r.outputCalls())
	}
}

func TestOfflineSnapshotRunsQemuImgOnEveryDisk(t *testing.T) {
	b, r := newTestBackend(t)
	vm := baseVM()
	vm.Disks = append(vm.Disks, model.Disk{Path: "/d/second.qcow2"})
	if err := b.CreateSnapshot(context.Background(), vm, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := b.RestoreSnapshot(context.Background(), vm, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteSnapshot(context.Background(), vm, "s1"); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range r.outputCalls() {
		got = append(got, strings.Join(c[1:], " "))
	}
	want := []string{
		"snapshot -c s1 " + vm.Disks[0].Path, "snapshot -c s1 /d/second.qcow2",
		"snapshot -a s1 " + vm.Disks[0].Path, "snapshot -a s1 /d/second.qcow2",
		"snapshot -d s1 " + vm.Disks[0].Path, "snapshot -d s1 /d/second.qcow2",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
}

func TestSnapshotNoDisksAndBadDiskPath(t *testing.T) {
	b, _ := newTestBackend(t)
	vm := baseVM()
	vm.Disks = nil
	if err := b.CreateSnapshot(context.Background(), vm, "s"); err == nil {
		t.Fatal("no disks must error")
	}
	if _, err := b.ListSnapshots(context.Background(), vm); err == nil {
		t.Fatal("no disks must error for list")
	}
	vm.Disks = []model.Disk{{Path: "-U"}}
	if err := b.CreateSnapshot(context.Background(), vm, "s"); err == nil {
		t.Fatal("dash disk path must error")
	}
}

func TestListSnapshotsParsesRunnerOutput(t *testing.T) {
	b, r := newTestBackend(t)
	r.outputFn = func(string, []string) ([]byte, error) { return []byte(sampleList), nil }
	snaps, err := b.ListSnapshots(context.Background(), baseVM())
	if err != nil || len(snaps) != 2 {
		t.Fatalf("snaps=%v err=%v", snaps, err)
	}
	c := r.outputCalls()[0]
	if strings.Join(c[1:], " ") != "snapshot -l -U "+baseVM().Disks[0].Path {
		t.Fatalf("args = %v", c)
	}
}

func TestOnlineSnapshotUsesHMP(t *testing.T) {
	b, r, vm := startedVM(t)
	if err := b.CreateSnapshot(context.Background(), vm, "live1"); err != nil {
		t.Fatal(err)
	}
	if got := r.lastQMP().commands(); len(got) != 1 || got[0] != "hmp:savevm live1" {
		t.Fatalf("commands = %v", got)
	}
	if len(r.outputCalls()) != 0 {
		t.Fatal("qemu-img must not touch a running VM's image")
	}
	q := r.lastQMP()
	q.mu.Lock()
	q.hmpOut = "Error: no block device can store vmstate"
	q.mu.Unlock()
	err := b.RestoreSnapshot(context.Background(), vm, "live1")
	if err == nil || !strings.Contains(err.Error(), "no block device") {
		t.Fatalf("HMP error text must surface, got %v", err)
	}
}

// ---- qmpClient over net.Pipe ----

func pipeClient(t *testing.T) (*qmpClient, net.Conn) {
	t.Helper()
	cl, srv := net.Pipe()
	t.Cleanup(func() { _ = cl.Close(); _ = srv.Close() })
	return &qmpClient{conn: cl, dec: json.NewDecoder(cl), log: New(Options{}).log}, srv
}

func TestQMPHandshakeRejectsBadGreeting(t *testing.T) {
	c, srv := pipeClient(t)
	go func() { _, _ = srv.Write([]byte(`{"hello":"world"}` + "\n")) }()
	if err := c.handshake(context.Background()); err == nil {
		t.Fatal("handshake accepted a non-QMP greeting")
	}
}

func TestQMPHandshakeGarbageAndEOF(t *testing.T) {
	for name, payload := range map[string]string{"garbage": "not json at all\n", "eof": ""} {
		t.Run(name, func(t *testing.T) {
			c, srv := pipeClient(t)
			go func() {
				_, _ = srv.Write([]byte(payload))
				_ = srv.Close()
			}()
			if err := c.handshake(context.Background()); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestQMPExecuteContextCancelUnblocks(t *testing.T) {
	c, srv := pipeClient(t)
	go func() {
		dec := json.NewDecoder(srv)
		var req map[string]any
		_ = dec.Decode(&req) // swallow the request, never reply
	}()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	done := make(chan error, 1)
	go func() { _, err := c.Execute(ctx, "stop", nil); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return after cancel")
	}
}

func TestQMPExecuteMalformedReturn(t *testing.T) {
	c, srv := pipeClient(t)
	go func() {
		dec := json.NewDecoder(srv)
		var req map[string]any
		_ = dec.Decode(&req)
		_, _ = srv.Write([]byte(`{"return": 42}` + "\n"))
	}()
	if _, err := c.HumanCommand(context.Background(), "info"); err == nil {
		t.Fatal("non-string HMP return must be a decode error")
	}
}

func TestDialQMPUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := dialQMP(ctx, QMPEndpoint{Network: "tcp", Addr: addr}, New(Options{}).log); err == nil {
		t.Fatal("expected dial error")
	}
}
