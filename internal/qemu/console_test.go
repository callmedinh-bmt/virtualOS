package qemu

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// vncArg returns the value following "-vnc" and whether it was present.
func vncArg(args []string) (string, bool) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-vnc" {
			return args[i+1], true
		}
	}
	return "", false
}

func TestBuildArgsEmbeddedVNCOffsetAndLoopback(t *testing.T) {
	for _, port := range []int{5900, 5901, 5950, 5999} {
		vm := baseVM()
		vm.Display = "embedded"
		in := baseInput(vm)
		in.VNCPort = port
		args := BuildArgs(in)
		got, ok := vncArg(args)
		if want := "127.0.0.1:" + strconv.Itoa(port-5900); !ok || got != want {
			t.Fatalf("port %d: -vnc = %q (present=%v), want %q", port, got, ok, want)
		}
		assertTablet(t, vm, args)
		if indexOfDevice(args, xhciArg) == -1 {
			t.Fatalf("tablet args missing: %v", args)
		}
	}
}

// Counter-check for a regression where ":N" alone binds every interface and exposes the guest screen.
func TestBuildArgsVNCNeverBindsAllInterfaces(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		vm := baseVM()
		vm.Display = rapid.SampledFrom([]string{"embedded", "vnc"}).Draw(rt, "display")
		in := baseInput(vm)
		if vm.Display == "vnc" {
			vm.VNCPort = rapid.IntRange(5900, 65535).Draw(rt, "vnc")
			in.VM = vm
		} else {
			in.VNCPort = rapid.IntRange(5900, 5999).Draw(rt, "pick")
			in.VM.VNCPort = rapid.IntRange(0, 70000).Draw(rt, "ignored")
		}
		args := BuildArgs(in)
		got, ok := vncArg(args)
		if !ok || !strings.HasPrefix(got, "127.0.0.1:") {
			rt.Fatalf("-vnc %q is not loopback-bound: %v", got, args)
		}
		for _, a := range args {
			if strings.HasPrefix(a, ":") && len(a) > 1 && a[1] >= '0' && a[1] <= '9' {
				rt.Fatalf("bare %q argument would bind all interfaces: %v", a, args)
			}
		}
		want := in.VNCPort
		if vm.Display == "vnc" {
			want = vm.VNCPort
		}
		if got != "127.0.0.1:"+strconv.Itoa(want-5900) {
			rt.Fatalf("-vnc %q does not match port %d", got, want)
		}
	})
}

func TestBuildArgsEmbeddedHasNoWindowDisplay(t *testing.T) {
	vm := baseVM()
	vm.Display = "embedded"
	in := baseInput(vm)
	in.VNCPort = 5901
	args := BuildArgs(in)
	for i, a := range args {
		if a == "-display" {
			t.Fatalf("embedded must not open a window, found -display %s", args[i+1])
		}
	}
}

func TestValidateVMEmbeddedNeedsNoVNCPort(t *testing.T) {
	for _, p := range []int{0, 1, 5901, 70000, -5} {
		vm := baseVM()
		vm.Display, vm.VNCPort = "embedded", p
		if err := ValidateVM(vm); err != nil {
			t.Fatalf("vncPort=%d: %v", p, err)
		}
	}
	vm := baseVM()
	vm.Display, vm.VNCPort = "vnc", 0
	if err := ValidateVM(vm); err == nil {
		t.Fatal("display=vnc without port must still be rejected")
	}
}

// newConsoleBackend builds a Backend with a controllable PortFree so tests never touch real ports.
func newConsoleBackend(t *testing.T, portFree func(int) bool) (*Backend, *fakeRunner) {
	t.Helper()
	qdir := t.TempDir()
	for _, n := range []string{"qemu-system-x86_64", "qemu-img"} {
		if err := os.WriteFile(filepath.Join(qdir, exeName(n)), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := &fakeRunner{t: t}
	return New(Options{DataDir: t.TempDir(), QEMUDir: qdir, Runner: r, PortFree: portFree}), r
}

func embeddedVM(id int) model.VM {
	vm := baseVM()
	vm.ID, vm.Name, vm.Display = id, "emb"+strconv.Itoa(id), "embedded"
	return vm
}

func startedPorts(r *fakeRunner) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, a := range r.starts {
		v, _ := vncArg(a)
		out = append(out, v)
	}
	return out
}

func TestPickVNCPortUniqueAcrossConcurrentStarts(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(2, 12).Draw(rt, "vms")
		b, r := newConsoleBackend(t, func(int) bool { return true })
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				if err := b.Start(context.Background(), embeddedVM(id)); err != nil {
					errs <- err
				}
			}(100 + i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			rt.Fatalf("Start: %v", err)
		}
		seen := map[string]bool{}
		for _, p := range startedPorts(r) {
			if seen[p] {
				rt.Fatalf("duplicate VNC display %s among %v", p, startedPorts(r))
			}
			seen[p] = true
		}
		addrs := map[string]bool{}
		for i := 0; i < n; i++ {
			a, err := b.ConsoleAddr(100 + i)
			if err != nil {
				rt.Fatalf("ConsoleAddr(%d): %v", 100+i, err)
			}
			if addrs[a] {
				rt.Fatalf("duplicate console address %s", a)
			}
			addrs[a] = true
		}
	})
}

func TestPickVNCPortSkipsBusyPortsAndExhausts(t *testing.T) {
	// Only 5902 and 5903 are bindable.
	b, r := newConsoleBackend(t, func(p int) bool { return p == 5902 || p == 5903 })
	for id := 100; id < 102; id++ {
		if err := b.Start(context.Background(), embeddedVM(id)); err != nil {
			t.Fatalf("Start %d: %v", id, err)
		}
	}
	if got := startedPorts(r); got[0] != "127.0.0.1:2" || got[1] != "127.0.0.1:3" {
		t.Fatalf("displays = %v, want :2 then :3", got)
	}
	err := b.Start(context.Background(), embeddedVM(102))
	if err == nil || !strings.Contains(err.Error(), "no free VNC port") {
		t.Fatalf("third Start err = %v, want no free VNC port", err)
	}
	if st := b.Status(102); st.State != model.StateError {
		t.Fatalf("state after exhaustion = %v", st.State)
	}
	if r.startCount() != 2 {
		t.Fatalf("runner must not spawn when no port is free, starts=%d", r.startCount())
	}
	if _, err := b.ConsoleAddr(102); err == nil {
		t.Fatal("ConsoleAddr must fail for a VM that failed to start")
	}
}

func TestPickVNCPortFreedWhenProcessExits(t *testing.T) {
	b, r := newConsoleBackend(t, func(p int) bool { return p == 5905 })
	if err := b.Start(context.Background(), embeddedVM(100)); err != nil {
		t.Fatal(err)
	}
	if err := b.Start(context.Background(), embeddedVM(101)); err == nil {
		t.Fatal("second VM must not get the only port")
	}
	r.lastProc().exit(nil)
	eventually(t, "vm 100 stopped", func() bool { return b.Status(100).State == model.StateStopped })
	if err := b.Start(context.Background(), embeddedVM(101)); err != nil {
		t.Fatalf("port should be reusable after exit: %v", err)
	}
}

func TestConsoleAddrStates(t *testing.T) {
	b, r := newConsoleBackend(t, func(int) bool { return true })
	if _, err := b.ConsoleAddr(100); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("unknown VM: %v, want ErrNotRunning", err)
	}
	if err := b.Start(context.Background(), embeddedVM(100)); err != nil {
		t.Fatal(err)
	}
	addr, err := b.ConsoleAddr(100)
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("addr %q must be loopback host:port (%v)", addr, err)
	}
	if p, _ := strconv.Atoi(port); p < 5900 || p > 5999 {
		t.Fatalf("port %s outside 5900-5999", port)
	}
	if want := fmt.Sprintf("127.0.0.1:%d", func() int {
		v, _ := vncArg(r.starts[0])
		_, n, _ := strings.Cut(v, ":")
		x, _ := strconv.Atoi(n)
		return 5900 + x
	}()); addr != want {
		t.Fatalf("ConsoleAddr %q disagrees with the -vnc argument (%q)", addr, want)
	}
	r.lastProc().exit(nil)
	eventually(t, "stopped", func() bool { return b.Status(100).State == model.StateStopped })
	if _, err := b.ConsoleAddr(100); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("after exit: %v, want ErrNotRunning", err)
	}
}

func TestConsoleAddrNoVNCDisplay(t *testing.T) {
	for _, display := range []string{"sdl", "gtk", "none"} {
		b, _ := newConsoleBackend(t, nil)
		vm := baseVM()
		vm.Display = display
		if err := b.Start(context.Background(), vm); err != nil {
			t.Fatal(err)
		}
		_, err := b.ConsoleAddr(vm.ID)
		if err == nil || !strings.Contains(err.Error(), "no VNC display") {
			t.Fatalf("display %s: err = %v, want 'no VNC display'", display, err)
		}
	}
}

func TestConsoleAddrVNCDisplayUsesConfiguredPort(t *testing.T) {
	b, _ := newConsoleBackend(t, nil)
	vm := baseVM()
	vm.Display, vm.VNCPort = "vnc", 5933
	if err := b.Start(context.Background(), vm); err != nil {
		t.Fatal(err)
	}
	if addr, err := b.ConsoleAddr(vm.ID); err != nil || addr != "127.0.0.1:5933" {
		t.Fatalf("addr=%q err=%v", addr, err)
	}
}

func TestConsoleAddrClearedAfterKill(t *testing.T) {
	b, _ := newConsoleBackend(t, func(int) bool { return true })
	if err := b.Start(context.Background(), embeddedVM(100)); err != nil {
		t.Fatal(err)
	}
	if err := b.Stop(context.Background(), 100, true); err != nil {
		t.Fatal(err)
	}
	eventually(t, "address cleared", func() bool { _, err := b.ConsoleAddr(100); return err != nil })
	b.mu.Lock()
	v := b.vms[100].vnc
	b.mu.Unlock()
	if v != "" {
		t.Fatalf("entry still holds vnc %q after exit", v)
	}
}
