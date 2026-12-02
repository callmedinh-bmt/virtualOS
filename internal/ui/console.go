package ui

import (
	"context"
	"fmt"
	"image"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gogpu/ui/core/button"
	"github.com/gogpu/ui/event"
	"github.com/gogpu/ui/geometry"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
	"github.com/callmedinh-bmt/virtualOS/internal/vnc"
)

// consoleTabIndex is the position of the Console tab in newVMView.
const consoleTabIndex = 4

const (
	consoleRetryEvery = time.Second      // QEMU needs a moment before its VNC port accepts connections
	consoleRetryFor   = 15 * time.Second // give up after this long and show the error
	consoleInputQueue = 512              // pending input events per session
	consoleFontSize   = 14
	consoleLineHeight = 22
	consoleDefaultW   = 640
	consoleDefaultH   = 400
	consoleMaxReason  = 90
)

// --- VNC connection seam ------------------------------------------------------

// consoleConn is the part of *vnc.Client the console uses; tests inject a fake.
type consoleConn interface {
	Size() (w, h int)
	Snapshot() *image.RGBA
	Key(sym uint32, down bool) error
	Pointer(x, y int, buttons uint8) error
	Close() error
	Done() <-chan struct{}
	Err() error
}

// consoleDialer opens a VNC session; onUpdate fires after each framebuffer change.
type consoleDialer func(ctx context.Context, addr string, onUpdate func(), log *slog.Logger) (consoleConn, error)

// dialVNC is the production dialer. The session context also owns the socket's
// lifetime: cancelling it closes the connection.
func dialVNC(ctx context.Context, addr string, onUpdate func(), log *slog.Logger) (consoleConn, error) {
	cl, err := vnc.Dial(ctx, addr, vnc.Options{OnUpdate: onUpdate, Logger: log})
	if err != nil {
		return nil, err
	}
	return cl, nil
}

// --- Pure logic (unit-testable) -----------------------------------------------

// consolePlan says what the Console tab should do for the selected VM.
type consolePlan struct {
	connect bool   // open a VNC session
	notice  string // shown instead of a screen when not connecting
}

// planConsole decides between connecting, waiting for the VM, or explaining.
func planConsole(vm model.VM, st model.Status, ok bool) consolePlan {
	if !ok {
		return consolePlan{notice: "Select a VM to see its console."}
	}
	if vm.Display != "embedded" && vm.Display != "vnc" {
		_, hint := consoleInfo(vm)
		return consolePlan{notice: hint}
	}
	switch st.State {
	case model.StateRunning, model.StatePaused:
		return consolePlan{connect: true}
	case model.StateStarting:
		return consolePlan{notice: "VM is starting..."}
	case model.StateStopping:
		return consolePlan{notice: "VM is shutting down..."}
	}
	return consolePlan{notice: fmt.Sprintf("VM %s is not running.\nStart it to see its screen here.", vmLabel(vm))}
}

// fitRect returns where a srcW x srcH framebuffer is drawn inside a box of
// boxW x boxH (box-local coordinates): centred, aspect ratio kept, scaled to
// fill the box when fit is set, otherwise 1:1.
func fitRect(srcW, srcH int, boxW, boxH float32, fit bool) geometry.Rect {
	if srcW <= 0 || srcH <= 0 || boxW <= 0 || boxH <= 0 {
		return geometry.Rect{}
	}
	scale := float64(1)
	if fit {
		scale = math.Min(float64(boxW)/float64(srcW), float64(boxH)/float64(srcH))
	}
	w := math.Max(1, math.Round(float64(srcW)*scale))
	h := math.Max(1, math.Round(float64(srcH)*scale))
	x := math.Floor((float64(boxW) - w) / 2)
	y := math.Floor((float64(boxH) - h) / 2)
	return geometry.NewRect(float32(x), float32(y), float32(w), float32(h))
}

// framebufferPoint maps a widget-local point to framebuffer pixels, clamped to
// the framebuffer; inside reports whether the point was on the image (not letterbox).
func framebufferPoint(p geometry.Point, img geometry.Rect, srcW, srcH int) (x, y int, inside bool) {
	if srcW <= 0 || srcH <= 0 || img.Width() <= 0 || img.Height() <= 0 {
		return 0, 0, false
	}
	fx := float64(p.X-img.Min.X) / float64(img.Width()) * float64(srcW)
	fy := float64(p.Y-img.Min.Y) / float64(img.Height()) * float64(srcH)
	x = max(0, min(int(math.Floor(fx)), srcW-1))
	y = max(0, min(int(math.Floor(fy)), srcH-1))
	inside = p.X >= img.Min.X && p.X < img.Max.X && p.Y >= img.Min.Y && p.Y < img.Max.Y
	return x, y, inside
}

// scaleNearest resamples src to w x h into a NEW image (never reused, because
// the canvas may cache textures by image identity).
func scaleNearest(src *image.RGBA, w, h int) *image.RGBA {
	if src == nil || w <= 0 || h <= 0 {
		return nil
	}
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw == 0 || sh == 0 {
		return nil
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	xs := make([]int, w)
	for x := range xs {
		xs[x] = (x * sw / w) * 4
	}
	for y := 0; y < h; y++ {
		row := src.Pix[src.PixOffset(sb.Min.X, sb.Min.Y+y*sh/h):]
		out := dst.Pix[y*dst.Stride : y*dst.Stride+w*4]
		for x, sx := range xs {
			copy(out[x*4:x*4+4], row[sx:sx+4])
		}
	}
	return dst
}

// VNC pointer button bits (RFB PointerEvent).
const (
	ptrLeft      uint8 = 1 << 0
	ptrMiddle    uint8 = 1 << 1
	ptrRight     uint8 = 1 << 2
	ptrWheelUp   uint8 = 1 << 3
	ptrWheelDown uint8 = 1 << 4
	maxWheelStep       = 5
)

// buttonBit maps a toolkit mouse button to its RFB bit (0 = not forwarded).
func buttonBit(b event.Button) uint8 {
	switch b {
	case event.ButtonLeft:
		return ptrLeft
	case event.ButtonMiddle:
		return ptrMiddle
	case event.ButtonRight:
		return ptrRight
	}
	return 0
}

// wheelClicks converts a scroll delta (positive = down) into RFB wheel bit and repeat count.
func wheelClicks(dy float32) (bit uint8, n int) {
	if dy == 0 || math.IsNaN(float64(dy)) {
		return 0, 0
	}
	// Clamp as float first: converting +-Inf or huge values to int is
	// implementation-defined and differs between architectures.
	clicks := math.Min(math.Ceil(math.Abs(float64(dy))), maxWheelStep)
	n = max(int(clicks), 1)
	if dy < 0 {
		return ptrWheelUp, n
	}
	return ptrWheelDown, n
}

// keyOp is one RFB KeyEvent.
type keyOp struct {
	sym  uint32
	down bool
}

// X11 keysyms that internal/vnc does not export.
const (
	symShiftR     uint32 = 0xffe2
	symControlR   uint32 = 0xffe4
	symAltR       uint32 = 0xffea
	symSuperR     uint32 = 0xffec
	symNumLock    uint32 = 0xff7f
	symScrollLock uint32 = 0xff14
	symMenu       uint32 = 0xff67
	symPrint      uint32 = 0xff61
	symPause      uint32 = 0xff13
	symKPEnter    uint32 = 0xff8d
	symKP0        uint32 = 0xffb0
)

// printableKeys are physical keys that also produce text input events; they are
// only sent as key presses while Ctrl/Alt/Super is held (shortcuts).
var printableKeys = map[event.Key]uint32{
	event.KeySpace: ' ', event.KeyMinus: '-', event.KeyEqual: '=', event.KeyLeftBracket: '[',
	event.KeyRightBracket: ']', event.KeyBackslash: '\\', event.KeySemicolon: ';',
	event.KeyApostrophe: '\'', event.KeyGrave: '`', event.KeyComma: ',', event.KeyPeriod: '.',
	event.KeySlash: '/', event.KeyNumpadDecimal: 0xffae, event.KeyNumpadAdd: 0xffab,
	event.KeyNumpadSubtract: 0xffad, event.KeyNumpadMultiply: 0xffaa, event.KeyNumpadDivide: 0xffaf,
}

// specialKeys never produce text, so they are always forwarded.
var specialKeys = map[event.Key]uint32{
	event.KeyEnter: vnc.KeyReturn, event.KeyNumpadEnter: symKPEnter, event.KeyTab: vnc.KeyTab,
	event.KeyBackspace: vnc.KeyBackSpace, event.KeyDelete: vnc.KeyDelete, event.KeyInsert: vnc.KeyInsert,
	event.KeyEscape: vnc.KeyEscape, event.KeyUp: vnc.KeyUp, event.KeyDown: vnc.KeyDown,
	event.KeyLeft: vnc.KeyLeft, event.KeyRight: vnc.KeyRight, event.KeyHome: vnc.KeyHome,
	event.KeyEnd: vnc.KeyEnd, event.KeyPageUp: vnc.KeyPageUp, event.KeyPageDown: vnc.KeyPageDown,
	event.KeyLeftShift: vnc.KeyShiftL, event.KeyRightShift: symShiftR,
	event.KeyLeftCtrl: vnc.KeyControlL, event.KeyRightCtrl: symControlR,
	event.KeyLeftAlt: vnc.KeyAltL, event.KeyRightAlt: symAltR,
	event.KeyLeftSuper: vnc.KeySuperL, event.KeyRightSuper: symSuperR,
	event.KeyCapsLock: vnc.KeyCapsLock, event.KeyNumLock: symNumLock, event.KeyScrollLock: symScrollLock,
	event.KeyMenu: symMenu, event.KeyPrintScreen: symPrint, event.KeyPause: symPause,
}

// keysymForKey maps a physical key to its keysym; printable says the key also
// arrives as a text input event.
func keysymForKey(k event.Key) (sym uint32, printable bool) {
	switch {
	case k >= event.KeyA && k <= event.KeyZ:
		return 'a' + uint32(k-event.KeyA), true
	case k >= event.Key0 && k <= event.Key9:
		return '0' + uint32(k-event.Key0), true
	case k >= event.KeyNumpad0 && k <= event.KeyNumpad9:
		return symKP0 + uint32(k-event.KeyNumpad0), true
	case k >= event.KeyF1 && k <= event.KeyF24:
		return vnc.KeyF1 + uint32(k-event.KeyF1), false
	}
	if s, ok := printableKeys[k]; ok {
		return s, true
	}
	return specialKeys[k], false
}

// isModifierKey reports keys whose auto-repeat must not be forwarded.
func isModifierKey(k event.Key) bool {
	return k >= event.KeyLeftShift && k <= event.KeyScrollLock
}

// keyState remembers which keysym each physical key pressed, so a release
// always matches its press even if modifiers changed in between.
type keyState struct{ held map[event.Key]uint32 }

// translate converts one toolkit key event into RFB key operations.
// The platform reports typed characters as KeyPress with Key unknown and Rune
// set (no release), and other keys with Rune 0.
func (s *keyState) translate(e *event.KeyEvent) []keyOp {
	if e.Rune >= ' ' && e.Rune != 0x7f {
		if e.KeyType == event.KeyRelease {
			return nil
		}
		sym := vnc.KeysymFromRune(e.Rune)
		if sym == 0 {
			return nil
		}
		return []keyOp{{sym, true}, {sym, false}}
	}
	sym, printable := keysymForKey(e.Key)
	if sym == 0 {
		return nil
	}
	if e.KeyType == event.KeyRelease {
		return s.release(e.Key)
	}
	if printable && !e.Modifiers().HasAny(event.ModCtrl|event.ModAlt|event.ModSuper) {
		return nil // the text input event carries this character
	}
	_, held := s.held[e.Key]
	if held && (e.KeyType == event.KeyRepeat || isModifierKey(e.Key)) {
		return nil
	}
	if s.held == nil {
		s.held = map[event.Key]uint32{}
	}
	s.held[e.Key] = sym
	return []keyOp{{sym, true}}
}

func (s *keyState) release(k event.Key) []keyOp {
	sym, ok := s.held[k]
	if !ok {
		return nil
	}
	delete(s.held, k)
	return []keyOp{{sym, false}}
}

// releaseAll lifts every held key (capture lost), in a stable order.
func (s *keyState) releaseAll() []keyOp {
	keys := make([]int, 0, len(s.held))
	for k := range s.held {
		keys = append(keys, int(k))
	}
	sort.Ints(keys)
	ops := make([]keyOp, 0, len(keys))
	for _, k := range keys {
		ops = append(ops, keyOp{s.held[event.Key(k)], false})
	}
	s.held = nil
	return ops
}

// ctrlAltDelOps is the sequence behind the "Ctrl+Alt+Del" button.
var ctrlAltDelOps = []keyOp{
	{vnc.KeyControlL, true}, {vnc.KeyAltL, true}, {vnc.KeyDelete, true},
	{vnc.KeyDelete, false}, {vnc.KeyAltL, false}, {vnc.KeyControlL, false},
}

// isReleaseChord reports the Ctrl+Alt+G press that gives input back to the host.
func isReleaseChord(e *event.KeyEvent) bool {
	return e.KeyType == event.KeyPress && e.Key == event.KeyG && e.Modifiers().IsCtrl() && e.Modifiers().IsAlt()
}

// consolePhase is the connection state shown in the toolbar.
type consolePhase int

const (
	phaseIdle consolePhase = iota
	phaseConnecting
	phaseConnected
	phaseDisconnected
	phaseFailed
)

// consoleStatusText is the toolbar status line.
func consoleStatusText(p consolePhase, attempt, w, h int, reason string) string {
	switch p {
	case phaseConnecting:
		if attempt > 1 {
			return fmt.Sprintf("Connecting (attempt %d)...", attempt)
		}
		return "Connecting..."
	case phaseConnected:
		return fmt.Sprintf("Connected %dx%d", w, h)
	case phaseDisconnected:
		return "Disconnected" + reasonSuffix(reason)
	case phaseFailed:
		return "Connection failed" + reasonSuffix(reason)
	}
	return "Not connected"
}

func reasonSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	r := []rune(reason)
	if len(r) > consoleMaxReason {
		reason = string(r[:consoleMaxReason]) + "..."
	}
	return ": " + reason
}

// consoleOverlay is the text drawn over the screen area; isErr selects the error colour.
func consoleOverlay(p consolePhase, plan consolePlan, attempt int, reason string) (text string, isErr bool) {
	switch p {
	case phaseConnecting:
		if attempt > 1 {
			return fmt.Sprintf("Connecting to the VM display...\n(attempt %d, QEMU may still be opening its port)", attempt), false
		}
		return "Connecting to the VM display...", false
	case phaseDisconnected:
		return strings.TrimSpace("Console disconnected.\n" + reason + "\nPress Reconnect to try again."), true
	case phaseFailed:
		return "Could not connect to the console.\n" + reason, true
	case phaseIdle:
		return plan.notice, false
	}
	return "", false
}

// wrapLines splits text on newlines and wraps long lines at about maxRunes.
func wrapLines(text string, maxRunes int) []string {
	maxRunes = max(maxRunes, 16)
	var out []string
	for _, line := range strings.Split(text, "\n") {
		cur := ""
		for _, word := range strings.Fields(line) {
			if cur != "" && len([]rune(word)) > maxRunes {
				out, cur = append(out, cur), "" // flush first so the chunks keep reading order
			}
			for len([]rune(word)) > maxRunes {
				r := []rune(word)
				out, word = append(out, string(r[:maxRunes])), string(r[maxRunes:])
			}
			switch {
			case cur == "":
				cur = word
			case len([]rune(cur))+1+len([]rune(word)) <= maxRunes:
				cur += " " + word
			default:
				out, cur = append(out, cur), word
			}
		}
		out = append(out, cur)
	}
	return out
}

// --- Session controller -------------------------------------------------------

// consoleDeps are the collaborators of consoleCtl (injected for tests).
type consoleDeps struct {
	svc        interface{ ConsoleAddr(id int) (string, error) }
	log        *slog.Logger
	ctx        context.Context // app lifetime; sessions end when it is cancelled
	post       func(func(widget.Context))
	dial       consoleDialer
	retryEvery time.Duration
	retryFor   time.Duration
}

// consoleSession is one connect attempt series plus its live connection.
type consoleSession struct {
	key    string // "<vm id>/<pid>": a restarted VM gets a new session
	cancel context.CancelFunc
	in     chan func(consoleConn) error // input is written by the session goroutine only
}

// consoleCtl owns the VNC session of the Console tab. All methods are safe
// from any goroutine; the screen widget reads it from the UI thread.
type consoleCtl struct {
	deps consoleDeps

	status, fitLabel   state.Signal[string]
	offConn, offReconn state.Signal[bool]

	dirty       atomic.Bool   // framebuffer changed since the screen last copied it
	epoch       atomic.Uint64 // bumped when a session ends so the screen drops its old frame
	fit         atomic.Bool
	postPending atomic.Bool
	screen      *consoleScreen

	mu        sync.Mutex
	tabActive bool
	plan      consolePlan
	vmID      int
	key       string
	sess      *consoleSession
	conn      consoleConn
	phase     consolePhase
	attempt   int
	reason    string
	w, h      int
}

func newConsoleCtl(d consoleDeps) *consoleCtl {
	if d.dial == nil {
		d.dial = dialVNC
	}
	if d.retryEvery <= 0 {
		d.retryEvery = consoleRetryEvery
	}
	if d.retryFor <= 0 {
		d.retryFor = consoleRetryFor
	}
	c := &consoleCtl{
		deps:   d,
		status: state.NewSignal(consoleStatusText(phaseIdle, 0, 0, 0, "")), fitLabel: state.NewSignal("100%"),
		offConn: state.NewSignal(true), offReconn: state.NewSignal(true),
	}
	c.fit.Store(true)
	return c
}

// update feeds the selected VM (any goroutine) and starts or stops the session.
func (c *consoleCtl) update(vm model.VM, st model.Status, ok bool) {
	plan := planConsole(vm, st, ok)
	c.mu.Lock()
	c.plan, c.vmID, c.key = plan, 0, ""
	if ok {
		c.vmID, c.key = vm.ID, fmt.Sprintf("%d/%d", vm.ID, st.PID)
	}
	c.applyLocked()
	c.mu.Unlock()
	c.publish()
}

// setTabActive connects only while the Console tab is visible.
func (c *consoleCtl) setTabActive(active bool) {
	c.mu.Lock()
	c.tabActive = active
	c.applyLocked()
	c.mu.Unlock()
	c.publish()
}

// reconnect drops the current session and dials again.
func (c *consoleCtl) reconnect() {
	c.mu.Lock()
	c.stopLocked()
	if c.plan.connect && c.tabActive && c.vmID != 0 {
		c.startLocked()
	}
	c.mu.Unlock()
	c.publish()
}

func (c *consoleCtl) applyLocked() {
	want := c.plan.connect && c.tabActive && c.vmID != 0
	switch {
	case !want:
		c.stopLocked()
	case c.sess != nil && c.sess.key == c.key:
		// Same VM process: keep the session, even an ended one (use Reconnect).
	default:
		c.stopLocked()
		c.startLocked()
	}
}

// stopLocked cancels the session; its goroutine closes the socket.
func (c *consoleCtl) stopLocked() {
	if c.sess != nil {
		c.sess.cancel()
		c.deps.log.Info("console session stopped", "vm", c.vmID, "key", c.sess.key)
	}
	c.sess, c.conn = nil, nil
	c.phase, c.attempt, c.reason, c.w, c.h = phaseIdle, 0, "", 0, 0
	c.epoch.Add(1)
}

func (c *consoleCtl) startLocked() {
	ctx, cancel := context.WithCancel(c.deps.ctx)
	s := &consoleSession{key: c.key, cancel: cancel, in: make(chan func(consoleConn) error, consoleInputQueue)}
	c.sess, c.phase, c.attempt = s, phaseConnecting, 0
	c.deps.log.Info("console session starting", "vm", c.vmID, "key", s.key)
	go c.run(ctx, s, c.vmID)
}

// run connects (with retries), then pumps input until the session ends.
func (c *consoleCtl) run(ctx context.Context, s *consoleSession, vmID int) {
	log := c.deps.log.With("vm", vmID)
	conn, err := c.connect(ctx, s, vmID)
	if err != nil {
		if ctx.Err() == nil {
			log.Error("console connect failed", "err", err)
			c.finish(s, phaseFailed, err.Error())
		}
		return
	}
	defer func() {
		if cerr := conn.Close(); cerr != nil {
			log.Debug("console close", "err", cerr)
		}
	}()
	if !c.attach(s, conn) {
		return
	}
	for {
		select {
		case fn := <-s.in:
			if ierr := fn(conn); ierr != nil {
				log.Warn("console input failed", "err", ierr)
			}
		case <-conn.Done():
			reason := "connection closed"
			if cerr := conn.Err(); cerr != nil {
				reason = cerr.Error()
			}
			log.Info("console disconnected", "reason", reason)
			c.finish(s, phaseDisconnected, reason)
			return
		case <-ctx.Done():
			return
		}
	}
}

// connect asks the service for the VNC address and dials, once per retryEvery.
func (c *consoleCtl) connect(ctx context.Context, s *consoleSession, vmID int) (consoleConn, error) {
	maxAttempts := int(c.deps.retryFor/c.deps.retryEvery) + 1
	var lastErr error
	for attempt := 1; ; attempt++ {
		c.setAttempt(s, attempt)
		conn, err := c.dialOnce(ctx, vmID)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if attempt >= maxAttempts {
			return nil, fmt.Errorf("after %d attempts: %w", attempt, lastErr)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.deps.retryEvery):
		}
	}
}

func (c *consoleCtl) dialOnce(ctx context.Context, vmID int) (consoleConn, error) {
	addr, err := c.deps.svc.ConsoleAddr(vmID)
	if err != nil {
		return nil, fmt.Errorf("console address: %w", err)
	}
	conn, err := c.deps.dial(ctx, addr, c.markDirty, c.deps.log)
	if err != nil {
		return nil, fmt.Errorf("connect %s: %w", addr, err)
	}
	return conn, nil
}

func (c *consoleCtl) setAttempt(s *consoleSession, n int) {
	c.mu.Lock()
	if c.sess == s {
		c.attempt = n
	}
	c.mu.Unlock()
	c.publish()
}

// attach publishes a fresh connection unless the session was replaced meanwhile.
func (c *consoleCtl) attach(s *consoleSession, conn consoleConn) bool {
	c.mu.Lock()
	if c.sess != s {
		c.mu.Unlock()
		return false
	}
	c.conn, c.phase = conn, phaseConnected
	c.w, c.h = conn.Size()
	c.mu.Unlock()
	c.dirty.Store(true)
	c.publish()
	return true
}

// finish records how an active session ended (ignored if it was replaced).
func (c *consoleCtl) finish(s *consoleSession, p consolePhase, reason string) {
	c.mu.Lock()
	if c.sess != s {
		c.mu.Unlock()
		return
	}
	c.phase, c.reason, c.conn = p, reason, nil
	c.mu.Unlock()
	c.publish()
}

// noteSize updates the status line when the guest changes resolution. It runs
// inside Draw, and setting a signal while the toolkit is mid-frame hangs the UI
// thread (seen when the guest switched mode during boot), so the publish is
// deferred to the UI queue, which Drain runs between frames.
func (c *consoleCtl) noteSize(w, h int) {
	c.mu.Lock()
	changed := c.phase == phaseConnected && (c.w != w || c.h != h)
	if changed {
		c.w, c.h = w, h
	}
	c.mu.Unlock()
	if changed {
		c.deps.post(func(widget.Context) { c.publish() })
	}
}

// consoleView is the immutable state the screen draws from.
type consoleView struct {
	phase   consolePhase
	plan    consolePlan
	attempt int
	reason  string
	w, h    int
}

func (c *consoleCtl) view() consoleView {
	c.mu.Lock()
	defer c.mu.Unlock()
	return consoleView{c.phase, c.plan, c.attempt, c.reason, c.w, c.h}
}

// snapshot copies the current framebuffer, nil when not connected.
func (c *consoleCtl) snapshot() *image.RGBA {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return nil
	}
	return conn.Snapshot()
}

// markDirty is the vnc OnUpdate callback (reader goroutine, must not block).
func (c *consoleCtl) markDirty() {
	c.dirty.Store(true)
	c.redraw()
}

// redraw asks the UI thread for one repaint of the screen; bursts coalesce.
func (c *consoleCtl) redraw() {
	if c.postPending.Swap(true) {
		return
	}
	c.deps.post(func(widget.Context) {
		c.postPending.Store(false)
		if c.screen != nil {
			c.screen.SetNeedsRedraw(true)
		}
	})
}

// publish pushes the state into the toolbar signals and repaints.
func (c *consoleCtl) publish() {
	v := c.view()
	c.status.Set(consoleStatusText(v.phase, v.attempt, v.w, v.h, v.reason))
	c.offConn.Set(v.phase != phaseConnected)
	c.mu.Lock()
	canDial := c.plan.connect && c.tabActive && c.vmID != 0
	c.mu.Unlock()
	c.offReconn.Set(!canDial)
	c.redraw()
}

// send queues an input action for the session goroutine; drops (with a warning) when the queue is full.
func (c *consoleCtl) send(fn func(consoleConn) error) {
	c.mu.Lock()
	s, live := c.sess, c.conn != nil
	c.mu.Unlock()
	if s == nil || !live {
		return
	}
	select {
	case s.in <- fn:
	default:
		c.deps.log.Warn("console input queue full, event dropped")
	}
}

func (c *consoleCtl) sendKeys(ops []keyOp) {
	if len(ops) == 0 {
		return
	}
	c.send(func(cn consoleConn) error {
		for _, op := range ops {
			if err := cn.Key(op.sym, op.down); err != nil {
				return fmt.Errorf("send key %#x: %w", op.sym, err)
			}
		}
		return nil
	})
}

func (c *consoleCtl) sendPointer(x, y int, mask uint8) {
	c.send(func(cn consoleConn) error { return cn.Pointer(x, y, mask) })
}

func (c *consoleCtl) sendWheel(x, y int, mask, bit uint8, n int) {
	c.send(func(cn consoleConn) error {
		for i := 0; i < n; i++ {
			if err := cn.Pointer(x, y, mask|bit); err != nil {
				return fmt.Errorf("send wheel: %w", err)
			}
			if err := cn.Pointer(x, y, mask); err != nil {
				return fmt.Errorf("send wheel: %w", err)
			}
		}
		return nil
	})
}

func (c *consoleCtl) sendCtrlAltDel() { c.sendKeys(ctrlAltDelOps) }

func (c *consoleCtl) toggleFit() {
	fit := !c.fit.Load()
	c.fit.Store(fit)
	if fit {
		c.fitLabel.Set("100%")
	} else {
		c.fitLabel.Set("Fit")
	}
	c.redraw()
}

// --- Screen widget -------------------------------------------------------------

// consoleScreen draws the VM framebuffer letterboxed and forwards input while captured.
type consoleScreen struct {
	widget.WidgetBase
	ctl *consoleCtl
	st  *styles

	// Input capture (UI thread only).
	captured     bool
	keys         keyState
	mask         uint8
	lastX, lastY int

	// Draw cache (UI thread only).
	epoch     uint64
	src       *image.RGBA // last framebuffer snapshot
	scaled    *image.RGBA // src resampled for scaledW x scaledH
	scaledSrc *image.RGBA
}

var (
	_ widget.Widget     = (*consoleScreen)(nil)
	_ widget.Focusable  = (*consoleScreen)(nil)
	_ widget.KeyGrabber = (*consoleScreen)(nil)
)

func newConsoleScreen(ctl *consoleCtl, st *styles) *consoleScreen {
	s := &consoleScreen{ctl: ctl, st: st}
	s.SetVisible(true)
	s.SetEnabled(true)
	ctl.screen = s
	return s
}

// IsFocusable lets the screen take keyboard focus when clicked.
func (s *consoleScreen) IsFocusable() bool { return true }

// GrabsKey stops the focus manager from eating Tab while input is captured.
func (s *consoleScreen) GrabsKey(event.Key) bool { return s.captured }

// SetFocused drops the capture (and lifts held keys) when focus moves away.
func (s *consoleScreen) SetFocused(focused bool) {
	s.WidgetBase.SetFocused(focused)
	if !focused {
		s.dropCapture()
	}
}

func (s *consoleScreen) Children() []widget.Widget { return nil }

// Layout fills the available area.
func (s *consoleScreen) Layout(_ widget.Context, c geometry.Constraints) geometry.Size {
	size := c.Biggest()
	if c.HasInfiniteWidth() {
		size.Width = consoleDefaultW
	}
	if c.HasInfiniteHeight() {
		size.Height = consoleDefaultH
	}
	return c.Constrain(size)
}

// srcSize is the framebuffer size last drawn (0,0 before the first frame).
func (s *consoleScreen) srcSize() (int, int) {
	if s.src == nil {
		return 0, 0
	}
	b := s.src.Bounds()
	return b.Dx(), b.Dy()
}

// imageRect is the framebuffer area in widget-local coordinates.
func (s *consoleScreen) imageRect() geometry.Rect {
	w, h := s.srcSize()
	b := s.Bounds()
	return fitRect(w, h, b.Width(), b.Height(), s.ctl.fit.Load())
}

func (s *consoleScreen) Draw(_ widget.Context, canvas widget.Canvas) {
	if !s.IsVisible() {
		return
	}
	b := s.Bounds()
	canvas.DrawRect(b, widget.RGB8(0, 0, 0))
	canvas.PushClip(b)
	defer canvas.PopClip()

	v := s.ctl.view()
	s.refreshFrame(v)
	if s.src != nil {
		s.drawFrame(canvas, b)
	}
	if v.phase != phaseConnected && s.src != nil {
		canvas.DrawRect(b, widget.RGBA(0, 0, 0, 0.6)) // dim the stale frame
	}
	s.drawOverlay(canvas, b, v)
	if s.captured {
		canvas.StrokeRect(b, s.st.cs.Primary, 2)
	}
}

// refreshFrame copies a new snapshot only when the framebuffer changed.
func (s *consoleScreen) refreshFrame(v consoleView) {
	if ep := s.ctl.epoch.Load(); ep != s.epoch {
		s.epoch, s.src, s.scaled, s.scaledSrc = ep, nil, nil, nil
	}
	if v.phase != phaseConnected {
		return
	}
	if s.ctl.dirty.Swap(false) || s.src == nil {
		if snap := s.ctl.snapshot(); snap != nil {
			s.src = snap
			w, h := s.srcSize()
			s.ctl.noteSize(w, h)
		}
	}
}

func (s *consoleScreen) drawFrame(canvas widget.Canvas, b geometry.Rect) {
	r := s.imageRect()
	iw, ih := int(r.Width()), int(r.Height())
	sw, sh := s.srcSize()
	img := s.src
	if iw != sw || ih != sh {
		if s.scaledSrc != s.src || s.scaled == nil || s.scaled.Bounds().Dx() != iw || s.scaled.Bounds().Dy() != ih {
			s.scaled, s.scaledSrc = scaleNearest(s.src, iw, ih), s.src
		}
		img = s.scaled
	}
	if img == nil {
		return
	}
	canvas.DrawImage(img, geometry.Pt(b.Min.X+r.Min.X, b.Min.Y+r.Min.Y))
}

// drawOverlay writes status text centred on the screen, or a capture hint at the bottom.
func (s *consoleScreen) drawOverlay(canvas widget.Canvas, b geometry.Rect, v consoleView) {
	cs := s.st.cs
	if v.phase == phaseConnected {
		if !s.captured {
			hint := "Click the screen to capture keyboard and mouse  |  Ctrl+Alt+G releases"
			r := geometry.NewRect(b.Min.X, b.Max.Y-consoleLineHeight-6, b.Width(), consoleLineHeight)
			canvas.DrawText(hint, r, fontSmall, cs.OnSurfaceSecondary, false, widget.TextAlignCenter)
		}
		return
	}
	text, isErr := consoleOverlay(v.phase, v.plan, v.attempt, v.reason)
	color := cs.OnSurface
	if isErr {
		color = cs.Error
	}
	lines := wrapLines(text, int(b.Width()/9)-2)
	top := b.Min.Y + (b.Height()-float32(len(lines)*consoleLineHeight))/2
	for i, line := range lines {
		r := geometry.NewRect(b.Min.X, top+float32(i*consoleLineHeight), b.Width(), consoleLineHeight)
		canvas.DrawText(line, r, consoleFontSize, color, false, widget.TextAlignCenter)
	}
}

// --- Input ----------------------------------------------------------------------

func (s *consoleScreen) Event(ctx widget.Context, e event.Event) bool {
	switch ev := e.(type) {
	case *event.MouseEvent:
		return s.onMouse(ctx, ev)
	case *event.WheelEvent:
		return s.onWheel(ev)
	case *event.KeyEvent:
		return s.onKey(ctx, ev)
	}
	return false
}

func (s *consoleScreen) fbPoint(pos geometry.Point) (int, int) {
	w, h := s.srcSize()
	x, y, _ := framebufferPoint(pos.Sub(s.Bounds().Min), s.imageRect(), w, h)
	s.lastX, s.lastY = x, y
	return x, y
}

func (s *consoleScreen) onMouse(ctx widget.Context, e *event.MouseEvent) bool {
	switch e.MouseType {
	case event.MousePress:
		if s.ctl.view().phase != phaseConnected {
			return false
		}
		if !s.captured {
			s.capture(ctx)
			return true
		}
		s.mask |= buttonBit(e.Button)
	case event.MouseRelease:
		if !s.captured {
			return false
		}
		s.mask &^= buttonBit(e.Button)
	case event.MouseMove, event.MouseDrag:
		if !s.captured {
			return false
		}
	default:
		return false
	}
	x, y := s.fbPoint(e.Position)
	s.ctl.sendPointer(x, y, s.mask)
	return true
}

func (s *consoleScreen) onWheel(e *event.WheelEvent) bool {
	if !s.captured {
		return false
	}
	bit, n := wheelClicks(e.Delta.Y)
	if n == 0 {
		return true
	}
	x, y := s.fbPoint(e.Position)
	s.ctl.sendWheel(x, y, s.mask, bit, n)
	return true
}

func (s *consoleScreen) onKey(ctx widget.Context, e *event.KeyEvent) bool {
	if !s.captured {
		return false
	}
	if isReleaseChord(e) {
		s.dropCapture()
		ctx.ReleaseFocus(s)
		ctx.Invalidate()
		return true
	}
	s.ctl.sendKeys(s.keys.translate(e))
	return true
}

func (s *consoleScreen) capture(ctx widget.Context) {
	ctx.RequestFocus(s)
	s.captured = true
	s.SetNeedsRedraw(true)
	ctx.Invalidate()
}

// dropCapture ends the capture and lifts every key and mouse button the guest still sees pressed.
func (s *consoleScreen) dropCapture() {
	if !s.captured {
		return
	}
	s.captured = false
	s.ctl.sendKeys(s.keys.releaseAll())
	if s.mask != 0 {
		s.mask = 0
		s.ctl.sendPointer(s.lastX, s.lastY, 0)
	}
	// SetFocused(false) runs inside Context.RequestFocus, which holds the context
	// lock; SetNeedsRedraw would re-enter that lock (RegisterDirtyBoundary) and
	// deadlock the UI thread when a tab is clicked while the console is captured.
	// The repaint is queued for the next frame instead.
	s.ctl.redraw()
}

// --- Wiring into the App --------------------------------------------------------

// vmConsoleTab builds the toolbar (status + actions) above the screen.
func (a *App) vmConsoleTab() widget.Widget {
	s := a.st
	c := newConsoleCtl(consoleDeps{
		svc: a.svc, log: a.log.With("component", "console"), ctx: a.ctx, post: a.post,
	})
	a.console = c
	screen := newConsoleScreen(c, s)
	bar := primitives.HBox(
		s.bound(c.status), spacer(),
		s.primaryBtn("Start VM", a.startSelected, buttonDisabled(a.sig.offStart)),
		s.btn("Ctrl+Alt+Del", c.sendCtrlAltDel, buttonDisabled(c.offConn)),
		s.btn("Reconnect", c.reconnect, buttonDisabled(c.offReconn)),
		s.btn("", c.toggleFit, button.TextSignal(c.fitLabel)),
	).Gap(8).PaddingXY(8, 6).CrossAlign(primitives.CrossAxisCenter).Background(s.cs.Surface)
	return primitives.VBox(bar, primitives.Expanded(screen)).CrossAlign(primitives.CrossAxisStretch)
}

// consoleUpdate tells the console which VM is selected (any goroutine).
func (a *App) consoleUpdate(vm model.VM, st model.Status, ok bool) {
	if a.console != nil {
		a.console.update(vm, st, ok)
	}
}

// consoleTabSelected connects when the Console tab is shown and disconnects when it is left.
func (a *App) consoleTabSelected(index int) {
	if a.console != nil {
		a.console.setTabActive(index == consoleTabIndex)
	}
}
