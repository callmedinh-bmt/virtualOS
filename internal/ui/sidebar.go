package ui

import (
	"fmt"
	"strings"

	"github.com/gogpu/ui/core/button"
	"github.com/gogpu/ui/core/treeview"
	"github.com/gogpu/ui/geometry"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/theme/devtools"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// nodeData is the payload of a tree node: the VM state drives the status dot.
type nodeData struct {
	vm    bool
	state model.State
}

// sidebar holds the "Datacenter > node > VM" tree and what is needed to refresh it.
type sidebar struct {
	tree      *treeview.Widget
	root      state.Signal[*treeview.TreeNode]
	selection state.Signal[string]
	expanded  map[string]bool // remembered across rebuilds; UI thread only
	lastSig   string
}

// treePainter decorates the DevTools tree painter with a coloured status dot,
// the Proxmox convention: green running, yellow paused, grey stopped.
type treePainter struct {
	devtools.TreeViewPainter
	st  *styles
	cur *treeview.TreeNode // row whose label is painted next (rows paint in order)
}

func (p *treePainter) PaintRowBackground(c widget.Canvas, s treeview.RowPaintState) {
	p.cur = s.Node
	p.TreeViewPainter.PaintRowBackground(c, s)
}

func (p *treePainter) PaintLabel(c widget.Canvas, s treeview.LabelState) {
	const radius float32 = 4
	col := p.st.cs.OnSurfaceSecondary
	if p.cur != nil {
		if d, ok := p.cur.Data.(nodeData); ok {
			col = p.st.stateColor(d.state)
			if !d.vm {
				col = p.st.cs.Success // the host node itself is reachable
			}
		}
	}
	cy := s.Bounds.Min.Y + s.Bounds.Height()/2
	c.DrawCircle(geometry.Pt(s.Bounds.Min.X+radius, cy), radius, col)
	s.Bounds.Min.X += 2*radius + 6
	p.TreeViewPainter.PaintLabel(c, s)
}

// buildSidebar creates the left panel with the resource tree.
func (a *App) buildSidebar() widget.Widget {
	sb := &sidebar{
		root:      state.NewSignal[*treeview.TreeNode](nil),
		selection: state.NewSignal(nodeDatacenter),
		expanded:  map[string]bool{nodeDatacenter: true, nodeHost: true},
	}
	a.sidebar = sb
	sb.root.Set(a.buildTreeRoot(sb, "node", nil, nil))
	painter := &treePainter{TreeViewPainter: devtools.TreeViewPainter{Theme: a.st.dt}, st: a.st}
	sb.tree = treeview.New(
		treeview.RootSignal(sb.root),
		treeview.SelectedNodeSignal(sb.selection),
		treeview.ItemHeight(24), treeview.IndentWidth(16), treeview.ShowLines(false),
		treeview.SelectionModeOpt(treeview.SelectionSingle),
		treeview.PainterOpt(painter),
		treeview.OnSelect(func(n *treeview.TreeNode) {
			if n != nil {
				a.selectNode(n.ID)
			}
		}),
		treeview.OnToggle(func(n *treeview.TreeNode, open bool) { sb.expanded[n.ID] = open }),
	)
	header := primitives.Box(a.st.muted("RESOURCE TREE")).PaddingXY(10, 6)
	return primitives.VBox(header, primitives.Expanded(sb.tree)).
		CrossAlign(primitives.CrossAxisStretch).Background(a.st.cs.Surface)
}

// buildTreeRoot assembles Datacenter > host > VMs from cached data.
func (a *App) buildTreeRoot(sb *sidebar, hostname string, vms []model.VM, st map[int]model.Status) *treeview.TreeNode {
	var children []*treeview.TreeNode
	for _, vm := range vms {
		children = append(children, &treeview.TreeNode{
			ID: vmNodeID(vm.ID), Label: vmLabel(vm), Data: nodeData{vm: true, state: st[vm.ID].State},
		})
	}
	node := &treeview.TreeNode{
		ID: nodeHost, Label: hostname, Children: children, Expanded: sb.expanded[nodeHost],
		Data: nodeData{},
	}
	return &treeview.TreeNode{
		ID: nodeDatacenter, Label: "Datacenter", Children: []*treeview.TreeNode{node},
		Expanded: sb.expanded[nodeDatacenter],
	}
}

// syncTree rebuilds the tree only when names or states changed (UI thread).
func (a *App) syncTree(ctx widget.Context) {
	sb := a.sidebar
	a.mu.RLock()
	vms := append([]model.VM(nil), a.vms...)
	statuses := make(map[int]model.Status, len(a.statuses))
	for k, v := range a.statuses {
		statuses[k] = v
	}
	hostname := a.host.Hostname
	a.mu.RUnlock()
	if hostname == "" {
		hostname = "localhost"
	}

	var sig strings.Builder
	sig.WriteString(hostname)
	for _, vm := range vms {
		fmt.Fprintf(&sig, "|%d:%s:%s", vm.ID, vm.Name, statuses[vm.ID].State)
	}
	if sig.String() != sb.lastSig {
		sb.lastSig = sig.String()
		sb.root.Set(a.buildTreeRoot(sb, hostname, vms, statuses))
	}
	a.mu.Lock()
	pending := a.pendingSelect
	a.mu.Unlock()
	if _, _, found := a.vmSnapshot(pending); pending > 0 && found {
		a.mu.Lock()
		a.pendingSelect = 0
		a.mu.Unlock()
		sb.selection.Set(vmNodeID(pending))
		a.selectNode(vmNodeID(pending))
	}
	if id, ok := a.selectedVMID(); ok {
		if _, _, found := a.vmSnapshot(id); !found {
			a.log.Info("selected VM disappeared, selecting host", "vm", id)
			sb.selection.Set(nodeHost)
			a.selectNode(nodeHost)
		}
	}
	ctx.Invalidate()
}

// buildToolbar is the top bar: product name, Create VM and power controls.
func (a *App) buildToolbar() widget.Widget {
	s, sg := a.st, a.sig
	title := primitives.Text("VirtualOS").FontSize(17).Bold().Color(s.cs.HeaderForeground)
	sub := primitives.Text("Virtual Environment").FontSize(fontSmall).Color(s.cs.OnSurfaceSecondary)
	off := func(sig state.Signal[bool]) button.Option { return button.DisabledSignal(sig) }

	return primitives.HBox(
		primitives.VBox(title, sub).Gap(0),
		s.primaryBtn("Create VM", a.openCreateWizard),
		s.btn("Start", a.startSelected, off(sg.offStart)),
		s.btn("Shutdown", a.shutdownSelected, off(sg.offShutdown)),
		s.btn("Stop", a.stopSelected, off(sg.offStop)),
		s.btn("Reset", a.resetSelected, off(sg.offReset)),
		s.btn("", a.togglePause, off(sg.offPause), button.TextSignal(sg.pauseLabel)),
		s.btn("Clone", a.cloneSelected, off(sg.offClone)),
		s.btn("Delete", a.deleteSelected, off(sg.offDelete)),
		spacer(),
		primitives.Box(primitives.Text("").ContentSignal(sg.activity).FontSize(fontSmall).Color(s.cs.Warning)).Width(260),
		s.btn("Refresh", func() { go a.refresh() }),
	).Gap(8).PaddingXY(12, 8).Background(s.cs.HeaderBackground).CrossAlign(primitives.CrossAxisCenter)
}
