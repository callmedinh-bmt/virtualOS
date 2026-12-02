package vnc

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"runtime"
	"testing"
	"time"
)

// newBare builds a Client that reads from data without any connection, so the parsers can be
// driven directly (and fast) by fuzzers and property tests.
func newBare(data []byte, w, h int) *Client {
	return &Client{
		conn: nopConn{},
		rd:   bufio.NewReaderSize(bytes.NewReader(data), 64<<10),
		log:  quiet,
		fb:   newFB(w, h),
		want: make(chan struct{}, 1),
	}
}

// nopConn swallows writes and never delivers data.
type nopConn struct{}

func (nopConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (nopConn) Write(p []byte) (int, error)      { return len(p), nil }
func (nopConn) Close() error                     { return nil }
func (nopConn) LocalAddr() net.Addr              { return nil }
func (nopConn) RemoteAddr() net.Addr             { return nil }
func (nopConn) SetDeadline(time.Time) error      { return nil }
func (nopConn) SetReadDeadline(time.Time) error  { return nil }
func (nopConn) SetWriteDeadline(time.Time) error { return nil }

func heapAllocated() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.TotalAlloc
}

func assertAllocBelow(t testing.TB, before uint64, limit uint64) {
	t.Helper()
	if d := heapAllocated() - before; d > limit {
		t.Fatalf("allocated %d MiB while handling hostile input (limit %d MiB)", d>>20, limit>>20)
	}
}

func FuzzServe(f *testing.F) {
	f.Add(updateMsg(rawRect(0, 0, 2, 2, make([][3]byte, 4))))
	f.Add(updateMsg(copyRect(0, 0, 2, 2, 1, 1)))
	f.Add(updateMsg(rectHdr(0, 0, 8, 8, encDesktopSize)))
	f.Add(append([]byte{msgCutText, 0, 0, 0}, be32(5)...))
	f.Add([]byte{msgColourMap, 0, 0, 0, 0, 0, 2, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12})
	f.Add([]byte{msgBell, msgBell})
	f.Fuzz(func(t *testing.T, data []byte) {
		c := newBare(data, 8, 8)
		before := heapAllocated()
		_ = c.serve()
		w, h := c.Size()
		if w <= 0 || h <= 0 || w*h > maxPixels || len(c.fb.Pix) != w*h*4 {
			t.Fatalf("broken framebuffer %dx%d len=%d", w, h, len(c.fb.Pix))
		}
		if len(data) < 1<<16 {
			// Only a legal (<= 64M pixel) resize may allocate big; anything else must stay small.
			if d := heapAllocated() - before; d > uint64(maxPixels)*4*2 {
				t.Fatalf("allocated %d MiB for %d input bytes", d>>20, len(data))
			}
		}
	})
}

func FuzzHandshake(f *testing.F) {
	srv := func(version string, sec []byte, w, h int) []byte {
		b := []byte(version)
		b = append(b, sec...)
		b = append(b, be32(0)...) // SecurityResult
		b = binary.BigEndian.AppendUint16(b, uint16(w))
		b = binary.BigEndian.AppendUint16(b, uint16(h))
		b = append(b, make([]byte, 16)...)
		return append(b, be32(4)...)
	}
	f.Add(srv("RFB 003.008\n", []byte{1, 1}, 4, 4))
	f.Add(srv("RFB 003.007\n", []byte{1, 1}, 640, 480))
	f.Add(srv("RFB 003.003\n", be32(1), 1, 1))
	f.Add(srv("RFB 003.008\n", []byte{0}, 4, 4))
	f.Add([]byte("RFB 003.008\n\x01\x02" + "0123456789abcdef"))
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, pw := range []string{"", "secret"} {
			c := newBare(data, 1, 1)
			c.opts.Password = pw
			before := heapAllocated()
			err := c.handshake()
			if err == nil {
				if w, h := c.Size(); checkSize(w, h) != nil {
					t.Fatalf("handshake accepted size %dx%d", w, h)
				}
			}
			if d := heapAllocated() - before; d > uint64(maxPixels)*4*2 {
				t.Fatalf("handshake allocated %d MiB", d>>20)
			}
		}
	})
}
