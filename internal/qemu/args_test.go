package qemu

import (
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// nasty holds strings that try to break out of a QEMU option string or look like flags.
var nasty = []string{
	"a,b", ",", ",,", "a,", ",a", "x,file=/etc/passwd", "-drive", "-", "a b", "a\nb", "a\x00b",
	"x=y", "debug-threads=on", "process=evil", `C:\a b\c.qcow2`, "é中", "", " ", "x,,y", "x,,,y",
}

func baseVM() model.VM {
	return model.VM{
		ID: 100, Name: "vm1", OS: "linux", Arch: "x86_64", Sockets: 1, Cores: 2, MemoryMB: 1024,
		BIOS: "seabios", Machine: "q35", Accel: "auto", Display: "sdl",
		Disks: []model.Disk{{ID: "disk0", Path: "/data/disks/vm-100-disk-0.qcow2", SizeGB: 8, Bus: "virtio"}},
		NICs:  []model.NIC{{Model: "virtio-net-pci", MAC: "52:54:00:aa:bb:cc", HostFwd: []string{"tcp::2222-:22"}}},
	}
}

func baseInput(vm model.VM) ArgsInput {
	return ArgsInput{
		VM: vm, GOOS: "linux", PidFile: "/data/vms/100/qemu.pid",
		QMP: QMPEndpoint{Network: "unix", Addr: "/data/run/virtualos-100.qmp"},
	}
}

// splitOpts splits a QEMU option string the way QEMU does: "," separates, ",," is a literal comma.
func splitOpts(s string) []string {
	var items []string
	var cur strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == ',' {
			if i+1 < len(s) && s[i+1] == ',' {
				cur.WriteByte(',')
				i++
				continue
			}
			items = append(items, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(s[i])
	}
	return append(items, cur.String())
}

// allowedKeys lists, per flag, the sub-option keys BuildArgs may legitimately emit.
var allowedKeys = map[string]map[string]bool{
	"-name":    {},
	"-machine": {"accel": true, "kernel-irqchip": true},
	"-smp":     {"sockets": true, "cores": true},
	"-drive":   {"file": true, "format": true, "if": true, "id": true, "unit": true, "readonly": true, "discard": true, "detect-zeroes": true},
	"-device":  {"id": true, "drive": true, "bus": true},
	"-nic":     {"model": true, "mac": true, "hostfwd": true},
	"-qmp":     {"server": true, "wait": true},
}

var knownFlags = map[string]bool{
	"-name": true, "-machine": true, "-cpu": true, "-smp": true, "-m": true, "-drive": true, "-cdrom": true,
	"-boot": true, "-nic": true, "-display": true, "-vnc": true, "-device": true, "-qmp": true, "-pidfile": true,
	"-action": true,
}

// checkStructure asserts flag/value alternation, known flags, and that no user data
// introduced an unexpected sub-option key.
func checkStructure(t interface{ Fatalf(string, ...any) }, args []string) {
	if len(args)%2 != 0 {
		t.Fatalf("odd number of args: %q", args)
	}
	for i := 0; i < len(args); i += 2 {
		flag, val := args[i], args[i+1]
		if !knownFlags[flag] {
			t.Fatalf("unknown flag %q in %q", flag, args)
		}
		if strings.HasPrefix(val, "-") {
			t.Fatalf("value for %s starts with '-': %q (args %q)", flag, val, args)
		}
		keys, parsed := allowedKeys[flag]
		if !parsed {
			continue
		}
		items := splitOpts(val)
		if flag == "-name" && len(items) != 1 {
			t.Fatalf("-name split into %d items: %q", len(items), items)
		}
		for j, it := range items {
			k, _, hasEq := strings.Cut(it, "=")
			if !hasEq {
				if j != 0 {
					t.Fatalf("%s: bare item %q at position %d in %q", flag, it, j, val)
				}
				continue
			}
			if !keys[k] {
				t.Fatalf("%s: unexpected sub-option key %q in %q", flag, k, val)
			}
		}
	}
}

func genNasty(label string) *rapid.Generator[string] {
	return rapid.OneOf(rapid.SampledFrom(nasty), rapid.String())
}

// genVM mutates one security-relevant field of a valid VM with hostile data.
func genVM() *rapid.Generator[model.VM] {
	return rapid.Custom(func(t *rapid.T) model.VM {
		vm := baseVM()
		s := genNasty("s").Draw(t, "hostile")
		switch rapid.IntRange(0, 9).Draw(t, "field") {
		case 0:
			vm.Name = s
		case 1:
			vm.ISO = s
		case 2:
			vm.Disks[0].Path = s
		case 3:
			vm.NICs[0].MAC = s
		case 4:
			vm.NICs[0].HostFwd = []string{s}
		case 5:
			vm.NICs[0].Model = s
		case 6:
			vm.Disks[0].Bus = s
		case 7:
			vm.Display = s
		case 8:
			vm.Machine = s
		case 9:
			vm.Disks = append(vm.Disks, model.Disk{Path: s, Bus: "sata"})
		}
		return vm
	})
}

func TestBuildArgsHostileInputNeverInjects(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		vm := genVM().Draw(rt, "vm")
		if err := ValidateVM(vm); err != nil {
			return // rejected input cannot reach BuildArgs
		}
		if strings.Contains(vm.Name, "=") {
			return // known bug, isolated in TestCounterexampleNameWithEqualsInjectsSubOption
		}
		args := BuildArgs(baseInput(vm))
		checkStructure(rt, args)
	})
}

func TestBuildArgsPathRoundTrip(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		path := genNasty("p").Draw(rt, "path")
		vm := baseVM()
		vm.Disks[0].Path = path
		vm.ISO = path
		if ValidateVM(vm) != nil {
			return
		}
		args := BuildArgs(baseInput(vm))
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-drive" && strings.HasPrefix(args[i+1], "file=") {
				first := splitOpts(args[i+1])[0]
				if got := strings.TrimPrefix(first, "file="); got != path {
					rt.Fatalf("disk path mangled: want %q got %q", path, got)
				}
			}
			if args[i] == "-cdrom" && args[i+1] != path {
				rt.Fatalf("iso mangled: want %q got %q", path, args[i+1])
			}
		}
	})
}

// Counterexample: a VM name with '=' (no comma) is accepted by ValidateVM and becomes a
// QEMU sub-option ("-name debug-threads=on"), because only commas are escaped.
func TestCounterexampleNameWithEqualsInjectsSubOption(t *testing.T) {
	vm := baseVM()
	vm.Name = "debug-threads=on"
	if err := ValidateVM(vm); err != nil {
		return // fixed: validation rejects it
	}
	checkStructure(t, BuildArgs(baseInput(vm)))
}

func TestBuildArgsTable(t *testing.T) {
	cases := []struct {
		name   string
		mut    func(*model.VM)
		goos   string
		want   []string // consecutive args that must appear
		absent string
	}{
		{"windows whpx", func(v *model.VM) {}, "windows", []string{"-machine", "q35,accel=whpx:tcg,kernel-irqchip=off"}, ""},
		{"linux kvm", func(v *model.VM) {}, "linux", []string{"-machine", "q35,accel=kvm:tcg"}, "kernel-irqchip"},
		{"darwin hvf", func(v *model.VM) {}, "darwin", []string{"-machine", "q35,accel=hvf:tcg"}, ""},
		{"aarch64 virt", func(v *model.VM) { v.Arch = "aarch64" }, "linux", []string{"-machine", "virt,accel=tcg"}, ""},
		{"explicit tcg", func(v *model.VM) { v.Accel = "tcg" }, "windows", []string{"-machine", "q35,accel=tcg"}, "whpx"},
		{"smp", func(v *model.VM) { v.Sockets, v.Cores = 2, 4 }, "linux", []string{"-smp", "8,sockets=2,cores=4"}, ""},
		{"no nic", func(v *model.VM) { v.NICs = nil }, "linux", []string{"-nic", "none"}, ""},
		{"vnc", func(v *model.VM) { v.Display, v.VNCPort = "vnc", 5905 }, "linux", []string{"-vnc", "127.0.0.1:5"}, ""},
		{"display none", func(v *model.VM) { v.Display = "none" }, "linux", []string{"-display", "none"}, "usb-tablet"},
		{"iso boot order", func(v *model.VM) { v.ISO = "/iso/a.iso" }, "linux", []string{"-boot", "order=cd"}, ""},
		{"no iso boot order", func(v *model.VM) {}, "linux", []string{"-boot", "order=c"}, "-cdrom"},
		{"guest reboot exits qemu", func(v *model.VM) {}, "windows", []string{"-action", "reboot=shutdown"}, ""},
		{"sata disk", func(v *model.VM) { v.Disks[0].Bus = "sata" }, "linux", []string{"-device", "ahci,id=ahci0"}, ""},
		{"comma escaped", func(v *model.VM) { v.Name = "a,b" }, "linux", []string{"-name", "a,,b"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vm := baseVM()
			c.mut(&vm)
			in := baseInput(vm)
			in.GOOS = c.goos
			args := BuildArgs(in)
			joined := strings.Join(args, " ")
			if !strings.Contains(joined, strings.Join(c.want, " ")) {
				t.Fatalf("missing %q in %q", c.want, args)
			}
			if c.absent != "" && strings.Contains(joined, c.absent) {
				t.Fatalf("unexpected %q in %q", c.absent, args)
			}
			checkStructure(t, args)
		})
	}
}

func TestBuildArgsUEFIAndPidFile(t *testing.T) {
	vm := baseVM()
	vm.BIOS = "uefi"
	in := baseInput(vm)
	in.FirmwareCode, in.FirmwareVars = "/fw/code,x.fd", "/fw/vars.fd"
	args := strings.Join(BuildArgs(in), "\x00")
	if !strings.Contains(args, "readonly=on,file=/fw/code,,x.fd") {
		t.Fatalf("firmware code path not escaped: %q", args)
	}
	if !strings.Contains(args, "-pidfile\x00/data/vms/100/qemu.pid") {
		t.Fatalf("pidfile missing")
	}
	in.PidFile = ""
	if strings.Contains(strings.Join(BuildArgs(in), " "), "-pidfile") {
		t.Fatal("empty PidFile must omit -pidfile")
	}
	vm.BIOS = "seabios"
	in.VM = vm
	if strings.Contains(strings.Join(BuildArgs(in), " "), "pflash") {
		t.Fatal("seabios must not add pflash")
	}
}

func TestQMPEndpointSpecEscapes(t *testing.T) {
	got := QMPEndpoint{Network: "unix", Addr: "/a,b/c.sock"}.Spec()
	if got != "unix:/a,,b/c.sock,server=on,wait=off" {
		t.Fatalf("spec = %q", got)
	}
}

func TestValidateVMTable(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*model.VM)
		ok   bool
	}{
		{"valid", func(v *model.VM) {}, true},
		{"id zero", func(v *model.VM) { v.ID = 0 }, false},
		{"id negative", func(v *model.VM) { v.ID = -5 }, false},
		{"empty name", func(v *model.VM) { v.Name = "" }, false},
		{"dash name", func(v *model.VM) { v.Name = "-boot" }, false},
		{"control name", func(v *model.VM) { v.Name = "a\tb" }, false},
		{"del char name", func(v *model.VM) { v.Name = "a\x7fb" }, false},
		{"bad arch", func(v *model.VM) { v.Arch = "arm" }, false},
		{"empty arch", func(v *model.VM) { v.Arch = "" }, false},
		{"zero sockets", func(v *model.VM) { v.Sockets = 0 }, false},
		{"zero cores", func(v *model.VM) { v.Cores = 0 }, false},
		{"zero mem", func(v *model.VM) { v.MemoryMB = 0 }, false},
		{"bad machine", func(v *model.VM) { v.Machine = "q35,accel=x" }, false},
		{"bad bios", func(v *model.VM) { v.BIOS = "coreboot" }, false},
		{"bad accel", func(v *model.VM) { v.Accel = "kvm,x=y" }, false},
		{"bad display", func(v *model.VM) { v.Display = "spice" }, false},
		{"vnc low", func(v *model.VM) { v.Display, v.VNCPort = "vnc", 5899 }, false},
		{"vnc zero", func(v *model.VM) { v.Display, v.VNCPort = "vnc", 0 }, false},
		{"vnc high", func(v *model.VM) { v.Display, v.VNCPort = "vnc", 65536 }, false},
		{"vnc ok", func(v *model.VM) { v.Display, v.VNCPort = "vnc", 5900 }, true},
		{"vnc max", func(v *model.VM) { v.Display, v.VNCPort = "vnc", 65535 }, true},
		{"iso dash", func(v *model.VM) { v.ISO = "-kernel" }, false},
		{"disk dash", func(v *model.VM) { v.Disks[0].Path = "-x" }, false},
		{"disk empty path", func(v *model.VM) { v.Disks[0].Path = "" }, false},
		{"disk bad bus", func(v *model.VM) { v.Disks[0].Bus = "scsi" }, false},
		{"nic bad model", func(v *model.VM) { v.NICs[0].Model = "ne2k,x=1" }, false},
		{"nic bad mac", func(v *model.VM) { v.NICs[0].MAC = "52:54:00:aa:bb" }, false},
		{"mac injection", func(v *model.VM) { v.NICs[0].MAC = "52:54:00:aa:bb:cc,hostfwd=tcp::1-:2" }, false},
		{"fwd injection", func(v *model.VM) { v.NICs[0].HostFwd = []string{"tcp::1-:2,restrict=off"} }, false},
		{"fwd newline", func(v *model.VM) { v.NICs[0].HostFwd = []string{"tcp::1-:2\n"} }, false},
		{"fwd proto", func(v *model.VM) { v.NICs[0].HostFwd = []string{"sctp::1-:2"} }, false},
		{"fwd ok udp", func(v *model.VM) { v.NICs[0].HostFwd = []string{"udp:127.0.0.1:5353-10.0.2.15:53"} }, true},
		{"e1000e", func(v *model.VM) { v.NICs[0].Model = "e1000e" }, true},
		{"empty optional enums", func(v *model.VM) { v.Machine, v.BIOS, v.Accel, v.Display = "", "", "", "" }, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vm := baseVM()
			c.mut(&vm)
			if err := ValidateVM(vm); (err == nil) != c.ok {
				t.Fatalf("ValidateVM ok=%v, err=%v", c.ok, err)
			}
		})
	}
}

// Counterexample: sockets*cores overflows int, so BuildArgs emits a wrong/zero -smp.
func TestCounterexampleSmpOverflow(t *testing.T) {
	vm := baseVM()
	vm.Sockets, vm.Cores = 1<<32, 1<<32
	if ValidateVM(vm) != nil {
		return
	}
	args := BuildArgs(baseInput(vm))
	for i, a := range args {
		if a == "-smp" && (strings.HasPrefix(args[i+1], "0,") || strings.HasPrefix(args[i+1], "-")) {
			t.Fatalf("-smp overflowed: %q", args[i+1])
		}
	}
}

func refSnapshotName(s string) bool {
	if len(s) < 1 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if i == 0 && !alnum {
			return false
		}
		if !alnum && c != '_' && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

func TestValidateSnapshotNameMatchesReference(t *testing.T) {
	alpha := rapid.StringOfN(rapid.SampledFrom([]rune("aZ09_.- ,;\n")), 0, 70, -1)
	rapid.Check(t, func(rt *rapid.T) {
		name := rapid.OneOf(alpha, rapid.String()).Draw(rt, "name")
		if got, want := ValidateSnapshotName(name) == nil, refSnapshotName(name); got != want {
			rt.Fatalf("ValidateSnapshotName(%q) ok=%v, want %v", name, got, want)
		}
	})
}

func TestValidateSnapshotNameBoundaries(t *testing.T) {
	for name, ok := range map[string]bool{
		"a": true, "-a": false, ".a": false, "_a": false, "a\n": false, "a b": false, "": false,
		strings.Repeat("a", 64): true, strings.Repeat("a", 65): false, "a;rm": false, "ä": false,
	} {
		if (ValidateSnapshotName(name) == nil) != ok {
			t.Errorf("ValidateSnapshotName(%q) ok want %v", name, ok)
		}
	}
}
