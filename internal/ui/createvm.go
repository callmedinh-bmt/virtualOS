package ui

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"

	"github.com/gogpu/ui/core/button"
	"github.com/gogpu/ui/core/checkbox"
	"github.com/gogpu/ui/core/dropdown"
	"github.com/gogpu/ui/core/scrollview"
	"github.com/gogpu/ui/core/slider"
	"github.com/gogpu/ui/core/tabview"
	"github.com/gogpu/ui/core/textfield"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// Allowed values for each dropdown; the first entry is the default.
var (
	choiceOS      = []string{"linux", "windows", "other"}
	choiceMachine = []string{"q35", "pc"}
	choiceBIOS    = []string{"seabios", "uefi"}
	choiceArch    = []string{"x86_64", "aarch64"}
	choiceAccel   = []string{"auto", "whpx", "kvm", "hvf", "tcg"}
	choiceDisplay = []string{"embedded", "sdl", "gtk", "vnc", "none"}
	// displayLabels are the dropdown captions, index-aligned with choiceDisplay.
	displayLabels = []string{"Embedded (in app)", "SDL", "GTK", "VNC", "None"}
	choiceBus     = []string{"virtio", "sata", "ide"}
	choiceNIC     = []string{"virtio-net-pci", "e1000", "rtl8139"}
)

const (
	wizardWidth  float32 = 640
	wizardBodyH  float32 = 400
	editBodyH    float32 = 420
	labelWidth   float32 = 130
	defaultVNC           = 5901
	maxNameChars         = 63
)

// vmForm holds every editable VM attribute as signals shared by wizard and edit dialog.
type vmForm struct {
	name, iso, notes, vnc, fwd                        state.Signal[string]
	os, machine, bios, arch, accel, display, bus, nic state.Signal[int]
	startOnBoot                                       state.Signal[bool]
	sockets, cores, mem, disk                         state.Signal[float32]
}

func indexOf(list []string, v string) int {
	for i, s := range list {
		if s == v {
			return i
		}
	}
	return 0
}

// newVMForm pre-fills a form from vm (edit) or with sensible defaults (create).
func (a *App) newVMForm(vm *model.VM) *vmForm {
	f := &vmForm{
		name: state.NewSignal(""), iso: state.NewSignal(""), notes: state.NewSignal(""),
		vnc: state.NewSignal(strconv.Itoa(a.nextVNCPort())), fwd: state.NewSignal(""),
		os: state.NewSignal(0), machine: state.NewSignal(0), bios: state.NewSignal(0), arch: state.NewSignal(0),
		accel: state.NewSignal(0), display: state.NewSignal(0), bus: state.NewSignal(0), nic: state.NewSignal(0),
		startOnBoot: state.NewSignal(false),
		sockets:     state.NewSignal(float32(1)), cores: state.NewSignal(float32(2)),
		mem: state.NewSignal(float32(2048)), disk: state.NewSignal(float32(32)),
	}
	if vm == nil {
		f.fwd.Set(a.defaultSSHForward())
		return f
	}
	f.name.Set(vm.Name)
	f.iso.Set(vm.ISO)
	f.notes.Set(vm.Notes)
	if vm.VNCPort > 0 {
		f.vnc.Set(strconv.Itoa(vncPort(vm.VNCPort)))
	}
	f.os.Set(indexOf(choiceOS, vm.OS))
	f.machine.Set(indexOf(choiceMachine, vm.Machine))
	f.bios.Set(indexOf(choiceBIOS, vm.BIOS))
	f.arch.Set(indexOf(choiceArch, vm.Arch))
	f.accel.Set(indexOf(choiceAccel, vm.Accel))
	f.display.Set(indexOf(choiceDisplay, vm.Display))
	f.startOnBoot.Set(vm.StartOnBoot)
	f.sockets.Set(float32(vm.Sockets))
	f.cores.Set(float32(vm.Cores))
	f.mem.Set(float32(vm.MemoryMB))
	if len(vm.NICs) > 0 {
		f.nic.Set(indexOf(choiceNIC, vm.NICs[0].Model))
		f.fwd.Set(strings.Join(vm.NICs[0].HostFwd, ", "))
	}
	if f.fwd.Get() == "" {
		// Older VMs have no forward; pre-fill one so SSH works without hand-typing a rule.
		f.fwd.Set(a.defaultSSHForward())
	}
	return f
}

// defaultSSHForward proposes a loopback-only SSH rule on a random free host port.
func (a *App) defaultSSHForward() string {
	used := map[int]bool{}
	for _, vm := range a.vmsCopy() {
		for _, n := range vm.NICs {
			for _, spec := range n.HostFwd {
				if f, ok := parseHostFwd(spec); ok {
					p, _ := strconv.Atoi(f.hostPort)
					used[p] = true
				}
			}
		}
	}
	port, ok := randomFreePort(used)
	if !ok {
		return ""
	}
	return fmt.Sprintf("tcp:127.0.0.1:%d-:22", port)
}

// randomFreePort picks a port in the dynamic range that no VM uses and the host can bind now.
// Random (not sequential) so a stale rule or another app on a fixed port is unlikely to clash.
func randomFreePort(used map[int]bool) (int, bool) {
	const lo, hi = 20000, 60000
	for range 50 {
		p := lo + rand.IntN(hi-lo)
		if used[p] {
			continue
		}
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err != nil {
			continue
		}
		l.Close()
		return p, true
	}
	return 0, false
}

// nextVNCPort proposes the first free port from 5901 so new VMs do not collide.
func (a *App) nextVNCPort() int {
	used := map[int]bool{}
	for _, vm := range a.vmsCopy() {
		used[vncPort(vm.VNCPort)] = true
	}
	port := defaultVNC
	for used[port] {
		port++
	}
	return port
}

// forwards splits the comma-separated hostfwd field.
func (f *vmForm) forwards() []string {
	var out []string
	for _, p := range strings.Split(f.fwd.Get(), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// validate returns a user-facing message for the first problem, or "".
func (f *vmForm) validate() string {
	if msg := validateName(f.name.Get()); msg != "" {
		return "General: " + msg
	}
	if choiceDisplay[f.display.Get()] == "vnc" {
		if p, err := strconv.Atoi(strings.TrimSpace(f.vnc.Get())); err != nil || p < 1 || p > 65535 {
			return "System: VNC port must be a number between 1 and 65535."
		}
	}
	for _, spec := range f.forwards() {
		if _, ok := parseHostFwd(spec); !ok {
			return fmt.Sprintf("Network: %q is not a valid forward (expected tcp::2222-:22).", spec)
		}
	}
	return ""
}

// apply writes the form onto base. New VMs get one disk and one NIC; for existing
// VMs disks stay untouched (shrinking a disk image here would destroy data).
func (f *vmForm) apply(base model.VM, create bool) model.VM {
	vm := base
	vm.Name = strings.TrimSpace(f.name.Get())
	vm.OS, vm.Machine, vm.BIOS = choiceOS[f.os.Get()], choiceMachine[f.machine.Get()], choiceBIOS[f.bios.Get()]
	vm.Arch, vm.Accel, vm.Display = choiceArch[f.arch.Get()], choiceAccel[f.accel.Get()], choiceDisplay[f.display.Get()]
	vm.Sockets, vm.Cores, vm.MemoryMB = int(f.sockets.Get()), int(f.cores.Get()), int(f.mem.Get())
	vm.ISO, vm.Notes, vm.StartOnBoot = strings.TrimSpace(f.iso.Get()), f.notes.Get(), f.startOnBoot.Get()
	vm.VNCPort = 0
	if vm.Display == "vnc" {
		vm.VNCPort, _ = strconv.Atoi(strings.TrimSpace(f.vnc.Get()))
	}
	if create {
		vm.Disks = []model.Disk{{ID: "disk0", SizeGB: int(f.disk.Get()), Bus: choiceBus[f.bus.Get()]}}
	}
	nics := append([]model.NIC(nil), vm.NICs...)
	if len(nics) == 0 {
		nics = []model.NIC{{}}
	}
	nics[0].Model, nics[0].HostFwd = choiceNIC[f.nic.Get()], f.forwards()
	vm.NICs = nics
	return vm
}

// --- Form widgets --------------------------------------------------------------

// field lays out "Label  [control]" with a fixed label column.
func (a *App) field(label string, w widget.Widget) widget.Widget {
	return primitives.HBox(primitives.Box(a.st.muted(label)).Width(labelWidth), primitives.Expanded(w)).
		Gap(8).CrossAlign(primitives.CrossAxisCenter)
}

func (a *App) input(sig state.Signal[string], placeholder string) widget.Widget {
	return textfield.New(textfield.ValueSignal(sig), textfield.Placeholder(placeholder), textfield.PainterOpt(a.st.p.TextField))
}

func (a *App) choice(items []string, sig state.Signal[int]) widget.Widget {
	return dropdown.New(dropdown.Items(items...), dropdown.SelectedSignal(sig), dropdown.PainterOpt(a.st.p.Dropdown))
}

// slide is a slider with a live value label such as "4096 MiB".
func (a *App) slide(sig state.Signal[float32], lo, hi, step float32, format func(float32) string) widget.Widget {
	label := state.NewComputed(func() string { return format(sig.Get()) }, sig)
	sl := slider.New(slider.Min(lo), slider.Max(hi), slider.Step(step), slider.ValueSignal(sig), slider.PainterOpt(a.st.p.Slider))
	return primitives.HBox(primitives.Expanded(sl), primitives.Box(a.st.bound(label)).Width(90)).Gap(8).CrossAlign(primitives.CrossAxisCenter)
}

func (a *App) check(label string, sig state.Signal[bool]) widget.Widget {
	return checkbox.New(checkbox.Label(label), checkbox.CheckedSignal(sig), checkbox.PainterOpt(a.st.p.Checkbox))
}

func unitFmt(unit string) func(float32) string {
	return func(v float32) string { return fmt.Sprintf("%d %s", int(v), unit) }
}

// --- Wizard --------------------------------------------------------------------

var wizardSteps = []string{"General", "OS", "System", "Disks", "CPU", "Memory", "Network", "Confirm"}

// openCreateWizard shows the Proxmox-style "Create: Virtual Machine" wizard.
func (a *App) openCreateWizard() {
	f := a.newVMForm(nil)
	step := state.NewSignal(0)
	last := len(wizardSteps) - 1
	atFirst := state.NewComputed(func() bool { return step.Get() == 0 }, step)
	atLast := state.NewComputed(func() bool { return step.Get() == last }, step)
	notLast := state.NewComputed(func() bool { return step.Get() != last }, step)

	panels := []widget.Widget{
		a.stepGeneral(f), a.stepOS(f), a.stepSystem(f), a.stepDisks(f),
		a.stepCPU(f), a.stepMemory(f), a.stepNetwork(f), a.stepConfirm(f),
	}
	tabs := make([]tabview.Tab, len(panels))
	for i, p := range panels {
		tabs[i] = tabview.Tab{Label: wizardSteps[i], Content: primitives.VBox(p).Padding(12).Background(a.st.cs.Background)}
	}
	tv := tabview.New(tabs, tabview.SelectedSignalOpt(step), tabview.PainterOpt(a.st.p.TabView))
	sized := primitives.Box(tv).Width(wizardWidth - 40).Height(wizardBodyH)

	// Changing the selection through the signal does not invalidate the tab view's
	// cached layout, so the newly shown step would never be sized; force it.
	goStep := func(n int) {
		step.Set(n)
		tv.MarkNeedsLayout()
		tv.SetNeedsRedraw(true)
	}
	errSig := state.NewSignal(blank)
	var closeFn func()
	create := a.primaryBtnRO("Create", func() {
		if msg := f.validate(); msg != "" {
			errSig.Set(msg)
			return
		}
		closeFn()
		a.createVM(f.apply(model.VM{}, true))
	}, notLast)
	footer := primitives.HBox(
		primitives.Text("").ContentSignal(errSig).FontSize(fontSmall).Color(a.st.cs.Error),
		spacer(),
		a.st.btn("Cancel", func() { closeFn() }),
		a.st.btn("Back", func() { goStep(max(step.Get()-1, 0)) }, button.DisabledReadonlySignal(atFirst)),
		a.st.btn("Next", func() { goStep(min(step.Get()+1, last)) }, button.DisabledReadonlySignal(atLast)),
		create,
	).Gap(8).CrossAlign(primitives.CrossAxisCenter)
	closeFn = a.modal("Create: Virtual Machine", primitives.VBox(sized, footer).Gap(10), wizardWidth)
}

// primaryBtnRO is a filled button disabled by a read-only signal.
func (a *App) primaryBtnRO(label string, onClick func(), off state.ReadonlySignal[bool]) *button.Widget {
	return a.st.primaryBtn(label, onClick, button.DisabledReadonlySignal(off))
}

func (a *App) stepGeneral(f *vmForm) widget.Widget {
	return primitives.VBox(
		a.field("Name", a.input(f.name, "e.g. ubuntu-server")),
		a.field("Start at boot", a.check("Start VM when VirtualOS starts", f.startOnBoot)),
		a.field("Notes", a.input(f.notes, "optional description")),
		a.st.muted("The VM ID is assigned automatically (first free ID from 100)."),
	).Gap(10)
}

func (a *App) stepOS(f *vmForm) widget.Widget {
	return primitives.VBox(
		a.field("Guest OS type", a.choice(choiceOS, f.os)),
		a.field("ISO image", a.isoField(f.iso)),
		a.st.muted("Browse for an .iso, or type/paste a path. Leave empty to boot from the disk only."),
	).Gap(10)
}

func (a *App) stepSystem(f *vmForm) widget.Widget {
	return primitives.VBox(
		a.field("Architecture", a.choice(choiceArch, f.arch)),
		a.field("Machine", a.choice(choiceMachine, f.machine)),
		a.field("BIOS", a.choice(choiceBIOS, f.bios)),
		a.field("Accelerator", a.choice(choiceAccel, f.accel)),
		a.field("Display", a.choice(displayLabels, f.display)),
		a.field("VNC port", a.input(f.vnc, "used when display is vnc")),
	).Gap(8)
}

func (a *App) stepDisks(f *vmForm) widget.Widget {
	return primitives.VBox(
		a.field("Bus/Device", a.choice(choiceBus, f.bus)),
		a.field("Disk size", a.slide(f.disk, 1, 1024, 1, unitFmt("GiB"))),
		a.st.muted("A qcow2 image is created; it only uses real space as the guest writes."),
	).Gap(10)
}

func (a *App) stepCPU(f *vmForm) widget.Widget {
	total := state.NewComputed(func() string {
		return fmt.Sprintf("Total vCPUs: %d", int(f.sockets.Get())*int(f.cores.Get()))
	}, f.sockets, f.cores)
	return primitives.VBox(
		a.field("Sockets", a.slide(f.sockets, 1, 4, 1, unitFmt(""))),
		a.field("Cores", a.slide(f.cores, 1, 32, 1, unitFmt(""))),
		a.st.bound(total),
	).Gap(10)
}

func (a *App) stepMemory(f *vmForm) widget.Widget {
	return primitives.VBox(
		a.field("Memory", a.slide(f.mem, 256, 32768, 256, unitFmt("MiB"))),
		a.st.muted("Make sure the host has enough free RAM for all running VMs."),
	).Gap(10)
}

func (a *App) stepNetwork(f *vmForm) widget.Widget {
	return primitives.VBox(
		a.field("Mode", a.st.text("User-mode NAT (QEMU SLIRP)")),
		a.field("Model", a.choice(choiceNIC, f.nic)),
		a.field("Port forwards", a.input(f.fwd, "tcp:127.0.0.1:2222-:22, tcp::8080-:80")),
		a.st.muted("Comma-separated hostfwd rules: proto:hostaddr:hostport-guestaddr:guestport."),
	).Gap(10)
}

// stepConfirm shows a live read-only summary of every choice.
func (a *App) stepConfirm(f *vmForm) widget.Widget {
	deps := []any{f.name, f.os, f.iso, f.machine, f.bios, f.arch, f.accel, f.display, f.vnc, f.bus, f.nic,
		f.sockets, f.cores, f.mem, f.disk, f.fwd, f.startOnBoot}
	row := func(label string, fn func() string) widget.Widget {
		return a.st.kv(label, state.NewComputed(fn, deps...))
	}
	return primitives.VBox(
		row("Name", func() string { return orDash(strings.TrimSpace(f.name.Get())) }),
		row("OS / ISO", func() string { return choiceOS[f.os.Get()] + " / " + orDash(strings.TrimSpace(f.iso.Get())) }),
		row("System", func() string {
			return fmt.Sprintf("%s, %s, %s, accel %s, display %s", choiceArch[f.arch.Get()], choiceMachine[f.machine.Get()],
				choiceBIOS[f.bios.Get()], choiceAccel[f.accel.Get()], choiceDisplay[f.display.Get()])
		}),
		row("Disk", func() string { return fmt.Sprintf("%d GiB on %s", int(f.disk.Get()), choiceBus[f.bus.Get()]) }),
		row("CPU", func() string {
			return fmt.Sprintf("%d sockets x %d cores", int(f.sockets.Get()), int(f.cores.Get()))
		}),
		row("Memory", func() string { return fmtMB(int(f.mem.Get())) }),
		row("Network", func() string {
			return choiceNIC[f.nic.Get()] + ", forwards: " + orDash(strings.Join(f.forwards(), " "))
		}),
		row("Start at boot", func() string { return yesNo(f.startOnBoot.Get()) }),
	).Gap(6)
}

// createVM runs CreateVM off the UI thread and selects the new VM once listed.
func (a *App) createVM(vm model.VM) {
	a.run("Create VM "+vm.Name, func(ctx context.Context) error {
		created, err := a.svc.CreateVM(ctx, vm)
		if err != nil {
			return err
		}
		a.mu.Lock()
		a.pendingSelect = created.ID
		a.mu.Unlock()
		return nil
	})
}

// openEditVM edits the general settings of an existing VM (disks are not touched).
func (a *App) openEditVM(vm model.VM) {
	f := a.newVMForm(&vm)
	body := primitives.VBox(
		a.field("Name", a.input(f.name, "")),
		a.field("Start at boot", a.check("Start VM when VirtualOS starts", f.startOnBoot)),
		a.field("Memory", a.slide(f.mem, 256, 32768, 256, unitFmt("MiB"))),
		a.field("Sockets", a.slide(f.sockets, 1, 4, 1, unitFmt(""))),
		a.field("Cores", a.slide(f.cores, 1, 32, 1, unitFmt(""))),
		a.field("ISO image", a.isoField(f.iso)),
		a.field("Display", a.choice(displayLabels, f.display)),
		a.field("VNC port", a.input(f.vnc, "used when display is vnc")),
		a.field("Port forwards", a.input(f.fwd, "tcp::2222-:22")),
		a.field("Notes", a.input(f.notes, "")),
	).Gap(8)
	// The form is taller than small windows allow, so it scrolls.
	scroll := primitives.Box(scrollview.New(body, scrollview.PainterOpt(a.st.p.Scrollbar))).Height(editBodyH)
	a.formDialog("Edit VM "+vmLabel(vm), scroll, "Save", 560, f.validate, func() {
		updated := f.apply(vm, false)
		a.run(fmt.Sprintf("Update VM %d", vm.ID), func(ctx context.Context) error {
			_, err := a.svc.UpdateVM(ctx, updated)
			return err
		})
	})
}
