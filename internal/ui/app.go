// Package ui is the desktop front-end of VirtualOS (Proxmox VE style) built on
// github.com/gogpu/ui. It depends only on model.Service.
package ui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gogpu/gogpu"
	"github.com/gogpu/ui/app"
	"github.com/gogpu/ui/desktop"
	"github.com/gogpu/ui/event"
	"github.com/gogpu/ui/geometry"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// Defaults used when Config leaves a field zero.
const (
	defaultInterval      = 2 * time.Second
	// Safety net only: it must exceed the service timeouts (SlowTimeout 10m, InstallTimeout 30m),
	// otherwise it kills long qemu-img jobs such as compact first (Windows reports that as "exit status 1").
	defaultActionTimeout = 35 * time.Minute
	defaultWidth         = 1280
	defaultHeight        = 800
	taskLimit            = 100
)

// Tree node identifiers; VM nodes are "vm:<id>".
const (
	nodeDatacenter = "dc"
	nodeHost       = "node"
	nodeVMPrefix   = "vm:"
)

// Indices of the right-hand view switcher.
const (
	viewDatacenter = iota
	viewHost
	viewVM
)

// Config configures an App.
type Config struct {
	Service       model.Service
	Logger        *slog.Logger
	Redraw        func()        // wakes the render loop after off-thread state changes; nil in headless use
	Interval      time.Duration // data refresh period (default 2s)
	ActionTimeout time.Duration // per-action timeout (default 35m)
	Title         string
	Width, Height int
	FilePicker    FilePicker              // native file dialog; nil = ZenityPicker (tests inject a fake)
	OpenFolder    func(path string) error // reveal a folder in the OS file manager; nil = default
}

// App is the UI controller: it owns cached service data, signals and widgets.
type App struct {
	svc           model.Service
	log           *slog.Logger
	redraw        func()
	interval      time.Duration
	actionTimeout time.Duration
	cfg           Config
	st            *styles

	ctx    context.Context
	cancel context.CancelFunc

	// Cached service data. Guarded by mu; read by widgets on the UI thread.
	mu         sync.RWMutex
	vms        []model.VM
	statuses   map[int]model.Status
	host       model.HostInfo
	hostOK     bool
	tasks      []model.Task
	snaps      []model.Snapshot
	snapsVM    int
	qemuOK     bool
	qemuVer    string
	qemuInfo   model.QEMUInfo
	appPaths   model.AppPaths
	selected   string
	vmSortKey  string
	vmSortAsc  bool
	lastErrMsg string
	rows       []vmRow // sorted VM table cache
	disks      []diskRow
	nics       []nicRow
	fwds       []fwdRow
	hwRows     []kvRow // Hardware tab of the selected VM
	optRows    []kvRow // Options tab of the selected VM

	// pendingSelect is a freshly created VM to select once it shows up in the tree.
	pendingSelect int

	refreshing atomic.Bool
	installing atomic.Bool
	picking    atomic.Bool
	busy       atomic.Int32

	// UI-thread work queue; drained from the frame callback.
	qmu     sync.Mutex
	pending []func(widget.Context)
	uiCtx   widget.Context

	sig     *signals
	charts  []hostChart
	tables  []interface{ SetNeedsRedraw(bool) }
	views   *switcher
	banner  *switcher
	sidebar *sidebar
	console *consoleCtl // VNC session of the Console tab
}

// New builds the widget tree and caches; call Root to obtain it and Start to begin refreshing.
func New(cfg Config) *App {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.FilePicker == nil {
		cfg.FilePicker = ZenityPicker
	}
	if cfg.OpenFolder == nil {
		cfg.OpenFolder = openFolder
	}
	a := &App{
		svc: cfg.Service, log: cfg.Logger.With("module", "ui"), redraw: cfg.Redraw, cfg: cfg,
		interval: orDefault(cfg.Interval, defaultInterval), actionTimeout: orDefault(cfg.ActionTimeout, defaultActionTimeout),
		st: newStyles(), statuses: map[int]model.Status{}, selected: nodeDatacenter, vmSortKey: "id", vmSortAsc: true,
	}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	a.sig = newSignals()
	return a
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// Run opens the window and blocks until it is closed.
func Run(cfg Config) error {
	a := New(cfg)
	w, h := cfg.Width, cfg.Height
	if w <= 0 || h <= 0 {
		w, h = defaultWidth, defaultHeight
	}
	title := cfg.Title
	if title == "" {
		title = "VirtualOS"
	}
	g := gogpu.NewApp(gogpu.DefaultConfig().WithTitle(title).WithSize(w, h).WithMinSize(960, 600))
	a.redraw = g.RequestRedraw

	uiApp := app.New(
		app.WithWindowProvider(g), app.WithPlatformProvider(g),
		app.WithEventSource(g.EventSource()), app.WithTheme(a.st.theme()),
	)
	uiApp.SetFrameCallback(func(app.FrameStats) { a.Drain() })
	uiApp.SetRoot(a.Root())

	a.Start(context.Background())
	defer a.Stop()
	a.log.Info("window opening", "width", w, "height", h)
	if err := desktop.Run(g, uiApp); err != nil {
		return fmt.Errorf("run window: %w", err)
	}
	a.log.Info("window closed")
	return nil
}

// Root builds the full widget tree.
func (a *App) Root() widget.Widget {
	toolbar := a.buildToolbar()
	a.banner = newSwitcher(primitives.Box(), a.qemuBanner(), a.errorBanner())
	left := a.buildSidebar()
	a.views = newSwitcher(a.newHostTabs("Datacenter"), a.newHostTabs("Node"), a.newVMView())

	// Not splitview: its drag recognizer claims every press inside it, so a tab
	// click plus slight movement rewrote the ratio and blew the Tasks panel up.
	cols := newDock(a.views, left, false, a.st.cs.Border, func(total float32) float32 {
		return clampDock(sidebarWidth, minSidebarWidth, total-minContentWidth)
	})
	rows := newDock(cols, a.buildTasks(), true, a.st.cs.Border, func(total float32) float32 {
		return clampDock(tasksHeight, minTasksHeight, total*maxTasksShare)
	})
	probe := &ctxProbe{onMount: a.setUICtx}
	probe.SetVisible(true)
	return primitives.VBox(toolbar, a.banner, primitives.Expanded(rows), probe).
		CrossAlign(primitives.CrossAxisStretch).Background(a.st.cs.Background)
}

// Start begins the periodic refresh loop; Stop ends it.
func (a *App) Start(ctx context.Context) {
	go func() {
		a.log.Info("refresh loop started", "interval", a.interval)
		a.refresh()
		t := time.NewTicker(a.interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				a.refresh()
			case <-ctx.Done():
				return
			case <-a.ctx.Done():
				a.log.Info("refresh loop stopped")
				return
			}
		}
	}()
}

// Stop cancels the refresh loop and any in-flight actions.
func (a *App) Stop() { a.cancel() }

func (a *App) wake() {
	if a.redraw != nil {
		a.redraw()
	}
}

// --- UI-thread queue ---------------------------------------------------------

func (a *App) setUICtx(ctx widget.Context) {
	a.qmu.Lock()
	a.uiCtx = ctx
	a.qmu.Unlock()
}

// post schedules fn on the UI thread (next frame). Dialog, overlay and widget
// mutations must go through it because the toolkit is single-threaded.
func (a *App) post(fn func(widget.Context)) {
	a.qmu.Lock()
	a.pending = append(a.pending, fn)
	a.qmu.Unlock()
	a.wake()
}

// Drain runs queued UI work. Called from the frame callback; exported so headless
// tests can pump the queue.
func (a *App) Drain() {
	a.qmu.Lock()
	ctx, fns := a.uiCtx, a.pending
	if ctx == nil || len(fns) == 0 {
		a.qmu.Unlock()
		return
	}
	a.pending = nil
	a.qmu.Unlock()
	for _, fn := range fns {
		fn(ctx)
	}
	ctx.Invalidate()
}

// --- Actions and errors -------------------------------------------------------

// run executes a service call off the UI thread: logs it, tracks activity,
// reports failure in a dialog and refreshes the cached data afterwards.
func (a *App) run(action string, fn func(ctx context.Context) error) {
	go func() {
		log := a.log.With("action", action)
		a.setBusy(1, action)
		log.Info("action started")
		ctx, cancel := context.WithTimeout(a.ctx, a.actionTimeout)
		err := fn(ctx)
		cancel()
		if err != nil {
			log.Error("action failed", "err", err)
			a.showError(action, err)
		} else {
			log.Info("action finished")
		}
		a.setBusy(-1, "")
		a.refresh()
	}()
}

func (a *App) setBusy(delta int32, action string) {
	n := a.busy.Add(delta)
	switch {
	case n <= 0:
		a.sig.activity.Set(blank)
	case action != "":
		a.sig.activity.Set("Working: " + action + "...")
	}
}

// showError displays a service error in a modal dialog (never swallowed).
func (a *App) showError(action string, err error) {
	var closeFn func()
	ok := a.st.primaryBtn("OK", func() { closeFn() })
	body := primitives.VBox(append(a.textLines(err.Error(), 70), primitives.HBox(spacer(), ok))...).
		Gap(4).CrossAlign(primitives.CrossAxisStretch)
	closeFn = a.modal(action+" failed", body, 500)
}

// textLines splits s into wrapped Text widgets (the toolkit's Text does not wrap).
func (a *App) textLines(s string, width int) []widget.Widget {
	var out []widget.Widget
	for _, l := range wrapText(s, width) {
		out = append(out, a.st.text(l))
	}
	return out
}

// confirm asks before a destructive action; onOK runs on the UI thread after OK.
func (a *App) confirm(title, msg, okLabel string, onOK func()) {
	var closeFn func()
	cancel := a.st.btn("Cancel", func() { closeFn() })
	ok := a.st.primaryBtn(okLabel, func() {
		closeFn()
		onOK()
	})
	body := primitives.VBox(append(a.textLines(msg, 64), primitives.HBox(spacer(), cancel, ok).Gap(8))...).
		Gap(6).CrossAlign(primitives.CrossAxisStretch)
	closeFn = a.modal(title, body, 440)
}

// modal shows content in an overlay panel and returns a function that closes it.
// core/dialog cannot host interactive content (no layout or events for its
// content), so forms use modalWidget instead.
func (a *App) modal(title string, content widget.Widget, maxW float32) (closeFn func()) {
	m := newModal(a.st, title, content, maxW)
	a.post(m.open)
	return func() { a.post(m.close) }
}

// formDialog shows body with Cancel/OK; OK validates first and keeps the dialog open on error.
func (a *App) formDialog(title string, body widget.Widget, okLabel string, width float32, validate func() string, onOK func()) {
	errSig := state.NewSignal(blank)
	var closeFn func()
	ok := a.st.primaryBtn(okLabel, func() {
		if validate != nil {
			if msg := validate(); msg != "" {
				errSig.Set(msg)
				return
			}
		}
		closeFn()
		onOK()
	})
	cancel := a.st.btn("Cancel", func() { closeFn() })
	errTxt := primitives.Text("").ContentSignal(errSig).FontSize(fontSmall).Color(a.st.cs.Error)
	content := primitives.VBox(body, errTxt, primitives.HBox(spacer(), cancel, ok).Gap(8)).
		Gap(10).CrossAlign(primitives.CrossAxisStretch)
	closeFn = a.modal(title, content, width)
}

// --- Cached data accessors ----------------------------------------------------

func vmNodeID(id int) string { return nodeVMPrefix + strconv.Itoa(id) }

// parseVMNode extracts the VM id from a "vm:<id>" tree node id.
func parseVMNode(node string) (int, bool) {
	rest, ok := strings.CutPrefix(node, nodeVMPrefix)
	if !ok {
		return 0, false
	}
	id, err := strconv.Atoi(rest)
	return id, err == nil
}

// selectedVMID returns the id of the selected VM, if a VM node is selected.
func (a *App) selectedVMID() (int, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return parseVMNode(a.selected)
}

// vmSnapshot returns a copy of the VM and its status.
func (a *App) vmSnapshot(id int) (model.VM, model.Status, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	for _, vm := range a.vms {
		if vm.ID == id {
			return vm, a.statuses[id], true
		}
	}
	return model.VM{}, model.Status{}, false
}

// selectedVM returns the selected VM with its status.
func (a *App) selectedVM() (model.VM, model.Status, bool) {
	id, ok := a.selectedVMID()
	if !ok {
		return model.VM{}, model.Status{}, false
	}
	return a.vmSnapshot(id)
}

func (a *App) vmsCopy() []model.VM {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return append([]model.VM(nil), a.vms...)
}

// --- Refresh ------------------------------------------------------------------

// refresh pulls fresh data from the service; overlapping calls are coalesced.
func (a *App) refresh() {
	if !a.refreshing.CompareAndSwap(false, true) {
		return
	}
	defer a.refreshing.Store(false)

	vms, vmErr := a.svc.ListVMs()
	host, hostErr := a.svc.Host()
	tasks := a.svc.Tasks(taskLimit)
	qemuOK := a.svc.QEMUInstalled()
	statuses := make(map[int]model.Status, len(vms))
	for _, vm := range vms {
		statuses[vm.ID] = a.svc.VMStatus(vm.ID)
	}
	var ver string
	if qemuOK {
		v, err := a.svc.QEMUVersion(a.ctx)
		if err != nil {
			a.log.Warn("qemu version failed", "err", err)
		}
		ver = v
	}
	errMsg := joinErrors(vmErr, hostErr)
	a.applySettings(a.svc.QEMUInfo(), a.svc.AppPaths(), ver)

	a.mu.Lock()
	if vmErr == nil {
		a.vms, a.statuses = vms, statuses
	}
	if hostErr == nil {
		a.host, a.hostOK = host, true
	}
	a.tasks, a.qemuOK, a.qemuVer = tasks, qemuOK, ver
	a.rebuildVMRows()
	a.disks = collectDisks(a.vms)
	a.nics, a.fwds = collectNet(a.vms)
	alloc := allocText(a.disks)
	changed := errMsg != a.lastErrMsg
	a.lastErrMsg = errMsg
	a.mu.Unlock()

	a.sig.alloc.Set(alloc)
	a.sig.taskCount.Set(fmt.Sprintf("(%d)", len(tasks)))
	if changed && errMsg != "" {
		a.log.Warn("refresh failed", "err", errMsg)
	}
	a.applyData(errMsg)
}

func joinErrors(errs ...error) string {
	e := errors.Join(errs...)
	if e == nil {
		return ""
	}
	return strings.ReplaceAll(e.Error(), "\n", "; ")
}

// applyData pushes cached data into signals/charts and schedules UI-thread updates.
func (a *App) applyData(errMsg string) {
	a.mu.RLock()
	host, hostOK, qemuOK, ver := a.host, a.hostOK, a.qemuOK, a.qemuVer
	a.mu.RUnlock()
	if hostOK {
		a.applyHost(host, ver)
	}
	a.sig.refreshErr.Set(orBlank(errMsg))
	a.applySelection()
	a.post(func(ctx widget.Context) {
		a.syncTree(ctx)
		a.syncBanner(qemuOK, errMsg)
		for _, t := range a.tables {
			t.SetNeedsRedraw(true)
		}
	})
}

// syncBanner picks none / "install QEMU" / "refresh error" for the banner switcher.
func (a *App) syncBanner(qemuOK bool, errMsg string) {
	switch {
	case !qemuOK:
		a.banner.Select(1)
	case errMsg != "":
		a.banner.Select(2)
	default:
		a.banner.Select(0)
	}
}

// errorBanner is shown when listing VMs or sampling the host fails.
func (a *App) errorBanner() widget.Widget {
	t := primitives.Text("").ContentSignal(a.sig.refreshErr).FontSize(fontBody).Color(a.st.cs.OnPrimary)
	return primitives.HBox(a.st.text("Service error:"), t).Gap(8).PaddingXY(12, 6).Background(a.st.cs.ErrorBackground)
}

// --- Selection ----------------------------------------------------------------

// selectNode switches the right-hand view for the selected tree node (UI thread).
func (a *App) selectNode(id string) {
	a.mu.Lock()
	a.selected = id
	a.mu.Unlock()
	switch _, isVM := parseVMNode(id); {
	case id == nodeDatacenter:
		a.views.Select(viewDatacenter)
	case id == nodeHost:
		a.views.Select(viewHost)
	case isVM:
		a.views.Select(viewVM)
	}
	a.applySelection()
	if vmID, ok := parseVMNode(id); ok {
		go a.loadSnapshots(vmID)
	}
	a.wake()
}

// chooseVM selects a VM from outside the tree (e.g. clicking a row in the VM table).
func (a *App) chooseVM(id int) {
	a.sidebar.selection.Set(vmNodeID(id))
	a.selectNode(vmNodeID(id))
}

// --- Layout helpers -----------------------------------------------------------

// switcher shows exactly one of its children and lays out only that one.
// BoxWidget fixes its children at construction, so dynamic views need this.
type switcher struct {
	widget.WidgetBase
	kids   []widget.Widget
	mu     sync.Mutex
	active int
}

func newSwitcher(kids ...widget.Widget) *switcher {
	s := &switcher{kids: kids}
	s.SetVisible(true)
	s.SetEnabled(true)
	for i, k := range kids {
		if ps, ok := k.(interface{ SetParent(widget.Widget) }); ok {
			ps.SetParent(s)
		}
		if vs, ok := k.(interface{ SetVisible(bool) }); ok {
			vs.SetVisible(i == 0)
		}
	}
	return s
}

// Select makes child i the visible one (UI thread).
func (s *switcher) Select(i int) {
	s.mu.Lock()
	if i < 0 || i >= len(s.kids) || i == s.active {
		s.mu.Unlock()
		return
	}
	s.active = i
	s.mu.Unlock()
	for j, k := range s.kids {
		if vs, ok := k.(interface{ SetVisible(bool) }); ok {
			vs.SetVisible(j == i)
		}
	}
	s.MarkNeedsLayout()
	s.SetNeedsRedraw(true)
}

func (s *switcher) current() widget.Widget {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.kids) == 0 {
		return nil
	}
	return s.kids[s.active]
}

// Layout sizes the active child and adopts its size.
func (s *switcher) Layout(ctx widget.Context, c geometry.Constraints) geometry.Size {
	child := s.current()
	if child == nil {
		return c.Constrain(geometry.Size{})
	}
	size := widget.LayoutChild(child, ctx, c)
	if bs, ok := child.(interface{ SetBounds(geometry.Rect) }); ok {
		bs.SetBounds(geometry.FromPointSize(geometry.Point{}, size))
	}
	s.SetBounds(geometry.FromPointSize(s.Position(), size))
	return size
}

// Draw paints the active child translated to this widget's origin.
func (s *switcher) Draw(ctx widget.Context, canvas widget.Canvas) {
	child := s.current()
	if child == nil || !s.IsVisible() {
		return
	}
	canvas.PushTransform(s.Bounds().Min)
	widget.StampScreenOrigin(child, canvas)
	widget.DrawChild(child, ctx, canvas)
	canvas.PopTransform()
}

// Event forwards input to the active child in local coordinates.
func (s *switcher) Event(ctx widget.Context, ev event.Event) bool {
	child := s.current()
	if child == nil || !s.IsVisible() || !s.IsEnabled() {
		return false
	}
	switch e := ev.(type) {
	case *event.MouseEvent:
		local := *e
		local.Position = e.Position.Sub(s.Bounds().Min)
		return child.Event(ctx, &local)
	case *event.WheelEvent:
		local := *e
		local.Position = e.Position.Sub(s.Bounds().Min)
		return child.Event(ctx, &local)
	}
	return child.Event(ctx, ev)
}

// Children lists every view so each one is mounted (signal bindings active).
func (s *switcher) Children() []widget.Widget { return s.kids }

// dockWidget lays out main (fills the rest) and side (fixed size from sizeFn,
// placed at the bottom when vertical, else on the left) with a 1px divider.
// Unlike splitview it has no drag handling, so the side size can only come from sizeFn.
type dockWidget struct {
	widget.WidgetBase
	main, side widget.Widget
	vertical   bool
	line       widget.Color
	sizeFn     func(total float32) float32
}

const dockDivider float32 = 1

func newDock(main, side widget.Widget, vertical bool, line widget.Color, sizeFn func(float32) float32) *dockWidget {
	d := &dockWidget{main: main, side: side, vertical: vertical, line: line, sizeFn: sizeFn}
	d.SetVisible(true)
	d.SetEnabled(true)
	for _, k := range []widget.Widget{main, side} {
		if ps, ok := k.(interface{ SetParent(widget.Widget) }); ok {
			ps.SetParent(d)
		}
	}
	return d
}

// clampDock keeps v within [lo, hi]; lo wins when the window is too small for both.
func clampDock(v, lo, hi float32) float32 {
	return max(lo, min(v, hi))
}

// Layout gives the side widget a bounded size and the main widget everything else,
// so tab content can never push the side panel bigger.
func (d *dockWidget) Layout(ctx widget.Context, c geometry.Constraints) geometry.Size {
	size := c.Biggest()
	total := size.Width
	if d.vertical {
		total = size.Height
	}
	side := d.sizeFn(total)
	mainSize := max(total-side-dockDivider, 0)
	var mainRect, sideRect geometry.Rect
	if d.vertical {
		mainRect = geometry.NewRect(0, 0, size.Width, mainSize)
		sideRect = geometry.NewRect(0, mainSize+dockDivider, size.Width, side)
	} else {
		sideRect = geometry.NewRect(0, 0, side, size.Height)
		mainRect = geometry.NewRect(side+dockDivider, 0, mainSize, size.Height)
	}
	for _, p := range []struct {
		w widget.Widget
		r geometry.Rect
	}{{d.main, mainRect}, {d.side, sideRect}} {
		widget.LayoutChild(p.w, ctx, geometry.Tight(p.r.Size()))
		if bs, ok := p.w.(interface{ SetBounds(geometry.Rect) }); ok {
			bs.SetBounds(p.r)
		}
	}
	return size
}

// Draw paints both children in local coordinates plus the divider line.
func (d *dockWidget) Draw(ctx widget.Context, canvas widget.Canvas) {
	b := d.Bounds()
	if b.IsEmpty() {
		return
	}
	canvas.PushTransform(b.Min)
	for _, k := range []widget.Widget{d.main, d.side} {
		widget.StampScreenOrigin(k, canvas)
		widget.DrawChild(k, ctx, canvas)
	}
	if d.vertical {
		canvas.DrawRect(geometry.NewRect(0, childBounds(d.main).Max.Y, b.Width(), dockDivider), d.line)
	} else {
		canvas.DrawRect(geometry.NewRect(childBounds(d.side).Max.X, 0, dockDivider, b.Height()), d.line)
	}
	canvas.PopTransform()
}

// Event routes pointer events to the child under the cursor (local coordinates)
// and broadcasts everything else.
func (d *dockWidget) Event(ctx widget.Context, ev event.Event) bool {
	var pos *geometry.Point
	switch e := ev.(type) {
	case *event.MouseEvent:
		local := *e
		local.Position = e.Position.Sub(d.Bounds().Min)
		pos, ev = &local.Position, &local
	case *event.WheelEvent:
		local := *e
		local.Position = e.Position.Sub(d.Bounds().Min)
		pos, ev = &local.Position, &local
	}
	for _, k := range []widget.Widget{d.side, d.main} {
		if pos != nil && !childBounds(k).Contains(*pos) {
			continue
		}
		if k.Event(ctx, ev) {
			return true
		}
	}
	return false
}

// childBounds reads the bounds a child was given in Layout (zero if it has none).
func childBounds(w widget.Widget) geometry.Rect {
	if bg, ok := w.(interface{ Bounds() geometry.Rect }); ok {
		return bg.Bounds()
	}
	return geometry.Rect{}
}

func (d *dockWidget) Children() []widget.Widget { return []widget.Widget{d.main, d.side} }

// ctxProbe is a zero-size widget that captures the window context when mounted,
// which dialogs need in order to open as overlays from queued work.
type ctxProbe struct {
	widget.WidgetBase
	onMount func(widget.Context)
}

func (p *ctxProbe) Mount(ctx widget.Context) { p.onMount(ctx) }
func (p *ctxProbe) Unmount()                 {}
func (p *ctxProbe) Layout(_ widget.Context, c geometry.Constraints) geometry.Size {
	return c.Constrain(geometry.Size{})
}
func (p *ctxProbe) Draw(widget.Context, widget.Canvas)     {}
func (p *ctxProbe) Event(widget.Context, event.Event) bool { return false }
func (p *ctxProbe) Children() []widget.Widget              { return nil }

// modalWidget is a centred panel over a dimmed backdrop, pushed as an overlay.
// It lays out and forwards events to arbitrary content (text fields, dropdowns).
type modalWidget struct {
	widget.WidgetBase
	panel  *primitives.BoxWidget
	maxW   float32
	opened bool
}

const (
	modalScrimAlpha  = 0.5
	modalWindowRatio = 0.92 // the panel never exceeds this share of the window
)

func newModal(st *styles, title string, content widget.Widget, maxW float32) *modalWidget {
	panel := primitives.VBox(st.title(title), content).Gap(12).Padding(16).
		CrossAlign(primitives.CrossAxisStretch).Background(st.cs.Surface).Rounded(6).
		BorderStyle(1, st.cs.BorderStrong)
	m := &modalWidget{panel: panel, maxW: maxW}
	m.SetVisible(true)
	m.SetEnabled(true)
	m.AddChild(panel)
	panel.SetParent(m)
	return m
}

// open pushes the modal on the overlay stack (UI thread).
func (m *modalWidget) open(ctx widget.Context) {
	om := ctx.OverlayManager()
	if om == nil || m.opened {
		return
	}
	m.opened = true
	om.PushOverlay(m, func() { m.close(ctx) })
}

// close removes the modal (UI thread); safe to call repeatedly.
func (m *modalWidget) close(ctx widget.Context) {
	om := ctx.OverlayManager()
	if om == nil || !m.opened {
		return
	}
	m.opened = false
	om.RemoveOverlay(m)
}

// place sizes the panel and centres it in the window.
func (m *modalWidget) place(ctx widget.Context) {
	win := ctx.WindowSize()
	m.SetBounds(geometry.NewRect(0, 0, win.Width, win.Height))
	w := min(m.maxW, win.Width*modalWindowRatio)
	m.panel.Width(w)
	size := m.panel.Layout(ctx, geometry.Loose(geometry.Sz(w, win.Height*modalWindowRatio)))
	m.panel.SetBounds(geometry.NewRect((win.Width-size.Width)/2, (win.Height-size.Height)/2, size.Width, size.Height))
}

func (m *modalWidget) Layout(ctx widget.Context, c geometry.Constraints) geometry.Size {
	m.place(ctx)
	return c.Constrain(ctx.WindowSize())
}

func (m *modalWidget) Draw(ctx widget.Context, canvas widget.Canvas) {
	m.place(ctx)
	canvas.DrawRect(m.Bounds(), widget.RGBA(0, 0, 0, modalScrimAlpha))
	widget.StampScreenOrigin(m.panel, canvas)
	m.panel.Draw(ctx, canvas)
}

// Event gives the content first chance; Escape or a click outside closes. Always consumes (modal).
func (m *modalWidget) Event(ctx widget.Context, e event.Event) bool {
	if m.panel.Event(ctx, e) {
		return true
	}
	switch ev := e.(type) {
	case *event.KeyEvent:
		if ev.KeyType == event.KeyPress && ev.Key == event.KeyEscape {
			m.close(ctx)
		}
	case *event.MouseEvent:
		if ev.MouseType == event.MousePress && !m.panel.Bounds().Contains(ev.Position) {
			m.close(ctx)
		}
	}
	return true
}

// Modal reports that the overlay blocks the UI below it.
func (m *modalWidget) Modal() bool { return true }

// Dismiss is called by the overlay stack (e.g. Escape handled upstream).
func (m *modalWidget) Dismiss() { m.opened = false }
