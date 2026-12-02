package ui

import (
	"context"
	"errors"
	"image"
	"image/color"
	"io"
	"log/slog"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogpu/ui/event"
	"github.com/gogpu/ui/geometry"
	"github.com/gogpu/ui/widget"
	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
	"github.com/callmedinh-bmt/virtualOS/internal/vnc"
)

// --- planConsole ---

func ccVM(display string) model.VM {
	return model.VM{ID: 100, Name: "vm", Display: display}
}

func TestPlanConsoleTable(t *testing.T) {
	st := func(s model.State) model.Status { return model.Status{State: s} }
	cases := []struct {
		name    string
		vm      model.VM
		st      model.Status
		ok      bool
		connect bool
		notice  string
	}{
		{"no selection", ccVM("embedded"), st(model.StateRunning), false, false, "Select a VM"},
		{"embedded running", ccVM("embedded"), st(model.StateRunning), true, true, ""},
		{"embedded paused", ccVM("embedded"), st(model.StatePaused), true, true, ""},
		{"vnc running", ccVM("vnc"), st(model.StateRunning), true, true, ""},
		{"starting", ccVM("embedded"), st(model.StateStarting), true, false, "starting"},
		{"stopping", ccVM("embedded"), st(model.StateStopping), true, false, "shutting down"},
		{"stopped", ccVM("embedded"), st(model.StateStopped), true, false, "not running"},
		{"error", ccVM("embedded"), st(model.StateError), true, false, "not running"},
		{"sdl running", ccVM("sdl"), st(model.StateRunning), true, false, "SDL"},
		{"gtk running", ccVM("gtk"), st(model.StateRunning), true, false, "GTK"},
		{"none running", ccVM("none"), st(model.StateRunning), true, false, "headless"},
		{"empty display running", ccVM(""), st(model.StateRunning), true, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := planConsole(c.vm, c.st, c.ok)
			if p.connect != c.connect {
				t.Fatalf("connect = %v", p.connect)
			}
			if p.connect && p.notice != "" || !p.connect && p.notice == "" {
				t.Fatalf("notice %q inconsistent with connect=%v", p.notice, p.connect)
			}
			if !strings.Contains(p.notice, c.notice) {
				t.Fatalf("notice %q lacks %q", p.notice, c.notice)
			}
		})
	}
}

func TestPlanConsoleConnectsOnlyWhenPossible(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		vm := ccVM(rapid.SampledFrom([]string{"embedded", "vnc", "sdl", "gtk", "none", "", "x"}).Draw(rt, "display"))
		s := model.Status{State: rapid.SampledFrom([]model.State{model.StateStopped, model.StateStarting, model.StateRunning,
			model.StatePaused, model.StateStopping, model.StateError, "weird"}).Draw(rt, "state")}
		ok := rapid.Bool().Draw(rt, "ok")
		p := planConsole(vm, s, ok)
		want := ok && (vm.Display == "embedded" || vm.Display == "vnc") && (s.State == model.StateRunning || s.State == model.StatePaused)
		if p.connect != want {
			rt.Fatalf("connect=%v want %v for %+v %+v ok=%v", p.connect, want, vm, s, ok)
		}
	})
}

// --- fitRect / framebufferPoint ---

func TestFitRectProperties(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		sw := rapid.IntRange(1, 4000).Draw(rt, "sw")
		sh := rapid.IntRange(1, 4000).Draw(rt, "sh")
		bw := rapid.IntRange(1, 4000).Draw(rt, "bw")
		bh := rapid.IntRange(1, 4000).Draw(rt, "bh")
		r := fitRect(sw, sh, float32(bw), float32(bh), true)
		w, h := r.Width(), r.Height()
		if r.Min.X < 0 || r.Min.Y < 0 || r.Max.X > float32(bw) || r.Max.Y > float32(bh) {
			rt.Fatalf("src %dx%d box %dx%d -> %+v outside the box", sw, sh, bw, bh, r)
		}
		if w < 1 || h < 1 {
			rt.Fatalf("empty result %+v", r)
		}
		if float32(bw)-w > 1 && float32(bh)-h > 1 && w+1 < float32(bw) && h+1 < float32(bh) {
			rt.Fatalf("image %vx%v does not touch any side of box %dx%d", w, h, bw, bh)
		}
		scale := math.Min(float64(bw)/float64(sw), float64(bh)/float64(sh))
		if float64(sw)*scale >= 2 && float64(sh)*scale >= 2 { // below 2px rounding dominates
			if d := math.Abs(float64(w)*float64(sh) - float64(h)*float64(sw)); d > float64(sw+sh)/2+1e-6 {
				rt.Fatalf("aspect ratio broken: %vx%v from %dx%d (err %v)", w, h, sw, sh, d)
			}
		}
		if math.Abs(float64(r.Min.X)-float64(float32(bw)-r.Max.X)) > 1 || math.Abs(float64(r.Min.Y)-float64(float32(bh)-r.Max.Y)) > 1 {
			rt.Fatalf("not centred: %+v in %dx%d", r, bw, bh)
		}
	})
}

func TestFitRectOneToOne(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		sw := rapid.IntRange(1, 3000).Draw(rt, "sw")
		sh := rapid.IntRange(1, 3000).Draw(rt, "sh")
		r := fitRect(sw, sh, float32(rapid.IntRange(1, 3000).Draw(rt, "bw")), float32(rapid.IntRange(1, 3000).Draw(rt, "bh")), false)
		if int(r.Width()) != sw || int(r.Height()) != sh {
			rt.Fatalf("1:1 gave %vx%v for %dx%d", r.Width(), r.Height(), sw, sh)
		}
	})
}

func TestFitRectDegenerateInputs(t *testing.T) {
	for _, c := range []struct {
		sw, sh int
		bw, bh float32
	}{{0, 10, 100, 100}, {10, 0, 100, 100}, {-1, 5, 5, 5}, {5, 5, 0, 100}, {5, 5, 100, -3}} {
		for _, fit := range []bool{true, false} {
			if r := fitRect(c.sw, c.sh, c.bw, c.bh, fit); r.Width() != 0 || r.Height() != 0 {
				t.Errorf("%+v fit=%v -> %+v, want empty", c, fit, r)
			}
		}
	}
}

// Fractional box sizes are what the layout engine really hands over (DPI scaling).
func TestFitRectFractionalBoxStaysWithinHalfPixel(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		sw := rapid.IntRange(1, 4000).Draw(rt, "sw")
		sh := rapid.IntRange(1, 4000).Draw(rt, "sh")
		bw := rapid.Float32Range(1, 4000).Draw(rt, "bw")
		bh := rapid.Float32Range(1, 4000).Draw(rt, "bh")
		r := fitRect(sw, sh, bw, bh, true)
		if r.Min.X < -1 || r.Min.Y < -1 || r.Max.X > bw+1 || r.Max.Y > bh+1 {
			rt.Fatalf("src %dx%d box %vx%v -> %+v overflows by more than 1px", sw, sh, bw, bh, r)
		}
	})
}

func TestFramebufferPointAlwaysInRange(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		sw := rapid.IntRange(1, 3000).Draw(rt, "sw")
		sh := rapid.IntRange(1, 3000).Draw(rt, "sh")
		bw := float32(rapid.IntRange(1, 3000).Draw(rt, "bw"))
		bh := float32(rapid.IntRange(1, 3000).Draw(rt, "bh"))
		img := fitRect(sw, sh, bw, bh, rapid.Bool().Draw(rt, "fit"))
		coord := rapid.Float32Range(-10000, 10000)
		p := geometry.Pt(coord.Draw(rt, "px"), coord.Draw(rt, "py"))
		x, y, inside := framebufferPoint(p, img, sw, sh)
		if x < 0 || x >= sw || y < 0 || y >= sh {
			rt.Fatalf("(%d,%d) outside %dx%d for point %v img %+v", x, y, sw, sh, p, img)
		}
		wantInside := p.X >= img.Min.X && p.X < img.Max.X && p.Y >= img.Min.Y && p.Y < img.Max.Y
		if inside != wantInside {
			rt.Fatalf("inside=%v want %v for %v in %+v", inside, wantInside, p, img)
		}
	})
}

func TestFramebufferPointExtremeFloats(t *testing.T) {
	img := fitRect(640, 400, 800, 600, true)
	inf, nan := float32(math.Inf(1)), float32(math.NaN())
	for _, p := range []geometry.Point{{X: inf, Y: inf}, {X: -inf, Y: -inf}, {X: nan, Y: nan}, {X: math.MaxFloat32, Y: -math.MaxFloat32}} {
		x, y, _ := framebufferPoint(p, img, 640, 400)
		if x < 0 || x >= 640 || y < 0 || y >= 400 {
			t.Errorf("%v -> (%d,%d) out of range", p, x, y)
		}
	}
}

func TestFramebufferPointCornersAndDegenerate(t *testing.T) {
	img := geometry.NewRect(10, 20, 200, 100)
	if x, y, in := framebufferPoint(geometry.Pt(10, 20), img, 400, 200); x != 0 || y != 0 || !in {
		t.Fatalf("top-left -> %d,%d,%v", x, y, in)
	}
	if x, y, in := framebufferPoint(geometry.Pt(209.99, 119.99), img, 400, 200); x != 399 || y != 199 || !in {
		t.Fatalf("bottom-right -> %d,%d,%v", x, y, in)
	}
	if _, _, in := framebufferPoint(geometry.Pt(210, 50), img, 400, 200); in {
		t.Fatal("right edge is exclusive")
	}
	if x, y, in := framebufferPoint(geometry.Pt(5, 5), img, 400, 200); x != 0 || y != 0 || in {
		t.Fatalf("letterbox -> %d,%d,%v", x, y, in)
	}
	for _, c := range []struct {
		img    geometry.Rect
		sw, sh int
	}{{geometry.Rect{}, 10, 10}, {img, 0, 10}, {img, 10, -1}} {
		if x, y, in := framebufferPoint(geometry.Pt(1, 1), c.img, c.sw, c.sh); x != 0 || y != 0 || in {
			t.Errorf("degenerate %+v -> %d,%d,%v", c, x, y, in)
		}
	}
}

// --- scaleNearest ---

func ccGradient(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{uint8(x), uint8(y), uint8(x ^ y), 255})
		}
	}
	return img
}

func TestScaleNearestProperties(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		sw := rapid.IntRange(1, 60).Draw(rt, "sw")
		sh := rapid.IntRange(1, 60).Draw(rt, "sh")
		w := rapid.IntRange(1, 90).Draw(rt, "w")
		h := rapid.IntRange(1, 90).Draw(rt, "h")
		src := ccGradient(sw, sh)
		dst := scaleNearest(src, w, h)
		if dst == nil || dst.Bounds().Dx() != w || dst.Bounds().Dy() != h {
			rt.Fatalf("size %v, want %dx%d", dst, w, h)
		}
		if &dst.Pix[0] == &src.Pix[0] {
			rt.Fatal("result aliases the source")
		}
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				if got, want := dst.RGBAAt(x, y), src.RGBAAt(x*sw/w, y*sh/h); got != want {
					rt.Fatalf("(%d,%d) = %v, want %v", x, y, got, want)
				}
			}
		}
		if w == sw && h == sh && string(dst.Pix) != string(src.Pix) {
			rt.Fatal("identity scale altered pixels")
		}
	})
}

func TestScaleNearestSubImageAndDegenerate(t *testing.T) {
	full := ccGradient(20, 20)
	sub := full.SubImage(image.Rect(5, 6, 15, 16)).(*image.RGBA)
	dst := scaleNearest(sub, 10, 10)
	if dst.RGBAAt(0, 0) != full.RGBAAt(5, 6) || dst.RGBAAt(9, 9) != full.RGBAAt(14, 15) {
		t.Fatal("sub-image origin ignored")
	}
	if scaleNearest(nil, 4, 4) != nil || scaleNearest(full, 0, 4) != nil || scaleNearest(full, 4, -1) != nil ||
		scaleNearest(image.NewRGBA(image.Rect(0, 0, 0, 0)), 4, 4) != nil {
		t.Fatal("degenerate input must give nil")
	}
	if d := scaleNearest(full, 1, 1); d.RGBAAt(0, 0) != full.RGBAAt(0, 0) {
		t.Fatal("1x1 target")
	}
	if a, b := scaleNearest(full, 5, 5), scaleNearest(full, 5, 5); a == b || &a.Pix[0] == &b.Pix[0] {
		t.Fatal("a NEW image per call is required (texture cache keyed by identity)")
	}
}

// --- buttons / wheel ---

func TestButtonBit(t *testing.T) {
	for b, want := range map[event.Button]uint8{event.ButtonLeft: 1, event.ButtonMiddle: 2, event.ButtonRight: 4,
		event.ButtonNone: 0, event.ButtonX1: 0, event.ButtonX2: 0, 200: 0} {
		if got := buttonBit(b); got != want {
			t.Errorf("buttonBit(%d) = %d, want %d", b, got, want)
		}
	}
}

func TestWheelClicksProperties(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		dy := rapid.Float32Range(-1000, 1000).Draw(rt, "dy")
		bit, n := wheelClicks(dy)
		switch {
		case dy == 0:
			if bit != 0 || n != 0 {
				rt.Fatalf("zero delta -> %d,%d", bit, n)
			}
			return
		case dy < 0:
			if bit != ptrWheelUp {
				rt.Fatalf("negative delta must scroll up, bit=%d", bit)
			}
		default:
			if bit != ptrWheelDown {
				rt.Fatalf("positive delta must scroll down, bit=%d", bit)
			}
		}
		if want := min(max(int(math.Ceil(math.Abs(float64(dy)))), 1), maxWheelStep); n != want {
			rt.Fatalf("n=%d want %d for %v", n, want, dy)
		}
	})
}

func TestWheelClicksSpecialValues(t *testing.T) {
	if b, n := wheelClicks(float32(math.NaN())); b != 0 || n != 0 {
		t.Errorf("NaN -> %d,%d", b, n)
	}
	for _, v := range []float32{float32(math.Inf(1)), float32(math.Inf(-1)), math.MaxFloat32, -math.MaxFloat32} {
		b, n := wheelClicks(v)
		if b == 0 || n < 1 || n > maxWheelStep {
			t.Errorf("wheelClicks(%v) = %d,%d", v, b, n)
		}
		if n != maxWheelStep {
			t.Errorf("wheelClicks(%v) n=%d, a huge delta should be the maximum %d", v, n, maxWheelStep)
		}
	}
}

// --- keys ---

func ccKey(typ event.KeyEventType, k event.Key, r rune, mods event.Modifiers) *event.KeyEvent {
	return event.NewKeyEvent(typ, k, r, mods)
}

func TestKeysymForKeyTable(t *testing.T) {
	for _, c := range []struct {
		k         event.Key
		sym       uint32
		printable bool
	}{
		{event.KeyA, 'a', true}, {event.KeyZ, 'z', true}, {event.Key0, '0', true}, {event.Key9, '9', true},
		{event.KeyNumpad0, symKP0, true}, {event.KeyNumpad9, symKP0 + 9, true},
		{event.KeyF1, vnc.KeyF1, false}, {event.KeyF12, vnc.KeyF12, false}, {event.KeyF24, vnc.KeyF1 + 23, false},
		{event.KeySpace, ' ', true}, {event.KeyEnter, vnc.KeyReturn, false}, {event.KeyEscape, vnc.KeyEscape, false},
		{event.KeyLeftShift, vnc.KeyShiftL, false}, {event.KeyRightCtrl, symControlR, false},
		{event.KeyUp, vnc.KeyUp, false}, {event.KeyDelete, vnc.KeyDelete, false},
		{event.Key(0), 0, false}, {event.Key(60000), 0, false},
	} {
		if sym, p := keysymForKey(c.k); sym != c.sym || p != c.printable {
			t.Errorf("key %d -> %#x,%v want %#x,%v", c.k, sym, p, c.sym, c.printable)
		}
	}
}

func TestKeysymForKeyInjectiveOverAllKeys(t *testing.T) {
	seen := map[uint32]event.Key{}
	for k := event.Key(0); k < 1200; k++ {
		sym, _ := keysymForKey(k)
		if sym == 0 {
			continue
		}
		if prev, dup := seen[sym]; dup {
			t.Errorf("keys %d and %d both map to %#x", prev, k, sym)
		}
		seen[sym] = k
	}
	if len(seen) < 100 {
		t.Fatalf("only %d mapped keys, mapping table lost entries", len(seen))
	}
}

func TestTranslateTypedRune(t *testing.T) {
	var ks keyState
	for r, sym := range map[rune]uint32{'a': 'a', 'Z': 'Z', ' ': ' ', 'é': 0xe9, '€': 0x010020AC, '界': 0x01000000 + '界', '😀': 0x01000000 + 0x1F600} {
		ops := ks.translate(ccKey(event.KeyPress, 0, r, 0))
		if len(ops) != 2 || ops[0] != (keyOp{sym, true}) || ops[1] != (keyOp{sym, false}) {
			t.Errorf("rune %q -> %v", r, ops)
		}
		if ops := ks.translate(ccKey(event.KeyRelease, 0, r, 0)); ops != nil {
			t.Errorf("release of typed rune %q gave %v", r, ops)
		}
	}
	if len(ks.held) != 0 {
		t.Fatalf("typed characters must never remain held: %v", ks.held)
	}
}

func TestTranslateShortcutsAndRelease(t *testing.T) {
	var ks keyState
	if ops := ks.translate(ccKey(event.KeyPress, event.KeyC, 0, 0)); ops != nil {
		t.Fatalf("plain letter must wait for the text event, got %v", ops)
	}
	if ops := ks.translate(ccKey(event.KeyPress, event.KeyLeftCtrl, 0, event.ModCtrl)); len(ops) != 1 || ops[0] != (keyOp{vnc.KeyControlL, true}) {
		t.Fatalf("ctrl down = %v", ops)
	}
	if ops := ks.translate(ccKey(event.KeyPress, event.KeyC, 0, event.ModCtrl)); len(ops) != 1 || ops[0] != (keyOp{'c', true}) {
		t.Fatalf("ctrl+c = %v", ops)
	}
	if ops := ks.translate(ccKey(event.KeyRepeat, event.KeyC, 0, event.ModCtrl)); ops != nil {
		t.Fatalf("auto-repeat must not be forwarded: %v", ops)
	}
	// Ctrl is lifted before C: the release must still match the press.
	if ops := ks.translate(ccKey(event.KeyRelease, event.KeyLeftCtrl, 0, 0)); len(ops) != 1 || ops[0] != (keyOp{vnc.KeyControlL, false}) {
		t.Fatalf("ctrl up = %v", ops)
	}
	if ops := ks.translate(ccKey(event.KeyRelease, event.KeyC, 0, 0)); len(ops) != 1 || ops[0] != (keyOp{'c', false}) {
		t.Fatalf("c up after ctrl up = %v", ops)
	}
	if ops := ks.translate(ccKey(event.KeyRelease, event.KeyC, 0, 0)); ops != nil {
		t.Fatalf("second release = %v", ops)
	}
	if ops := ks.translate(ccKey(event.KeyPress, event.Key(0), 0, 0)); ops != nil {
		t.Fatalf("unknown key = %v", ops)
	}
	if ops := ks.translate(ccKey(event.KeyPress, event.KeyLeftShift, 0, 0)); len(ops) != 1 {
		t.Fatal("shift down")
	}
	if ops := ks.translate(ccKey(event.KeyPress, event.KeyLeftShift, 0, 0)); ops != nil {
		t.Fatalf("duplicate modifier press = %v", ops)
	}
}

func TestTranslateDeleteRuneIsKey(t *testing.T) {
	var ks keyState
	// The platform may attach 0x7f to Delete; that is a control char, not typed text.
	if ops := ks.translate(ccKey(event.KeyPress, event.KeyDelete, 0x7f, 0)); len(ops) != 1 || ops[0] != (keyOp{vnc.KeyDelete, true}) {
		t.Fatalf("delete = %v", ops)
	}
	if ops := ks.translate(ccKey(event.KeyPress, event.KeyEnter, '\r', 0)); len(ops) != 1 || ops[0].sym != vnc.KeyReturn {
		t.Fatalf("enter with CR rune = %v", ops)
	}
}

func TestKeyStateNeverReleasesUnpressedAndReleaseAllBalances(t *testing.T) {
	keys := []event.Key{event.KeyA, event.KeyC, event.KeyLeftCtrl, event.KeyRightAlt, event.KeyEnter, event.KeyF5,
		event.KeyLeftShift, event.KeySpace, event.KeyNumpad3, event.KeyUp, event.Key(0), event.KeyCapsLock}
	rapid.Check(t, func(rt *rapid.T) {
		var ks keyState
		down := map[uint32]bool{} // RFB key state is a set: a repeated press is harmless, a release lifts the key
		apply := func(ops []keyOp) {
			if len(ops) == 2 && ops[0].down && !ops[1].down && ops[0].sym == ops[1].sym {
				return // typed character: self-contained press+release
			}
			for _, op := range ops {
				if op.sym == 0 {
					rt.Fatalf("zero keysym emitted")
				}
				if op.down {
					down[op.sym] = true
					continue
				}
				if !down[op.sym] {
					rt.Fatalf("keysym %#x released without press", op.sym)
				}
				delete(down, op.sym)
			}
		}
		for i, n := 0, rapid.IntRange(0, 60).Draw(rt, "n"); i < n; i++ {
			typ := rapid.SampledFrom([]event.KeyEventType{event.KeyPress, event.KeyRelease, event.KeyRepeat}).Draw(rt, "type")
			mods := rapid.SampledFrom([]event.Modifiers{0, event.ModCtrl, event.ModAlt, event.ModShift, event.ModCtrl | event.ModAlt}).Draw(rt, "mods")
			r := rapid.SampledFrom([]rune{0, 0, 'a', '€', 0x7f, 1}).Draw(rt, "rune")
			apply(ks.translate(ccKey(typ, rapid.SampledFrom(keys).Draw(rt, "key"), r, mods)))
		}
		heldBefore := len(ks.held)
		ops := ks.releaseAll()
		if len(ops) != heldBefore {
			rt.Fatalf("releaseAll returned %d ops for %d held keys", len(ops), heldBefore)
		}
		for _, op := range ops {
			if op.down {
				rt.Fatal("releaseAll emitted a press")
			}
		}
		apply(ops)
		if len(down) != 0 {
			rt.Fatalf("keys still down after releaseAll: %v", down)
		}
		if len(ks.held) != 0 || len(ks.releaseAll()) != 0 {
			rt.Fatal("releaseAll is not idempotent")
		}
	})
}

func TestReleaseAllOrderIsStable(t *testing.T) {
	ks := keyState{held: map[event.Key]uint32{event.KeyF1: 1, event.KeyA: 2, event.KeyLeftShift: 3, event.KeyEnter: 4}}
	first := ks.releaseAll()
	for i := 0; i < 20; i++ {
		ks.held = map[event.Key]uint32{event.KeyF1: 1, event.KeyA: 2, event.KeyLeftShift: 3, event.KeyEnter: 4}
		again := ks.releaseAll()
		for j := range first {
			if first[j] != again[j] {
				t.Fatalf("order differs: %v vs %v", first, again)
			}
		}
	}
}

func TestIsReleaseChord(t *testing.T) {
	cases := []struct {
		e    *event.KeyEvent
		want bool
	}{
		{ccKey(event.KeyPress, event.KeyG, 0, event.ModCtrl|event.ModAlt), true},
		{ccKey(event.KeyPress, event.KeyG, 'g', event.ModCtrl|event.ModAlt|event.ModShift), true},
		{ccKey(event.KeyRelease, event.KeyG, 0, event.ModCtrl|event.ModAlt), false},
		{ccKey(event.KeyRepeat, event.KeyG, 0, event.ModCtrl|event.ModAlt), false},
		{ccKey(event.KeyPress, event.KeyG, 0, event.ModCtrl), false},
		{ccKey(event.KeyPress, event.KeyG, 0, event.ModAlt), false},
		{ccKey(event.KeyPress, event.KeyG, 0, 0), false},
		{ccKey(event.KeyPress, event.KeyH, 0, event.ModCtrl|event.ModAlt), false},
	}
	for i, c := range cases {
		if got := isReleaseChord(c.e); got != c.want {
			t.Errorf("case %d: %v want %v", i, got, c.want)
		}
	}
}

// --- text helpers ---

func TestWrapLinesProperties(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		text := rapid.StringMatching("[a-zA-Z0-9éü界 \\n/._-]{0,300}").Draw(rt, "text")
		limit := rapid.IntRange(1, 60).Draw(rt, "limit")
		lines := wrapLines(text, limit)
		eff := max(limit, 16)
		for _, l := range lines {
			if n := len([]rune(l)); n > eff {
				rt.Fatalf("line %q has %d runes > %d", l, n, eff)
			}
			if l != strings.TrimSpace(l) {
				rt.Fatalf("line %q has stray spaces", l)
			}
		}
		if len(lines) < strings.Count(text, "\n")+1 {
			rt.Fatalf("%d lines for %d paragraphs", len(lines), strings.Count(text, "\n")+1)
		}
		if got, want := strings.Join(strings.Fields(strings.Join(lines, " ")), ""), strings.Join(strings.Fields(text), ""); got != want {
			rt.Fatalf("content or order changed:\n got %q\nwant %q", got, want)
		}
	})
}

func TestWrapLinesWordsOfAnyLengthKeepOrder(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		words := rapid.SliceOfN(rapid.StringMatching("[a-z]{1,50}"), 1, 8).Draw(rt, "words")
		text := strings.Join(words, " ")
		lines := wrapLines(text, rapid.IntRange(1, 30).Draw(rt, "limit"))
		if got, want := strings.ReplaceAll(strings.Join(lines, ""), " ", ""), strings.Join(words, ""); got != want {
			rt.Fatalf("text reordered or lost:\n got %q\nwant %q (lines %q)", got, want, lines)
		}
	})
}

// Counterexample probe: a long unbreakable word after normal words must not reorder the text.
func TestWrapLinesLongWordKeepsOrder(t *testing.T) {
	got := wrapLines("error: "+strings.Repeat("x", 40), 20)
	if strings.Join(strings.Fields(strings.Join(got, " ")), "") != "error:"+strings.Repeat("x", 40) {
		t.Fatalf("wrapLines reordered text: %q", got)
	}
}

func TestWrapLinesEmpty(t *testing.T) {
	if got := wrapLines("", 40); len(got) != 1 || got[0] != "" {
		t.Fatalf("got %q", got)
	}
	if got := wrapLines("a\n\nb", 40); len(got) != 3 {
		t.Fatalf("blank line lost: %q", got)
	}
}

func TestConsoleStatusAndOverlay(t *testing.T) {
	if s := consoleStatusText(phaseConnected, 0, 640, 400, ""); s != "Connected 640x400" {
		t.Fatal(s)
	}
	if s := consoleStatusText(phaseConnecting, 1, 0, 0, ""); s != "Connecting..." {
		t.Fatal(s)
	}
	if s := consoleStatusText(phaseConnecting, 3, 0, 0, ""); !strings.Contains(s, "attempt 3") {
		t.Fatal(s)
	}
	if s := consoleStatusText(phaseFailed, 0, 0, 0, "boom"); s != "Connection failed: boom" {
		t.Fatal(s)
	}
	if s := consoleStatusText(phaseDisconnected, 0, 0, 0, ""); s != "Disconnected" {
		t.Fatal(s)
	}
	if s := consoleStatusText(phaseIdle, 0, 0, 0, "ignored"); s != "Not connected" {
		t.Fatal(s)
	}
	rapid.Check(t, func(rt *rapid.T) {
		reason := rapid.String().Draw(rt, "reason")
		suffix := reasonSuffix(reason)
		if reason == "" && suffix != "" {
			rt.Fatal("empty reason must give empty suffix")
		}
		if n := len([]rune(suffix)); n > 2+consoleMaxReason+3 {
			rt.Fatalf("suffix has %d runes", n)
		}
	})
	if _, isErr := consoleOverlay(phaseFailed, consolePlan{}, 0, "x"); !isErr {
		t.Fatal("failed overlay must be an error")
	}
	if txt, isErr := consoleOverlay(phaseIdle, consolePlan{notice: "N"}, 0, ""); txt != "N" || isErr {
		t.Fatal("idle overlay shows the plan notice")
	}
	if txt, _ := consoleOverlay(phaseConnected, consolePlan{notice: "N"}, 0, ""); txt != "" {
		t.Fatal("connected has no overlay")
	}
}

// --- consoleCtl with a fake VNC ---

type ccConn struct {
	w, h    int
	done    chan struct{}
	once    sync.Once
	closed  atomic.Int32
	mu      sync.Mutex
	err     error
	events  []string
	blockIn chan struct{} // when set, Key/Pointer block until closed
}

func newCCConn(w, h int) *ccConn { return &ccConn{w: w, h: h, done: make(chan struct{})} }

func (c *ccConn) Size() (int, int)      { return c.w, c.h }
func (c *ccConn) Snapshot() *image.RGBA { return image.NewRGBA(image.Rect(0, 0, c.w, c.h)) }
func (c *ccConn) Done() <-chan struct{} { return c.done }
func (c *ccConn) Err() error            { c.mu.Lock(); defer c.mu.Unlock(); return c.err }
func (c *ccConn) rec(s string)          { c.mu.Lock(); c.events = append(c.events, s); c.mu.Unlock() }
func (c *ccConn) log() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.events...)
}
func (c *ccConn) drop(err error) {
	c.mu.Lock()
	c.err = err
	c.mu.Unlock()
	c.once.Do(func() { close(c.done) })
}
func (c *ccConn) Close() error { c.closed.Add(1); c.once.Do(func() { close(c.done) }); return nil }
func (c *ccConn) Key(s uint32, d bool) error {
	if c.blockIn != nil {
		<-c.blockIn
	}
	c.rec(ccFmt("key", int(s), d))
	return nil
}
func (c *ccConn) Pointer(x, y int, b uint8) error {
	if c.blockIn != nil {
		<-c.blockIn
	}
	c.rec(ccFmt("ptr", x*1000+y, b))
	return nil
}

func ccFmt(kind string, v int, extra any) string {
	return kind + ":" + strings.TrimSpace(strings.Join([]string{itoa(v), toStr(extra)}, ","))
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b []byte
	for ; v > 0; v /= 10 {
		b = append([]byte{byte('0' + v%10)}, b...)
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}

func toStr(x any) string {
	switch v := x.(type) {
	case bool:
		if v {
			return "down"
		}
		return "up"
	case uint8:
		return itoa(int(v))
	}
	return "?"
}

type ccEnv struct {
	t      *testing.T
	ctl    *consoleCtl
	cancel context.CancelFunc
	mu     sync.Mutex
	conns  []*ccConn
	dials  atomic.Int32
	addrs  atomic.Int32
	failN  atomic.Int32 // the first failN dial attempts fail
	svcErr atomic.Pointer[error]
	block  chan struct{} // when set, dial blocks until ctx is done or closed
}

type ccSvc struct{ e *ccEnv }

func (s ccSvc) ConsoleAddr(int) (string, error) {
	s.e.addrs.Add(1)
	if p := s.e.svcErr.Load(); p != nil {
		return "", *p
	}
	return "127.0.0.1:5901", nil
}

func newCCEnv(t *testing.T, retryEvery, retryFor time.Duration) *ccEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	e := &ccEnv{t: t, cancel: cancel}
	e.ctl = newConsoleCtl(consoleDeps{
		svc: ccSvc{e}, log: slog.New(slog.NewTextHandler(io.Discard, nil)), ctx: ctx,
		post: func(func(widget.Context)) {}, retryEvery: retryEvery, retryFor: retryFor,
		dial: func(ctx context.Context, addr string, onUpdate func(), _ *slog.Logger) (consoleConn, error) {
			n := e.dials.Add(1)
			if e.block != nil {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-e.block:
				}
			}
			if n <= e.failN.Load() {
				return nil, errors.New("connection refused")
			}
			c := newCCConn(640, 400)
			e.mu.Lock()
			e.conns = append(e.conns, c)
			e.mu.Unlock()
			return c, nil
		},
	})
	t.Cleanup(cancel)
	return e
}

func (e *ccEnv) conn(i int) *ccConn {
	e.mu.Lock()
	defer e.mu.Unlock()
	if i >= len(e.conns) {
		return nil
	}
	return e.conns[i]
}

func (e *ccEnv) opened() int { e.mu.Lock(); defer e.mu.Unlock(); return len(e.conns) }

func (e *ccEnv) closedAll() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.conns {
		if c.closed.Load() < 1 {
			return false
		}
	}
	return true
}

func ccRunning(pid int) (model.VM, model.Status) {
	return ccVM("embedded"), model.Status{State: model.StateRunning, PID: pid}
}

func (e *ccEnv) show(pid int) {
	vm, st := ccRunning(pid)
	e.ctl.update(vm, st, true)
	e.ctl.setTabActive(true)
}

func TestConsoleCtlConnectsWhenRunning(t *testing.T) {
	e := newCCEnv(t, 5*time.Millisecond, 50*time.Millisecond)
	e.show(11)
	waitFor(t, "connected", func() bool { return e.ctl.view().phase == phaseConnected })
	if got := e.ctl.status.Get(); got != "Connected 640x400" {
		t.Fatalf("status = %q", got)
	}
	if e.ctl.offConn.Get() {
		t.Fatal("Ctrl+Alt+Del must be enabled while connected")
	}
	if e.ctl.snapshot() == nil {
		t.Fatal("snapshot nil while connected")
	}
}

func TestConsoleCtlWaitsForTabAndDisconnectsOnTabChange(t *testing.T) {
	e := newCCEnv(t, 5*time.Millisecond, 50*time.Millisecond)
	vm, st := ccRunning(11)
	e.ctl.update(vm, st, true)
	time.Sleep(50 * time.Millisecond)
	if e.dials.Load() != 0 {
		t.Fatal("dialled while the Console tab was hidden")
	}
	e.ctl.setTabActive(true)
	waitFor(t, "connected", func() bool { return e.ctl.view().phase == phaseConnected })
	e.ctl.setTabActive(false)
	waitFor(t, "conn closed", func() bool { return e.conn(0).closed.Load() >= 1 })
	if e.ctl.view().phase != phaseIdle || e.ctl.snapshot() != nil {
		t.Fatal("tab switch must return to idle without a framebuffer")
	}
	e.ctl.setTabActive(true)
	waitFor(t, "second connection", func() bool { return e.opened() == 2 })
}

func TestConsoleCtlRetriesThenSucceeds(t *testing.T) {
	e := newCCEnv(t, 3*time.Millisecond, 200*time.Millisecond)
	e.failN.Store(3)
	e.show(11)
	waitFor(t, "connected after retries", func() bool { return e.ctl.view().phase == phaseConnected })
	if got := e.dials.Load(); got != 4 {
		t.Fatalf("dial attempts = %d, want 4", got)
	}
}

func TestConsoleCtlRetriesThenFails(t *testing.T) {
	e := newCCEnv(t, 5*time.Millisecond, 20*time.Millisecond) // 5 attempts
	e.failN.Store(1 << 30)
	e.show(11)
	waitFor(t, "failed", func() bool { return e.ctl.view().phase == phaseFailed })
	v := e.ctl.view()
	if !strings.Contains(v.reason, "after 5 attempts") || !strings.Contains(v.reason, "connection refused") {
		t.Fatalf("reason = %q", v.reason)
	}
	time.Sleep(40 * time.Millisecond)
	if got := e.dials.Load(); got != 5 {
		t.Fatalf("dial attempts = %d, want exactly 5 (no endless retry)", got)
	}
	if !strings.HasPrefix(e.ctl.status.Get(), "Connection failed") || e.ctl.offReconn.Get() {
		t.Fatalf("status=%q offReconn=%v", e.ctl.status.Get(), e.ctl.offReconn.Get())
	}
	e.failN.Store(0)
	e.ctl.reconnect()
	waitFor(t, "reconnected", func() bool { return e.ctl.view().phase == phaseConnected })
}

func TestConsoleCtlServiceAddressErrorRetried(t *testing.T) {
	e := newCCEnv(t, 5*time.Millisecond, 15*time.Millisecond)
	err := errors.New("vm is not running")
	e.svcErr.Store(&err)
	e.show(11)
	waitFor(t, "failed", func() bool { return e.ctl.view().phase == phaseFailed })
	if !strings.Contains(e.ctl.view().reason, "vm is not running") || e.dials.Load() != 0 {
		t.Fatalf("reason=%q dials=%d", e.ctl.view().reason, e.dials.Load())
	}
}

func TestConsoleCtlDisconnectsWhenVMStops(t *testing.T) {
	e := newCCEnv(t, 5*time.Millisecond, 50*time.Millisecond)
	e.show(11)
	waitFor(t, "connected", func() bool { return e.ctl.view().phase == phaseConnected })
	vm, _ := ccRunning(11)
	e.ctl.update(vm, model.Status{State: model.StateStopped}, true)
	waitFor(t, "closed", func() bool { return e.conn(0).closed.Load() >= 1 })
	v := e.ctl.view()
	if v.phase != phaseIdle || !strings.Contains(v.plan.notice, "not running") {
		t.Fatalf("view = %+v", v)
	}
	e.ctl.update(vm, model.Status{State: model.StateStopped}, false)
	if !strings.Contains(e.ctl.view().plan.notice, "Select a VM") {
		t.Fatal("deselecting must show the selection hint")
	}
}

func TestConsoleCtlSameProcessKeepsSessionRestartReconnects(t *testing.T) {
	e := newCCEnv(t, 5*time.Millisecond, 50*time.Millisecond)
	e.show(11)
	waitFor(t, "connected", func() bool { return e.ctl.view().phase == phaseConnected })
	for i := 0; i < 5; i++ {
		e.show(11) // polling re-announces the same state
	}
	time.Sleep(30 * time.Millisecond)
	if e.dials.Load() != 1 || e.conn(0).closed.Load() != 0 {
		t.Fatalf("same process reconnected: dials=%d closed=%d", e.dials.Load(), e.conn(0).closed.Load())
	}
	e.show(22) // new QEMU process
	waitFor(t, "second session", func() bool { return e.opened() == 2 && e.ctl.view().phase == phaseConnected })
	if e.conn(0).closed.Load() < 1 {
		t.Fatal("old session not closed after restart")
	}
}

func TestConsoleCtlServerDropThenReconnect(t *testing.T) {
	e := newCCEnv(t, 5*time.Millisecond, 50*time.Millisecond)
	e.show(11)
	waitFor(t, "connected", func() bool { return e.ctl.view().phase == phaseConnected })
	e.conn(0).drop(errors.New("read message type: EOF"))
	waitFor(t, "disconnected", func() bool { return e.ctl.view().phase == phaseDisconnected })
	if !strings.Contains(e.ctl.status.Get(), "EOF") || !e.ctl.offConn.Get() {
		t.Fatalf("status = %q", e.ctl.status.Get())
	}
	if e.conn(0).closed.Load() < 1 {
		t.Fatal("dropped connection must still be closed")
	}
	e.ctl.reconnect()
	waitFor(t, "reconnected", func() bool { return e.opened() == 2 && e.ctl.view().phase == phaseConnected })
}

func TestConsoleCtlInputDelivery(t *testing.T) {
	e := newCCEnv(t, 5*time.Millisecond, 50*time.Millisecond)
	e.ctl.sendKeys([]keyOp{{'a', true}}) // not connected: silently dropped
	e.ctl.sendPointer(1, 1, 0)
	e.show(11)
	waitFor(t, "connected", func() bool { return e.ctl.view().phase == phaseConnected })
	e.ctl.sendKeys([]keyOp{{'a', true}, {'a', false}})
	e.ctl.sendKeys(nil)
	e.ctl.sendPointer(5, 7, ptrLeft)
	e.ctl.sendWheel(2, 3, ptrLeft, ptrWheelDown, 2)
	e.ctl.sendCtrlAltDel()
	want := 2 + 1 + 4 + len(ctrlAltDelOps)
	waitFor(t, "input delivered", func() bool { return len(e.conn(0).log()) == want })
	got := e.conn(0).log()
	if got[0] != "key:97,down" || got[1] != "key:97,up" || got[2] != "ptr:5007,1" {
		t.Fatalf("events = %v", got)
	}
	if got[3] != "ptr:2003,17" || got[4] != "ptr:2003,1" || got[5] != "ptr:2003,17" || got[6] != "ptr:2003,1" {
		t.Fatalf("wheel events = %v", got[3:7])
	}
	if got[7] != "key:"+itoa(int(vnc.KeyControlL))+",down" || got[len(got)-1] != "key:"+itoa(int(vnc.KeyControlL))+",up" {
		t.Fatalf("ctrl-alt-del = %v", got[7:])
	}
}

func TestConsoleCtlFullInputQueueNeverBlocks(t *testing.T) {
	e := newCCEnv(t, 5*time.Millisecond, 50*time.Millisecond)
	e.show(11)
	waitFor(t, "connected", func() bool { return e.ctl.view().phase == phaseConnected })
	gate := make(chan struct{})
	e.conn(0).blockIn = gate
	done := make(chan struct{})
	go func() {
		for i := 0; i < consoleInputQueue*4; i++ {
			e.ctl.sendPointer(i%100, 0, 0)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("UI thread blocked on a stuck connection")
	}
	close(gate)
}

func TestConsoleCtlStopDuringDial(t *testing.T) {
	e := newCCEnv(t, 5*time.Millisecond, 50*time.Millisecond)
	e.block = make(chan struct{})
	e.show(11)
	waitFor(t, "dialling", func() bool { return e.dials.Load() == 1 })
	if e.ctl.view().phase != phaseConnecting {
		t.Fatalf("phase = %v", e.ctl.view().phase)
	}
	e.ctl.setTabActive(false)
	time.Sleep(30 * time.Millisecond)
	if e.opened() != 0 || e.ctl.view().phase != phaseIdle {
		t.Fatalf("opened=%d phase=%v", e.opened(), e.ctl.view().phase)
	}
	if e.dials.Load() != 1 {
		t.Fatalf("a cancelled session kept dialling (%d)", e.dials.Load())
	}
}

func TestConsoleCtlAppShutdownClosesConnection(t *testing.T) {
	e := newCCEnv(t, 5*time.Millisecond, 50*time.Millisecond)
	e.show(11)
	waitFor(t, "connected", func() bool { return e.ctl.view().phase == phaseConnected })
	e.cancel()
	waitFor(t, "closed on app cancel", func() bool { return e.conn(0).closed.Load() >= 1 })
}

func TestConsoleCtlNoGoroutineLeakAcrossChurn(t *testing.T) {
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	base := runtime.NumGoroutine()
	e := newCCEnv(t, 2*time.Millisecond, 10*time.Millisecond)
	for i := 0; i < 30; i++ {
		e.show(100 + i)
		if i%3 == 0 {
			e.ctl.reconnect()
		}
		if i%5 == 0 {
			vm, _ := ccRunning(1)
			e.ctl.update(vm, model.Status{State: model.StateStopped}, true)
		}
		if i%7 == 0 && e.conn(0) != nil {
			e.conn(0).drop(errors.New("x"))
		}
	}
	e.ctl.setTabActive(false)
	e.cancel()
	waitFor(t, "all connections closed", e.closedAll)
	var n int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if n = runtime.NumGoroutine(); n <= base {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	buf := make([]byte, 1<<16)
	t.Fatalf("goroutines: before=%d after=%d\n%s", base, n, buf[:runtime.Stack(buf, true)])
}

// Hammer the controller from many goroutines (run with -race); every connection opened must be closed.
func TestConsoleCtlConcurrentUseClosesEveryConnection(t *testing.T) {
	e := newCCEnv(t, time.Millisecond, 4*time.Millisecond)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				switch (g + i) % 6 {
				case 0:
					e.show(i % 4)
				case 1:
					e.ctl.setTabActive(i%2 == 0)
				case 2:
					e.ctl.reconnect()
				case 3:
					vm, _ := ccRunning(1)
					e.ctl.update(vm, model.Status{State: model.StateStopped}, true)
				case 4:
					e.ctl.sendKeys([]keyOp{{'x', true}, {'x', false}})
					e.ctl.sendPointer(i, i, 1)
				case 5:
					_ = e.ctl.view()
					_ = e.ctl.snapshot()
					e.ctl.toggleFit()
				}
			}
		}()
	}
	wg.Wait()
	e.ctl.setTabActive(false)
	e.cancel()
	waitFor(t, "every opened connection closed", e.closedAll)
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, c := range e.conns {
		if n := c.closed.Load(); n != 1 {
			t.Errorf("conn %d closed %d times, want exactly 1", i, n)
		}
	}
}

func TestConsoleCtlToggleFitLabel(t *testing.T) {
	e := newCCEnv(t, time.Millisecond, 2*time.Millisecond)
	if !e.ctl.fit.Load() || e.ctl.fitLabel.Get() != "100%" {
		t.Fatal("initial fit state")
	}
	e.ctl.toggleFit()
	if e.ctl.fit.Load() || e.ctl.fitLabel.Get() != "Fit" {
		t.Fatal("after toggle")
	}
	e.ctl.toggleFit()
	if !e.ctl.fit.Load() {
		t.Fatal("toggle twice")
	}
}

// Clicking another tab while the console is captured moves focus, which calls
// SetFocused(false) under the context lock. Invalidating the widget there
// deadlocked the UI thread, so the repaint must be deferred to the UI queue.
func TestDropCaptureOnFocusLossDefersRedraw(t *testing.T) {
	var queue []func(widget.Context)
	ctl := newConsoleCtl(consoleDeps{
		svc: ccSvc{&ccEnv{}}, log: slog.New(slog.NewTextHandler(io.Discard, nil)), ctx: context.Background(),
		post: func(fn func(widget.Context)) { queue = append(queue, fn) },
	})
	scr := newConsoleScreen(ctl, nil)
	scr.captured = true
	scr.SetNeedsRedraw(false)
	queue = nil

	scr.SetFocused(false)

	if scr.captured {
		t.Fatal("focus loss must end the capture")
	}
	if scr.NeedsRedraw() {
		t.Fatal("SetFocused(false) invalidated the widget synchronously (deadlocks under Context.RequestFocus)")
	}
	if len(queue) != 1 {
		t.Fatalf("queued UI jobs = %d, want 1", len(queue))
	}
	queue[0](nil)
	if !scr.NeedsRedraw() {
		t.Fatal("queued job did not request a repaint")
	}
}

// Setting a signal inside Draw hung the UI thread when the guest changed
// resolution, so noteSize must only queue the status update.
func TestNoteSizeDefersPublishOutOfDraw(t *testing.T) {
	var queue []func(widget.Context)
	ctl := newConsoleCtl(consoleDeps{
		svc: ccSvc{&ccEnv{}}, log: slog.New(slog.NewTextHandler(io.Discard, nil)), ctx: context.Background(),
		post: func(fn func(widget.Context)) { queue = append(queue, fn) },
	})
	ctl.mu.Lock()
	ctl.phase, ctl.w, ctl.h = phaseConnected, 720, 400
	ctl.mu.Unlock()
	before := ctl.status.Get()

	ctl.noteSize(1280, 800)

	if got := ctl.status.Get(); got != before {
		t.Fatalf("status changed synchronously to %q", got)
	}
	if len(queue) == 0 {
		t.Fatal("no deferred publish queued")
	}
	for _, fn := range queue {
		fn(nil)
	}
	if got, want := ctl.status.Get(), "Connected 1280x800"; got != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
}
