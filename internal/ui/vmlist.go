package ui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/gogpu/ui/core/datatable"
	"github.com/gogpu/ui/geometry"
	"github.com/gogpu/ui/theme/devtools"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

const (
	tableRowHeight float32 = 24
	cellPadding    float32 = 8
)

// vmRow is one line of the VM table (config plus live status).
type vmRow struct {
	vm model.VM
	st model.Status
}

// tablePainter colours the status column; everything else is the DevTools look.
type tablePainter struct {
	devtools.DataTablePainter
	st        *styles
	statusCol int                                     // column index holding a status word, -1 for none
	colorOf   func(st *styles, v string) widget.Color // maps the status word to a colour
}

func (p tablePainter) PaintCell(c widget.Canvas, s datatable.CellPaintState) {
	if p.statusCol < 0 || s.ColIndex != p.statusCol || s.Bounds.IsEmpty() {
		p.DataTablePainter.PaintCell(c, s)
		return
	}
	b := geometry.NewRect(s.Bounds.Min.X+cellPadding, s.Bounds.Min.Y, s.Bounds.Width()-2*cellPadding, s.Bounds.Height())
	c.DrawText(s.Value, b, fontBody, p.colorOf(p.st, s.Value), true, s.Align)
}

// newTable builds a table with the shared painter and registers it so that it
// is repainted after each data refresh.
func (a *App) newTable(cols []datatable.Column, statusCol int, colorOf func(*styles, string) widget.Color,
	rows func() int, cell func(row int, col string) string, extra ...datatable.Option) *datatable.Widget {
	painter := tablePainter{DataTablePainter: devtools.DataTablePainter{Theme: a.st.dt}, st: a.st, statusCol: statusCol, colorOf: colorOf}
	opts := []datatable.Option{
		datatable.Columns(cols), datatable.RowCountFn(rows), datatable.CellValue(cell),
		datatable.RowHeight(tableRowHeight), datatable.PainterOpt(painter),
		datatable.SelectionModeOpt(datatable.SelectionSingle),
	}
	t := datatable.New(append(opts, extra...)...)
	a.tables = append(a.tables, t)
	return t
}

func vmStateColor(s *styles, v string) widget.Color { return s.stateColor(model.State(v)) }

// rebuildVMRows refreshes the sorted row cache. Caller holds a.mu for writing.
func (a *App) rebuildVMRows() {
	rows := make([]vmRow, 0, len(a.vms))
	for _, vm := range a.vms {
		rows = append(rows, vmRow{vm: vm, st: a.statuses[vm.ID]})
	}
	key, asc := a.vmSortKey, a.vmSortAsc
	sort.SliceStable(rows, func(i, j int) bool {
		less := vmRowLess(rows[i], rows[j], key)
		if !asc {
			return vmRowLess(rows[j], rows[i], key)
		}
		return less
	})
	a.rows = rows
}

func vmRowLess(x, y vmRow, key string) bool {
	switch key {
	case "name":
		return strings.ToLower(x.vm.Name) < strings.ToLower(y.vm.Name)
	case "status":
		return x.st.State < y.st.State
	case "memory":
		return x.vm.MemoryMB < y.vm.MemoryMB
	case "uptime":
		return x.st.Uptime < y.st.Uptime
	default:
		return x.vm.ID < y.vm.ID
	}
}

func vmCell(r vmRow, col string) string {
	switch col {
	case "id":
		return fmt.Sprint(r.vm.ID)
	case "name":
		return r.vm.Name
	case "status":
		return string(r.st.State)
	case "cpu":
		return fmt.Sprintf("%d (%d sockets, %d cores)", r.vm.Sockets*r.vm.Cores, r.vm.Sockets, r.vm.Cores)
	case "memory":
		return fmtMB(r.vm.MemoryMB)
	case "usage":
		if r.st.State != model.StateRunning {
			return "-"
		}
		return fmtPct(r.st.CPUPct)
	case "uptime":
		return fmtDuration(r.st.Uptime)
	}
	return ""
}

// newVMList is the "Virtual Machines" tab: every VM with state, size and uptime.
func (a *App) newVMList() widget.Widget {
	cols := []datatable.Column{
		{Key: "id", Title: "VMID", Width: 70, Sortable: true},
		{Key: "name", Title: "Name", MinWidth: 140, Sortable: true},
		{Key: "status", Title: "Status", Width: 90, Sortable: true},
		{Key: "cpu", Title: "CPU", MinWidth: 150},
		{Key: "memory", Title: "Memory", Width: 100, Sortable: true},
		{Key: "usage", Title: "CPU usage", Width: 90},
		{Key: "uptime", Title: "Uptime", Width: 120, Sortable: true},
	}
	rows := func() int {
		a.mu.RLock()
		defer a.mu.RUnlock()
		return len(a.rows)
	}
	cell := func(row int, col string) string {
		a.mu.RLock()
		defer a.mu.RUnlock()
		if row < 0 || row >= len(a.rows) {
			return ""
		}
		return vmCell(a.rows[row], col)
	}
	return a.newTable(cols, 2, vmStateColor, rows, cell,
		datatable.OnRowSelect(func(row int) {
			a.mu.RLock()
			valid := row >= 0 && row < len(a.rows)
			var id int
			if valid {
				id = a.rows[row].vm.ID
			}
			a.mu.RUnlock()
			if valid {
				a.chooseVM(id)
			}
		}),
		datatable.OnSort(func(col string, asc bool) {
			a.mu.Lock()
			a.vmSortKey, a.vmSortAsc = col, asc
			a.rebuildVMRows()
			a.mu.Unlock()
		}),
	)
}
