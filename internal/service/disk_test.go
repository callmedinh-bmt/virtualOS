package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

func vmWithDisks(id int, names ...string) model.VM {
	vm := model.VM{ID: id, Name: "d"}
	for _, n := range names {
		vm.Disks = append(vm.Disks, model.Disk{Path: "/data/disks/" + n, SizeGB: 1, Bus: "virtio"})
	}
	return vm
}

func compactCalls(e *env) []string {
	var out []string
	for _, c := range e.be.callList() {
		if len(c) >= 7 && c[:7] == "compact" {
			out = append(out, c)
		}
	}
	return out
}

func TestCompactDisksRejectsNonStoppedWithoutBackendCall(t *testing.T) {
	for _, st := range []model.State{model.StateRunning, model.StatePaused, model.StateStarting, model.StateStopping} {
		e := newEnv(t)
		e.seed(t, vmWithDisks(100, "a", "b"))
		e.be.setState(100, st)
		err := e.svc.CompactDisks(context.Background(), 100)
		if !errors.Is(err, ErrBadState) {
			t.Fatalf("state %s: err = %v, want ErrBadState", st, err)
		}
		if len(e.be.callList()) != 0 {
			t.Fatalf("state %s: backend touched: %v", st, e.be.callList())
		}
		if tk := lastTask(t, e.svc); tk.Status != "error" || tk.Action != "compact-disk" {
			t.Fatalf("task = %+v", tk)
		}
	}
}

func TestCompactDisksStoppedAndErrorCallInDiskOrder(t *testing.T) {
	for _, st := range []model.State{model.StateStopped, model.StateError} {
		e := newEnv(t)
		e.seed(t, vmWithDisks(100, "c", "a", "b"))
		e.be.setState(100, st)
		if err := e.svc.CompactDisks(context.Background(), 100); err != nil {
			t.Fatalf("state %s: %v", st, err)
		}
		want := []string{"compact c", "compact a", "compact b"}
		if got := compactCalls(e); !reflect.DeepEqual(got, want) {
			t.Fatalf("compact calls = %v, want %v", got, want)
		}
		if tk := lastTask(t, e.svc); tk.Status != "ok" || tk.VMID != 100 {
			t.Fatalf("task = %+v", tk)
		}
	}
}

func TestCompactDisksStopsAtFirstError(t *testing.T) {
	e := newEnv(t)
	e.seed(t, vmWithDisks(100, "a", "b", "c"))
	e.be.setState(100, model.StateStopped)
	boom := errors.New("boom")
	e.be.compactErr = map[string]error{"b": boom}
	err := e.svc.CompactDisks(context.Background(), 100)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want wrapping boom", err)
	}
	if got, want := compactCalls(e), []string{"compact a", "compact b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("compact calls = %v, want %v", got, want)
	}
	if tk := lastTask(t, e.svc); tk.Status != "error" {
		t.Fatalf("task = %+v", tk)
	}
}

func TestCompactDisksUsageProbeFailureSkipsCompact(t *testing.T) {
	e := newEnv(t)
	e.seed(t, vmWithDisks(100, "a"))
	e.be.usageErr = map[string]error{"a": errors.New("no info")}
	if err := e.svc.CompactDisks(context.Background(), 100); err == nil {
		t.Fatal("want error")
	}
	if len(compactCalls(e)) != 0 {
		t.Fatalf("compact ran despite failed probe: %v", e.be.callList())
	}
}

func TestCompactDisksNoDisksAndUnknownVM(t *testing.T) {
	e := newEnv(t)
	e.seed(t, vmWithDisks(100))
	if err := e.svc.CompactDisks(context.Background(), 100); err != nil {
		t.Fatalf("no disks: %v", err)
	}
	if err := e.svc.CompactDisks(context.Background(), 999); !errors.Is(err, errNotFound) {
		t.Fatalf("unknown vm err = %v", err)
	}
	if len(e.be.callList()) != 0 {
		t.Fatalf("backend touched: %v", e.be.callList())
	}
}

func TestCompactDisksContextCancelledReachesBackendOnly(t *testing.T) {
	e := newEnv(t)
	e.seed(t, vmWithDisks(100, "a"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Must not panic or deadlock; result depends on backend honouring ctx.
	_ = e.svc.CompactDisks(ctx, 100)
}

func TestDiskUsagesLengthAndValues(t *testing.T) {
	e := newEnv(t)
	e.seed(t, vmWithDisks(100, "a", "b", "c"))
	e.be.usage = map[string]model.DiskUsage{
		"a": {ActualBytes: 1, VirtualBytes: 10}, "b": {ActualBytes: 2, VirtualBytes: 20}, "c": {ActualBytes: 3, VirtualBytes: 30},
	}
	got, err := e.svc.DiskUsages(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	want := []model.DiskUsage{{ActualBytes: 1, VirtualBytes: 10}, {ActualBytes: 2, VirtualBytes: 20}, {ActualBytes: 3, VirtualBytes: 30}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestDiskUsagesNoDisksIsEmptyNotError(t *testing.T) {
	e := newEnv(t)
	e.seed(t, vmWithDisks(100))
	got, err := e.svc.DiskUsages(context.Background(), 100)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v err %v", got, err)
	}
}

func TestDiskUsagesUnknownVMAndBackendError(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.DiskUsages(context.Background(), 5); !errors.Is(err, errNotFound) {
		t.Fatalf("err = %v", err)
	}
	e.seed(t, vmWithDisks(100, "a", "b"))
	e.be.usageErr = map[string]error{"b": errors.New("bad image")}
	got, err := e.svc.DiskUsages(context.Background(), 100)
	if err == nil || got != nil {
		t.Fatalf("got %v err %v, want nil+error", got, err)
	}
}

func TestDiskUsagesWorksWhileRunning(t *testing.T) {
	e := newEnv(t)
	e.seed(t, vmWithDisks(100, "a"))
	e.be.setState(100, model.StateRunning)
	if _, err := e.svc.DiskUsages(context.Background(), 100); err != nil {
		t.Fatalf("read-only probe must work on running VM: %v", err)
	}
}

func TestConcurrentCompactDisksSameVMDoNotOverlap(t *testing.T) {
	e := newEnv(t)
	e.seed(t, vmWithDisks(100, "a", "b"))
	e.be.setState(100, model.StateStopped)
	e.be.onCompact = func(string) { time.Sleep(5 * time.Millisecond) }
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.svc.CompactDisks(context.Background(), 100); err != nil {
				t.Errorf("compact: %v", err)
			}
		}()
	}
	wg.Wait()
	if e.be.compactPeak != 1 {
		t.Fatalf("%d compactions overlapped on one VM", e.be.compactPeak)
	}
	if n := len(compactCalls(e)); n != 16 {
		t.Fatalf("compact calls = %d, want 16", n)
	}
	e.svc.mu.Lock()
	leaked := len(e.svc.locks)
	e.svc.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("%d VM locks leaked", leaked)
	}
}

func TestCompactDisksBlocksStartOnSameVM(t *testing.T) {
	e := newEnv(t)
	e.seed(t, vmWithDisks(100, "a"))
	e.be.setState(100, model.StateStopped)
	inCompact, release := make(chan struct{}), make(chan struct{})
	e.be.onCompact = func(string) { close(inCompact); <-release }
	done := make(chan error, 1)
	go func() { done <- e.svc.CompactDisks(context.Background(), 100) }()
	<-inCompact
	started := make(chan error, 1)
	go func() { started <- e.svc.StartVM(context.Background(), 100) }()
	select {
	case err := <-started:
		t.Fatalf("StartVM ran during compaction: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	<-started
	var order []string
	for _, c := range e.be.callList() {
		if c == "compact a" || c == fmt.Sprintf("start %d", 100) {
			order = append(order, c)
		}
	}
	if !reflect.DeepEqual(order, []string{"compact a", "start 100"}) {
		t.Fatalf("order = %v", order)
	}
}
