// Package host samples host resource usage via gopsutil.
package host

import (
	"fmt"
	"log/slog"
	"runtime"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	gohost "github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

const (
	mib = 1 << 20
	gib = 1 << 30
)

var _ model.HostMonitor = (*Monitor)(nil)

// Monitor implements model.HostMonitor. diskPath is the directory whose
// filesystem usage is reported (the VirtualOS data dir).
type Monitor struct {
	diskPath string
	log      *slog.Logger
}

// New returns a Monitor reporting disk usage for diskPath.
func New(diskPath string, log *slog.Logger) *Monitor {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Monitor{diskPath: diskPath, log: log}
}

// Sample collects a HostInfo. Each metric fails independently: on error the
// field stays zero and the error is logged, so the dashboard still renders.
func (m *Monitor) Sample() (model.HostInfo, error) {
	info := model.HostInfo{OS: runtime.GOOS}
	m.sampleHost(&info)
	m.sampleCPU(&info)
	m.sampleMem(&info)
	m.sampleDisk(&info)
	return info, nil
}

func (m *Monitor) sampleHost(info *model.HostInfo) {
	h, err := gohost.Info()
	if err != nil {
		m.warn("host info", err)
		return
	}
	info.Hostname = h.Hostname
	info.Uptime = time.Duration(h.Uptime) * time.Second
	if h.Platform != "" {
		info.OS = fmt.Sprintf("%s %s", h.Platform, h.PlatformVersion)
	}
}

func (m *Monitor) sampleCPU(info *model.HostInfo) {
	if n, err := cpu.Counts(true); err != nil {
		m.warn("cpu count", err)
	} else {
		info.CPUCores = n
	}
	if infos, err := cpu.Info(); err != nil {
		m.warn("cpu model", err)
	} else if len(infos) > 0 {
		info.CPUModel = infos[0].ModelName
	}
	// interval 0 = usage since the previous call, so Sample never blocks the UI.
	if pct, err := cpu.Percent(0, false); err != nil {
		m.warn("cpu percent", err)
	} else if len(pct) > 0 {
		info.CPUPct = pct[0]
	}
}

func (m *Monitor) sampleMem(info *model.HostInfo) {
	vm, err := mem.VirtualMemory()
	if err != nil {
		m.warn("memory", err)
		return
	}
	info.MemTotalMB = int(vm.Total / mib)
	info.MemUsedMB = int(vm.Used / mib)
}

func (m *Monitor) sampleDisk(info *model.HostInfo) {
	u, err := disk.Usage(m.diskPath)
	if err != nil {
		m.warn("disk usage of "+m.diskPath, err)
		return
	}
	info.DiskTotalGB = int(u.Total / gib)
	info.DiskUsedGB = int(u.Used / gib)
}

func (m *Monitor) warn(what string, err error) {
	m.log.Warn("host metric unavailable", "metric", what, "error", err)
}
