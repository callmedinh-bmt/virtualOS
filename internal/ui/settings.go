package ui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/gogpu/ui/core/scrollview"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// sourceText explains in plain words where QEMU was resolved from.
func sourceText(info model.QEMUInfo) string {
	switch info.Source {
	case "app":
		return "app (installed by VirtualOS in the QEMU directory)"
	case "path":
		return "path (found on the system PATH)"
	case "default":
		return "default (OS default install location)"
	case "missing":
		return "missing (QEMU is not installed)"
	}
	return orDash(info.Source)
}

// applySettings mirrors service data into the Settings signals (any goroutine).
func (a *App) applySettings(info model.QEMUInfo, paths model.AppPaths, ver string) {
	a.mu.Lock()
	a.qemuInfo, a.appPaths = info, paths
	a.mu.Unlock()
	sg := a.sig
	sg.setSource.Set(sourceText(info))
	sg.setQEMUDir.Set(orDash(info.Dir))
	sg.setSystem.Set(orDash(info.SystemPath))
	sg.setImg.Set(orDash(info.ImgPath))
	sg.setVer.Set(orDash(ver))
	sg.setData.Set(orDash(paths.DataDir))
	sg.setDisks.Set(orDash(paths.DisksDir))
	sg.setVMs.Set(orDash(paths.VMsDir))
	sg.setLog.Set(orDash(paths.LogFile))
}

// newSettingsView is the Settings tab: QEMU location and the app's folders.
func (a *App) newSettingsView() widget.Widget {
	s, sg := a.st, a.sig
	qemu := s.card("QEMU",
		s.kv("Source", sg.setSource), s.kv("QEMU dir", sg.setQEMUDir),
		s.kv("qemu-system", sg.setSystem), s.kv("qemu-img", sg.setImg), s.kv("Version", sg.setVer),
		primitives.HBox(
			s.primaryBtn("Install QEMU", a.openInstallQEMU),
			s.btn("Open folder", func() { a.openFolderOf(func(m *settingsPaths) string { return m.qemuDir }) }),
		).Gap(8),
		s.muted("Install QEMU downloads it into the QEMU dir. Set VIRTUALOS_QEMU_DIR to change it."),
	)
	row := func(label string, sig state.Signal[string], pick func(*settingsPaths) string) widget.Widget {
		return primitives.HBox(
			s.kv(label, sig), spacer(),
			s.btn("Open folder", func() { a.openFolderOf(pick) }),
		).Gap(8).CrossAlign(primitives.CrossAxisCenter)
	}
	folders := s.card("Application folders",
		row("Data", sg.setData, func(m *settingsPaths) string { return m.data }),
		row("Disks", sg.setDisks, func(m *settingsPaths) string { return m.disks }),
		row("VMs", sg.setVMs, func(m *settingsPaths) string { return m.vms }),
		row("Log", sg.setLog, func(m *settingsPaths) string { return m.logDir }),
		s.muted("Set VIRTUALOS_DATA_DIR to move the data folder; VIRTUALOS_LOG_LEVEL controls log verbosity."),
	)
	content := s.pane(s.title("Settings"), qemu, folders).CrossAlign(primitives.CrossAxisStretch)
	return scrollview.New(content, scrollview.PainterOpt(s.p.Scrollbar))
}

// settingsPaths are the folders the Open folder buttons can reveal.
type settingsPaths struct{ qemuDir, data, disks, vms, logDir string }

func (a *App) settingsPaths() *settingsPaths {
	a.mu.RLock()
	defer a.mu.RUnlock()
	p := &settingsPaths{qemuDir: a.qemuInfo.Dir, data: a.appPaths.DataDir, disks: a.appPaths.DisksDir, vms: a.appPaths.VMsDir}
	if a.appPaths.LogFile != "" {
		// The log entry is a file; reveal the folder that contains it.
		p.logDir = filepath.Dir(a.appPaths.LogFile)
	}
	return p
}

// openFolderOf resolves a folder at click time (paths may arrive after the tab is built)
// and opens it off the UI thread: file managers can take a while to start.
func (a *App) openFolderOf(pick func(*settingsPaths) string) {
	dir := pick(a.settingsPaths())
	if dir == "" {
		a.showError("Open folder", fmt.Errorf("the folder is not known yet"))
		return
	}
	go func() {
		a.log.Info("open folder", "path", dir)
		if err := a.cfg.OpenFolder(dir); err != nil {
			a.log.Error("open folder failed", "path", dir, "err", err)
			a.showError("Open folder", err)
		}
	}()
}

// openFolder reveals dir in Explorer / Finder / the xdg default file manager.
// The folder is created first so the button also works for not-yet-created
// directories (e.g. the QEMU install target). No shell is involved: dir is one argv entry.
func openFolder(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create folder %s: %w", dir, err)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer.exe", dir)
	case "darwin":
		cmd = exec.Command("open", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("open folder %s: %w", dir, err)
	}
	// Reap the child without waiting: explorer.exe exits non-zero even on success,
	// so its exit status says nothing about whether the window opened.
	go func() { _ = cmd.Wait() }()
	return nil
}
