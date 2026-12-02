package fake

import (
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"io"
	"net"
	"sync"
	"sync/atomic"
)

// rfbServer is a minimal RFB 3.8 server (no authentication, Raw encoding) that
// shows a test pattern with a square following the pointer and one bar per key
// press. It lets the embedded console be exercised without QEMU.
type rfbServer struct {
	ln   net.Listener
	name string

	ver     atomic.Uint64 // bumped on every input event so idle clients get an update
	mu      sync.Mutex
	conns   map[*rfbConn]struct{}
	closed  bool
	ptrX    int
	ptrY    int
	buttons uint8
	keys    int
}

const (
	rfbWidth  = 800
	rfbHeight = 600
	maxBars   = 60
)

func newRFBServer(name string) (*rfbServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("fake vnc listen: %w", err)
	}
	r := &rfbServer{ln: ln, name: name, conns: map[*rfbConn]struct{}{}}
	go r.acceptLoop()
	return r, nil
}

// Addr is the loopback host:port to dial.
func (r *rfbServer) Addr() string { return r.ln.Addr().String() }

// Close stops listening and drops every client.
func (r *rfbServer) Close() error {
	r.mu.Lock()
	r.closed = true
	conns := make([]*rfbConn, 0, len(r.conns))
	for c := range r.conns {
		conns = append(conns, c)
	}
	r.mu.Unlock()
	err := r.ln.Close()
	for _, c := range conns {
		_ = c.conn.Close()
	}
	return err
}

func (r *rfbServer) acceptLoop() {
	for {
		nc, err := r.ln.Accept()
		if err != nil {
			return // listener closed
		}
		c := &rfbConn{srv: r, conn: nc, pf: defaultPixelFormat(), sent: ^uint64(0)}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			_ = nc.Close()
			return
		}
		r.conns[c] = struct{}{}
		r.mu.Unlock()
		go c.serve()
	}
}

// input records a pointer/key change and wakes clients waiting for an update.
func (r *rfbServer) input(f func()) {
	r.mu.Lock()
	f()
	conns := make([]*rfbConn, 0, len(r.conns))
	for c := range r.conns {
		conns = append(conns, c)
	}
	r.mu.Unlock()
	r.ver.Add(1)
	for _, c := range conns {
		c.flush(false)
	}
}

// frame draws the current test pattern.
func (r *rfbServer) frame() *image.RGBA {
	r.mu.Lock()
	px, py, btn, keys := r.ptrX, r.ptrY, r.buttons, r.keys
	r.mu.Unlock()
	img := image.NewRGBA(image.Rect(0, 0, rfbWidth, rfbHeight))
	for y := 0; y < rfbHeight; y++ {
		for x := 0; x < rfbWidth; x++ {
			g := uint8(40 + (x*60/rfbWidth + y*60/rfbHeight))
			if (x/50+y/50)%2 == 0 {
				g += 12
			}
			img.SetRGBA(x, y, color.RGBA{R: g / 2, G: g, B: g + 40, A: 255})
		}
	}
	fill(img, image.Rect(0, 0, rfbWidth, 28), color.RGBA{R: 20, G: 24, B: 40, A: 255})
	for i := 0; i < min(keys, maxBars); i++ {
		fill(img, image.Rect(8+i*12, 8, 16+i*12, 20), color.RGBA{R: 240, G: 200, B: 60, A: 255})
	}
	c := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	if btn != 0 {
		c = color.RGBA{R: 255, G: 60, B: 60, A: 255}
	}
	fill(img, image.Rect(px-8, py-8, px+8, py+8), c)
	return img
}

func fill(img *image.RGBA, r image.Rectangle, c color.RGBA) {
	r = r.Intersect(img.Bounds())
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			img.SetRGBA(x, y, c)
		}
	}
}

// pixelFormat is the client's requested true-colour layout.
type pixelFormat struct {
	bpp                 int
	bigEndian           bool
	rMax, gMax, bMax    uint32
	rShift, gShift, bSh uint32
}

func defaultPixelFormat() pixelFormat {
	return pixelFormat{bpp: 32, rMax: 255, gMax: 255, bMax: 255, rShift: 16, gShift: 8, bSh: 0}
}

type rfbConn struct {
	srv  *rfbServer
	conn net.Conn

	mu      sync.Mutex // guards pf, pending, sent and writes
	pf      pixelFormat
	pending bool
	sent    uint64
}

func (c *rfbConn) serve() {
	defer func() {
		_ = c.conn.Close()
		c.srv.mu.Lock()
		delete(c.srv.conns, c)
		c.srv.mu.Unlock()
	}()
	if err := c.handshake(); err != nil {
		return
	}
	for {
		if err := c.readMessage(); err != nil {
			return
		}
	}
}

func (c *rfbConn) handshake() error {
	buf := make([]byte, 12)
	if _, err := io.WriteString(c.conn, "RFB 003.008\n"); err != nil {
		return err
	}
	if _, err := io.ReadFull(c.conn, buf); err != nil {
		return err
	}
	if _, err := c.conn.Write([]byte{1, 1}); err != nil { // one security type: None
		return err
	}
	if _, err := io.ReadFull(c.conn, buf[:1]); err != nil {
		return err
	}
	if _, err := c.conn.Write([]byte{0, 0, 0, 0}); err != nil { // SecurityResult OK
		return err
	}
	if _, err := io.ReadFull(c.conn, buf[:1]); err != nil { // ClientInit
		return err
	}
	return c.writeServerInit()
}

func (c *rfbConn) writeServerInit() error {
	name := c.srv.name
	b := make([]byte, 24+len(name))
	binary.BigEndian.PutUint16(b[0:], rfbWidth)
	binary.BigEndian.PutUint16(b[2:], rfbHeight)
	b[4], b[5], b[6], b[7] = 32, 24, 0, 1 // bpp, depth, little-endian, true colour
	binary.BigEndian.PutUint16(b[8:], 255)
	binary.BigEndian.PutUint16(b[10:], 255)
	binary.BigEndian.PutUint16(b[12:], 255)
	b[14], b[15], b[16] = 16, 8, 0
	binary.BigEndian.PutUint32(b[20:], uint32(len(name)))
	copy(b[24:], name)
	_, err := c.conn.Write(b)
	return err
}

func (c *rfbConn) readMessage() error {
	var t [1]byte
	if _, err := io.ReadFull(c.conn, t[:]); err != nil {
		return err
	}
	switch t[0] {
	case 0:
		return c.readSetPixelFormat()
	case 2:
		return c.skipSetEncodings()
	case 3:
		return c.readUpdateRequest()
	case 4:
		return c.readKey()
	case 5:
		return c.readPointer()
	case 6:
		return c.skipCutText()
	}
	return fmt.Errorf("fake vnc: unknown message %d", t[0])
}

func (c *rfbConn) readSetPixelFormat() error {
	b := make([]byte, 19)
	if _, err := io.ReadFull(c.conn, b); err != nil {
		return err
	}
	p := b[3:]
	if p[3] == 0 {
		return fmt.Errorf("fake vnc: palette pixel formats are not supported")
	}
	c.mu.Lock()
	c.pf = pixelFormat{
		bpp: int(p[0]), bigEndian: p[2] != 0,
		rMax: uint32(binary.BigEndian.Uint16(p[4:])), gMax: uint32(binary.BigEndian.Uint16(p[6:])),
		bMax:   uint32(binary.BigEndian.Uint16(p[8:])),
		rShift: uint32(p[10]), gShift: uint32(p[11]), bSh: uint32(p[12]),
	}
	c.mu.Unlock()
	return nil
}

func (c *rfbConn) skipSetEncodings() error {
	b := make([]byte, 3)
	if _, err := io.ReadFull(c.conn, b); err != nil {
		return err
	}
	_, err := io.CopyN(io.Discard, c.conn, int64(binary.BigEndian.Uint16(b[1:]))*4)
	return err
}

func (c *rfbConn) skipCutText() error {
	b := make([]byte, 7)
	if _, err := io.ReadFull(c.conn, b); err != nil {
		return err
	}
	_, err := io.CopyN(io.Discard, c.conn, int64(binary.BigEndian.Uint32(b[3:])))
	return err
}

func (c *rfbConn) readUpdateRequest() error {
	b := make([]byte, 9)
	if _, err := io.ReadFull(c.conn, b); err != nil {
		return err
	}
	c.mu.Lock()
	c.pending = true
	c.mu.Unlock()
	c.flush(b[0] == 0)
	return nil
}

func (c *rfbConn) readKey() error {
	b := make([]byte, 7)
	if _, err := io.ReadFull(c.conn, b); err != nil {
		return err
	}
	if b[0] == 1 { // key down
		c.srv.input(func() { c.srv.keys++ })
	}
	return nil
}

func (c *rfbConn) readPointer() error {
	b := make([]byte, 5)
	if _, err := io.ReadFull(c.conn, b); err != nil {
		return err
	}
	mask := b[0]
	x, y := int(binary.BigEndian.Uint16(b[1:])), int(binary.BigEndian.Uint16(b[3:]))
	c.srv.input(func() { c.srv.ptrX, c.srv.ptrY, c.srv.buttons = x, y, mask })
	return nil
}

// flush sends a full-frame update if one was requested and something changed (or force).
func (c *rfbConn) flush(force bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ver := c.srv.ver.Load()
	if !c.pending || (!force && ver == c.sent) {
		return
	}
	c.pending, c.sent = false, ver
	if _, err := c.conn.Write(encodeUpdate(c.srv.frame(), c.pf)); err != nil {
		_ = c.conn.Close()
	}
}

// encodeUpdate builds a FramebufferUpdate with one Raw rectangle.
func encodeUpdate(img *image.RGBA, pf pixelFormat) []byte {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	bytesPP := pf.bpp / 8
	out := make([]byte, 16+w*h*bytesPP)
	out[2], out[3] = 0, 1 // one rectangle
	binary.BigEndian.PutUint16(out[8:], uint16(w))
	binary.BigEndian.PutUint16(out[10:], uint16(h))
	o := 16
	for i := 0; i < w*h; i++ {
		p := img.Pix[i*4:]
		v := uint32(p[0])*pf.rMax/255<<pf.rShift | uint32(p[1])*pf.gMax/255<<pf.gShift | uint32(p[2])*pf.bMax/255<<pf.bSh
		for k := 0; k < bytesPP; k++ {
			shift := uint(8 * k)
			if pf.bigEndian {
				shift = uint(8 * (bytesPP - 1 - k))
			}
			out[o+k] = byte(v >> shift)
		}
		o += bytesPP
	}
	return out
}
