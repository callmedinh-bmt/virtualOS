package ui

import (
	"fmt"
	"strings"

	"github.com/gogpu/ui/core/datatable"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// hostFwd is a parsed QEMU hostfwd rule "proto:hostaddr:hostport-guestaddr:guestport".
type hostFwd struct {
	proto, hostAddr, hostPort, guestAddr, guestPort string
}

// parseHostFwd parses a hostfwd rule; empty addresses mean "any" / "guest default".
func parseHostFwd(spec string) (hostFwd, bool) {
	parts := strings.SplitN(strings.TrimSpace(spec), ":", 3)
	if len(parts) != 3 {
		return hostFwd{}, false
	}
	hostPort, guest, found := strings.Cut(parts[2], "-")
	if !found {
		return hostFwd{}, false
	}
	i := strings.LastIndex(guest, ":")
	if i < 0 {
		return hostFwd{}, false
	}
	f := hostFwd{proto: parts[0], hostAddr: parts[1], hostPort: hostPort, guestAddr: guest[:i], guestPort: guest[i+1:]}
	if f.proto == "" {
		f.proto = "tcp"
	}
	if (f.proto != "tcp" && f.proto != "udp") || !isPort(f.hostPort) || !isPort(f.guestPort) {
		return hostFwd{}, false
	}
	return f, true
}

func isPort(s string) bool {
	if s == "" || len(s) > 5 {
		return false
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
		n = n*10 + int(r-'0')
	}
	return n >= 1 && n <= 65535
}

// nicRow and fwdRow back the two tables of the Network tab.
type nicRow struct {
	vmID   int
	vmName string
	index  int
	nic    model.NIC
}

type fwdRow struct {
	vmID   int
	vmName string
	raw    string
	fwd    hostFwd
	valid  bool
}

func collectNet(vms []model.VM) ([]nicRow, []fwdRow) {
	var nics []nicRow
	var fwds []fwdRow
	for _, vm := range vms {
		for i, n := range vm.NICs {
			nics = append(nics, nicRow{vmID: vm.ID, vmName: vm.Name, index: i, nic: n})
			for _, spec := range n.HostFwd {
				f, ok := parseHostFwd(spec)
				fwds = append(fwds, fwdRow{vmID: vm.ID, vmName: vm.Name, raw: spec, fwd: f, valid: ok})
			}
		}
	}
	return nics, fwds
}

// newNetworkView explains the NAT setup and lists NICs and port forwards.
func (a *App) newNetworkView() widget.Widget {
	s := a.st
	info := s.card("Virtual network: user-mode NAT",
		s.text("Guests sit behind QEMU's built-in NAT (10.0.2.0/24, gateway 10.0.2.2, DNS 10.0.2.3) and can reach the internet."),
		s.muted("To reach a guest from this machine, add a port forward (hostfwd), e.g. tcp::2222-:22 lets you ssh to localhost:2222."),
	)
	nicCols := []datatable.Column{
		{Key: "vm", Title: "VM", Width: 170}, {Key: "dev", Title: "Device", Width: 70},
		{Key: "model", Title: "Model", Width: 140}, {Key: "mac", Title: "MAC address", MinWidth: 150},
	}
	nicCell := func(row int, col string) string {
		a.mu.RLock()
		defer a.mu.RUnlock()
		if row < 0 || row >= len(a.nics) {
			return ""
		}
		r := a.nics[row]
		switch col {
		case "vm":
			return fmt.Sprintf("%d (%s)", r.vmID, r.vmName)
		case "dev":
			return fmt.Sprintf("net%d", r.index)
		case "model":
			return r.nic.Model
		}
		return orDash(r.nic.MAC)
	}
	nicCount := func() int {
		a.mu.RLock()
		defer a.mu.RUnlock()
		return len(a.nics)
	}
	fwdCols := []datatable.Column{
		{Key: "vm", Title: "VM", Width: 170}, {Key: "proto", Title: "Protocol", Width: 80},
		{Key: "host", Title: "Host address", Width: 130}, {Key: "hport", Title: "Host port", Width: 90},
		{Key: "guest", Title: "Guest address", Width: 130}, {Key: "gport", Title: "Guest port", MinWidth: 90},
	}
	fwdCell := func(row int, col string) string {
		a.mu.RLock()
		defer a.mu.RUnlock()
		if row < 0 || row >= len(a.fwds) {
			return ""
		}
		r := a.fwds[row]
		if col == "vm" {
			return fmt.Sprintf("%d (%s)", r.vmID, r.vmName)
		}
		if !r.valid {
			if col == "proto" {
				return "invalid: " + r.raw
			}
			return ""
		}
		switch col {
		case "proto":
			return r.fwd.proto
		case "host":
			return orAny(r.fwd.hostAddr)
		case "hport":
			return r.fwd.hostPort
		case "guest":
			return orAny(r.fwd.guestAddr)
		}
		return r.fwd.guestPort
	}
	fwdCount := func() int {
		a.mu.RLock()
		defer a.mu.RUnlock()
		return len(a.fwds)
	}
	none := datatable.SelectionModeOpt(datatable.SelectionNone)
	nicTable := a.newTable(nicCols, -1, nil, nicCount, nicCell, none)
	fwdTable := a.newTable(fwdCols, -1, nil, fwdCount, fwdCell, none)
	return primitives.VBox(
		primitives.Box(info).Padding(12).CrossAlign(primitives.CrossAxisStretch),
		primitives.Box(s.muted("NETWORK DEVICES")).PaddingXY(12, 2),
		primitives.Expanded(nicTable),
		primitives.Box(s.muted("PORT FORWARDS (HOSTFWD)")).PaddingXY(12, 2),
		primitives.Expanded(fwdTable),
	).CrossAlign(primitives.CrossAxisStretch)
}

func orAny(s string) string {
	if s == "" {
		return "any"
	}
	return s
}

// sshCommand returns the ssh command for the first tcp forward to guest port 22.
// Wildcard hosts (empty or 0.0.0.0) listen on all interfaces, so 127.0.0.1 is shown.
func sshCommand(vm model.VM) string {
	for _, n := range vm.NICs {
		for _, spec := range n.HostFwd {
			f, ok := parseHostFwd(spec)
			if !ok || f.proto != "tcp" || f.guestPort != "22" {
				continue
			}
			host := f.hostAddr
			if host == "" || host == "0.0.0.0" {
				host = "127.0.0.1"
			}
			return fmt.Sprintf("ssh -p %s <user>@%s", f.hostPort, host)
		}
	}
	return "No SSH forward. Add hostfwd tcp:127.0.0.1:2222-:22 in Hardware > Edit, then run: ssh -p 2222 <user>@127.0.0.1"
}
