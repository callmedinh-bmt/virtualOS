package qemu

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// noKillRunner spawns the usual fakeProc but ignores Kill, like a QEMU stuck in uninterruptible I/O.
type noKillRunner struct{ *fakeRunner }

type noKillProc struct{ *fakeProc }

func (n noKillRunner) Start(bin string, args ...string) (Process, error) {
	p, err := n.fakeRunner.Start(bin, args...)
	if err != nil {
		return nil, err
	}
	return noKillProc{p.(*fakeProc)}, nil
}

func (noKillProc) Kill() error { return nil }

// allProcs returns every fake process the runner has spawned, in spawn order.
func allProcs(r *fakeRunner) []*fakeProc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*fakeProc(nil), r.procs...)
}

// startVMs starts n fake VMs with consecutive IDs (baseVM().ID, +1, ...) and no display.
func startVMs(t *testing.T, b *Backend, n int) []model.VM {
	t.Helper()
	vms := make([]model.VM, 0, n)
	for i := 0; i < n; i++ {
		vm := baseVM()
		vm.ID += i
		vm.Display = "none"
		if err := b.Start(context.Background(), vm); err != nil {
			t.Fatalf("Start vm %d: %v", vm.ID, err)
		}
		vms = append(vms, vm)
	}
	return vms
}

func TestShutdownKillsEveryActiveVM(t *testing.T) {
	b, r := newTestBackend(t)
	vms := startVMs(t, b, 2)

	if err := b.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	procs := allProcs(r)
	if len(procs) != len(vms) {
		t.Fatalf("spawned %d procs, want %d", len(procs), len(vms))
	}
	for i, p := range procs {
		if !p.killed.Load() {
			t.Errorf("proc %d (pid %d) was not killed", i, p.PID())
		}
	}
	// Shutdown waits on e.done and watch sets the state before closing it, so this is deterministic.
	for _, vm := range vms {
		if st := b.Status(vm.ID).State; st != model.StateStopped {
			t.Errorf("vm %d state = %v, want Stopped", vm.ID, st)
		}
	}
}

func TestStartAfterShutdownRefusedWithoutSpawning(t *testing.T) {
	b, r := newTestBackend(t)
	startVMs(t, b, 1)
	if err := b.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	before := r.startCount()

	// Both a new VM ID and the VM that was just killed (ID 100) must be refused.
	for _, id := range []int{baseVM().ID, baseVM().ID + 1} {
		vm := baseVM()
		vm.ID = id
		vm.Display = "none"
		err := b.Start(context.Background(), vm)
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("Start vm %d after Shutdown err = %v, want ErrShuttingDown", vm.ID, err)
		}
	}
	if got := r.startCount(); got != before {
		t.Fatalf("runner spawned %d process(es) after Shutdown", got-before)
	}
}

func TestShutdownIsIdempotent(t *testing.T) {
	b, r := newTestBackend(t)
	startVMs(t, b, 1)
	for i := 1; i <= 2; i++ {
		if err := b.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown call %d: %v", i, err)
		}
	}
	if !allProcs(r)[0].killed.Load() {
		t.Fatal("proc not killed by first Shutdown")
	}
}

func TestShutdownWithoutVMsReturnsNil(t *testing.T) {
	b, r := newTestBackend(t)
	if err := b.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown with no VMs: %v", err)
	}
	if n := r.startCount(); n != 0 {
		t.Fatalf("Shutdown spawned %d process(es)", n)
	}
}

func TestShutdownSkipsAlreadyStoppedVM(t *testing.T) {
	b, r, vm := startedVM(t)
	r.lastProc().exit(nil)
	eventually(t, "stopped", func() bool { return b.Status(vm.ID).State == model.StateStopped })

	if err := b.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if r.lastProc().killed.Load() {
		t.Fatal("Shutdown killed a process that had already exited on its own")
	}
}

func TestShutdownExpiredCtxWithStuckProcReturnsError(t *testing.T) {
	b, r := newTestBackend(t)
	b.runner = noKillRunner{r}
	startVMs(t, b, 1)
	// Let the watch goroutine finish once the test is over.
	t.Cleanup(func() { r.lastProc().exit(nil) })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- b.Shutdown(ctx) }()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown err = %v, want wrapped context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown hung on a stuck process with an expired context")
	}
}

func TestShutdownRacingStartsLeavesNoLiveProcess(t *testing.T) {
	b, r := newTestBackend(t)
	const n = 8
	gate := make(chan struct{})
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		vm := baseVM()
		vm.ID = 200 + i
		vm.Display = "none"
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			errs <- b.Start(context.Background(), vm)
		}()
	}
	close(gate)
	if err := b.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
	wg.Wait()
	close(errs)

	// Start may lose the race in three ways: refused, or killed mid-launch. Anything else is a bug.
	for err := range errs {
		if err != nil && !errors.Is(err, ErrShuttingDown) && !strings.Contains(err.Error(), "exited before QMP") {
			t.Errorf("unexpected Start error: %v", err)
		}
	}
	// Every spawned process must be dead once all Starts have returned, even those
	// that Shutdown did not see because they were still launching.
	for i, p := range allProcs(r) {
		if !p.killed.Load() {
			t.Errorf("proc %d (pid %d) still alive after Shutdown and Starts returned", i, p.PID())
		}
	}
}
