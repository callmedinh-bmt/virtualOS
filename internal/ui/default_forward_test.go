package ui

import (
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

const (
	fwdLo = 20000 // inclusive lower bound of randomFreePort's range
	fwdHi = 60000 // exclusive upper bound
)

var defaultFwdRe = regexp.MustCompile(`^tcp:127\.0\.0\.1:(\d+)-:22$`)

// newFwdApp builds an App whose cached VM list is vms, without starting any refresh.
func newFwdApp(t *testing.T, vms ...model.VM) *App {
	t.Helper()
	a := New(Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	a.mu.Lock()
	a.vms = vms
	a.mu.Unlock()
	return a
}

// checkDefaultFwd asserts s is the exact default SSH rule and returns its host port.
func checkDefaultFwd(t *testing.T, s string) int {
	t.Helper()
	m := defaultFwdRe.FindStringSubmatch(s)
	if m == nil {
		t.Fatalf("default forward %q does not match tcp:127.0.0.1:<port>-:22", s)
	}
	f, ok := parseHostFwd(s)
	if !ok {
		t.Fatalf("default forward %q is not a valid hostfwd rule", s)
	}
	if f.proto != "tcp" || f.hostAddr != "127.0.0.1" || f.guestPort != "22" {
		t.Fatalf("default forward %q parsed as %+v", s, f)
	}
	p, err := strconv.Atoi(m[1])
	if err != nil || p < fwdLo || p >= fwdHi {
		t.Fatalf("default forward port %q outside [%d,%d)", m[1], fwdLo, fwdHi)
	}
	return p
}

// fwdSpec builds a valid hostfwd rule for a host port.
func fwdSpec(port int) string {
	return "tcp:127.0.0.1:" + strconv.Itoa(port) + "-:22"
}

// holdPorts binds n distinct listeners on random ports in the range; closed on cleanup.
func holdPorts(t *testing.T, n int) map[int]bool {
	t.Helper()
	held := map[int]bool{}
	for len(held) < n {
		p := fwdLo + rand.IntN(fwdHi-fwdLo)
		if held[p] {
			continue
		}
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err != nil {
			continue // already taken on this host, pick another
		}
		t.Cleanup(func() { l.Close() })
		held[p] = true
	}
	return held
}

// --- (a) new VM form pre-fills a default SSH forward ---

func TestDefaultSSHForwardOnNewVM(t *testing.T) {
	a := newFwdApp(t)
	f := a.newVMForm(nil)
	checkDefaultFwd(t, f.fwd.Get())
}

func TestDefaultSSHForwardAvoidsUsedPortsProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Large used sets: many VMs, each with several rules, some on the guest/unparseable side.
		ports := rapid.SliceOfN(rapid.IntRange(fwdLo, fwdHi-1), 0, 3000).Draw(rt, "ports")
		var vms []model.VM
		for i := 0; i < len(ports); i += 1 + i%7 {
			end := min(i+1+i%7, len(ports))
			var fwd []string
			for _, p := range ports[i:end] {
				fwd = append(fwd, fwdSpec(p))
			}
			vms = append(vms, model.VM{NICs: []model.NIC{{HostFwd: fwd}}})
		}
		// Bad rules must be ignored, not treated as ports.
		vms = append(vms, model.VM{NICs: []model.NIC{{HostFwd: []string{"garbage", "tcp::abc-:22"}}}})

		a := newFwdApp(t, vms...)
		p := checkDefaultFwd(t, a.newVMForm(nil).fwd.Get())
		used := map[int]bool{}
		for _, q := range ports {
			used[q] = true
		}
		if used[p] {
			rt.Fatalf("default forward reuses port %d already in use by a VM", p)
		}
	})
}

// --- (b) edit form: pre-fill only when NIC 0 has no HostFwd ---

func TestEditFormKeepsExistingForwardProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 5).Draw(rt, "rules")
		var rules []string
		for i := 0; i < n; i++ {
			proto := rapid.SampledFrom([]string{"tcp", "udp"}).Draw(rt, "proto")
			port := rapid.IntRange(1, 65535).Draw(rt, "port")
			rules = append(rules, fmt.Sprintf("%s::%d-:22", proto, port))
		}
		vm := model.VM{NICs: []model.NIC{{HostFwd: rules}}}
		a := newFwdApp(t, vm)
		want := strings.Join(rules, ", ")
		if got := a.newVMForm(&vm).fwd.Get(); got != want {
			t.Fatalf("edit form fwd = %q, want unchanged %q", got, want)
		}
	})
}

func TestEditFormKeepsExistingForwardTable(t *testing.T) {
	tests := []struct {
		name string
		vm   model.VM
		want string
	}{
		{"loopback rule kept", model.VM{NICs: []model.NIC{{HostFwd: []string{"tcp:127.0.0.1:2300-:22"}}}}, "tcp:127.0.0.1:2300-:22"},
		{"non-ssh rule kept as is", model.VM{NICs: []model.NIC{{HostFwd: []string{"tcp::2300-:2300"}}}}, "tcp::2300-:2300"},
		{"two rules joined", model.VM{NICs: []model.NIC{{HostFwd: []string{"tcp::2300-:22", "tcp::3389-:3389"}}}}, "tcp::2300-:22, tcp::3389-:3389"},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			a := newFwdApp(t, c.vm)
			if got := a.newVMForm(&c.vm).fwd.Get(); got != c.want {
				t.Fatalf("fwd = %q, want %q", got, c.want)
			}
		})
	}
}

func TestEditFormPrefillsWhenNIC0HasNoForward(t *testing.T) {
	tests := []struct {
		name string
		vm   model.VM
	}{
		{"no NICs", model.VM{}},
		{"NIC0 empty HostFwd", model.VM{NICs: []model.NIC{{}}}},
		{"NIC0 empty, NIC1 has forward", model.VM{NICs: []model.NIC{{}, {HostFwd: []string{"tcp::2300-:22"}}}}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			a := newFwdApp(t, c.vm)
			checkDefaultFwd(t, a.newVMForm(&c.vm).fwd.Get())
		})
	}
}

func TestEditFormPrefillAvoidsOwnNIC1Port(t *testing.T) {
	// NIC0 has no rule, so the pre-fill must still avoid the port NIC1 already forwards.
	vm := model.VM{NICs: []model.NIC{{}, {HostFwd: []string{fwdSpec(30000)}}}}
	a := newFwdApp(t, vm)
	for range 50 {
		if p := checkDefaultFwd(t, a.newVMForm(&vm).fwd.Get()); p == 30000 {
			t.Fatalf("pre-fill reused port 30000 of the VM's own NIC1")
		}
	}
}

// --- (c) randomFreePort ---

func TestRandomFreePortReturnsFalseWhenAllUsed(t *testing.T) {
	used := map[int]bool{}
	for p := fwdLo; p < fwdHi; p++ {
		used[p] = true
	}
	for range 5 {
		if p, ok := randomFreePort(used); ok {
			t.Fatalf("randomFreePort returned %d with every port in range used", p)
		}
	}
}

func TestRandomFreePortAlmostAllUsedProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		// Exactly one port in range is left free; the only valid answer is that port or false.
		free := rapid.IntRange(fwdLo, fwdHi-1).Draw(rt, "free")
		used := make(map[int]bool, fwdHi-fwdLo)
		for p := fwdLo; p < fwdHi; p++ {
			if p != free {
				used[p] = true
			}
		}
		p, ok := randomFreePort(used)
		if ok && p != free {
			rt.Fatalf("returned %d, the only unused port is %d", p, free)
		}
	})
}

func TestRandomFreePortRangeAndUsedProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		used := map[int]bool{}
		for _, p := range rapid.SliceOfN(rapid.IntRange(fwdLo, fwdHi-1), 0, 20000).Draw(rt, "used") {
			used[p] = true
		}
		p, ok := randomFreePort(used)
		if !ok {
			return // allowed: 50 random tries can all miss on a crowded range
		}
		if p < fwdLo || p >= fwdHi {
			rt.Fatalf("port %d outside [%d,%d)", p, fwdLo, fwdHi)
		}
		if used[p] {
			rt.Fatalf("returned used port %d", p)
		}
	})
}

func TestRandomFreePortNeverReturnsHeldPort(t *testing.T) {
	// Candidates = held ports (really bound) + free ports. Every port outside
	// these two sets is marked used, so the function can only pick from them.
	held := holdPorts(t, 200)
	free := map[int]bool{}
	for len(free) < 200 {
		p := fwdLo + rand.IntN(fwdHi-fwdLo)
		if !held[p] {
			free[p] = true
		}
	}
	used := map[int]bool{}
	for p := fwdLo; p < fwdHi; p++ {
		if !held[p] && !free[p] {
			used[p] = true
		}
	}
	got := 0
	for range 300 {
		p, ok := randomFreePort(used)
		if !ok {
			continue
		}
		got++
		if held[p] {
			t.Fatalf("returned port %d that is bound by a live listener", p)
		}
		if !free[p] {
			t.Fatalf("returned port %d outside the candidate set", p)
		}
	}
	if got == 0 {
		t.Fatalf("no successful picks in 300 calls; test cannot show the bind check works")
	}
}

func TestRandomFreePortSpreads(t *testing.T) {
	seen := map[int]bool{}
	for range 200 {
		p, ok := randomFreePort(map[int]bool{})
		if !ok {
			t.Fatalf("randomFreePort failed on an empty used set")
		}
		seen[p] = true
	}
	if len(seen) < 100 {
		t.Fatalf("200 calls gave only %d distinct ports; not random", len(seen))
	}
}
