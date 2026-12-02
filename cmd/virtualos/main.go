// Command virtualos is the VirtualOS desktop app: a Proxmox-style manager for QEMU VMs.
package main

import (
	"os"

	"github.com/callmedinh-bmt/virtualOS/internal/config"
	"github.com/callmedinh-bmt/virtualOS/internal/logx"
	"github.com/callmedinh-bmt/virtualOS/internal/ui"

	_ "github.com/gogpu/gg/gpu" // GPU-accelerated 2D rendering; kept out of internal/ui so headless rendering works
)

func main() { os.Exit(run()) }

// run returns the exit code so deferred cleanup (log file close) always runs.
func run() int {
	cfg, err := config.Load()
	if err != nil {
		// No logger yet: stderr is the only channel available.
		os.Stderr.WriteString("virtualos: cannot load config: " + err.Error() + "\n")
		return 1
	}
	base, closer, err := logx.NewWithFile(cfg.LogLevel, cfg.LogFile(), 0, os.Stderr, "main")
	if err != nil {
		os.Stderr.WriteString("virtualos: cannot open log file: " + err.Error() + "\n")
		return 1
	}
	defer closer.Close()

	base.Info("starting", "dataDir", cfg.DataDir, "qemuDir", cfg.QEMUDir)
	svc, err := newService(cfg, base)
	if err != nil {
		base.Error("cannot create service", "err", err)
		return 1
	}
	if err := ui.Run(ui.Config{Service: svc, Logger: base, Title: "VirtualOS"}); err != nil {
		base.Error("ui exited with error", "err", err)
		return 1
	}
	base.Info("stopped")
	return 0
}
