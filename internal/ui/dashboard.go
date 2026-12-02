package ui

import (
	"fmt"
	"strings"

	"github.com/gogpu/ui/core/linechart"
	"github.com/gogpu/ui/core/progressbar"
	"github.com/gogpu/ui/core/scrollview"
	"github.com/gogpu/ui/core/tabview"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

const (
	// blank is the initial value of text that is empty until something happens:
	// the toolkit lays text out once, so a zero-width initial text would never be drawn.
	blank       = " "
	loadingText = "Loading..."
	chartPoints = 60 // 2 minutes of history at the default 2s refresh
)

// signals are the reactive values widgets bind to. Any goroutine may Set them.
type signals struct {
	// Host summary.
	cpu, mem, disk                                  state.Signal[float64]
	cpuTxt, memTxt, diskTxt                         state.Signal[string]
	hostname, hostOS, hostCPU, hostUp, qemu, vmStat state.Signal[string]
	refreshErr, activity, alloc, taskCount          state.Signal[string]

	// Selected VM.
	vmTitle, vmState, vmPID, vmUptime, vmCPUTxt, vmMemTxt state.Signal[string]
	vmCPU, vmMem                                          state.Signal[float64]
	vmCompute, vmNotes, vmDisplay, vmHint, vmAddr, vmSSH  state.Signal[string]

	// Toolbar: true means the button is disabled.
	offStart, offShutdown, offStop, offReset, offPause, offClone, offDelete state.Signal[bool]
	offCompact                                                              state.Signal[bool] // Hardware tab: Compact disk

	// diskUse caches the disk sizes of the selected VM for the Hardware tab.
	diskUse    diskUsageCache
	pauseLabel state.Signal[string]

	// Snapshots tab.
	snapMsg state.Signal[string]
	snapSel state.Signal[int]
	offSnap state.Signal[bool] // Rollback/Delete need a selected snapshot

	// Settings tab.
	setSource, setQEMUDir, setSystem, setImg, setVer state.Signal[string]
	setData, setDisks, setVMs, setLog                state.Signal[string]
}

func newSignals() *signals {
	str := func() state.Signal[string] { return state.NewSignal("-") }
	flag := func() state.Signal[bool] { return state.NewSignal(true) }
	return &signals{
		cpu: state.NewSignal(0.0), mem: state.NewSignal(0.0), disk: state.NewSignal(0.0),
		cpuTxt: state.NewSignal(loadingText), memTxt: state.NewSignal(loadingText), diskTxt: state.NewSignal(loadingText),
		hostname: str(), hostOS: str(), hostCPU: str(), hostUp: str(), qemu: str(), vmStat: str(),
		refreshErr: state.NewSignal(blank), activity: state.NewSignal(blank), alloc: str(), taskCount: state.NewSignal(blank),
		vmTitle: state.NewSignal("No VM selected"), vmState: str(), vmPID: str(), vmUptime: str(),
		vmCPUTxt: str(), vmMemTxt: str(), vmCPU: state.NewSignal(0.0), vmMem: state.NewSignal(0.0),
		vmCompute: str(), vmNotes: str(), vmDisplay: str(), vmHint: str(), vmAddr: str(), vmSSH: str(),
		offStart: flag(), offShutdown: flag(), offStop: flag(), offReset: flag(), offPause: flag(),
		offClone: flag(), offDelete: flag(), offCompact: flag(), pauseLabel: state.NewSignal("Pause"),
		snapMsg: state.NewSignal(loadingText), snapSel: state.NewSignal(-1), offSnap: flag(),
		setSource: str(), setQEMUDir: str(), setSystem: str(), setImg: str(), setVer: str(),
		setData: str(), setDisks: str(), setVMs: str(), setLog: str(),
	}
}

// hostChart is one summary's pair of live charts; every summary view gets fed.
type hostChart struct{ cpu, mem *linechart.Widget }

// newHostTabs builds the tab set shown for Datacenter and for the host node.
func (a *App) newHostTabs(title string) widget.Widget {
	return tabview.New([]tabview.Tab{
		{Label: "Summary", Content: a.newSummary(title)},
		{Label: "Virtual Machines", Content: a.newVMList()},
		{Label: "Storage", Content: a.newStorageView()},
		{Label: "Network", Content: a.newNetworkView()},
		{Label: "Settings", Content: a.newSettingsView()},
	}, tabview.PainterOpt(a.st.p.TabView))
}

func (a *App) newChart(label string, color widget.Color) *linechart.Widget {
	c := linechart.New(
		linechart.MaxPoints(chartPoints), linechart.YRange(0, 100),
		linechart.ShowGrid(true), linechart.ShowLabels(true),
		linechart.PainterOpt(a.st.p.LineChart),
	)
	c.AddSeries(label, color)
	return c
}

// usageBar is a progress bar bound to a 0..1 signal.
func (a *App) usageBar(sig state.Signal[float64], color widget.Color) *progressbar.Widget {
	return progressbar.New(
		progressbar.ValueSignal(sig), progressbar.Height(14), progressbar.Radius(3),
		progressbar.ColorSchemeOpt(progressbar.ProgressBarColorScheme{
			Bar: color, Track: a.st.cs.ControlFill, Label: a.st.cs.OnSurface,
		}),
	)
}

// newSummary is the Proxmox-style Summary tab: gauges, live charts and host facts.
func (a *App) newSummary(title string) widget.Widget {
	s, sg := a.st, a.sig
	hc := hostChart{cpu: a.newChart("CPU", s.cs.Primary), mem: a.newChart("Memory", s.cs.Info)}
	a.charts = append(a.charts, hc)

	gauges := primitives.HBox(
		primitives.Expanded(s.card("CPU", s.bound(sg.cpuTxt), a.usageBar(sg.cpu, s.cs.Primary))),
		primitives.Expanded(s.card("Memory", s.bound(sg.memTxt), a.usageBar(sg.mem, s.cs.Warning))),
		primitives.Expanded(s.card("Disk", s.bound(sg.diskTxt), a.usageBar(sg.disk, s.cs.Success))),
	).Gap(10)
	charts := primitives.HBox(
		primitives.Expanded(s.card("CPU usage (%)", hc.cpu)),
		primitives.Expanded(s.card("Memory usage (%)", hc.mem)),
	).Gap(10)
	info := s.card("Host",
		s.kv("Hostname", sg.hostname), s.kv("Operating system", sg.hostOS), s.kv("CPU", sg.hostCPU),
		s.kv("Uptime", sg.hostUp), s.kv("QEMU", sg.qemu), s.kv("Virtual machines", sg.vmStat),
	)
	content := s.pane(s.title(title), gauges, charts, info).CrossAlign(primitives.CrossAxisStretch)
	return scrollview.New(content, scrollview.PainterOpt(s.p.Scrollbar))
}

// applyHost pushes a host sample into gauges, texts and charts (any goroutine).
func (a *App) applyHost(h model.HostInfo, qemuVer string) {
	sg := a.sig
	memFrac, diskFrac := ratio(h.MemUsedMB, h.MemTotalMB), ratio(h.DiskUsedGB, h.DiskTotalGB)
	sg.cpu.Set(clamp01(h.CPUPct / 100))
	sg.mem.Set(memFrac)
	sg.disk.Set(diskFrac)
	sg.cpuTxt.Set(fmt.Sprintf("%s of %d cores", fmtPct(h.CPUPct), h.CPUCores))
	sg.memTxt.Set(fmt.Sprintf("%s of %s (%s)", fmtMB(h.MemUsedMB), fmtMB(h.MemTotalMB), fmtPct(memFrac*100)))
	sg.diskTxt.Set(fmt.Sprintf("%d of %d GiB (%s)", h.DiskUsedGB, h.DiskTotalGB, fmtPct(diskFrac*100)))
	sg.hostname.Set(h.Hostname)
	sg.hostOS.Set(h.OS)
	sg.hostCPU.Set(fmt.Sprintf("%s (%d cores)", h.CPUModel, h.CPUCores))
	sg.hostUp.Set(fmtDuration(h.Uptime))
	sg.qemu.Set(orDash(qemuVer))
	sg.vmStat.Set(a.vmCounts())
	for _, c := range a.charts {
		c.cpu.PushValue("CPU", h.CPUPct)
		c.mem.PushValue("Memory", memFrac*100)
	}
}

// vmCounts summarises VM states: "4 total: 1 running, 1 paused, 2 stopped".
func (a *App) vmCounts() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	counts := map[model.State]int{}
	for _, vm := range a.vms {
		counts[a.statuses[vm.ID].State]++
	}
	var parts []string
	for _, st := range []model.State{model.StateRunning, model.StatePaused, model.StateStopped, model.StateError} {
		if counts[st] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[st], st))
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return fmt.Sprintf("%d total: %s", len(a.vms), strings.Join(parts, ", "))
}

func ratio(used, total int) float64 {
	if total <= 0 {
		return 0
	}
	return clamp01(float64(used) / float64(total))
}

func clamp01(v float64) float64 { return min(max(v, 0), 1) }

// orBlank keeps text signals non-empty (see blank).
func orBlank(s string) string {
	if s == "" {
		return blank
	}
	return s
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
