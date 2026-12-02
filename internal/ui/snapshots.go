package ui

import (
	"context"
	"fmt"
	"time"

	"github.com/gogpu/ui/core/datatable"
	"github.com/gogpu/ui/core/textfield"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// visibleSnaps returns the cached snapshots if they belong to the selected VM.
// Caller holds a.mu (read).
func (a *App) visibleSnaps() []model.Snapshot {
	id, ok := parseVMNode(a.selected)
	if !ok || id != a.snapsVM {
		return nil
	}
	return a.snaps
}

// newSnapshotsTab lists qcow2 snapshots with Take / Rollback / Delete controls.
func (a *App) newSnapshotsTab() widget.Widget {
	s, sg := a.st, a.sig
	cols := []datatable.Column{
		{Key: "name", Title: "Name", MinWidth: 200},
		{Key: "created", Title: "Date", Width: 180},
		{Key: "size", Title: "Size", Width: 110},
	}
	rows := func() int {
		a.mu.RLock()
		defer a.mu.RUnlock()
		return len(a.visibleSnaps())
	}
	cell := func(row int, col string) string {
		a.mu.RLock()
		defer a.mu.RUnlock()
		snaps := a.visibleSnaps()
		if row < 0 || row >= len(snaps) {
			return ""
		}
		switch col {
		case "name":
			return snaps[row].Name
		case "created":
			return snaps[row].CreatedAt.Format("2006-01-02 15:04:05")
		}
		return fmtBytes(snaps[row].SizeBytes)
	}
	table := a.newTable(cols, -1, nil, rows, cell,
		datatable.SelectedRowSignal(sg.snapSel),
		datatable.OnRowSelect(func(int) { sg.offSnap.Set(false) }),
	)
	bar := primitives.HBox(
		s.primaryBtn("Take Snapshot", a.takeSnapshot),
		s.btn("Rollback", a.rollbackSnapshot, buttonDisabled(sg.offSnap)),
		s.btn("Delete", a.deleteSnapshot, buttonDisabled(sg.offSnap)),
		s.btn("Refresh", func() {
			if id, ok := a.selectedVMID(); ok {
				go a.loadSnapshots(id)
			}
		}),
		s.bound(sg.snapMsg),
	).Gap(8).PaddingXY(8, 6).CrossAlign(primitives.CrossAxisCenter)
	return primitives.VBox(bar, primitives.Expanded(table)).CrossAlign(primitives.CrossAxisStretch)
}

// loadSnapshots fetches the snapshot list of a VM off the UI thread.
func (a *App) loadSnapshots(id int) {
	sg := a.sig
	sg.snapMsg.Set(loadingText)
	ctx, cancel := context.WithTimeout(a.ctx, a.actionTimeout)
	defer cancel()
	snaps, err := a.svc.ListSnapshots(ctx, id)
	a.applySnapshots(id, snaps, err)
}

// applySnapshots stores a snapshot list and updates the status message.
func (a *App) applySnapshots(id int, snaps []model.Snapshot, err error) {
	sg := a.sig
	a.mu.Lock()
	a.snaps, a.snapsVM = snaps, id
	a.mu.Unlock()
	sg.snapSel.Set(-1)
	sg.offSnap.Set(true)
	switch {
	case err != nil:
		a.log.Error("list snapshots failed", "vm", id, "err", err)
		a.mu.Lock()
		a.snaps = nil
		a.mu.Unlock()
		sg.snapMsg.Set("Failed to list snapshots: " + err.Error())
	case len(snaps) == 0:
		sg.snapMsg.Set("No snapshots yet.")
	default:
		sg.snapMsg.Set(fmt.Sprintf("%d snapshot(s)", len(snaps)))
	}
	a.post(func(widget.Context) {
		for _, t := range a.tables {
			t.SetNeedsRedraw(true)
		}
	})
}

// selectedSnapshot returns the highlighted snapshot of the selected VM.
func (a *App) selectedSnapshot() (model.VM, model.Snapshot, bool) {
	vm, _, ok := a.selectedVM()
	if !ok {
		return model.VM{}, model.Snapshot{}, false
	}
	idx := a.sig.snapSel.Get()
	a.mu.RLock()
	defer a.mu.RUnlock()
	snaps := a.visibleSnaps()
	if idx < 0 || idx >= len(snaps) {
		return vm, model.Snapshot{}, false
	}
	return vm, snaps[idx], true
}

// snapshotOp runs a snapshot service call, then reloads the list.
func (a *App) snapshotOp(label string, vmID int, op func(ctx context.Context) error) {
	a.run(label, func(ctx context.Context) error {
		err := op(ctx)
		a.loadSnapshots(vmID)
		return err
	})
}

func (a *App) takeSnapshot() {
	vm, _, ok := a.selectedVM()
	if !ok {
		return
	}
	name := state.NewSignal("snap-" + time.Now().Format("20060102-1504"))
	body := a.field("Snapshot name", textfield.New(textfield.ValueSignal(name)))
	a.formDialog("Take Snapshot of "+vmLabel(vm), body, "Take Snapshot", 460,
		func() string { return validateName(name.Get()) },
		func() {
			n := name.Get()
			a.snapshotOp(fmt.Sprintf("Snapshot VM %d", vm.ID), vm.ID, func(ctx context.Context) error {
				return a.svc.CreateSnapshot(ctx, vm.ID, n)
			})
		})
}

func (a *App) rollbackSnapshot() {
	vm, sn, ok := a.selectedSnapshot()
	if !ok {
		return
	}
	a.confirm("Rollback", fmt.Sprintf("Roll VM %s back to snapshot %q? Changes made since then are lost.", vmLabel(vm), sn.Name), "Rollback", func() {
		a.snapshotOp(fmt.Sprintf("Rollback VM %d", vm.ID), vm.ID, func(ctx context.Context) error {
			return a.svc.RestoreSnapshot(ctx, vm.ID, sn.Name)
		})
	})
}

func (a *App) deleteSnapshot() {
	vm, sn, ok := a.selectedSnapshot()
	if !ok {
		return
	}
	a.confirm("Delete Snapshot", fmt.Sprintf("Delete snapshot %q of VM %s?", sn.Name, vmLabel(vm)), "Delete", func() {
		a.snapshotOp(fmt.Sprintf("Delete snapshot of VM %d", vm.ID), vm.ID, func(ctx context.Context) error {
			return a.svc.DeleteSnapshot(ctx, vm.ID, sn.Name)
		})
	})
}
