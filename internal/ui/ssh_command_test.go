package ui

import (
	"fmt"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

const noSSHPrefix = "No SSH forward"

func vmWithFwd(fwd ...string) model.VM {
	return model.VM{NICs: []model.NIC{{HostFwd: fwd}}}
}

func TestSSHCommand(t *testing.T) {
	tests := []struct {
		name string
		vm   model.VM
		want string // exact string, or a prefix when it ends with "*"
	}{
		{"loopback rule", vmWithFwd("tcp:127.0.0.1:2300-:22"), "ssh -p 2300 <user>@127.0.0.1"},
		{"empty host means loopback", vmWithFwd("tcp::2222-:22"), "ssh -p 2222 <user>@127.0.0.1"},
		{"0.0.0.0 shown as loopback", vmWithFwd("tcp:0.0.0.0:2222-:22"), "ssh -p 2222 <user>@127.0.0.1"},
		{"explicit host kept", vmWithFwd("tcp:192.168.1.5:2222-:22"), "ssh -p 2222 <user>@192.168.1.5"},
		{"guest address ignored", vmWithFwd("tcp:127.0.0.1:2222-10.0.2.15:22"), "ssh -p 2222 <user>@127.0.0.1"},
		{"surrounding spaces trimmed", vmWithFwd(" tcp::2222-:22 "), "ssh -p 2222 <user>@127.0.0.1"},
		{"max port", vmWithFwd("tcp::65535-:22"), "ssh -p 65535 <user>@127.0.0.1"},
		{"udp:22 is not ssh", vmWithFwd("udp::2222-:22"), noSSHPrefix + "*"},
		{"tcp guest port 2222 is not ssh", vmWithFwd("tcp::2222-:2222"), noSSHPrefix + "*"},
		{"udp guest 22 with tcp host port", vmWithFwd("udp::22-:22"), noSSHPrefix + "*"},
		{"no guest part", vmWithFwd("tcp::2222"), noSSHPrefix + "*"},
		{"non-numeric host port", vmWithFwd("tcp::abc-:22"), noSSHPrefix + "*"},
		{"port out of range", vmWithFwd("tcp::70000-:22"), noSSHPrefix + "*"},
		{"injected option", vmWithFwd("tcp::2222-:22,restrict=off"), noSSHPrefix + "*"},
		{"empty rule", vmWithFwd(""), noSSHPrefix + "*"},
		{"no NIC", model.VM{}, noSSHPrefix + "*"},
		{"NIC without rules", vmWithFwd(), noSSHPrefix + "*"},
		{"first valid rule wins", vmWithFwd("udp::53-:22", "tcp::2250-:22", "tcp::2251-:22"), "ssh -p 2250 <user>@127.0.0.1"},
		{"second NIC used when first has no ssh", model.VM{NICs: []model.NIC{
			{HostFwd: []string{"tcp::3389-:3389"}},
			{HostFwd: []string{"tcp::2223-:22"}},
		}}, "ssh -p 2223 <user>@127.0.0.1"},
		{"first NIC wins over second", model.VM{NICs: []model.NIC{
			{HostFwd: []string{"tcp::2222-:22"}},
			{HostFwd: []string{"tcp::2223-:22"}},
		}}, "ssh -p 2222 <user>@127.0.0.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sshCommand(tt.vm)
			if prefix, ok := strings.CutSuffix(tt.want, "*"); ok {
				if !strings.HasPrefix(got, prefix) {
					t.Fatalf("sshCommand() = %q, want prefix %q", got, prefix)
				}
				return
			}
			if got != tt.want {
				t.Fatalf("sshCommand() = %q, want %q", got, tt.want)
			}
		})
	}
}

// Property: for a single rule, the command is an ssh line exactly when the rule is tcp to guest
// port 22, and its host is the rule's host (or 127.0.0.1 for empty / 0.0.0.0).
func TestSSHCommandProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		proto := rapid.SampledFrom([]string{"tcp", "udp"}).Draw(rt, "proto")
		host := rapid.SampledFrom([]string{"", "0.0.0.0", "127.0.0.1", "10.0.2.15"}).Draw(rt, "host")
		hostPort := rapid.IntRange(1, 65535).Draw(rt, "hostPort")
		guestPort := rapid.SampledFrom([]int{22, 2222, 3389, 65535}).Draw(rt, "guest")
		rule := fmt.Sprintf("%s:%s:%d-:%d", proto, host, hostPort, guestPort)

		got := sshCommand(vmWithFwd(rule))
		if proto != "tcp" || guestPort != 22 {
			if !strings.HasPrefix(got, noSSHPrefix) {
				rt.Fatalf("rule %q: sshCommand() = %q, want no-ssh hint", rule, got)
			}
			return
		}
		wantHost := host
		if host == "" || host == "0.0.0.0" {
			wantHost = "127.0.0.1"
		}
		want := fmt.Sprintf("ssh -p %d <user>@%s", hostPort, wantHost)
		if got != want {
			rt.Fatalf("rule %q: sshCommand() = %q, want %q", rule, got, want)
		}
	})
}

// Property: arbitrary rule strings and NIC layouts never panic and always give one of the two shapes.
func TestSSHCommandArbitraryInputProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		nics := rapid.SliceOfN(rapid.SliceOfN(rapid.String(), 0, 3), 0, 3).Draw(rt, "nics")
		vm := model.VM{}
		for _, fwd := range nics {
			vm.NICs = append(vm.NICs, model.NIC{HostFwd: fwd})
		}
		got := sshCommand(vm)
		if !strings.HasPrefix(got, "ssh -p ") && !strings.HasPrefix(got, noSSHPrefix) {
			rt.Fatalf("unexpected output %q for %v", got, nics)
		}
	})
}
