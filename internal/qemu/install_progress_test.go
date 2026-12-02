package qemu

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// uiPercentRe is the exact pattern the UI uses to read progress from a log line.
var uiPercentRe = regexp.MustCompile(`(\d{1,3})\s*%`)

// chunkReader returns at most chunk bytes per Read, so a small body produces many reads.
type chunkReader struct {
	r     io.Reader
	chunk int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(p) > c.chunk {
		p = p[:c.chunk]
	}
	return c.r.Read(p)
}

// sizedServer serves the index plus an installer of bodySize bytes whose declared
// Content-Length is contentLength (-1 = unknown, may differ from bodySize).
func sizedServer(bodySize int, contentLength int64, chunk int) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == nsisIndexURL {
			s := newInstaller
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(s)),
				ContentLength: int64(len(s)), Header: http.Header{}, Request: r}, nil
		}
		body := &chunkReader{r: bytes.NewReader(make([]byte, bodySize)), chunk: chunk}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(body),
			ContentLength: contentLength, Header: http.Header{}, Request: r}, nil
	})}
}

func newDownloadBackend(t *testing.T, client *http.Client) *Backend {
	t.Helper()
	b := New(Options{DataDir: t.TempDir(), QEMUDir: t.TempDir(), Runner: &fakeRunner{t: t}, GOOS: "windows", HTTPClient: client})
	hermetic(b)
	return b
}

// downloadLines runs download and returns the emitted lines plus the bytes written.
func downloadLines(t *testing.T, bodySize int, contentLength int64, chunk int) ([]string, int64) {
	t.Helper()
	b := newDownloadBackend(t, sizedServer(bodySize, contentLength, chunk))
	var lines []string
	rep := newDownloadReporter("x.exe", func(s string) { lines = append(lines, s) })
	dest := filepath.Join(t.TempDir(), "x.exe")
	if err := b.download(context.Background(), nsisIndexURL+"x.exe", dest, rep); err != nil {
		t.Fatalf("download: %v", err)
	}
	st, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	return lines, st.Size()
}

// fataler is the subset of testing.T and rapid.T the helpers need.
type fataler interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

// percents extracts and validates the UI-visible percentage of every line.
func percents(t fataler, lines []string) []int {
	t.Helper()
	var out []int
	for _, l := range lines {
		m := uiPercentRe.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("line %q does not match the UI regex", l)
		}
		p, _ := strconv.Atoi(m[1])
		if p > 100 {
			t.Fatalf("line %q has percent > 100", l)
		}
		out = append(out, p)
	}
	return out
}

// checkSequence asserts strictly increasing, steps >= progressStep (except the final 100), ends at 100.
func checkSequence(t fataler, ps []int) {
	t.Helper()
	if len(ps) == 0 {
		t.Fatal("no progress lines")
	}
	if ps[len(ps)-1] != 100 {
		t.Fatalf("last percent = %d, want 100 (all: %v)", ps[len(ps)-1], ps)
	}
	for i := 1; i < len(ps); i++ {
		if ps[i] <= ps[i-1] {
			t.Fatalf("percent not strictly increasing: %v", ps)
		}
		if ps[i]-ps[i-1] < progressStep && ps[i] != 100 {
			t.Fatalf("step < %d before the final line: %v", progressStep, ps)
		}
	}
	if len(ps) > 100/progressStep+1 {
		t.Fatalf("%d lines, want <= %d: %v", len(ps), 100/progressStep+1, ps)
	}
}

func TestDownloadReportsIncreasingPercentEndingAt100(t *testing.T) {
	lines, size := downloadLines(t, 1000, 1000, 1)
	if size != 1000 {
		t.Fatalf("wrote %d bytes, want 1000", size)
	}
	checkSequence(t, percents(t, lines))
	for _, l := range lines {
		if !strings.HasPrefix(l, "downloading x.exe: ") {
			t.Fatalf("unexpected line format %q", l)
		}
	}
}

func TestInstallEmitsPercentLinesWithContentLength(t *testing.T) {
	qdir := t.TempDir()
	srv := sizedServer(2000, 2000, 7)
	r := &fakeRunner{t: t}
	r.outputFn = func(string, []string) ([]byte, error) { fakeInstall(t, qdir); return nil, nil }
	b := New(Options{DataDir: t.TempDir(), QEMUDir: qdir, Runner: r, GOOS: "windows", HTTPClient: srv})
	hermetic(b)
	var pct []string
	if err := b.Install(context.Background(), func(s string) {
		if strings.HasPrefix(s, "downloading "+newInstaller+":") {
			pct = append(pct, s)
		}
	}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	checkSequence(t, percents(t, pct))
}

func TestDownloadUnknownLengthNoPercentLines(t *testing.T) {
	lines, size := downloadLines(t, 500, -1, 10)
	if len(lines) != 0 {
		t.Fatalf("want no progress lines for unknown length, got %v", lines)
	}
	if size != 500 {
		t.Fatalf("wrote %d bytes, want 500", size)
	}
}

func TestDownloadEmptyBodyNoPanic(t *testing.T) {
	for _, cl := range []int64{0, -1} {
		lines, size := downloadLines(t, 0, cl, 1)
		if len(lines) != 0 || size != 0 {
			t.Fatalf("contentLength=%d: lines=%v size=%d, want none", cl, lines, size)
		}
	}
}

func TestReporterIgnoresNonPositiveTotalAndNilReporter(t *testing.T) {
	var lines []string
	rep := newDownloadReporter("n", func(s string) { lines = append(lines, s) })
	rep.update(10, 0)
	rep.update(10, -1)
	rep.update(0, 0)
	if len(lines) != 0 {
		t.Fatalf("got %v", lines)
	}
	pr := &progressReader{r: strings.NewReader("abc"), total: 3} // nil reporter must be safe
	if _, err := io.Copy(io.Discard, pr); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadBodyLongerThanContentLengthCapsAt100(t *testing.T) {
	lines, size := downloadLines(t, 1000, 100, 3)
	if size != 1000 {
		t.Fatalf("wrote %d bytes, want 1000", size)
	}
	checkSequence(t, percents(t, lines))
}

func TestReporterProperties(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		total := rapid.Int64Range(1, 1<<40).Draw(rt, "total")
		over := rapid.Int64Range(0, total).Draw(rt, "overshoot") // bytes read beyond total
		minChunk := total/500 + 1                                // bounds the loop to ~500 reads
		var lines []string
		rep := newDownloadReporter("p.exe", func(s string) { lines = append(lines, s) })
		var done int64
		for done < total+over {
			c := rapid.Int64Range(minChunk, total).Draw(rt, "chunk")
			done += c
			rep.update(done, total)
			if rapid.Bool().Draw(rt, "repeat") { // a zero-byte Read / EOF call re-reports the same count
				rep.update(done, total)
			}
		}
		ps := percents(rt, lines)
		checkSequence(rt, ps)
	})
}

func TestProgressReaderProperties(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		size := rapid.IntRange(1, 4000).Draw(rt, "size")
		chunk := rapid.IntRange(1, 300).Draw(rt, "chunk")
		extra := rapid.IntRange(0, 500).Draw(rt, "extra") // body longer than declared
		var lines []string
		rep := newDownloadReporter("q.exe", func(s string) { lines = append(lines, s) })
		pr := &progressReader{r: &chunkReader{r: bytes.NewReader(make([]byte, size+extra)), chunk: chunk}, total: int64(size), rep: rep}
		n, err := io.Copy(io.Discard, pr)
		if err != nil || n != int64(size+extra) {
			rt.Fatalf("copy n=%d err=%v", n, err)
		}
		checkSequence(rt, percents(rt, lines))
	})
}
