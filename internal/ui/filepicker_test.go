package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gogpu/ui/state"
)

// pickCall records one fake FilePicker invocation.
type pickCall struct {
	title, start string
	filters      int
}

type fakePicker struct {
	mu      sync.Mutex
	calls   []pickCall
	release chan struct{} // when non-nil the picker blocks until it is closed
	path    string
	err     error
}

func (f *fakePicker) pick(_ context.Context, title, start string, filters ...FileFilter) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, pickCall{title, start, len(filters)})
	rel := f.release
	f.mu.Unlock()
	if rel != nil {
		<-rel
	}
	return f.path, f.err
}

func (f *fakePicker) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func newPickApp(f *fakePicker) *App {
	return New(Config{
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		FilePicker: f.pick,
	})
}

func (a *App) pendingCount() int {
	a.qmu.Lock()
	defer a.qmu.Unlock()
	return len(a.pending)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestPickIntoSetsChosenPath(t *testing.T) {
	f := &fakePicker{path: "/isos/a.iso"}
	a := newPickApp(f)
	sig := state.NewSignal("/old/b.iso")
	a.pickInto("Select ISO image", sig, isoFilters...)
	waitFor(t, "signal update", func() bool { return sig.Get() == "/isos/a.iso" })
	waitFor(t, "picking flag release", func() bool { return !a.picking.Load() })
	if c := f.calls[0]; c.title != "Select ISO image" || c.start != "/old/b.iso" || c.filters != len(isoFilters) {
		t.Fatalf("picker call = %+v", c)
	}
	if a.pendingCount() != 0 {
		t.Fatal("success must not show a dialog")
	}
}

func TestPickIntoCanceledKeepsValueAndShowsNothing(t *testing.T) {
	for _, err := range []error{ErrPickCanceled, fmt.Errorf("wrapped: %w", ErrPickCanceled)} {
		f := &fakePicker{path: "/should/be/ignored", err: err}
		a := newPickApp(f)
		sig := state.NewSignal("keep.iso")
		a.pickInto("t", sig)
		waitFor(t, "picker called", func() bool { return f.callCount() == 1 })
		waitFor(t, "picking flag release", func() bool { return !a.picking.Load() })
		if sig.Get() != "keep.iso" || a.pendingCount() != 0 {
			t.Fatalf("err=%v: value=%q pending=%d", err, sig.Get(), a.pendingCount())
		}
	}
}

func TestPickIntoFailureShowsErrorDialog(t *testing.T) {
	f := &fakePicker{err: errors.New("no display")}
	a := newPickApp(f)
	sig := state.NewSignal("keep.iso")
	a.pickInto("t", sig)
	waitFor(t, "error dialog queued", func() bool { return a.pendingCount() == 1 })
	waitFor(t, "picking flag release", func() bool { return !a.picking.Load() })
	if sig.Get() != "keep.iso" {
		t.Fatalf("value changed to %q on error", sig.Get())
	}
}

func TestPickIntoOnlyOneDialogAtATime(t *testing.T) {
	f := &fakePicker{release: make(chan struct{}), path: "/x.iso"}
	a := newPickApp(f)
	sig := state.NewSignal("")
	a.pickInto("t", sig)
	waitFor(t, "first picker call", func() bool { return f.callCount() == 1 })
	for i := 0; i < 5; i++ { // clicks while the dialog is open must be dropped
		a.pickInto("t", sig)
	}
	if f.callCount() != 1 {
		t.Fatalf("picker called %d times while a dialog was open", f.callCount())
	}
	close(f.release)
	waitFor(t, "picking flag release", func() bool { return !a.picking.Load() })
	a.pickInto("t", sig) // allowed again after the first closed
	waitFor(t, "second picker call", func() bool { return f.callCount() == 2 })
	waitFor(t, "picking flag release", func() bool { return !a.picking.Load() })
}

func TestPickIntoConcurrentClicksOpenExactlyOne(t *testing.T) {
	f := &fakePicker{release: make(chan struct{})}
	a := newPickApp(f)
	sig := state.NewSignal("")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); a.pickInto("t", sig) }()
	}
	wg.Wait()
	waitFor(t, "picker called", func() bool { return f.callCount() >= 1 })
	if f.callCount() != 1 {
		t.Fatalf("picker called %d times, want 1", f.callCount())
	}
	close(f.release)
	waitFor(t, "picking flag release", func() bool { return !a.picking.Load() })
}

func TestDialogStart(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.iso")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.Separator)
	for _, tc := range []struct{ name, in, want string }{
		{"empty", "", ""},
		{"blank", "   \t", ""},
		{"existing file", file, file},
		{"padded existing file", "  " + file + " ", file},
		{"missing file in existing dir", filepath.Join(dir, "gone.iso"), dir + sep},
		{"missing dir", filepath.Join(dir, "no", "such", "x.iso"), ""},
		{"parent is a file", filepath.Join(file, "x.iso"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := dialogStart(tc.in); got != tc.want {
				t.Fatalf("dialogStart(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
