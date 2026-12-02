package vnc

import (
	"bytes"
	"context"
	"crypto/des"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"log/slog"
	"math/bits"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// srvCfg scripts the fake RFB server used in handshake tests.
type srvCfg struct {
	version  string // 12 bytes, e.g. "RFB 003.008\n"
	secTypes []byte // offered security types (3.7+)
	sec33    uint32 // security type announced to a 3.3 client
	password string // expected VNC Auth password
	refuse   string // when set, refuse the connection with this reason
	w, h     int
	name     string
	nameLen  *uint32 // overrides the advertised desktop-name length
	reasonN  *uint32 // overrides the advertised refusal-reason length
}

func defaultCfg() srvCfg {
	return srvCfg{version: "RFB 003.008\n", secTypes: []byte{secNone}, sec33: secNone, w: 4, h: 4, name: "test"}
}

// hsInfo is what the fake server observed from the client during the handshake.
type hsInfo struct {
	clientVersion string
	chosen        byte
	authResp      []byte
	authOK        bool
	setPixel      []byte
	setEnc        []byte
	firstReq      []byte
}

// refAuth is an independent reference for the VNC Auth response (bits.Reverse8 instead of the client's loop).
func refAuth(password string, ch []byte) []byte {
	var key [8]byte
	copy(key[:], password)
	for i := range key {
		key[i] = bits.Reverse8(key[i])
	}
	blk, err := des.NewCipher(key[:])
	if err != nil {
		panic(err)
	}
	out := make([]byte, 16)
	blk.Encrypt(out[:8], ch[:8])
	blk.Encrypt(out[8:], ch[8:])
	return out
}

func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

func writeReason(w io.Writer, cfg srvCfg) error {
	n := uint32(len(cfg.refuse))
	if cfg.reasonN != nil {
		n = *cfg.reasonN
	}
	_, err := w.Write(append(be32(n), cfg.refuse...))
	return err
}

// readClientMsg reads exactly one client-to-server message.
func readClientMsg(r io.Reader) ([]byte, error) {
	var t [1]byte
	if _, err := io.ReadFull(r, t[:]); err != nil {
		return nil, err
	}
	msg := append([]byte(nil), t[0])
	read := func(n int) error {
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return err
		}
		msg = append(msg, b...)
		return nil
	}
	var err error
	switch t[0] {
	case 0:
		err = read(19)
	case 2:
		if err = read(3); err == nil {
			err = read(4 * int(binary.BigEndian.Uint16(msg[2:4])))
		}
	case 3:
		err = read(9)
	case 4:
		err = read(7)
	case 5:
		err = read(5)
	case 6:
		if err = read(7); err == nil {
			err = read(int(binary.BigEndian.Uint32(msg[4:8])))
		}
	default:
		err = fmt.Errorf("unknown client message type %d", t[0])
	}
	return msg, err
}

// serverHandshake plays the server side of the RFB handshake on c.
func serverHandshake(c net.Conn, cfg srvCfg) (hs hsInfo, err error) {
	if _, err = c.Write([]byte(cfg.version)); err != nil {
		return hs, err
	}
	var ver [12]byte
	if _, err = io.ReadFull(c, ver[:]); err != nil {
		return hs, err
	}
	hs.clientVersion = string(ver[:])
	minor := int(ver[10] - '0')
	if hs, err = serverSecurity(c, cfg, minor, hs); err != nil {
		return hs, err
	}
	var ci [1]byte
	if _, err = io.ReadFull(c, ci[:]); err != nil {
		return hs, err
	}
	if err = writeServerInit(c, cfg); err != nil {
		return hs, err
	}
	for _, dst := range []*[]byte{&hs.setPixel, &hs.setEnc, &hs.firstReq} {
		if *dst, err = readClientMsg(c); err != nil {
			return hs, err
		}
	}
	return hs, nil
}

func writeServerInit(c net.Conn, cfg srvCfg) error {
	b := binary.BigEndian.AppendUint16(nil, uint16(cfg.w))
	b = binary.BigEndian.AppendUint16(b, uint16(cfg.h))
	b = append(b, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0)
	n := uint32(len(cfg.name))
	if cfg.nameLen != nil {
		n = *cfg.nameLen
	}
	b = append(b, be32(n)...)
	_, err := c.Write(append(b, cfg.name...))
	return err
}

func serverSecurity(c net.Conn, cfg srvCfg, minor int, hs hsInfo) (hsInfo, error) {
	var chosen byte
	if minor == 3 {
		sec := cfg.sec33
		if cfg.refuse != "" {
			sec = 0
		}
		if _, err := c.Write(be32(sec)); err != nil {
			return hs, err
		}
		if sec == 0 {
			return hs, writeReason(c, cfg)
		}
		chosen = byte(sec)
	} else {
		types := cfg.secTypes
		if cfg.refuse != "" {
			types = nil
		}
		if _, err := c.Write(append([]byte{byte(len(types))}, types...)); err != nil {
			return hs, err
		}
		if len(types) == 0 {
			return hs, writeReason(c, cfg)
		}
		var b [1]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return hs, err
		}
		chosen = b[0]
	}
	hs.chosen = chosen
	return serverAuth(c, cfg, minor, hs)
}

func serverAuth(c net.Conn, cfg srvCfg, minor int, hs hsInfo) (hsInfo, error) {
	switch hs.chosen {
	case secNone:
		hs.authOK = true
		if minor >= 8 {
			_, err := c.Write(be32(0))
			return hs, err
		}
		return hs, nil
	case secVNCAuth:
		ch := []byte("0123456789abcdef")
		if _, err := c.Write(ch); err != nil {
			return hs, err
		}
		hs.authResp = make([]byte, 16)
		if _, err := io.ReadFull(c, hs.authResp); err != nil {
			return hs, err
		}
		hs.authOK = bytes.Equal(hs.authResp, refAuth(cfg.password, ch))
		if hs.authOK {
			_, err := c.Write(be32(0))
			return hs, err
		}
		if _, err := c.Write(be32(1)); err != nil {
			return hs, err
		}
		if minor >= 8 {
			if err := writeReason(c, srvCfg{refuse: "bad password"}); err != nil {
				return hs, err
			}
		}
		return hs, errors.New("auth failed")
	}
	return hs, fmt.Errorf("client chose unsupported security %d", hs.chosen)
}

// session is a connected Client plus the scripted server side.
type session struct {
	t   *testing.T
	c   *Client
	srv net.Conn
	hs  hsInfo

	mu       sync.Mutex
	msgs     [][]byte
	upd      chan struct{}
	sinkDone chan struct{}
}

func (s *session) onUpdate() {
	select {
	case s.upd <- struct{}{}:
	default:
	}
}

// dial connects a Client to a fake server over net.Pipe.
func dial(t *testing.T, cfg srvCfg, password string) (*session, error) {
	t.Helper()
	cli, srv := net.Pipe()
	s := &session{t: t, srv: srv, upd: make(chan struct{}, 4096), sinkDone: make(chan struct{})}
	type res struct {
		c   *Client
		err error
	}
	cc := make(chan res, 1)
	go func() {
		c, err := NewClient(context.Background(), cli, Options{Password: password, OnUpdate: s.onUpdate, Logger: quiet})
		cc <- res{c, err}
	}()
	hsc := make(chan error, 1)
	var hs hsInfo
	go func() {
		var err error
		hs, err = serverHandshake(srv, cfg)
		hsc <- err
	}()
	var r res
	select {
	case r = <-cc:
	case <-time.After(5 * time.Second):
		t.Fatal("NewClient did not return within 5s")
	}
	select {
	case <-hsc:
	case <-time.After(5 * time.Second):
		_ = srv.Close()
		t.Fatal("fake server handshake did not finish within 5s")
	}
	if r.err != nil {
		_ = srv.Close()
		close(s.sinkDone)
		return nil, r.err
	}
	s.c, s.hs = r.c, hs
	go s.sink()
	t.Cleanup(s.shutdown)
	return s, nil
}

func mustDial(t *testing.T, cfg srvCfg, password string) *session {
	t.Helper()
	s, err := dial(t, cfg, password)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return s
}

// sink records every client message so tests can assert on the wire bytes.
func (s *session) sink() {
	defer close(s.sinkDone)
	for {
		m, err := readClientMsg(s.srv)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.msgs = append(s.msgs, m)
		s.mu.Unlock()
	}
}

func (s *session) shutdown() {
	_ = s.c.Close()
	_ = s.srv.Close()
	<-s.sinkDone
}

// send writes raw server bytes without blocking the test when the client stops reading.
func (s *session) send(b []byte) {
	go func() { _, _ = s.srv.Write(b) }()
}

// sendSync writes and waits until the client consumed every byte.
func (s *session) sendSync(b []byte) {
	s.t.Helper()
	if _, err := s.srv.Write(b); err != nil {
		s.t.Fatalf("server write: %v", err)
	}
}

func (s *session) waitUpdate() {
	s.t.Helper()
	select {
	case <-s.upd:
	case <-time.After(3 * time.Second):
		s.t.Fatal("no framebuffer update within 3s")
	}
}

// waitMsg polls recorded client messages for one satisfying pred.
func (s *session) waitMsg(pred func([]byte) bool) []byte {
	s.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		for _, m := range s.msgs {
			if pred(m) {
				s.mu.Unlock()
				return m
			}
		}
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	s.t.Fatal("expected client message not seen within 3s")
	return nil
}

func (s *session) waitDone() {
	s.t.Helper()
	select {
	case <-s.c.Done():
	case <-time.After(3 * time.Second):
		s.t.Fatal("client did not terminate within 3s")
	}
}

// --- server message builders ---

func rectHdr(x, y, w, h int, enc int32) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(x))
	b = binary.BigEndian.AppendUint16(b, uint16(y))
	b = binary.BigEndian.AppendUint16(b, uint16(w))
	b = binary.BigEndian.AppendUint16(b, uint16(h))
	return binary.BigEndian.AppendUint32(b, uint32(enc))
}

func updateMsg(rects ...[]byte) []byte {
	b := binary.BigEndian.AppendUint16([]byte{msgUpdate, 0}, uint16(len(rects)))
	for _, r := range rects {
		b = append(b, r...)
	}
	return b
}

// rawRect encodes colours (R,G,B) as Raw pixels in the 32bpp B,G,R,X layout the client requested.
func rawRect(x, y, w, h int, rgb [][3]byte) []byte {
	b := rectHdr(x, y, w, h, encRaw)
	for _, c := range rgb {
		b = append(b, c[2], c[1], c[0], 0)
	}
	return b
}

func copyRect(x, y, w, h, sx, sy int) []byte {
	b := rectHdr(x, y, w, h, encCopyRect)
	b = binary.BigEndian.AppendUint16(b, uint16(sx))
	return binary.BigEndian.AppendUint16(b, uint16(sy))
}

func rgbAt(img *image.RGBA, x, y int) [3]byte {
	o := img.PixOffset(x, y)
	return [3]byte{img.Pix[o], img.Pix[o+1], img.Pix[o+2]}
}

// settledGoroutines waits for the goroutine count to drop to want or below.
func settledGoroutines(want int) (int, bool) {
	deadline := time.Now().Add(3 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= want {
			return n, true
		}
		if time.Now().After(deadline) {
			return n, false
		}
		time.Sleep(10 * time.Millisecond)
	}
}
