package ui

import (
	"fmt"

	"github.com/gogpu/ui/core/datatable"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// diskRow is one disk image of one VM, as listed in the Storage tab.
type diskRow struct {
	vmID   int
	vmName string
	disk   model.Disk
}

// collectDisks flattens the disks of all VMs (sorted like vms).
func collectDisks(vms []model.VM) []diskRow {
	var rows []diskRow
	for _, vm := range vms {
		for _, d := range vm.Disks {
			rows = append(rows, diskRow{vmID: vm.ID, vmName: vm.Name, disk: d})
		}
	}
	return rows
}

// allocText summarises the virtual size allocated across all images.
func allocText(rows []diskRow) string {
	total := 0
	for _, r := range rows {
		total += r.disk.SizeGB
	}
	return fmt.Sprintf("%d GiB provisioned in %d image(s)", total, len(rows))
}

// newStorageView lists every qcow2 image and the host disk usage.
func (a *App) newStorageView() widget.Widget {
	s, sg := a.st, a.sig
	cols := []datatable.Column{
		{Key: "vm", Title: "VM", Width: 170},
		{Key: "disk", Title: "Disk", Width: 80},
		{Key: "bus", Title: "Bus", Width: 80},
		{Key: "size", Title: "Size", Width: 90},
		{Key: "path", Title: "Image path", MinWidth: 260},
	}
	rows := func() int {
		a.mu.RLock()
		defer a.mu.RUnlock()
		return len(a.disks)
	}
	cell := func(row int, col string) string {
		a.mu.RLock()
		defer a.mu.RUnlock()
		if row < 0 || row >= len(a.disks) {
			return ""
		}
		r := a.disks[row]
		switch col {
		case "vm":
			return fmt.Sprintf("%d (%s)", r.vmID, r.vmName)
		case "disk":
			return r.disk.ID
		case "bus":
			return r.disk.Bus
		case "size":
			return fmt.Sprintf("%d GiB", r.disk.SizeGB)
		}
		return r.disk.Path
	}
	table := a.newTable(cols, -1, nil, rows, cell, datatable.SelectionModeOpt(datatable.SelectionNone))
	top := primitives.HBox(
		primitives.Expanded(s.card("Host disk", s.bound(sg.diskTxt), a.usageBar(sg.disk, s.cs.Success))),
		primitives.Expanded(s.card("Virtual disks", s.bound(sg.alloc))),
	).Gap(10)
	return primitives.VBox(primitives.Box(top).Padding(12), primitives.Expanded(table)).
		CrossAlign(primitives.CrossAxisStretch)
}
