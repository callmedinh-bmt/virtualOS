// Package vnc là client VNC (RFB 3.3/3.7/3.8) viết thuần Go để nhúng màn hình VM QEMU.
//
// Tự viết thay vì bọc thư viện: kward/go-vnc và mitchellh/go-vnc (archive) không
// hỗ trợ CopyRect/DesktopSize đầy đủ hoặc đã ngừng bảo trì, amitbet/vnc2video
// kéo theo nhiều phụ thuộc (ffmpeg/video) không cần thiết. Phần cần thiết cho
// QEMU (None/VNC Auth, Raw, CopyRect, DesktopSize) chỉ khoảng vài trăm dòng.
package vnc

import (
	"bufio"
	"context"
	"crypto/des" //nolint:gosec // VNC Auth bắt buộc dùng DES theo đặc tả RFB
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxDim          = 16384
	maxPixels       = 64 << 20 // 64M pixel = 256MB RGBA; chặn server độc hại ép cấp phát lớn
	maxNameLen      = 4096
	maxCutTextLen   = 16 << 20
	maxReasonLen    = 4096
	maxSecTypes     = 255
	handshakeTO     = 15 * time.Second
	writeTO         = 5 * time.Second
	minUpdateGap    = time.Second / 30
	encRaw          = 0
	encCopyRect     = 1
	encDesktopSize  = -223
	msgUpdate       = 0
	msgColourMap    = 1
	msgBell         = 2
	msgCutText      = 3
	secNone         = 1
	secVNCAuth      = 2
	maxPointerCoord = 0xFFFF
)

// Options cấu hình kết nối VNC.
type Options struct {
	Password string
	// OnUpdate được gọi sau mỗi lần framebuffer đổi, từ goroutine đọc; không được block.
	OnUpdate func()
	Logger   *slog.Logger
}

// Client là một phiên VNC đang kết nối.
type Client struct {
	conn net.Conn
	rd   *bufio.Reader
	log  *slog.Logger
	opts Options

	wmu sync.Mutex // bảo vệ ghi socket

	fbMu sync.RWMutex
	fb   *image.RGBA

	needFull atomic.Bool
	want     chan struct{}
	quit     chan struct{}
	done     chan struct{}
	reqDone  chan struct{}

	stopOnce sync.Once
	errMu    sync.Mutex
	err      error
	closed   atomic.Bool
}

// Dial kết nối TCP tới addr rồi bắt tay RFB. ctx hủy sẽ đóng kết nối.
func Dial(ctx context.Context, addr string, opts Options) (*Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("vnc: dial %s: %w", addr, err)
	}
	return NewClient(ctx, conn, opts)
}

// NewClient bắt tay RFB trên conn có sẵn (dùng cho test với net.Pipe).
// Khi lỗi, conn được đóng.
func NewClient(ctx context.Context, conn net.Conn, opts Options) (*Client, error) {
	lg := opts.Logger
	if lg == nil {
		lg = slog.Default()
	}
	c := &Client{
		conn:    conn,
		rd:      bufio.NewReaderSize(conn, 64<<10),
		log:     lg.With("module", "vnc"),
		opts:    opts,
		want:    make(chan struct{}, 1),
		quit:    make(chan struct{}),
		done:    make(chan struct{}),
		reqDone: make(chan struct{}),
	}
	if err := c.handshakeCtx(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	w, h := c.Size()
	c.log.Info("vnc connected", "width", w, "height", h)
	go c.readLoop()
	go c.requestLoop()
	go c.watchCtx(ctx)
	return c, nil
}

// handshakeCtx chạy handshake với deadline và hủy theo ctx.
func (c *Client) handshakeCtx(ctx context.Context) error {
	deadline := time.Now().Add(handshakeTO)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	if err := c.conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("vnc: set deadline: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = c.conn.Close() })
	err := c.handshake()
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("vnc: handshake: %w", ctx.Err())
		}
		return fmt.Errorf("vnc: handshake: %w", err)
	}
	return c.conn.SetDeadline(time.Time{})
}

func (c *Client) watchCtx(ctx context.Context) {
	select {
	case <-ctx.Done():
		_ = c.Close()
	case <-c.quit:
	}
}

// handshake: version, security, init, SetPixelFormat, SetEncodings, request đầu.
func (c *Client) handshake() error {
	minor, err := c.negotiateVersion()
	if err != nil {
		return err
	}
	if err := c.negotiateSecurity(minor); err != nil {
		return err
	}
	if _, err := c.conn.Write([]byte{1}); err != nil { // ClientInit: shared
		return fmt.Errorf("write ClientInit: %w", err)
	}
	if err := c.readServerInit(); err != nil {
		return err
	}
	if err := c.sendSetup(); err != nil {
		return err
	}
	w, h := c.Size()
	return c.sendUpdateRequest(false, w, h)
}

func (c *Client) negotiateVersion() (int, error) {
	var ver [12]byte
	if _, err := io.ReadFull(c.rd, ver[:]); err != nil {
		return 0, fmt.Errorf("read version: %w", err)
	}
	major, errM := strconv.Atoi(string(ver[4:7]))
	minor, errN := strconv.Atoi(string(ver[8:11]))
	if string(ver[:4]) != "RFB " || ver[7] != '.' || errM != nil || errN != nil || major != 3 {
		return 0, fmt.Errorf("unsupported server version %q", string(ver[:]))
	}
	use := 3
	switch {
	case minor >= 8:
		use = 8
	case minor == 7:
		use = 7
	}
	reply := fmt.Sprintf("RFB 003.%03d\n", use)
	if _, err := c.conn.Write([]byte(reply)); err != nil {
		return 0, fmt.Errorf("write version: %w", err)
	}
	return use, nil
}

func (c *Client) negotiateSecurity(minor int) error {
	var chosen byte
	if minor >= 7 {
		n, err := c.rd.ReadByte()
		if err != nil {
			return fmt.Errorf("read security count: %w", err)
		}
		if n == 0 {
			return c.failReason("server refused connection")
		}
		types := make([]byte, int(n))
		if _, err := io.ReadFull(c.rd, types); err != nil {
			return fmt.Errorf("read security types: %w", err)
		}
		if chosen, err = pickSecurity(types, c.opts.Password != ""); err != nil {
			return err
		}
		if _, err := c.conn.Write([]byte{chosen}); err != nil {
			return fmt.Errorf("write security type: %w", err)
		}
	} else {
		var t uint32
		if err := binary.Read(c.rd, binary.BigEndian, &t); err != nil {
			return fmt.Errorf("read security type: %w", err)
		}
		if t == 0 {
			return c.failReason("server refused connection")
		}
		chosen = byte(t)
	}
	return c.authenticate(chosen, minor)
}

func pickSecurity(types []byte, havePassword bool) (byte, error) {
	var hasNone, hasAuth bool
	for _, t := range types {
		hasNone = hasNone || t == secNone
		hasAuth = hasAuth || t == secVNCAuth
	}
	switch {
	case hasAuth && (havePassword || !hasNone):
		if !havePassword {
			return 0, errors.New("server requires a password")
		}
		return secVNCAuth, nil
	case hasNone:
		return secNone, nil
	}
	return 0, fmt.Errorf("no supported security type in %v", types)
}

func (c *Client) authenticate(sec byte, minor int) error {
	switch sec {
	case secNone:
		if minor < 8 {
			return nil // RFB < 3.8 không có SecurityResult cho None
		}
	case secVNCAuth:
		if c.opts.Password == "" {
			return errors.New("server requires a password")
		}
		var ch [16]byte
		if _, err := io.ReadFull(c.rd, ch[:]); err != nil {
			return fmt.Errorf("read auth challenge: %w", err)
		}
		resp, err := vncAuthResponse(c.opts.Password, ch)
		if err != nil {
			return err
		}
		if _, err := c.conn.Write(resp); err != nil {
			return fmt.Errorf("write auth response: %w", err)
		}
	default:
		return fmt.Errorf("unsupported security type %d", sec)
	}
	var res uint32
	if err := binary.Read(c.rd, binary.BigEndian, &res); err != nil {
		return fmt.Errorf("read security result: %w", err)
	}
	if res == 0 {
		return nil
	}
	if minor >= 8 {
		return c.failReason("authentication failed")
	}
	return errors.New("authentication failed")
}

// failReason đọc chuỗi lý do (có giới hạn độ dài) từ server và trả về lỗi.
func (c *Client) failReason(prefix string) error {
	var n uint32
	if err := binary.Read(c.rd, binary.BigEndian, &n); err != nil {
		return errors.New(prefix)
	}
	if n > maxReasonLen {
		return fmt.Errorf("%s: reason too long (%d)", prefix, n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(c.rd, b); err != nil {
		return errors.New(prefix)
	}
	return fmt.Errorf("%s: %q", prefix, string(b))
}

// vncAuthResponse mã hóa challenge bằng DES; key là mật khẩu 8 byte với mỗi byte đảo bit (quirk của VNC).
func vncAuthResponse(password string, challenge [16]byte) ([]byte, error) {
	var key [8]byte
	copy(key[:], password)
	for i, b := range key {
		var r byte
		for j := 0; j < 8; j++ {
			r = r<<1 | (b>>uint(j))&1
		}
		key[i] = r
	}
	blk, err := des.NewCipher(key[:])
	if err != nil {
		return nil, fmt.Errorf("des cipher: %w", err)
	}
	out := make([]byte, 16)
	blk.Encrypt(out[:8], challenge[:8])
	blk.Encrypt(out[8:], challenge[8:])
	return out, nil
}

func checkSize(w, h int) error {
	if w <= 0 || h <= 0 || w > maxDim || h > maxDim || w*h > maxPixels {
		return fmt.Errorf("invalid framebuffer size %dx%d", w, h)
	}
	return nil
}

func newFB(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	return img
}

func (c *Client) readServerInit() error {
	var hdr [24]byte // w,h (4) + pixel format (16) + name length (4)
	if _, err := io.ReadFull(c.rd, hdr[:]); err != nil {
		return fmt.Errorf("read ServerInit: %w", err)
	}
	w := int(binary.BigEndian.Uint16(hdr[0:2]))
	h := int(binary.BigEndian.Uint16(hdr[2:4]))
	if err := checkSize(w, h); err != nil {
		return err
	}
	nameLen := binary.BigEndian.Uint32(hdr[20:24])
	if nameLen > maxNameLen {
		return fmt.Errorf("desktop name too long (%d)", nameLen)
	}
	if _, err := io.CopyN(io.Discard, c.rd, int64(nameLen)); err != nil {
		return fmt.Errorf("read desktop name: %w", err)
	}
	c.fb = newFB(w, h)
	return nil
}

// sendSetup ép định dạng 32bpp little-endian (byte B,G,R,X) và khai báo encoding hỗ trợ.
func (c *Client) sendSetup() error {
	pf := []byte{
		0, 0, 0, 0, // SetPixelFormat + padding
		32, 24, 0, 1, // bpp, depth, big-endian=0, true-colour=1
		0, 255, 0, 255, 0, 255, // max R,G,B
		16, 8, 0, // shift R,G,B
		0, 0, 0, // padding
	}
	encs := []int32{encCopyRect, encRaw, encDesktopSize}
	msg := make([]byte, 4+4*len(encs))
	msg[0] = 2
	binary.BigEndian.PutUint16(msg[2:], uint16(len(encs)))
	for i, e := range encs {
		binary.BigEndian.PutUint32(msg[4+4*i:], uint32(e))
	}
	return c.write(append(pf, msg...))
}

func (c *Client) write(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed.Load() {
		return net.ErrClosed
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(writeTO))
	if _, err := c.conn.Write(b); err != nil {
		return fmt.Errorf("vnc: write: %w", err)
	}
	return nil
}

func (c *Client) sendUpdateRequest(incremental bool, w, h int) error {
	b := make([]byte, 10)
	b[0] = 3
	if incremental {
		b[1] = 1
	}
	binary.BigEndian.PutUint16(b[6:], uint16(w))
	binary.BigEndian.PutUint16(b[8:], uint16(h))
	return c.write(b)
}

// Size trả kích thước framebuffer hiện tại.
func (c *Client) Size() (w, h int) {
	c.fbMu.RLock()
	defer c.fbMu.RUnlock()
	b := c.fb.Bounds()
	return b.Dx(), b.Dy()
}

// Snapshot trả bản sao framebuffer (alpha=255), an toàn đa luồng.
func (c *Client) Snapshot() *image.RGBA {
	c.fbMu.RLock()
	defer c.fbMu.RUnlock()
	cp := &image.RGBA{
		Pix:    append([]byte(nil), c.fb.Pix...),
		Stride: c.fb.Stride,
		Rect:   c.fb.Rect,
	}
	return cp
}

// Key gửi KeyEvent với keysym X11.
func (c *Client) Key(sym uint32, down bool) error {
	b := make([]byte, 8)
	b[0] = 4
	if down {
		b[1] = 1
	}
	binary.BigEndian.PutUint32(b[4:], sym)
	return c.write(b)
}

// Pointer gửi PointerEvent; buttons: bit0 trái, bit1 giữa, bit2 phải, bit3 wheel up, bit4 wheel down.
func (c *Client) Pointer(x, y int, buttons uint8) error {
	b := make([]byte, 6)
	b[0] = 5
	b[1] = buttons
	binary.BigEndian.PutUint16(b[2:], uint16(clamp(x)))
	binary.BigEndian.PutUint16(b[4:], uint16(clamp(y)))
	return c.write(b)
}

func clamp(v int) int {
	return max(0, min(v, maxPointerCoord))
}

// Close đóng kết nối và chờ goroutine thoát; gọi nhiều lần an toàn.
func (c *Client) Close() error {
	c.closed.Store(true)
	err := c.stop(nil)
	<-c.done
	return err
}

// Done đóng khi phiên kết thúc (Close, lỗi mạng hoặc ctx hủy).
func (c *Client) Done() <-chan struct{} { return c.done }

// Err trả lỗi làm phiên kết thúc; nil nếu còn chạy hoặc đóng chủ động.
func (c *Client) Err() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.err
}

// stop đóng conn đúng một lần và ghi lỗi nguyên nhân (nếu không phải đóng chủ động).
func (c *Client) stop(cause error) error {
	var closeErr error
	c.stopOnce.Do(func() {
		if cause != nil && !c.closed.Load() {
			c.errMu.Lock()
			c.err = cause
			c.errMu.Unlock()
		}
		close(c.quit)
		closeErr = c.conn.Close()
	})
	return closeErr
}

func (c *Client) readLoop() {
	err := c.serve()
	if err != nil && !c.closed.Load() {
		c.log.Warn("vnc session ended", "error", err)
	} else {
		c.log.Info("vnc session closed")
	}
	_ = c.stop(err)
	<-c.reqDone
	close(c.done)
}

// requestLoop gửi yêu cầu incremental update liên tục, tối đa ~30 lần/giây.
func (c *Client) requestLoop() {
	defer close(c.reqDone)
	var last time.Time
	for {
		select {
		case <-c.quit:
			return
		case <-c.want:
		}
		if wait := minUpdateGap - time.Since(last); wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-c.quit:
				t.Stop()
				return
			case <-t.C:
			}
		}
		last = time.Now()
		w, h := c.Size()
		incremental := !c.needFull.Swap(false)
		if err := c.sendUpdateRequest(incremental, w, h); err != nil {
			_ = c.stop(err)
			return
		}
	}
}

// serve đọc message từ server cho tới khi lỗi.
func (c *Client) serve() error {
	for {
		t, err := c.rd.ReadByte()
		if err != nil {
			return fmt.Errorf("read message type: %w", err)
		}
		switch t {
		case msgUpdate:
			if err := c.readUpdate(); err != nil {
				return err
			}
			if c.opts.OnUpdate != nil {
				c.opts.OnUpdate()
			}
			select {
			case c.want <- struct{}{}:
			default:
			}
		case msgColourMap:
			if err := c.skipColourMap(); err != nil {
				return err
			}
		case msgBell:
		case msgCutText:
			if err := c.skipCutText(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown server message type %d", t)
		}
	}
}

func (c *Client) skipColourMap() error {
	var h [5]byte // padding(1) + first colour(2) + count(2)
	if _, err := io.ReadFull(c.rd, h[:]); err != nil {
		return fmt.Errorf("read colour map: %w", err)
	}
	n := int64(binary.BigEndian.Uint16(h[3:5])) * 6
	if _, err := io.CopyN(io.Discard, c.rd, n); err != nil {
		return fmt.Errorf("skip colour map: %w", err)
	}
	return nil
}

func (c *Client) skipCutText() error {
	var h [7]byte // padding(3) + length(4)
	if _, err := io.ReadFull(c.rd, h[:]); err != nil {
		return fmt.Errorf("read cut text: %w", err)
	}
	n := binary.BigEndian.Uint32(h[3:7])
	if n > maxCutTextLen {
		return fmt.Errorf("cut text too long (%d)", n)
	}
	if _, err := io.CopyN(io.Discard, c.rd, int64(n)); err != nil {
		return fmt.Errorf("skip cut text: %w", err)
	}
	return nil
}

func (c *Client) readUpdate() error {
	var h [3]byte // padding(1) + số rect(2)
	if _, err := io.ReadFull(c.rd, h[:]); err != nil {
		return fmt.Errorf("read update header: %w", err)
	}
	n := int(binary.BigEndian.Uint16(h[1:3]))
	for i := 0; i < n; i++ {
		if err := c.readRect(); err != nil {
			return fmt.Errorf("rect %d/%d: %w", i+1, n, err)
		}
	}
	return nil
}

func (c *Client) readRect() error {
	var h [12]byte
	if _, err := io.ReadFull(c.rd, h[:]); err != nil {
		return fmt.Errorf("read rect header: %w", err)
	}
	x := int(binary.BigEndian.Uint16(h[0:2]))
	y := int(binary.BigEndian.Uint16(h[2:4]))
	w := int(binary.BigEndian.Uint16(h[4:6]))
	hh := int(binary.BigEndian.Uint16(h[6:8]))
	enc := int32(binary.BigEndian.Uint32(h[8:12]))
	if enc == encDesktopSize {
		return c.resize(w, hh)
	}
	fw, fh := c.Size()
	if x+w > fw || y+hh > fh {
		return fmt.Errorf("rect %d,%d %dx%d outside framebuffer %dx%d", x, y, w, hh, fw, fh)
	}
	switch enc {
	case encRaw:
		return c.readRaw(x, y, w, hh)
	case encCopyRect:
		return c.readCopyRect(x, y, w, hh)
	}
	return fmt.Errorf("unsupported encoding %d", enc)
}

func (c *Client) resize(w, h int) error {
	if err := checkSize(w, h); err != nil {
		return err
	}
	c.fbMu.Lock()
	c.fb = newFB(w, h)
	c.fbMu.Unlock()
	c.needFull.Store(true) // nội dung cũ đã mất, cần server gửi lại toàn bộ
	c.log.Info("vnc desktop resized", "width", w, "height", h)
	return nil
}

// readRaw đọc từng dòng (B,G,R,X) rồi ghi vào framebuffer, khóa theo dòng để Snapshot không bị chặn lâu.
func (c *Client) readRaw(x, y, w, h int) error {
	if w == 0 || h == 0 {
		return nil
	}
	row := make([]byte, w*4)
	for r := 0; r < h; r++ {
		if _, err := io.ReadFull(c.rd, row); err != nil {
			return fmt.Errorf("read raw row: %w", err)
		}
		c.fbMu.Lock()
		// Chỉ goroutine đọc đổi kích thước fb nên bounds đã kiểm ở readRect vẫn đúng.
		dst := c.fb.Pix[(y+r)*c.fb.Stride+x*4:]
		for i := 0; i < w*4; i += 4 {
			dst[i], dst[i+1], dst[i+2], dst[i+3] = row[i+2], row[i+1], row[i], 255
		}
		c.fbMu.Unlock()
	}
	return nil
}

func (c *Client) readCopyRect(x, y, w, h int) error {
	var s [4]byte
	if _, err := io.ReadFull(c.rd, s[:]); err != nil {
		return fmt.Errorf("read copyrect source: %w", err)
	}
	sx := int(binary.BigEndian.Uint16(s[0:2]))
	sy := int(binary.BigEndian.Uint16(s[2:4]))
	c.fbMu.Lock()
	defer c.fbMu.Unlock()
	b := c.fb.Bounds()
	if sx+w > b.Dx() || sy+h > b.Dy() {
		return fmt.Errorf("copyrect source %d,%d %dx%d outside framebuffer", sx, sy, w, h)
	}
	st := c.fb.Stride
	// Duyệt ngược khi đích nằm dưới nguồn để vùng chồng lấn không bị ghi đè trước khi đọc.
	for i := 0; i < h; i++ {
		r := i
		if y > sy {
			r = h - 1 - i
		}
		src := c.fb.Pix[(sy+r)*st+sx*4:][:w*4]
		copy(c.fb.Pix[(y+r)*st+x*4:][:w*4], src)
	}
	return nil
}
