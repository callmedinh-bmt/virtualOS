package service

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"strconv"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// ErrInvalid wraps every validation failure so the UI can use errors.Is.
var ErrInvalid = errors.New("invalid input")

// Limits from the product spec.
const (
	minCPU      = 1
	maxCPU      = 256
	minMemoryMB = 16
	maxMemoryMB = 4 * 1024 * 1024 // 4 TB
	minDiskGB   = 1
	maxDiskGB   = 65536
)

var (
	nameRe     = regexp.MustCompile(`^[a-zA-Z0-9_.][a-zA-Z0-9\-_. ]{0,62}$`)
	snapshotRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,39}$`)
	macRe      = regexp.MustCompile(`^[0-9a-fA-F]{2}(:[0-9a-fA-F]{2}){5}$`)
	// proto:hostaddr:hostport-guestaddr:guestport, addresses optional (QEMU hostfwd syntax).
	hostFwdRe = regexp.MustCompile(`^(tcp|udp):([0-9.]*):(\d{1,5})-([0-9.]*):(\d{1,5})$`)
)

var (
	validOS      = set("linux", "windows", "other")
	validArch    = set("x86_64", "aarch64")
	validBIOS    = set("seabios", "uefi")
	validMachine = set("q35", "pc")
	validAccel   = set("auto", "whpx", "kvm", "hvf", "tcg")
	validDisplay = set("embedded", "sdl", "gtk", "vnc", "none")
	validBus     = set("virtio", "sata", "ide")
	validNIC     = set("virtio-net-pci", "e1000", "rtl8139")
)

func set(v ...string) map[string]bool {
	m := make(map[string]bool, len(v))
	for _, s := range v {
		m[s] = true
	}
	return m
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// ValidateName checks a VM name.
func ValidateName(name string) error {
	if !nameRe.MatchString(name) {
		return invalidf("name must be 1-63 characters of [a-zA-Z0-9-_. ] and not start with '-', got %q", name)
	}
	return nil
}

// ValidateSnapshotName checks a snapshot name.
func ValidateSnapshotName(name string) error {
	if !snapshotRe.MatchString(name) {
		return invalidf("snapshot name must match [A-Za-z0-9][A-Za-z0-9_-]{0,39}, got %q", name)
	}
	return nil
}

// applyDefaults fills empty optional fields so users can submit minimal VMs.
func applyDefaults(vm *model.VM) {
	setDefault(&vm.OS, "other")
	setDefault(&vm.Arch, "x86_64")
	setDefault(&vm.BIOS, "seabios")
	setDefault(&vm.Machine, "q35")
	setDefault(&vm.Accel, "auto")
	setDefault(&vm.Display, "embedded")
	if vm.Sockets == 0 {
		vm.Sockets = 1
	}
	if vm.Cores == 0 {
		vm.Cores = 1
	}
	for i := range vm.Disks {
		setDefault(&vm.Disks[i].Bus, "virtio")
	}
	if len(vm.NICs) == 0 {
		vm.NICs = []model.NIC{{}}
	}
	for i := range vm.NICs {
		setDefault(&vm.NICs[i].Model, "virtio-net-pci")
	}
}

func setDefault(p *string, v string) {
	if *p == "" {
		*p = v
	}
}

// ValidateVM checks a VM after defaults were applied.
func ValidateVM(vm model.VM) error {
	checks := []func(model.VM) error{
		func(v model.VM) error { return ValidateName(v.Name) },
		validateResources, validateEnums, validateDisks, validateNICs, validateISO,
	}
	for _, c := range checks {
		if err := c(vm); err != nil {
			return err
		}
	}
	return nil
}

func validateResources(vm model.VM) error {
	// Check each factor first: the product of two huge values overflows int and could wrap into range.
	if vm.Sockets < 1 || vm.Cores < 1 || vm.Sockets > maxCPU || vm.Cores > maxCPU ||
		vm.Sockets*vm.Cores < minCPU || vm.Sockets*vm.Cores > maxCPU {
		return invalidf("CPU (sockets*cores) must be %d-%d, got %d*%d", minCPU, maxCPU, vm.Sockets, vm.Cores)
	}
	if vm.MemoryMB < minMemoryMB || vm.MemoryMB > maxMemoryMB {
		return invalidf("memory must be %d-%d MB, got %d", minMemoryMB, maxMemoryMB, vm.MemoryMB)
	}
	return nil
}

func validateEnums(vm model.VM) error {
	fields := []struct {
		name  string
		value string
		ok    map[string]bool
	}{
		{"os", vm.OS, validOS}, {"arch", vm.Arch, validArch}, {"bios", vm.BIOS, validBIOS},
		{"machine", vm.Machine, validMachine}, {"accel", vm.Accel, validAccel},
		{"display", vm.Display, validDisplay},
	}
	for _, f := range fields {
		if !f.ok[f.value] {
			return invalidf("unsupported %s %q", f.name, f.value)
		}
	}
	// Same range the QEMU backend requires, otherwise the VM could never start.
	if vm.Display == "vnc" && (vm.VNCPort < 5900 || vm.VNCPort > 65535) {
		return invalidf("vnc port %d out of range 5900-65535", vm.VNCPort)
	}
	return nil
}

func validateDisks(vm model.VM) error {
	for i, d := range vm.Disks {
		if d.SizeGB < minDiskGB || d.SizeGB > maxDiskGB {
			return invalidf("disk %d size must be %d-%d GB, got %d", i, minDiskGB, maxDiskGB, d.SizeGB)
		}
		if !validBus[d.Bus] {
			return invalidf("disk %d: unsupported bus %q", i, d.Bus)
		}
	}
	return nil
}

func validateNICs(vm model.VM) error {
	for i, n := range vm.NICs {
		if !validNIC[n.Model] {
			return invalidf("nic %d: unsupported model %q", i, n.Model)
		}
		if n.MAC != "" && !macRe.MatchString(n.MAC) {
			return invalidf("nic %d: bad MAC %q", i, n.MAC)
		}
		for _, f := range n.HostFwd {
			if err := validateHostFwd(f); err != nil {
				return fmt.Errorf("nic %d: %w", i, err)
			}
		}
	}
	return nil
}

// validateHostFwd checks regex shape, optional IPv4 addresses and port range.
func validateHostFwd(rule string) error {
	m := hostFwdRe.FindStringSubmatch(rule)
	if m == nil {
		return invalidf("bad hostfwd %q (want proto:hostaddr:hostport-guestaddr:guestport)", rule)
	}
	for _, addr := range []string{m[2], m[4]} {
		if addr == "" {
			continue
		}
		if a, err := netip.ParseAddr(addr); err != nil || !a.Is4() {
			return invalidf("bad address %q in hostfwd %q", addr, rule)
		}
	}
	for _, p := range []string{m[3], m[5]} {
		if n, _ := strconv.Atoi(p); n < 1 || n > 65535 {
			return invalidf("port %s out of range 1-65535 in hostfwd %q", p, rule)
		}
	}
	return nil
}

func validateISO(vm model.VM) error {
	if vm.ISO == "" {
		return nil
	}
	st, err := os.Stat(vm.ISO)
	if err != nil {
		return invalidf("ISO %q is not accessible: %v", vm.ISO, err)
	}
	if st.IsDir() {
		return invalidf("ISO %q is a directory", vm.ISO)
	}
	return nil
}
