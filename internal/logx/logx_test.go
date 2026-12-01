package logx

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

func parseLines(t testing.TB, b []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("log line is not JSON: %q (%v)", l, err)
		}
		out = append(out, m)
	}
	return out
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]slog.Level{
		"debug": slog.LevelDebug, "DEBUG": slog.LevelDebug, " Warn ": slog.LevelWarn, "warning": slog.LevelWarn,
		"error": slog.LevelError, "info": slog.LevelInfo, "": slog.LevelInfo, "garbage": slog.LevelInfo, "trace": slog.LevelInfo,
	} {
		if got := ParseLevel(in); got != want {
			t.Errorf("ParseLevel(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestNewLineFormat(t *testing.T) {
	var buf bytes.Buffer
	New("info", &buf, "qemu").Info("hello", "vm", 100)
	lines := parseLines(t, buf.Bytes())
	if len(lines) != 1 {
		t.Fatalf("lines = %d", len(lines))
	}
	l := lines[0]
	ts, _ := l["time"].(string)
	if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Fatalf("time %q is not RFC3339: %v", ts, err)
	}
	if l["level"] != "INFO" || l["module"] != "qemu" || l["msg"] != "hello" || l["vm"] != float64(100) {
		t.Fatalf("line = %v", l)
	}
}

func TestLevelFiltering(t *testing.T) {
	var buf bytes.Buffer
	lg := New("warn", &buf, "m")
	lg.Debug("d")
	lg.Info("i")
	lg.Warn("w")
	lg.Error("e")
	if got := parseLines(t, buf.Bytes()); len(got) != 2 || got[0]["msg"] != "w" || got[1]["msg"] != "e" {
		t.Fatalf("got %v", got)
	}
}

func TestSecretKeysAreMasked(t *testing.T) {
	var buf bytes.Buffer
	lg := New("debug", &buf, "auth")
	keys := []string{"password", "Password", "PASSWD", "api_key", "apiKey", "APIKEY", "AccessToken", "refresh_token",
		"client_secret", "Authorization", "db_password_hash", "secretValue"}
	for _, k := range keys {
		lg.Info("x", k, "SUPERSECRET")
	}
	lg.With(slog.Group("req", slog.String("token", "SUPERSECRET"))).Info("grouped")
	lg.WithGroup("g").Info("grouped2", "password", "SUPERSECRET")
	lg.Info("typed", "token", 12345678, "password", []string{"SUPERSECRET"})
	if strings.Contains(buf.String(), "SUPERSECRET") || strings.Contains(buf.String(), "12345678") {
		t.Fatalf("secret leaked:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "[REDACTED]") {
		t.Fatal("no redaction marker")
	}
}

func TestNonSecretKeysUntouched(t *testing.T) {
	var buf bytes.Buffer
	New("info", &buf, "m").Info("x", "vm", 1, "path", "/a/b", "tokens_per_sec_is_not_secret", "visible")
	// "tokens..." contains "token" and is masked by design (substring match); the others must stay.
	out := buf.String()
	if !strings.Contains(out, `"path":"/a/b"`) || !strings.Contains(out, `"vm":1`) {
		t.Fatalf("benign attrs altered: %s", out)
	}
}

func TestMaskingProperty(t *testing.T) {
	subs := []string{"password", "passwd", "secret", "token", "apikey", "api_key", "authorization"}
	rapid.Check(t, func(rt *rapid.T) {
		prefix := rapid.StringMatching(`[a-z]{0,5}`).Draw(rt, "pre")
		suffix := rapid.StringMatching(`[a-z_]{0,5}`).Draw(rt, "suf")
		sub := rapid.SampledFrom(subs).Draw(rt, "sub")
		if rapid.Bool().Draw(rt, "upper") {
			sub = strings.ToUpper(sub)
		}
		var buf bytes.Buffer
		New("info", &buf, "m").Info("x", prefix+sub+suffix, "LEAKME")
		if strings.Contains(buf.String(), "LEAKME") {
			rt.Fatalf("key %q leaked its value: %s", prefix+sub+suffix, buf.String())
		}
	})
}

// Counterexamples: plausible secret-bearing keys that the substring list does not catch.
func TestCounterexampleMaskMissesCommonSecretKeys(t *testing.T) {
	for _, k := range []string{"api-key", "x-api-key", "passphrase", "pwd", "private_key"} {
		var buf bytes.Buffer
		New("info", &buf, "m").Info("x", k, "LEAKME")
		if strings.Contains(buf.String(), "LEAKME") {
			t.Errorf("attribute key %q is logged in clear", k)
		}
	}
}

func TestNewWithFileWritesBoth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "app.log")
	var errOut bytes.Buffer
	lg, closer, err := NewWithFile("info", path, 0, &errOut, "main")
	if err != nil {
		t.Fatal(err)
	}
	lg.Info("both")
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"msg":"both"`) || !strings.Contains(errOut.String(), `"msg":"both"`) {
		t.Fatalf("file=%q stderr=%q", data, errOut.String())
	}
}

func TestNewWithFileBadPath(t *testing.T) {
	f := filepath.Join(t.TempDir(), "f")
	_ = os.WriteFile(f, nil, 0o600)
	if _, _, err := NewWithFile("info", filepath.Join(f, "x.log"), 0, &bytes.Buffer{}, "m"); err == nil {
		t.Fatal("expected error")
	}
}

// ---- rotation ----

type fataler interface {
	Helper()
	Fatal(args ...any)
}

func readFile(t fataler, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRotateBoundary(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	rf, err := OpenRotatingFile(p, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	_, _ = rf.Write([]byte("12345"))
	_, _ = rf.Write([]byte("67890")) // exactly max: must NOT rotate
	if _, err := os.Stat(p + ".1"); err == nil {
		t.Fatal("rotated at exactly max bytes")
	}
	_, _ = rf.Write([]byte("X")) // 11 > max: rotate
	if readFile(t, p+".1") != "1234567890" || readFile(t, p) != "X" {
		t.Fatalf("after rotate: current=%q backup=%q", readFile(t, p), readFile(t, p+".1"))
	}
}

func TestRotateKeepsOnlyOneBackup(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	rf, _ := OpenRotatingFile(p, 4)
	defer rf.Close()
	for _, s := range []string{"aaaa", "bbbb", "cccc", "dddd"} {
		if _, err := rf.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	if readFile(t, p) != "dddd" || readFile(t, p+".1") != "cccc" {
		t.Fatalf("current=%q backup=%q", readFile(t, p), readFile(t, p+".1"))
	}
	if _, err := os.Stat(p + ".2"); err == nil {
		t.Fatal("more than one backup kept")
	}
}

func TestReopenContinuesSizeAccounting(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	_ = os.WriteFile(p, []byte("12345678"), 0o600)
	rf, err := OpenRotatingFile(p, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	_, _ = rf.Write([]byte("abc")) // 8+3 > 10
	if readFile(t, p+".1") != "12345678" || readFile(t, p) != "abc" {
		t.Fatalf("existing size ignored: current=%q backup=%q", readFile(t, p), readFile(t, p+".1"))
	}
}

func TestOversizedFirstWriteNotRotatedAway(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	rf, _ := OpenRotatingFile(p, 3)
	defer rf.Close()
	if n, err := rf.Write([]byte("0123456789")); err != nil || n != 10 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if readFile(t, p) != "0123456789" {
		t.Fatal("line lost")
	}
}

func TestRotatingFileNeverSplitsLinesProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		dir, err := os.MkdirTemp("", "logx")
		if err != nil {
			rt.Fatal(err)
		}
		defer os.RemoveAll(dir)
		p := filepath.Join(dir, "a.log")
		max := int64(rapid.IntRange(1, 60).Draw(rt, "max"))
		rf, err := OpenRotatingFile(p, max)
		if err != nil {
			rt.Fatal(err)
		}
		n := rapid.IntRange(0, 40).Draw(rt, "n")
		var last string
		for i := 0; i < n; i++ {
			line := rapid.StringMatching(`[a-z]{1,30}`).Draw(rt, "line") + "\n"
			if _, err := rf.Write([]byte(line)); err != nil {
				rt.Fatalf("write: %v", err)
			}
			last = line
		}
		_ = rf.Close()
		cur := readFile(rt, p)
		if n > 0 && !strings.HasSuffix(cur, last) {
			rt.Fatalf("most recent line missing from current file: %q", cur)
		}
		if int64(len(cur)) > max && strings.Count(cur, "\n") > 1 {
			rt.Fatalf("current file %d bytes > max %d with several lines", len(cur), max)
		}
		for _, f := range []string{p, p + ".1"} {
			if b, err := os.ReadFile(f); err == nil && len(b) > 0 && !strings.HasSuffix(string(b), "\n") {
				rt.Fatalf("%s ends in a partial line: %q", f, b)
			}
		}
	})
}

func TestRotatingFileConcurrentWritesWholeLines(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	rf, _ := OpenRotatingFile(p, 2000)
	line := strings.Repeat("x", 49) + "\n"
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if _, err := rf.Write([]byte(line)); err != nil {
					t.Errorf("write: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	_ = rf.Close()
	for _, f := range []string{p, p + ".1"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
			if l != strings.Repeat("x", 49) {
				t.Fatalf("%s has an interleaved/partial line: %q", f, l)
			}
		}
	}
}

func TestWriteAfterCloseReturnsError(t *testing.T) {
	rf, _ := OpenRotatingFile(filepath.Join(t.TempDir(), "a.log"), 0)
	_ = rf.Close()
	if _, err := rf.Write([]byte("x")); err == nil {
		t.Fatal("write after close must fail, not panic")
	}
}

// Counterexample: after a failed rotation (backup path cannot be removed) the file handle stays
// closed, so every later Write fails forever even once the obstacle is gone: logging dies silently.
func TestCounterexampleLoggerRecoversAfterFailedRotation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	rf, _ := OpenRotatingFile(p, 5)
	defer rf.Close()
	_, _ = rf.Write([]byte("12345"))
	blocker := filepath.Join(p + ".1")
	if err := os.MkdirAll(filepath.Join(blocker, "keep"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := rf.Write([]byte("more")); err == nil {
		t.Fatal("rotation should have failed while the backup path is a non-empty directory")
	}
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	if _, err := rf.Write([]byte("later")); err != nil {
		t.Fatalf("logger stayed broken after the obstacle was removed: %v", err)
	}
}
