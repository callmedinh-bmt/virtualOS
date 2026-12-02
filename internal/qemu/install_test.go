package qemu

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"
)

// ---- fakes ----

// roundTripFunc lets a test serve HTTP without opening sockets.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const (
	oldInstaller = "qemu-w64-setup-20240101.exe"
	newInstaller = "qemu-w64-setup-20250315.exe"
	installerBin = "FAKE-INSTALLER-BYTES"
)

type fakeServer struct {
	mu   sync.Mutex
	urls []string
	idx  string
}

func (s *fakeServer) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		s.mu.Lock()
		s.urls = append(s.urls, r.URL.String())
		idx := s.idx
		s.mu.Unlock()
		body := installerBin
		if r.URL.String() == nsisIndexURL {
			body = idx
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)),
			Header: http.Header{}, Request: r}, nil
	})}
}

func (s *fakeServer) requested() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.urls...)
}

func defaultIndex() string {
	return "<a href=\"" + oldInstaller + "\">old</a> <a href=\"" + newInstaller + "\">new</a>"
}

// hermetic stops Installed() from finding a real QEMU on the dev machine via PATH or default dirs.
func hermetic(b *Backend) {
	b.loc.lookPath = func(string) (string, error) { return "", errors.New("not on PATH") }
	b.loc.getenv = func(string) string { return "" }
	inDir := b.loc.stat
	b.loc.stat = func(p string) (os.FileInfo, error) {
		if b.qemuDir != "" && strings.HasPrefix(p, b.qemuDir) {
			return inDir(p)
		}
		return nil, os.ErrNotExist
	}
}

// fakeInstall writes the QEMU binaries the way a successful installer would.
func fakeInstall(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Error(err)
		return
	}
	for _, n := range []string{"qemu-system-x86_64.exe", "qemu-img.exe"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o755); err != nil {
			t.Error(err)
		}
	}
}

func newInstallBackend(t *testing.T, qemuDir string) (*Backend, *fakeRunner, *fakeServer) {
	t.Helper()
	srv := &fakeServer{idx: defaultIndex()}
	r := &fakeRunner{t: t}
	b := New(Options{DataDir: t.TempDir(), QEMUDir: qemuDir, Runner: r, GOOS: "windows", HTTPClient: srv.client()})
	hermetic(b)
	return b, r, srv
}

func assertNoWinget(t *testing.T, calls [][]string) {
	t.Helper()
	for _, c := range calls {
		if strings.Contains(strings.ToLower(strings.Join(c, " ")), "winget") {
			t.Fatalf("winget must never be used, got call %v", c)
		}
	}
}

// ---- Install on Windows ----

func TestInstallWindowsDownloadsLatestAndRunsSilently(t *testing.T) {
	qdir := filepath.Join(t.TempDir(), "my qemu")
	b, r, srv := newInstallBackend(t, qdir)
	var gotBytes []byte
	r.outputFn = func(name string, args []string) ([]byte, error) {
		if len(args) == 1 && args[0] == "--version" {
			return []byte("QEMU emulator\n"), nil // smoke test
		}
		gotBytes, _ = os.ReadFile(name) // installer file only exists during the call
		fakeInstall(t, qdir)
		return []byte("ok\n"), nil
	}
	var progress []string
	if err := b.Install(context.Background(), func(s string) { progress = append(progress, s) }); err != nil {
		t.Fatalf("Install: %v", err)
	}

	want := []string{nsisIndexURL, nsisIndexURL + newInstaller}
	if strings.Join(srv.requested(), "|") != strings.Join(want, "|") {
		t.Fatalf("requests = %v, want %v", srv.requested(), want)
	}
	allCalls := r.outputCalls()
	// Since the fallback change, a successful install is followed by one smoke test (qemu-system --version).
	if len(allCalls) != 2 {
		t.Fatalf("runner calls = %v, want 1 direct run + 1 smoke test", allCalls)
	}
	calls := allCalls[:1]
	if sm := allCalls[1]; filepath.Base(sm[0]) != "qemu-system-x86_64.exe" || len(sm) != 2 || sm[1] != "--version" {
		t.Fatalf("smoke test call = %v", sm)
	}
	call := calls[0]
	if filepath.Base(call[0]) != newInstaller {
		t.Fatalf("ran %q, want the newest installer %q", call[0], newInstaller)
	}
	if string(gotBytes) != installerBin {
		t.Fatalf("installer content = %q", gotBytes)
	}
	if len(call) != 3 || call[1] != "/S" || call[len(call)-1] != "/D="+qdir {
		t.Fatalf("args = %v, want [/S /D=%s] with /D last", call[1:], qdir)
	}
	assertNoWinget(t, calls)
	if len(progress) == 0 {
		t.Fatal("progress callback never invoked")
	}
}

func TestInstallWindowsPicksNewestRegardlessOfOrder(t *testing.T) {
	qdir := t.TempDir()
	b, r, srv := newInstallBackend(t, qdir)
	srv.idx = newInstaller + " " + oldInstaller + " qemu-w64-setup-20231231.exe"
	r.outputFn = func(string, []string) ([]byte, error) { fakeInstall(t, qdir); return nil, nil }
	if err := b.Install(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := srv.requested()[1]; got != nsisIndexURL+newInstaller {
		t.Fatalf("downloaded %q", got)
	}
}

func TestInstallWindowsNoInstallerInIndex(t *testing.T) {
	b, r, srv := newInstallBackend(t, t.TempDir())
	srv.idx = "<html>nothing here</html>"
	if err := b.Install(context.Background(), nil); err == nil {
		t.Fatal("want error when index has no installer")
	}
	if len(r.outputCalls()) != 0 {
		t.Fatal("nothing must run when no installer was found")
	}
}

func TestInstallWindowsElevatesViaPowerShellWhenDirectRunFails(t *testing.T) {
	qdir := filepath.Join(t.TempDir(), "o'brien's qemu")
	b, r, _ := newInstallBackend(t, qdir)
	r.outputFn = func(name string, args []string) ([]byte, error) {
		if name == powershell {
			fakeInstall(t, qdir)
			return nil, nil
		}
		if len(args) == 1 && args[0] == "--version" {
			return nil, nil // smoke test
		}
		return []byte("requires elevation"), errors.New("exit status 740")
	}
	if err := b.Install(context.Background(), nil); err != nil {
		t.Fatalf("Install: %v", err)
	}
	all := r.outputCalls()
	if len(all) != 3 {
		t.Fatalf("calls = %v, want direct run, powershell, smoke test", all)
	}
	calls := all[:2]
	installer := calls[0][0]
	ps := calls[1]
	if ps[0] != powershell || ps[len(ps)-2] != "-Command" {
		t.Fatalf("powershell call = %v", ps)
	}
	script := ps[len(ps)-1]
	for _, want := range []string{
		"Start-Process", "-Verb RunAs", "-Wait",
		"-FilePath " + psQuote(installer),
		"-ArgumentList '/S'," + psQuote("/D="+qdir),
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("script %q lacks %q", script, want)
		}
	}
	if !strings.Contains(script, "o''brien''s qemu") {
		t.Fatalf("single quotes in QEMUDir not doubled: %q", script)
	}
	assertNoWinget(t, calls)
}

func TestInstallWindowsElevationFailureIsReported(t *testing.T) {
	b, r, _ := newInstallBackend(t, t.TempDir())
	r.outputFn = func(string, []string) ([]byte, error) { return nil, errors.New("denied by user") }
	err := b.Install(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "denied by user") {
		t.Fatalf("err = %v", err)
	}
}

func TestInstallWindowsErrorsWhenQEMUMissingAfterInstall(t *testing.T) {
	b, r, _ := newInstallBackend(t, t.TempDir())
	// Installer "succeeds" but writes nothing.
	err := b.Install(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v, want not-found error", err)
	}
	assertNoWinget(t, r.outputCalls())
}

func TestInstallWindowsEmptyQEMUDirFails(t *testing.T) {
	b, r, srv := newInstallBackend(t, "")
	err := b.Install(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "VIRTUALOS_QEMU_DIR") {
		t.Fatalf("err = %v", err)
	}
	if len(srv.requested()) != 0 || len(r.outputCalls()) != 0 {
		t.Fatalf("no network or process activity expected: %v %v", srv.requested(), r.outputCalls())
	}
}

func TestInstallWindowsHTTPErrorStatus(t *testing.T) {
	b, r, _ := newInstallBackend(t, t.TempDir())
	b.http = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 503, Body: io.NopCloser(bytes.NewReader(nil)), Request: req}, nil
	})}
	err := b.Install(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("err = %v", err)
	}
	if len(r.outputCalls()) != 0 {
		t.Fatal("must not run anything after a failed index fetch")
	}
}

func TestInstallUnsupportedOS(t *testing.T) {
	b := New(Options{DataDir: t.TempDir(), QEMUDir: t.TempDir(), Runner: &fakeRunner{t: t}, GOOS: "plan9"})
	if err := b.Install(context.Background(), nil); err == nil {
		t.Fatal("want error")
	}
}

// ---- psQuote ----

// validPSLiteral checks s is exactly one single-quoted PowerShell literal and
// returns its inner text with ” collapsed to '.
func validPSLiteral(s string) (string, bool) {
	if len(s) < 2 || s[0] != '\'' || s[len(s)-1] != '\'' {
		return "", false
	}
	inner := s[1 : len(s)-1]
	var out strings.Builder
	for i := 0; i < len(inner); i++ {
		if inner[i] != '\'' {
			out.WriteByte(inner[i])
			continue
		}
		if i+1 >= len(inner) || inner[i+1] != '\'' { // lone quote would end the literal early
			return "", false
		}
		out.WriteByte('\'')
		i++
	}
	return out.String(), true
}

func TestPSQuoteProperties(t *testing.T) {
	gen := rapid.OneOf(rapid.String(), rapid.StringOfN(rapid.SampledFrom([]rune("a' $`\"\\;()")), 0, 40, -1))
	rapid.Check(t, func(rt *rapid.T) {
		s := gen.Draw(rt, "s")
		q := psQuote(s)
		got, ok := validPSLiteral(q)
		if !ok {
			rt.Fatalf("psQuote(%q) = %q is not a single valid literal", s, q)
		}
		if got != s {
			rt.Fatalf("round trip: psQuote(%q) = %q decodes to %q", s, q, got)
		}
		inner := q[1 : len(q)-1]
		if inner != strings.ReplaceAll(s, "'", "''") {
			rt.Fatalf("inner %q does not double every quote of %q", inner, s)
		}
		if strings.Count(inner, "'") != 2*strings.Count(s, "'") {
			rt.Fatalf("quote count mismatch for %q", s)
		}
	})
}

func TestPSQuoteExamples(t *testing.T) {
	for in, want := range map[string]string{
		"":         "''",
		"abc":      "'abc'",
		"'":        "''''",
		"it's":     "'it''s'",
		"''":       "''''''",
		"$env:X":   "'$env:X'",
		`C:\a b\c`: `'C:\a b\c'`,
	} {
		if got := psQuote(in); got != want {
			t.Errorf("psQuote(%q) = %q, want %q", in, got, want)
		}
	}
}
