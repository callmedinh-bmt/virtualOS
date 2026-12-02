package ui

import (
	"fmt"

	"github.com/gogpu/ui/core/datatable"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/widget"
)

// Layout of the dock around the Tasks panel and the sidebar.
const (
	tasksHeight     float32 = 180 // default Tasks panel height
	minTasksHeight  float32 = 90  // header plus a couple of rows
	maxTasksShare   float32 = 0.4 // never taller than 40% of the area
	sidebarWidth    float32 = 250 // resource tree width
	minSidebarWidth float32 = 160
	minContentWidth float32 = 420 // right-hand views stay usable
)

// taskStatusColor colours the Status column of the task log.
func taskStatusColor(s *styles, v string) widget.Color { return s.taskColor(v) }

// buildTasks is the bottom "Tasks" panel fed from Service.Tasks (newest first).
func (a *App) buildTasks() widget.Widget {
	cols := []datatable.Column{
		{Key: "time", Title: "Start Time", Width: 150},
		{Key: "target", Title: "Target", Width: 110},
		{Key: "action", Title: "Description", Width: 220},
		{Key: "status", Title: "Status", Width: 80},
		{Key: "message", Title: "Message", MinWidth: 240},
	}
	rows := func() int {
		a.mu.RLock()
		defer a.mu.RUnlock()
		return len(a.tasks)
	}
	cell := func(row int, col string) string {
		a.mu.RLock()
		defer a.mu.RUnlock()
		if row < 0 || row >= len(a.tasks) {
			return ""
		}
		t := a.tasks[row]
		switch col {
		case "time":
			return t.Time.Format("2006-01-02 15:04:05")
		case "target":
			if t.VMID == 0 {
				return "Datacenter"
			}
			return fmt.Sprintf("VM %d", t.VMID)
		case "action":
			return t.Action
		case "status":
			return t.Status
		}
		return t.Message
	}
	table := a.newTable(cols, 3, taskStatusColor, rows, cell, datatable.SelectionModeOpt(datatable.SelectionNone))
	header := primitives.HBox(a.st.muted("TASKS"), a.st.muted("").ContentSignal(a.sig.taskCount)).Gap(8).PaddingXY(10, 4)
	return primitives.VBox(header, primitives.Expanded(table)).
		CrossAlign(primitives.CrossAxisStretch).Background(a.st.cs.Surface)
}
