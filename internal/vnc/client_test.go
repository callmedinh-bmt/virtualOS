package vnc

import (
	"bytes"
	"context"
	"errors"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

func TestHandshakeVersions(t *testing.T) {
	cases := []struct {
		server, reply string
	}{
		{"RFB 003.003\n", "RFB 003.003\n"},
		{"RFB 003.005\n", "RFB 003.003\n"},
		{"RFB 003.006\n", "RFB 003.003\n"},
		{"RFB 003.007\n", "RFB 003.007\n"},
		{"RFB 003.008\n", "RFB 003.008\n"},
		{"RFB 003.889\n", "RFB 003.008\n"}, // RealVNC-style future minors fall back to 3.8
	}
	for _, c := range cases {
		t.Run(strings.TrimSpace(c.server), func(t *testing.T) {
			cfg := defaultCfg()
			cfg.version = c.server
			s := mustDial(t, cfg, "")
			if s.hs.clientVersion != c.reply {
				t.Fatalf("client replied %q, want %q", s.hs.clientVersion, c.reply)
			}
			if w, h := s.c.Size(); w != 4 || h != 4 {
				t.Fatalf("size %dx%d", w, h)
			}
		})
	}
}

func TestHandshakeRejectsBadVersions(t *testing.T) {
	for _, v := range []string{"RFB 004.000\n", "HELLO WORLD!", "RFB 003.00x\n", "RFB 003 008\n", "\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00", "RFB 002.008\n"} {
		cfg := defaultCfg()
		cfg.version = v
		if _, err := dial(t, cfg, ""); err == nil {
			t.Errorf("version %q accepted", v)
		}
	}
}

func TestSecurityNoneAllVersions(t *testing.T) {
	for _, v := range []string{"RFB 003.003\n", "RFB 003.007\n", "RFB 003.008\n"} {
		cfg := defaultCfg()
		cfg.version = v
		s := mustDial(t, cfg, "")
		if s.hs.chosen != secNone || !s.hs.authOK {
			t.Fatalf("%s: chosen=%d", v, s.hs.chosen)
		}
	}
}

func TestVNCAuthCorrectAndWrongPassword(t *testing.T) {
	for _, v := range []string{"RFB 003.003\n", "RFB 003.007\n", "RFB 003.008\n"} {
		cfg := defaultCfg()
		cfg.version, cfg.secTypes, cfg.sec33, cfg.password = v, []byte{secVNCAuth}, secVNCAuth, "s3cret"
		s := mustDial(t, cfg, "s3cret")
		if s.hs.chosen != secVNCAuth || !s.hs.authOK {
			t.Fatalf("%s: correct password rejected: %+v", v, s.hs)
		}
		if !bytes.Equal(s.hs.authResp, refAuth("s3cret", []byte("0123456789abcdef"))) {
			t.Fatalf("%s: DES response differs from reference", v)
		}
		if _, err := dial(t, cfg, "wrong"); err == nil || !strings.Contains(err.Error(), "authentication failed") {
			t.Fatalf("%s: wrong password err = %v", v, err)
		}
	}
}

func TestVNCAuthPasswordTruncatedToEightBytes(t *testing.T) {
	cfg := defaultCfg()
	cfg.secTypes, cfg.sec33, cfg.password = []byte{secVNCAuth}, secVNCAuth, "abcdefgh"
	mustDial(t, cfg, "abcdefghIJKLMN")
	cfg.password = "ab"
	mustDial(t, cfg, "ab") // shorter than 8 bytes is zero padded
}

func TestVNCAuthWithoutPasswordFails(t *testing.T) {
	cfg := defaultCfg()
	cfg.secTypes, cfg.sec33, cfg.password = []byte{secVNCAuth}, secVNCAuth, "x"
	for _, v := range []string{"RFB 003.003\n", "RFB 003.008\n"} {
		cfg.version = v
		if _, err := dial(t, cfg, ""); err == nil || !strings.Contains(err.Error(), "password") {
			t.Fatalf("%s: err = %v, want password error", v, err)
		}
	}
}

func TestSecurityChoicePreference(t *testing.T) {
	cfg := defaultCfg()
	cfg.secTypes, cfg.password = []byte{secNone, secVNCAuth}, "pw"
	if s := mustDial(t, cfg, ""); s.hs.chosen != secNone {
		t.Fatalf("no password: chose %d, want None", s.hs.chosen)
	}
	if s := mustDial(t, cfg, "pw"); s.hs.chosen != secVNCAuth {
		t.Fatalf("with password: chose %d, want VNC Auth", s.hs.chosen)
	}
}

func TestSecurityUnsupportedAndRefused(t *testing.T) {
	cfg := defaultCfg()
	cfg.secTypes = []byte{16, 18} // Tight / VeNCrypt only
	if _, err := dial(t, cfg, ""); err == nil || !strings.Contains(err.Error(), "no supported security") {
		t.Fatalf("unsupported types err = %v", err)
	}
	for _, v := range []string{"RFB 003.003\n", "RFB 003.008\n"} {
		cfg = defaultCfg()
		cfg.version, cfg.refuse = v, "too many connections"
		if _, err := dial(t, cfg, ""); err == nil || !strings.Contains(err.Error(), "too many connections") {
			t.Fatalf("%s: refusal err = %v", v, err)
		}
	}
}

func TestHostileRefusalReasonLength(t *testing.T) {
	huge := uint32(0xFFFFFFFF)
	cfg := defaultCfg()
	cfg.refuse, cfg.reasonN = "x", &huge
	before := heapAllocated()
	if _, err := dial(t, cfg, ""); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("err = %v, want reason too long", err)
	}
	assertAllocBelow(t, before, 32<<20)
}

func TestHostileServerInit(t *testing.T) {
	big := uint32(0xFFFFFFFF)
	cases := []struct {
		name    string
		w, h    int
		nameLen *uint32
	}{
		{"zero width", 0, 10, nil}, {"zero height", 10, 0, nil}, {"0x0", 0, 0, nil},
		{"65535x65535", 65535, 65535, nil}, {"16385x1", 16385, 1, nil},
		{"over pixel budget", 8193, 8192, nil}, {"16384x16384", 16384, 16384, nil},
		{"huge name length", 4, 4, &big},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := defaultCfg()
			cfg.w, cfg.h, cfg.nameLen = c.w, c.h, c.nameLen
			before := heapAllocated()
			if _, err := dial(t, cfg, ""); err == nil {
				t.Fatal("hostile ServerInit accepted")
			}
			assertAllocBelow(t, before, 32<<20)
		})
	}
}

func TestServerInitBoundaries(t *testing.T) {
	for _, d := range [][2]int{{1, 1}, {16384, 1}, {1, 16384}} {
		cfg := defaultCfg()
		cfg.w, cfg.h = d[0], d[1]
		s := mustDial(t, cfg, "")
		if w, h := s.c.Size(); w != d[0] || h != d[1] {
			t.Fatalf("size %dx%d, want %v", w, h, d)
		}
	}
}

func TestHandshakeSendsExpectedSetup(t *testing.T) {
	cfg := defaultCfg()
	cfg.w, cfg.h = 640, 480
	s := mustDial(t, cfg, "")
	wantPF := []byte{0, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0}
	if !bytes.Equal(s.hs.setPixel, wantPF) {
		t.Fatalf("SetPixelFormat = %v, want %v", s.hs.setPixel, wantPF)
	}
	wantEnc := []byte{2, 0, 0, 3, 0, 0, 0, 1, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0x21} // CopyRect, Raw, DesktopSize(-223)
	if !bytes.Equal(s.hs.setEnc, wantEnc) {
		t.Fatalf("SetEncodings = %v, want %v", s.hs.setEnc, wantEnc)
	}
	wantReq := []byte{3, 0, 0, 0, 0, 0, 0x02, 0x80, 0x01, 0xe0} // full request 640x480
	if !bytes.Equal(s.hs.firstReq, wantReq) {
		t.Fatalf("first request = %v, want %v", s.hs.firstReq, wantReq)
	}
}

func TestRawCopyRectDesktopSize(t *testing.T) {
	s := mustDial(t, defaultCfg(), "")
	red, green, blue, odd := [3]byte{255, 0, 0}, [3]byte{0, 255, 0}, [3]byte{0, 0, 255}, [3]byte{10, 20, 30}
	s.sendSync(updateMsg(rawRect(1, 1, 2, 2, [][3]byte{red, green, blue, odd})))
	s.waitUpdate()
	img := s.c.Snapshot()
	for p, want := range map[[2]int][3]byte{{1, 1}: red, {2, 1}: green, {1, 2}: blue, {2, 2}: odd, {0, 0}: {}, {3, 3}: {}} {
		if got := rgbAt(img, p[0], p[1]); got != want {
			t.Errorf("raw pixel %v = %v, want %v", p, got, want)
		}
	}
	for i := 3; i < len(img.Pix); i += 4 {
		if img.Pix[i] != 255 {
			t.Fatalf("alpha at %d = %d, want 255", i, img.Pix[i])
		}
	}
	s.sendSync(updateMsg(copyRect(0, 0, 2, 2, 1, 1)))
	s.waitUpdate()
	img = s.c.Snapshot()
	for p, want := range map[[2]int][3]byte{{0, 0}: red, {1, 0}: green, {0, 1}: blue, {1, 1}: odd} {
		if got := rgbAt(img, p[0], p[1]); got != want {
			t.Errorf("copyrect pixel %v = %v, want %v", p, got, want)
		}
	}
	s.sendSync(updateMsg(rectHdr(0, 0, 8, 6, encDesktopSize)))
	s.waitUpdate()
	if w, h := s.c.Size(); w != 8 || h != 6 {
		t.Fatalf("size after DesktopSize = %dx%d", w, h)
	}
	for i, v := range s.c.Snapshot().Pix {
		if (i%4 == 3) != (v == 255) || (i%4 != 3 && v != 0) {
			t.Fatalf("resized framebuffer not cleared at %d: %d", i, v)
		}
	}
	// A full (non-incremental) request for the new size must follow the resize.
	s.waitMsg(func(m []byte) bool {
		return m[0] == 3 && m[1] == 0 && m[8] == 0 && m[9] == 6 && m[6] == 0 && m[7] == 8
	})
}

func TestSnapshotIsACopy(t *testing.T) {
	s := mustDial(t, defaultCfg(), "")
	a := s.c.Snapshot()
	for i := range a.Pix {
		a.Pix[i] = 7
	}
	if b := s.c.Snapshot(); b.Pix[0] != 0 || b.Pix[3] != 255 {
		t.Fatal("mutating a Snapshot changed the client's framebuffer")
	}
}

func TestSkippableServerMessages(t *testing.T) {
	s := mustDial(t, defaultCfg(), "")
	cut := append([]byte{msgCutText, 0, 0, 0}, be32(100000)...)
	cut = append(cut, bytes.Repeat([]byte{'x'}, 100000)...)
	cmap := append([]byte{msgColourMap, 0, 0, 0, 0, 3}, make([]byte, 18)...)
	s.sendSync(cut)
	s.sendSync(cmap)
	s.sendSync([]byte{msgBell})
	s.sendSync(updateMsg(rawRect(0, 0, 1, 1, [][3]byte{{1, 2, 3}})))
	s.waitUpdate()
	if got := rgbAt(s.c.Snapshot(), 0, 0); got != [3]byte{1, 2, 3} {
		t.Fatalf("pixel after skipped messages = %v", got)
	}
	if s.c.Err() != nil {
		t.Fatalf("unexpected error %v", s.c.Err())
	}
}

func TestZeroSizedRectsAreHarmless(t *testing.T) {
	s := mustDial(t, defaultCfg(), "")
	var rects [][]byte
	for i := 0; i < 2000; i++ {
		rects = append(rects, rectHdr(4, 4, 0, 0, encRaw), rectHdr(0, 0, 0, 3, encRaw), append(rectHdr(2, 2, 2, 0, encCopyRect), 0, 0, 0, 0))
	}
	s.sendSync(updateMsg(rects...))
	s.waitUpdate()
	select {
	case <-s.c.Done():
		t.Fatalf("zero sized rects killed the session: %v", s.c.Err())
	default:
	}
}

func TestKeyAndPointerWireFormat(t *testing.T) {
	s := mustDial(t, defaultCfg(), "")
	check := func(want []byte) {
		t.Helper()
		s.waitMsg(func(m []byte) bool { return bytes.Equal(m, want) })
	}
	if err := s.c.Key(0x41, true); err != nil {
		t.Fatal(err)
	}
	check([]byte{4, 1, 0, 0, 0, 0, 0, 0x41})
	if err := s.c.Key(0xff0d, false); err != nil {
		t.Fatal(err)
	}
	check([]byte{4, 0, 0, 0, 0, 0, 0xff, 0x0d})
	if err := s.c.Key(0x01000000+0x20ac, true); err != nil {
		t.Fatal(err)
	}
	check([]byte{4, 1, 0, 0, 0x01, 0x00, 0x20, 0xac})
	if err := s.c.Pointer(10, 20, 5); err != nil {
		t.Fatal(err)
	}
	check([]byte{5, 5, 0, 10, 0, 20})
	if err := s.c.Pointer(-5, 70000, 0xff); err != nil {
		t.Fatal(err)
	}
	check([]byte{5, 0xff, 0, 0, 0xff, 0xff}) // coordinates clamp to 0..65535
}

func TestConcurrentInputNeverInterleavesMessages(t *testing.T) {
	s := mustDial(t, defaultCfg(), "")
	const n = 64
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.c.Key(uint32(0x100+i), true)
			_ = s.c.Pointer(i, i, uint8(i))
		}()
	}
	wg.Wait()
	seenKeys := map[uint32]bool{}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(seenKeys) < n {
		s.mu.Lock()
		for _, m := range s.msgs {
			if m[0] == 4 {
				seenKeys[uint32(m[4])<<24|uint32(m[5])<<16|uint32(m[6])<<8|uint32(m[7])] = true
			}
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	if len(seenKeys) != n {
		t.Fatalf("saw %d distinct key messages, want %d (framing corrupted?)", len(seenKeys), n)
	}
}

func TestInputAfterCloseFails(t *testing.T) {
	s := mustDial(t, defaultCfg(), "")
	if err := s.c.Close(); err != nil {
		t.Logf("first Close: %v", err)
	}
	if err := s.c.Key(1, true); err == nil {
		t.Fatal("Key after Close succeeded")
	}
	if err := s.c.Pointer(1, 1, 0); err == nil {
		t.Fatal("Pointer after Close succeeded")
	}
	if s.c.Err() != nil {
		t.Fatalf("deliberate Close must leave Err nil, got %v", s.c.Err())
	}
}

func TestCloseIdempotentConcurrentAndNoGoroutineLeak(t *testing.T) {
	runtime.GC()
	base := runtime.NumGoroutine()
	for round := 0; round < 5; round++ {
		s := mustDial(t, defaultCfg(), "")
		s.sendSync(updateMsg(rawRect(0, 0, 1, 1, [][3]byte{{9, 9, 9}})))
		s.waitUpdate()
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); _ = s.c.Close() }()
		}
		wg.Wait()
		_ = s.c.Close()
		select {
		case <-s.c.Done():
		default:
			t.Fatal("Done not closed after Close returned")
		}
		_ = s.srv.Close()
		<-s.sinkDone
	}
	if n, ok := settledGoroutines(base); !ok {
		buf := make([]byte, 1<<16)
		t.Fatalf("goroutines leaked: before=%d after=%d\n%s", base, n, buf[:runtime.Stack(buf, true)])
	}
}

func TestContextCancelClosesSession(t *testing.T) {
	cli, srv := net.Pipe()
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	type res struct {
		c   *Client
		err error
	}
	cc := make(chan res, 1)
	go func() {
		c, err := NewClient(ctx, cli, Options{Logger: quiet})
		cc <- res{c, err}
	}()
	go func() { _, _ = serverHandshake(srv, defaultCfg()) }()
	r := <-cc
	if r.err != nil {
		t.Fatal(r.err)
	}
	go func() { _, _ = bytes.NewReader(nil).WriteTo(nopWriter{}); drain(srv) }()
	cancel()
	select {
	case <-r.c.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not end the session")
	}
	if r.c.Err() != nil {
		t.Fatalf("ctx cancel is a deliberate close, Err = %v", r.c.Err())
	}
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

func drain(c net.Conn) {
	buf := make([]byte, 4096)
	for {
		if _, err := c.Read(buf); err != nil {
			return
		}
	}
}

func TestHandshakeHonoursContextDeadline(t *testing.T) {
	cli, srv := net.Pipe() // the server never answers
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := NewClient(ctx, cli, Options{Logger: quiet})
	if err == nil {
		t.Fatal("silent server accepted")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("handshake took %v despite 150ms deadline", d)
	}
}

func TestHandshakeCancelledContext(t *testing.T) {
	cli, srv := net.Pipe()
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	done := make(chan error, 1)
	go func() { _, err := NewClient(ctx, cli, Options{Logger: quiet}); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("NewClient hung after cancel")
	}
}

func TestOnUpdateCalledPerUpdate(t *testing.T) {
	s := mustDial(t, defaultCfg(), "")
	for i := 0; i < 5; i++ {
		s.sendSync(updateMsg())
		s.waitUpdate()
	}
}

func TestDialTCPLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		if _, err := serverHandshake(c, defaultCfg()); err == nil {
			drain(c)
		}
	}()
	cl, err := Dial(context.Background(), ln.Addr().String(), Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if w, h := cl.Size(); w != 4 || h != 4 {
		t.Fatalf("size %dx%d", w, h)
	}
	_ = cl.Close()
	if _, err := Dial(context.Background(), "127.0.0.1:1", Options{Logger: quiet}); err == nil {
		t.Fatal("dial to a closed port succeeded")
	}
}

// --- hostile servers after a successful handshake ---

func TestHostileMessagesTerminateCleanly(t *testing.T) {
	big := be32(0xFFFFFFFF)
	cases := map[string][]byte{
		"desktopsize 0x0":              updateMsg(rectHdr(0, 0, 0, 0, encDesktopSize)),
		"desktopsize width 0":          updateMsg(rectHdr(0, 0, 0, 10, encDesktopSize)),
		"desktopsize 65535x65535":      updateMsg(rectHdr(0, 0, 65535, 65535, encDesktopSize)),
		"desktopsize 16384x16384":      updateMsg(rectHdr(0, 0, 16384, 16384, encDesktopSize)),
		"desktopsize over budget":      updateMsg(rectHdr(0, 0, 8193, 8192, encDesktopSize)),
		"raw outside":                  updateMsg(rawRect(3, 3, 2, 2, make([][3]byte, 4))),
		"raw far outside":              updateMsg(rectHdr(65535, 65535, 65535, 65535, encRaw)),
		"raw wider than fb":            updateMsg(rectHdr(0, 0, 5, 1, encRaw)),
		"copyrect dest outside":        updateMsg(append(rectHdr(3, 3, 2, 2, encCopyRect), 0, 0, 0, 0)),
		"copyrect source outside":      updateMsg(copyRect(0, 0, 2, 2, 3, 3)),
		"copyrect source far":          updateMsg(copyRect(0, 0, 1, 1, 65535, 65535)),
		"unknown encoding hextile":     updateMsg(rectHdr(0, 0, 1, 1, 5)),
		"unknown encoding tight":       updateMsg(rectHdr(0, 0, 1, 1, 7)),
		"unknown encoding negative":    updateMsg(rectHdr(0, 0, 1, 1, -1)),
		"unknown encoding max":         updateMsg(rectHdr(0, 0, 1, 1, 0x7fffffff)),
		"unknown message type":         {0xFF},
		"client-only message type":     {4, 0, 0, 0},
		"cut text huge length":         append([]byte{msgCutText, 0, 0, 0}, big...),
		"cut text length then EOF":     append([]byte{msgCutText, 0, 0, 0}, be32(1<<20)...),
		"colour map then EOF":          {msgColourMap, 0, 0, 0, 0, 0xff, 0xff},
		"raw truncated":                append(rectHdr(0, 0, 4, 4, encRaw), 1, 2, 3),
		"update header truncated":      {msgUpdate, 0, 0xff},
		"65535 rects then nothing":     {msgUpdate, 0, 0xff, 0xff},
		"rect after valid bad rect":    updateMsg(rawRect(0, 0, 1, 1, [][3]byte{{1, 1, 1}}), rectHdr(9, 9, 9, 9, encRaw)),
		"copyrect truncated":           append(rectHdr(0, 0, 1, 1, encCopyRect), 0, 0),
		"update with 0xffff bad rects": append([]byte{msgUpdate, 0, 0xff, 0xff}, bytes.Repeat(rectHdr(60000, 60000, 1, 1, encRaw), 3)...),
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			s := mustDial(t, defaultCfg(), "")
			before := heapAllocated()
			s.send(payload)
			if name == "raw truncated" || name == "copyrect truncated" || name == "cut text length then EOF" ||
				name == "colour map then EOF" || name == "update header truncated" || name == "65535 rects then nothing" {
				time.Sleep(20 * time.Millisecond)
				_ = s.srv.Close() // server vanishes mid-message
			}
			s.waitDone()
			if s.c.Err() == nil {
				t.Fatal("session ended without an error")
			}
			if w, h := s.c.Size(); (w != 4 || h != 4) && !strings.Contains(name, "desktopsize") {
				t.Fatalf("framebuffer changed to %dx%d", w, h)
			}
			if w, h := s.c.Size(); w*h > maxPixels || w <= 0 || h <= 0 {
				t.Fatalf("invalid framebuffer %dx%d survived", w, h)
			}
			assertAllocBelow(t, before, 32<<20)
			closed := make(chan struct{})
			go func() { _ = s.c.Close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(3 * time.Second):
				t.Fatal("Close hung after hostile input")
			}
		})
	}
}

func TestOutOfBoundsRectLeavesFramebufferUntouched(t *testing.T) {
	s := mustDial(t, defaultCfg(), "")
	s.sendSync(updateMsg(rawRect(0, 0, 1, 1, [][3]byte{{200, 100, 50}})))
	s.waitUpdate()
	s.send(updateMsg(copyRect(0, 0, 4, 4, 1, 1)))
	s.waitDone()
	if got := rgbAt(s.c.Snapshot(), 0, 0); got != [3]byte{200, 100, 50} {
		t.Fatalf("pixel clobbered by rejected copyrect: %v", got)
	}
}

func TestCloseWhileServerStalledMidRect(t *testing.T) {
	s := mustDial(t, defaultCfg(), "")
	s.sendSync(append(updateMsg()[:0:0], append([]byte{msgUpdate, 0, 0, 1}, rectHdr(0, 0, 4, 4, encRaw)...)...))
	time.Sleep(30 * time.Millisecond)
	done := make(chan struct{})
	go func() { _ = s.c.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close hung while the reader waited for pixel data")
	}
}

func TestServerDisconnectBetweenMessagesSetsErr(t *testing.T) {
	s := mustDial(t, defaultCfg(), "")
	_ = s.srv.Close()
	s.waitDone()
	if s.c.Err() == nil {
		t.Fatal("EOF must surface as Err")
	}
}

func TestRandomGarbageNeverPanicsOrHangs(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		data := rapid.SliceOfN(rapid.Byte(), 0, 600).Draw(rt, "garbage")
		c := newBare(data, 6, 5)
		done := make(chan error, 1)
		go func() { done <- c.serve() }()
		select {
		case err := <-done:
			if err == nil {
				rt.Fatal("serve returned nil on a finite stream")
			}
		case <-time.After(2 * time.Second):
			rt.Fatalf("serve hung on %x", data)
		}
		w, h := c.Size()
		if w <= 0 || h <= 0 || w*h > maxPixels {
			rt.Fatalf("framebuffer %dx%d after garbage", w, h)
		}
		if len(c.fb.Pix) != w*h*4 {
			rt.Fatalf("pix length %d != %d", len(c.fb.Pix), w*h*4)
		}
	})
}

// A reference model of Raw and CopyRect (including overlapping copies) against the decoder.
func TestRawCopyRectMatchReferenceModel(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		w := rapid.IntRange(1, 12).Draw(rt, "w")
		h := rapid.IntRange(1, 12).Draw(rt, "h")
		model := make([][3]byte, w*h)
		var stream []byte
		for i, n := 0, rapid.IntRange(1, 15).Draw(rt, "ops"); i < n; i++ {
			rw := rapid.IntRange(0, w).Draw(rt, "rw")
			rh := rapid.IntRange(0, h).Draw(rt, "rh")
			x := rapid.IntRange(0, w-rw).Draw(rt, "x")
			y := rapid.IntRange(0, h-rh).Draw(rt, "y")
			if rapid.Bool().Draw(rt, "raw") {
				flat := rapid.SliceOfN(rapid.Byte(), 3*rw*rh, 3*rw*rh).Draw(rt, "px")
				px := make([][3]byte, rw*rh)
				for j := range px {
					px[j] = [3]byte{flat[3*j], flat[3*j+1], flat[3*j+2]}
				}
				stream = append(stream, updateMsg(rawRect(x, y, rw, rh, px))...)
				for j, c := range px {
					model[(y+j/rw)*w+x+j%rw] = c
				}
				continue
			}
			sx := rapid.IntRange(0, w-rw).Draw(rt, "sx")
			sy := rapid.IntRange(0, h-rh).Draw(rt, "sy")
			stream = append(stream, updateMsg(copyRect(x, y, rw, rh, sx, sy))...)
			src := make([][3]byte, 0, rw*rh)
			for r := 0; r < rh; r++ {
				for q := 0; q < rw; q++ {
					src = append(src, model[(sy+r)*w+sx+q])
				}
			}
			for j, c := range src {
				model[(y+j/max(rw, 1))*w+x+j%max(rw, 1)] = c
			}
		}
		c := newBare(stream, w, h)
		if err := c.serve(); err == nil || !strings.Contains(err.Error(), "EOF") {
			rt.Fatalf("serve = %v, want EOF at end of stream", err)
		}
		img := c.Snapshot()
		for yy := 0; yy < h; yy++ {
			for xx := 0; xx < w; xx++ {
				if got := rgbAt(img, xx, yy); got != model[yy*w+xx] {
					rt.Fatalf("pixel %d,%d = %v, want %v", xx, yy, got, model[yy*w+xx])
				}
			}
		}
	})
}
