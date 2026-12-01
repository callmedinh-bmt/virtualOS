// Package logx builds the application's slog.Logger: RFC3339 timestamps,
// level, module attribute, secret redaction and a size-rotated log file.
package logx

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DefaultMaxFileBytes is the size at which the log file is rotated.
const DefaultMaxFileBytes int64 = 5 << 20

const redacted = "[REDACTED]"

// sensitiveKeys are substrings of attribute keys whose values must never be logged.
// Keys are compared after dropping '-' and '_' and lowercasing.
var sensitiveKeys = []string{"password", "passwd", "passphrase", "pwd", "secret", "token", "apikey", "privatekey", "authorization"}

var keyNormalizer = strings.NewReplacer("-", "", "_", "")

// ParseLevel maps a level name to slog.Level; unknown values fall back to info.
func ParseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// New returns a JSON logger writing to w, tagged with module.
func New(level string, w io.Writer, module string) *slog.Logger {
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level:       ParseLevel(level),
		ReplaceAttr: replaceAttr,
	})
	return slog.New(h).With("module", module)
}

// replaceAttr formats time as RFC3339 and masks secret-looking attributes.
func replaceAttr(_ []string, a slog.Attr) slog.Attr {
	if a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
		return slog.String(slog.TimeKey, a.Value.Time().Format(time.RFC3339))
	}
	key := keyNormalizer.Replace(strings.ToLower(a.Key))
	for _, s := range sensitiveKeys {
		if strings.Contains(key, s) {
			return slog.String(a.Key, redacted)
		}
	}
	return a
}

// NewWithFile logs to both stderr (errOut) and a rotated file at path.
// The returned Closer must be closed on shutdown.
func NewWithFile(level, path string, maxBytes int64, errOut io.Writer, module string) (*slog.Logger, io.Closer, error) {
	rf, err := OpenRotatingFile(path, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	return New(level, io.MultiWriter(errOut, rf), module), rf, nil
}

// RotatingFile is an io.WriteCloser that renames the file to <path>.1 when it
// would exceed max bytes. Only one backup is kept to bound disk usage.
type RotatingFile struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

// OpenRotatingFile opens (appending) the log file, creating parent directories.
func OpenRotatingFile(path string, maxBytes int64) (*RotatingFile, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxFileBytes
	}
	r := &RotatingFile{path: path, max: maxBytes}
	if err := r.open(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *RotatingFile) open() error {
	if err := os.MkdirAll(filepath.Dir(r.path), 0o750); err != nil {
		return fmt.Errorf("logx: create log dir for %q: %w", r.path, err)
	}
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return fmt.Errorf("logx: open log file %q: %w", r.path, err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("logx: stat log file %q: %w", r.path, err)
	}
	r.f, r.size = f, st.Size()
	return nil
}

// Write implements io.Writer.
func (r *RotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		if err := r.open(); err != nil {
			return 0, err
		}
	}
	if r.size > 0 && r.size+int64(len(p)) > r.max {
		if err := r.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

// rotate removes the old backup first because os.Rename onto an existing file
// is not portable across platforms.
func (r *RotatingFile) rotate() error {
	if err := r.f.Close(); err != nil {
		return fmt.Errorf("logx: close %q before rotate: %w", r.path, err)
	}
	if err := r.moveToBackup(); err != nil {
		// Reopen the old file so later writes keep working instead of failing forever.
		if oerr := r.open(); oerr != nil {
			r.f = nil
			return errors.Join(err, oerr)
		}
		return err
	}
	return r.open()
}

func (r *RotatingFile) moveToBackup() error {
	backup := r.path + ".1"
	if err := os.Remove(backup); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("logx: remove old backup %q: %w", backup, err)
	}
	if err := os.Rename(r.path, backup); err != nil {
		return fmt.Errorf("logx: rotate %q: %w", r.path, err)
	}
	return nil
}

// Close closes the underlying file.
func (r *RotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.f.Close()
}
