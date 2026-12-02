// Command virtualos is the VirtualOS desktop app: a Proxmox-style manager for QEMU VMs.
package main

import (
	"context"
	"os"
	"time"

	"github.com/callmedinh-bmt/virtualOS/internal/config"
	"github.com/callmedinh-bmt/virtualOS/internal/logx"
	"github.com/callmedinh-bmt/virtualOS/internal/ui"

	_ "github.com/gogpu/gg/gpu" // GPU-accelerated 2D rendering; kept out of internal/ui so headless rendering works
)

const shutdownTimeout = 10 * time.Second // max wait for killed QEMU processes to exit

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
	svc, shutdown, err := newService(cfg, base)
	if err != nil {
		base.Error("cannot create service", "err", err)
		return 1
	}
	runErr := ui.Run(ui.Config{Service: svc, Logger: base, Title: "VirtualOS"})
	// Always runs, even when the UI failed: QEMU children must not outlive the app.
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := shutdown(sctx); err != nil {
		base.Error("vm shutdown incomplete", "err", err)
	}
	if runErr != nil {
		base.Error("ui exited with error", "err", runErr)
		return 1
	}
	base.Info("stopped")
	return 0
}
