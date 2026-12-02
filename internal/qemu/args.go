package qemu

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// QMPEndpoint is where QEMU's QMP server listens: a unix socket on
// Linux/macOS, 127.0.0.1:<port> on Windows (no unix sockets in QEMU there).
type QMPEndpoint struct {
	Network string // "unix" | "tcp"
	Addr    string
}

// Spec is the value for the -qmp option.
func (e QMPEndpoint) Spec() string {
	return e.Network + ":" + escapeOpt(e.Addr) + ",server=on,wait=off"
}

// ArgsInput is everything BuildArgs needs; keeping it explicit keeps BuildArgs pure.
type ArgsInput struct {
	VM           model.VM
	GOOS         string
	QMP          QMPEndpoint
	PidFile      string
	FirmwareCode string // UEFI code image (read-only pflash); used when VM.BIOS == "uefi"
	FirmwareVars string // per-VM writable copy of the UEFI variable store
	// VNCPort is the loopback port (5900..5999) picked at Start for Display "embedded";
	// ignored for other displays (Display "vnc" uses VM.VNCPort).
	VNCPort int
}

var (
	snapshotNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	macRe          = regexp.MustCompile(`^[0-9A-Fa-f]{2}(:[0-9A-Fa-f]{2}){5}$`)
	hostFwdRe      = regexp.MustCompile(`^(tcp|udp):[0-9.]*:[0-9]{1,5}-[0-9.]*:[0-9]{1,5}$`)
)

// maxCPUDim caps sockets and cores individually.
const maxCPUDim = 256

// VNC display N listens on TCP port vncBasePort+N; embedded VMs pick from vncBasePort..vncMaxPort.
const (
	vncBasePort = 5900
	vncMaxPort  = 5999
)

// escapeOpt doubles commas: QEMU's option parser treats ",," as a literal comma,
// so user data can never inject extra sub-options.
func escapeOpt(s string) string { return strings.ReplaceAll(s, ",", ",,") }

// validateName rejects empty values, a leading "-" (would look like a flag)
// and control characters.
func validateName(kind, s string) error {
	if s == "" {
		return fmt.Errorf("%s is empty", kind)
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("%s %q must not start with '-'", kind, s)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return fmt.Errorf("%s contains a control character", kind)
		}
	}
	return nil
}

// ValidateSnapshotName allows only [A-Za-z0-9_.-], max 64, no leading "-".
func ValidateSnapshotName(name string) error {
	if !snapshotNameRe.MatchString(name) {
		return fmt.Errorf("invalid snapshot name %q: use letters, digits, '_', '.', '-' (max 64, must start alphanumeric)", name)
	}
	return nil
}

func oneOf(v string, allowed ...string) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}

// ValidateVM checks the fields that end up on the QEMU command line.
func ValidateVM(vm model.VM) error {
	if vm.ID <= 0 {
		return fmt.Errorf("invalid vm id %d", vm.ID)
	}
	if err := validateName("vm name", vm.Name); err != nil {
		return err
	}
	if _, err := systemBinaryName(vm.Arch); err != nil {
		return err
	}
	if strings.Contains(vm.Name, "=") {
		// '=' would make QEMU parse the name as a sub-option (e.g. "debug-threads=on").
		return fmt.Errorf("vm name %q must not contain '='", vm.Name)
	}
	// Bound each value before BuildArgs multiplies them, so sockets*cores cannot overflow.
	if vm.Sockets < 1 || vm.Sockets > maxCPUDim || vm.Cores < 1 || vm.Cores > maxCPUDim || vm.MemoryMB < 1 {
		return fmt.Errorf("sockets and cores must be 1..%d and memory >= 1", maxCPUDim)
	}
	if !oneOf(vm.Machine, "", "q35", "pc") || !oneOf(vm.BIOS, "", "seabios", "uefi") ||
		!oneOf(vm.Accel, "", "auto", "whpx", "kvm", "hvf", "tcg") || !oneOf(vm.Display, "", "embedded", "sdl", "gtk", "vnc", "none") {
		return fmt.Errorf("invalid machine/bios/accel/display value")
	}
	if vm.Display == "vnc" && (vm.VNCPort < 5900 || vm.VNCPort > 65535) {
		return fmt.Errorf("vnc port %d out of range 5900-65535", vm.VNCPort)
	}
	return validateDevices(vm)
}

func validateDevices(vm model.VM) error {
	if vm.ISO != "" {
		if err := validateName("iso path", vm.ISO); err != nil {
			return err
		}
	}
	for _, d := range vm.Disks {
		if err := validateName("disk path", d.Path); err != nil {
			return err
		}
		if !oneOf(d.Bus, "", "virtio", "sata", "ide") {
			return fmt.Errorf("invalid disk bus %q", d.Bus)
		}
	}
	for _, n := range vm.NICs {
		if !oneOf(n.Model, "", "virtio-net-pci", "e1000", "e1000e", "rtl8139") {
			return fmt.Errorf("invalid nic model %q", n.Model)
		}
		if n.MAC != "" && !macRe.MatchString(n.MAC) {
			return fmt.Errorf("invalid mac %q", n.MAC)
		}
		for _, f := range n.HostFwd {
			if !hostFwdRe.MatchString(f) {
				return fmt.Errorf("invalid hostfwd %q", f)
			}
		}
	}
	return nil
}

// accelSpec turns the configured accelerator into QEMU's "a:b" fallback list.
func accelSpec(vm model.VM, goos string) string {
	if vm.Accel != "" && vm.Accel != "auto" {
		return vm.Accel
	}
	switch goos {
	case "windows":
		if vm.Arch == "x86_64" {
			return "whpx:tcg"
		}
	case "linux":
		if vm.Arch == "x86_64" {
			return "kvm:tcg"
		}
	case "darwin":
		return "hvf:tcg"
	}
	return "tcg"
}

func machineArg(vm model.VM, goos string) string {
	mt := vm.Machine
	if vm.Arch == "aarch64" {
		mt = "virt"
	} else if mt == "" {
		mt = "q35"
	}
	accel := accelSpec(vm, goos)
	s := mt + ",accel=" + accel
	// WHPX has no in-kernel irqchip; QEMU refuses to start without this.
	if strings.Contains(accel, "whpx") {
		s += ",kernel-irqchip=off"
	}
	return s
}

func diskArgs(disks []model.Disk) []string {
	var a []string
	for i, d := range disks {
		// discard/detect-zeroes let guest TRIM and zero writes shrink the qcow2 on the host.
		file := "file=" + escapeOpt(d.Path) + ",format=qcow2,discard=unmap,detect-zeroes=unmap"
		id := "disk" + strconv.Itoa(i)
		switch d.Bus {
		case "sata":
			// -drive has no if=sata; attach an explicit AHCI controller instead.
			a = append(a, "-drive", file+",if=none,id="+id,
				"-device", "ahci,id=ahci"+strconv.Itoa(i),
				"-device", "ide-hd,drive="+id+",bus=ahci"+strconv.Itoa(i)+".0")
		case "ide":
			a = append(a, "-drive", file+",if=ide")
		default:
			a = append(a, "-drive", file+",if=virtio")
		}
	}
	return a
}

func nicArgs(nics []model.NIC) []string {
	var a []string
	for _, n := range nics {
		m := n.Model
		if m == "" {
			m = "virtio-net-pci"
		}
		s := "user,model=" + m
		if n.MAC != "" {
			s += ",mac=" + n.MAC
		}
		for _, f := range n.HostFwd {
			s += ",hostfwd=" + f
		}
		a = append(a, "-nic", s)
	}
	if len(a) == 0 {
		a = []string{"-nic", "none"}
	}
	return a
}

// tabletArgs adds an absolute-pointer device so the mouse does not drift between host and guest.
// q35 has no default USB controller, so a usb-tablet alone fails with "No 'usb-bus' bus found";
// an explicit xHCI controller works on every machine type.
var tabletArgs = []string{"-device", "qemu-xhci,id=xhci", "-device", "usb-tablet,bus=xhci.0"}

// displayArgs: vnc and embedded bind 127.0.0.1 only so the guest screen is never exposed to the network.
func displayArgs(vm model.VM) []string {
	switch vm.Display {
	case "vnc", "embedded":
		return append([]string{"-vnc", "127.0.0.1:" + strconv.Itoa(max(vm.VNCPort-vncBasePort, 0))}, tabletArgs...)
	case "none":
		return []string{"-display", "none"}
	case "gtk":
		return append([]string{"-display", "gtk"}, tabletArgs...)
	default:
		return append([]string{"-display", "sdl"}, tabletArgs...)
	}
}

// BuildArgs builds the qemu-system command line. It is pure: no I/O, so it can
// be unit-tested exhaustively. Call ValidateVM first.
func BuildArgs(in ArgsInput) []string {
	vm := in.VM
	if vm.Display == "embedded" {
		vm.VNCPort = in.VNCPort
	}
	args := []string{
		"-name", escapeOpt(vm.Name),
		"-machine", machineArg(vm, in.GOOS),
		"-cpu", "max",
		"-smp", fmt.Sprintf("%d,sockets=%d,cores=%d", vm.Sockets*vm.Cores, vm.Sockets, vm.Cores),
		"-m", strconv.Itoa(vm.MemoryMB),
	}
	if vm.BIOS == "uefi" && in.FirmwareCode != "" {
		args = append(args,
			"-drive", "if=pflash,format=raw,unit=0,readonly=on,file="+escapeOpt(in.FirmwareCode),
			"-drive", "if=pflash,format=raw,unit=1,file="+escapeOpt(in.FirmwareVars))
	}
	args = append(args, diskArgs(vm.Disks)...)
	if vm.ISO != "" {
		// Disk first, CD as fallback: an empty disk falls through to the installer, but once
		// the OS is installed the reboot boots the disk instead of restarting the installer.
		args = append(args, "-cdrom", vm.ISO, "-boot", "order=cd")
	} else {
		args = append(args, "-boot", "order=c")
	}
	args = append(args, nicArgs(vm.NICs)...)
	args = append(args, displayArgs(vm)...)
	// A guest reboot inside the same QEMU process (e.g. after an OS install) leaves the
	// display black under WHPX (vCPU state cannot be restored on reset). Exiting instead
	// lets the user Start a fresh process, which boots normally.
	args = append(args, "-action", "reboot=shutdown")
	args = append(args, "-qmp", in.QMP.Spec())
	if in.PidFile != "" {
		args = append(args, "-pidfile", in.PidFile)
	}
	return args
}
