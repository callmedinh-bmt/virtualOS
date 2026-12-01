package ui

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"sync"

	"github.com/gogpu/ui/core/button"
	"github.com/gogpu/ui/core/progressbar"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/widget"
)

const installLogLines = 12 // visible tail of the installer output

var percentRe = regexp.MustCompile(`(\d{1,3})\s*%`)

// qemuBanner is the warning strip shown while QEMU is not installed.
func (a *App) qemuBanner() widget.Widget {
	s := a.st
	return primitives.HBox(
		s.text("QEMU was not found. Install it to create and start virtual machines."),
		spacer(),
		s.primaryBtn("Install QEMU", a.openInstallQEMU),
	).Gap(12).PaddingXY(12, 6).CrossAlign(primitives.CrossAxisCenter).Background(s.cs.Warning.WithAlpha(0.25))
}

// installLog keeps the last installLogLines lines, mirrored into signals.
type installLog struct {
	mu    sync.Mutex
	lines []string
	sigs  []state.Signal[string]
}

func newInstallLog() *installLog {
	l := &installLog{}
	for i := 0; i < installLogLines; i++ {
		l.sigs = append(l.sigs, state.NewSignal(blank))
	}
	return l
}

func (l *installLog) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
	if len(l.lines) > installLogLines {
		l.lines = l.lines[len(l.lines)-installLogLines:]
	}
	for i, sig := range l.sigs {
		text := ""
		if i < len(l.lines) {
			text = l.lines[i]
		}
		sig.Set(orBlank(text))
	}
}

// openInstallQEMU shows a progress dialog and runs Service.InstallQEMU in a goroutine.
func (a *App) openInstallQEMU() {
	if !a.installing.CompareAndSwap(false, true) {
		a.log.Info("qemu install already running")
		return
	}
	s := a.st
	logs := newInstallLog()
	status := state.NewSignal("Starting installation...")
	progress := state.NewSignal(0.0)
	offCancel, offClose := state.NewSignal(false), state.NewSignal(true)
	ctx, cancel := context.WithCancel(a.ctx)

	var lineWidgets []widget.Widget
	for _, sig := range logs.sigs {
		lineWidgets = append(lineWidgets, primitives.Text("").ContentSignal(sig).FontSize(fontSmall).Color(s.cs.OnSurfaceSecondary))
	}
	bar := progressbar.New(progressbar.ValueSignal(progress), progressbar.Height(12), progressbar.Radius(3), progressbar.ColorSchemeOpt(progressbar.ProgressBarColorScheme{Bar: s.cs.Primary, Track: s.cs.ControlFill, Label: s.cs.OnSurface}))
	var closeFn func()
	footer := primitives.HBox(
		spacer(),
		s.btn("Cancel", cancel, button.DisabledSignal(offCancel)),
		s.primaryBtn("Close", func() { closeFn() }, button.DisabledSignal(offClose)),
	).Gap(8)
	body := primitives.VBox(
		s.bound(status), bar,
		primitives.VBox(lineWidgets...).Gap(2).Padding(8).Background(s.cs.Background).Rounded(4).MinHeightValue(190),
		footer,
	).Gap(10).CrossAlign(primitives.CrossAxisStretch)
	closeFn = a.modal("Install QEMU", body, 620)

	go a.installQEMU(ctx, logs, status, progress, offCancel, offClose)
}

// installQEMU does the work off the UI thread and reports through signals.
func (a *App) installQEMU(ctx context.Context, logs *installLog, status state.Signal[string],
	progress state.Signal[float64], offCancel, offClose state.Signal[bool]) {
	defer a.installing.Store(false)
	a.log.Info("qemu install started")
	err := a.svc.InstallQEMU(ctx, func(line string) {
		a.log.Info("qemu install progress", "line", line)
		logs.add(line)
		if m := percentRe.FindStringSubmatch(line); m != nil {
			if pct, convErr := strconv.Atoi(m[1]); convErr == nil {
				progress.Set(clamp01(float64(pct) / 100))
			}
		}
		status.Set(line)
	})
	offCancel.Set(true)
	offClose.Set(false)
	switch {
	case errors.Is(err, context.Canceled):
		a.log.Warn("qemu install cancelled")
		status.Set("Installation cancelled.")
	case err != nil:
		a.log.Error("qemu install failed", "err", err)
		status.Set("Installation failed: " + err.Error())
		logs.add("ERROR: " + err.Error())
	default:
		a.log.Info("qemu install finished")
		progress.Set(1)
		status.Set("QEMU installed successfully.")
	}
	a.refresh()
}
