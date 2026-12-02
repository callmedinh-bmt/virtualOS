package ui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gogpu/ui/core/button"
	"github.com/gogpu/ui/core/checkbox"
	"github.com/gogpu/ui/core/datatable"
	"github.com/gogpu/ui/core/scrollview"
	"github.com/gogpu/ui/core/tabview"
	"github.com/gogpu/ui/core/textfield"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// kvRow is a line of the Hardware/Options tables.
type kvRow struct{ key, value string }

// newVMView is the per-VM panel: header plus Summary/Hardware/Options/Snapshots/Console tabs.
func (a *App) newVMView() widget.Widget {
	s := a.st
	header := primitives.HBox(s.title("").ContentSignal(a.sig.vmTitle), s.muted("").ContentSignal(a.sig.vmState)).
		Gap(12).PaddingXY(12, 8).Background(s.cs.Surface).CrossAlign(primitives.CrossAxisCenter)
	tabs := tabview.New([]tabview.Tab{
		{Label: "Summary", Content: a.vmSummaryTab()},
		{Label: "Hardware", Content: a.kvTab(func() []kvRow { return a.hwRows }, "Edit hardware", a.st.btn("Compact disk", a.compactSelected, button.DisabledSignal(a.sig.offCompact)))},
		{Label: "Options", Content: a.kvTab(func() []kvRow { return a.optRows }, "Edit options")},
		{Label: "Snapshots", Content: a.newSnapshotsTab()},
		{Label: "Console", Content: a.vmConsoleTab()},
	}, tabview.PainterOpt(s.p.TabView), tabview.OnSelect(a.consoleTabSelected))
	return primitives.VBox(header, primitives.Expanded(tabs)).CrossAlign(primitives.CrossAxisStretch)
}

func (a *App) vmSummaryTab() widget.Widget {
	s, sg := a.st, a.sig
	status := s.card("Status",
		s.kv("State", sg.vmState), s.kv("QEMU process ID", sg.vmPID), s.kv("Uptime", sg.vmUptime),
	)
	usage := s.card("Resource usage",
		s.bound(sg.vmCPUTxt), a.usageBar(sg.vmCPU, s.cs.Primary),
		s.bound(sg.vmMemTxt), a.usageBar(sg.vmMem, s.cs.Warning),
	)
	cfg := s.card("Configuration",
		s.kv("Compute", sg.vmCompute), s.kv("Display", sg.vmDisplay), a.sshRow(),
	)
	notes := s.card("Notes", s.bound(sg.vmNotes))
	row := primitives.HBox(primitives.Expanded(status), primitives.Expanded(usage)).Gap(10)
	content := s.pane(row, cfg, notes).CrossAlign(primitives.CrossAxisStretch)
	return scrollview.New(content, scrollview.PainterOpt(s.p.Scrollbar))
}

// sshRow is the SSH line plus a button that puts the command on the clipboard (the text itself is not selectable).
func (a *App) sshRow() widget.Widget {
	copyBtn := a.st.btn("Copy", func() {
		// Only a real command is copied, never the "No SSH forward" hint.
		if cmd := a.sig.vmSSH.Get(); strings.HasPrefix(cmd, "ssh ") {
			widget.ClipboardWrite(cmd)
		}
	})
	return primitives.HBox(a.st.kv("SSH", a.sig.vmSSH), copyBtn).Gap(8).CrossAlign(primitives.CrossAxisCenter)
}

// kvTab shows a two-column read-only table with an Edit button (plus optional extra buttons) above it.
func (a *App) kvTab(rows func() []kvRow, editLabel string, extra ...widget.Widget) widget.Widget {
	cols := []datatable.Column{
		{Key: "key", Title: "Item", Width: 220},
		{Key: "value", Title: "Value", MinWidth: 240},
	}
	get := func() []kvRow {
		a.mu.RLock()
		defer a.mu.RUnlock()
		return rows()
	}
	count := func() int { return len(get()) }
	cell := func(row int, col string) string {
		r := get()
		if row < 0 || row >= len(r) {
			return ""
		}
		if col == "key" {
			return r[row].key
		}
		return r[row].value
	}
	table := a.newTable(cols, -1, nil, count, cell, datatable.SelectionModeOpt(datatable.SelectionNone))
	edit := a.st.btn(editLabel, a.editSelected)
	bar := primitives.HBox(append([]widget.Widget{edit}, extra...)...).Gap(8).PaddingXY(8, 6)
	return primitives.VBox(bar, primitives.Expanded(table)).CrossAlign(primitives.CrossAxisStretch)
}

// --- Selection-derived data ---------------------------------------------------

// applySelection recomputes everything that depends on the selected VM: toolbar
// enablement, summary texts and the Hardware/Options tables. Safe from any goroutine.
func (a *App) applySelection() {
	sg := a.sig
	vm, st, ok := a.selectedVM()
	if !ok {
		a.mu.Lock()
		a.hwRows, a.optRows = nil, nil
		a.mu.Unlock()
		sg.vmTitle.Set("No VM selected")
		a.consoleUpdate(model.VM{}, model.Status{}, false)
		for _, f := range []state.Signal[bool]{sg.offStart, sg.offShutdown, sg.offStop, sg.offReset, sg.offPause, sg.offClone, sg.offDelete, sg.offCompact} {
			f.Set(true)
		}
		return
	}
	stopped := st.State == model.StateStopped || st.State == model.StateError
	live := st.State == model.StateRunning || st.State == model.StatePaused
	sg.offStart.Set(!stopped)
	sg.offShutdown.Set(st.State != model.StateRunning)
	sg.offStop.Set(!live && st.State != model.StateStarting && st.State != model.StateStopping)
	sg.offReset.Set(st.State != model.StateRunning)
	sg.offPause.Set(!live)
	sg.offClone.Set(false)
	sg.offDelete.Set(!stopped)
	sg.offCompact.Set(!stopped)
	sg.pauseLabel.Set(map[bool]string{true: "Resume", false: "Pause"}[st.State == model.StatePaused])

	sg.vmTitle.Set("Virtual Machine " + vmLabel(vm))
	stateTxt := string(st.State)
	if st.State == model.StateError && st.Err != "" {
		stateTxt += ": " + st.Err
	}
	sg.vmState.Set(stateTxt)
	sg.vmPID.Set(pidText(st.PID))
	sg.vmUptime.Set(fmtDuration(st.Uptime))
	sg.vmCPUTxt.Set("CPU: " + fmtPct(st.CPUPct))
	sg.vmCPU.Set(clamp01(st.CPUPct / 100))
	sg.vmMemTxt.Set(fmt.Sprintf("Memory: %s of %s", fmtMB(st.MemUsedMB), fmtMB(vm.MemoryMB)))
	sg.vmMem.Set(ratio(st.MemUsedMB, vm.MemoryMB))
	sg.vmCompute.Set(fmt.Sprintf("%d vCPU (%d socket x %d cores), %s RAM", vm.Sockets*vm.Cores, vm.Sockets, vm.Cores, fmtMB(vm.MemoryMB)))
	sg.vmNotes.Set(orDash(vm.Notes))
	sg.vmDisplay.Set(vm.Display)
	addr, hint := consoleInfo(vm)
	sg.vmAddr.Set(addr)
	sg.vmSSH.Set(sshCommand(vm))
	sg.vmHint.Set(hint)
	a.consoleUpdate(vm, st, true)

	a.mu.Lock()
	a.hwRows, a.optRows = hardwareRows(vm, sg.diskUse.get(vm.ID)), optionRows(vm)
	a.mu.Unlock()
	a.requestDiskUsage(vm.ID, false)
}

// diskUsageTTL bounds how often the (potentially slow) disk probe runs while a VM stays selected.
const diskUsageTTL = 30 * time.Second

// diskUsageCache holds the disk sizes of the most recently selected VM. gen invalidates
// in-flight fetches when the selection changes or a fresh fetch is forced.
type diskUsageCache struct {
	mu    sync.Mutex
	id    int
	gen   int
	usage []model.DiskUsage
	at    time.Time
}

// get returns the cached usage for id, or nil when the cache holds another VM.
func (c *diskUsageCache) get(id int) []model.DiskUsage {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.id != id {
		return nil
	}
	return c.usage
}

// invalidate makes the next requestDiskUsage refetch, e.g. after the disks changed.
func (c *diskUsageCache) invalidate() {
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

// begin decides whether a fetch for id is needed and returns its generation.
func (c *diskUsageCache) begin(id int, force bool) (gen int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.id != id {
		c.id, c.usage, c.at = id, nil, time.Time{}
	} else if !force && time.Since(c.at) < diskUsageTTL {
		return 0, false
	}
	c.gen++
	c.at = time.Now() // also throttles retries after an error
	return c.gen, true
}

// finish stores a fetch result unless a newer fetch or another selection superseded it.
func (c *diskUsageCache) finish(id, gen int, usage []model.DiskUsage) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.id != id || c.gen != gen {
		return false
	}
	c.usage = usage
	return true
}

// requestDiskUsage refreshes the Hardware disk sizes in the background. Errors only drop
// the "(using ...)" suffix: the row stays valid without it.
func (a *App) requestDiskUsage(id int, force bool) {
	c := &a.sig.diskUse
	gen, ok := c.begin(id, force)
	if !ok {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, a.actionTimeout)
		defer cancel()
		usage, err := a.svc.DiskUsages(ctx, id)
		if err != nil {
			a.log.Warn("disk usage unavailable", "vm", id, "err", err)
			usage = nil
		}
		if !c.finish(id, gen, usage) {
			return
		}
		vm, _, ok := a.vmSnapshot(id)
		if !ok {
			return
		}
		a.mu.Lock()
		if cur, selected := parseVMNode(a.selected); selected && cur == id {
			a.hwRows = hardwareRows(vm, usage)
		}
		a.mu.Unlock()
		a.wake()
	}()
}

// compactSelected shrinks the disks of the selected (stopped) VM, then re-reads their sizes.
func (a *App) compactSelected() {
	a.vmAction("Compact disk", func(ctx context.Context, id int) error {
		err := a.svc.CompactDisks(ctx, id)
		a.sig.diskUse.invalidate() // refresh() runs applySelection next and refetches the sizes
		return err
	})
}

func pidText(pid int) string {
	if pid <= 0 {
		return "-"
	}
	return fmt.Sprint(pid)
}

// vncPort resolves VM.VNCPort, which may be a display number (1) or a TCP port (5901).
func vncPort(p int) int {
	if p > 0 && p < 100 {
		return 5900 + p
	}
	return p
}

// consoleInfo describes how to reach the VM's screen for each display backend.
func consoleInfo(vm model.VM) (addr, hint string) {
	switch vm.Display {
	case "vnc":
		port := vncPort(vm.VNCPort)
		return fmt.Sprintf("127.0.0.1:%d", port), "Connect any VNC client (TigerVNC, RealVNC, Remmina) to the address above."
	case "embedded":
		return "-", "The VM screen is shown in the Console tab."
	case "sdl", "gtk":
		return "-", "QEMU opens its own " + strings.ToUpper(vm.Display) + " window when the VM starts."
	default:
		return "-", "This VM runs headless: edit its options to enable Embedded, SDL, GTK or VNC."
	}
}

// hardwareRows lists the Hardware tab; usage (optional, in vm.Disks order) adds the real disk size.
func hardwareRows(vm model.VM, usage []model.DiskUsage) []kvRow {
	rows := []kvRow{
		{"Memory", fmtMB(vm.MemoryMB)},
		{"Processors", fmt.Sprintf("%d (%d sockets, %d cores)", vm.Sockets*vm.Cores, vm.Sockets, vm.Cores)},
		{"BIOS", vm.BIOS},
		{"Machine", vm.Machine},
		{"Display", vm.Display},
		{"CD/DVD Drive", orDash(vm.ISO)},
	}
	for i, d := range vm.Disks {
		val := fmt.Sprintf("%s, %d GiB", d.Path, d.SizeGB)
		if i < len(usage) && usage[i].ActualBytes > 0 {
			val += " (using " + fmtBytes(usage[i].ActualBytes) + ")"
		}
		rows = append(rows, kvRow{"Hard Disk (" + d.Bus + ")", val})
	}
	for i, n := range vm.NICs {
		rows = append(rows, kvRow{fmt.Sprintf("Network Device (net%d)", i), fmt.Sprintf("%s=%s, NAT", n.Model, orDash(n.MAC))})
	}
	return rows
}

func optionRows(vm model.VM) []kvRow {
	return []kvRow{
		{"Name", vm.Name},
		{"OS Type", vm.OS},
		{"Architecture", vm.Arch},
		{"Accelerator", vm.Accel},
		{"Start at boot", yesNo(vm.StartOnBoot)},
		{"VNC port", orDash(fmt.Sprint(vncPort(vm.VNCPort)))},
		{"Created", vm.CreatedAt.Format("2006-01-02 15:04:05")},
		{"Notes", orDash(vm.Notes)},
	}
}

func yesNo(b bool) string {
	if b {
		return "Yes"
	}
	return "No"
}

// --- Toolbar actions (UI thread; service calls run in goroutines) --------------

func (a *App) vmAction(name string, fn func(ctx context.Context, id int) error) {
	vm, _, ok := a.selectedVM()
	if !ok {
		return
	}
	a.run(fmt.Sprintf("%s VM %d", name, vm.ID), func(ctx context.Context) error { return fn(ctx, vm.ID) })
}

func (a *App) startSelected() {
	a.vmAction("Start", func(ctx context.Context, id int) error { return a.svc.StartVM(ctx, id) })
}

func (a *App) shutdownSelected() {
	a.vmAction("Shutdown", func(ctx context.Context, id int) error { return a.svc.StopVM(ctx, id, false) })
}

func (a *App) stopSelected() {
	vm, _, ok := a.selectedVM()
	if !ok {
		return
	}
	a.confirm("Stop VM", fmt.Sprintf("Force-stop VM %s? Like pulling the power plug, unsaved guest data is lost.", vmLabel(vm)), "Stop", func() {
		a.vmAction("Stop", func(ctx context.Context, id int) error { return a.svc.StopVM(ctx, id, true) })
	})
}

func (a *App) resetSelected() {
	vm, _, ok := a.selectedVM()
	if !ok {
		return
	}
	a.confirm("Reset VM", fmt.Sprintf("Hard-reset VM %s?", vmLabel(vm)), "Reset", func() {
		a.vmAction("Reset", func(ctx context.Context, id int) error { return a.svc.ResetVM(ctx, id) })
	})
}

func (a *App) togglePause() {
	_, st, ok := a.selectedVM()
	if !ok {
		return
	}
	if st.State == model.StatePaused {
		a.vmAction("Resume", func(ctx context.Context, id int) error { return a.svc.ResumeVM(ctx, id) })
		return
	}
	a.vmAction("Pause", func(ctx context.Context, id int) error { return a.svc.PauseVM(ctx, id) })
}

func (a *App) cloneSelected() {
	vm, _, ok := a.selectedVM()
	if !ok {
		return
	}
	name := state.NewSignal(vm.Name + "-clone")
	body := a.field("New name", textfield.New(textfield.ValueSignal(name)))
	a.formDialog("Clone VM "+vmLabel(vm), body, "Clone", 440,
		func() string { return validateName(name.Get()) },
		func() {
			newName := strings.TrimSpace(name.Get())
			a.run(fmt.Sprintf("Clone VM %d", vm.ID), func(ctx context.Context) error {
				_, err := a.svc.CloneVM(ctx, vm.ID, newName)
				return err
			})
		})
}

func (a *App) deleteSelected() {
	vm, _, ok := a.selectedVM()
	if !ok {
		return
	}
	purge := state.NewSignal(true)
	body := primitives.VBox(
		a.st.text(fmt.Sprintf("Permanently delete VM %s?", vmLabel(vm))),
		checkbox.New(checkbox.Label("Also delete its disk images"), checkbox.CheckedSignal(purge), checkbox.PainterOpt(a.st.p.Checkbox)),
	).Gap(8)
	a.formDialog("Delete VM", body, "Delete", 440, nil, func() {
		doPurge := purge.Get()
		a.run(fmt.Sprintf("Delete VM %d", vm.ID), func(ctx context.Context) error {
			return a.svc.DeleteVM(ctx, vm.ID, doPurge)
		})
	})
}

// editSelected opens the shared edit dialog for the selected VM.
func (a *App) editSelected() {
	if vm, _, ok := a.selectedVM(); ok {
		a.openEditVM(vm)
	}
}

// validateName enforces a simple, shell-safe VM/snapshot name.
func validateName(name string) string {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return "Name is required."
	case len(name) > 63:
		return "Name must be at most 63 characters."
	}
	for _, r := range name {
		ok := r == '-' || r == '_' || r == '.' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return "Use letters, digits, '-', '_' or '.' only."
		}
	}
	return ""
}
