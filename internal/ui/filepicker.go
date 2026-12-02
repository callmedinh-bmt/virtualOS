package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gogpu/ui/core/button"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/widget"
	"github.com/ncruces/zenity"
)

// ErrPickCanceled is returned by a FilePicker when the user dismisses the dialog.
// It is not a failure: callers leave the current value untouched and show nothing.
var ErrPickCanceled = errors.New("file selection canceled")

// FileFilter restricts a file dialog to patterns such as "*.iso".
type FileFilter struct {
	Name     string
	Patterns []string
}

// FilePicker opens a native "open file" dialog and blocks until it closes.
// startPath (may be empty) is the file or folder the dialog starts at.
// Implementations return ErrPickCanceled (possibly wrapped) when the user cancels.
type FilePicker func(ctx context.Context, title, startPath string, filters ...FileFilter) (string, error)

// isoFilters are offered by every ISO path field; the last one is the escape hatch.
var isoFilters = []FileFilter{
	{Name: "ISO image", Patterns: []string{"*.iso"}},
	{Name: "Disk image", Patterns: []string{"*.img"}},
	{Name: "All files", Patterns: []string{"*"}},
}

// ZenityPicker is the default FilePicker: the OS file dialog via ncruces/zenity
// (pure Go, no CGO; falls back to the zenity/kdialog binaries on Linux).
func ZenityPicker(ctx context.Context, title, startPath string, filters ...FileFilter) (string, error) {
	opts := []zenity.Option{zenity.Context(ctx), zenity.Title(title)}
	if start := dialogStart(startPath); start != "" {
		opts = append(opts, zenity.Filename(start))
	}
	var zf zenity.FileFilters
	for _, f := range filters {
		zf = append(zf, zenity.FileFilter{Name: f.Name, Patterns: f.Patterns, CaseFold: true})
	}
	if len(zf) > 0 {
		opts = append(opts, zf)
	}
	path, err := zenity.SelectFile(opts...)
	if errors.Is(err, zenity.ErrCanceled) {
		return "", ErrPickCanceled
	}
	if err != nil {
		return "", fmt.Errorf("open file dialog: %w", err)
	}
	return path, nil
}

// dialogStart turns the text typed in the field into a start location: the file
// itself when it exists, else its folder when that exists, else nothing. A folder
// start must end in a separator for zenity to treat it as a directory.
func dialogStart(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if _, err := os.Stat(p); err == nil {
		return p
	}
	dir := filepath.Dir(p)
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		return dir + string(filepath.Separator)
	}
	return ""
}

// pickInto opens the picker off the UI thread and writes the chosen path into sig.
// Only one dialog at a time: a second click while one is open is ignored.
func (a *App) pickInto(title string, sig state.Signal[string], filters ...FileFilter) {
	if !a.picking.CompareAndSwap(false, true) {
		a.log.Info("file dialog already open")
		return
	}
	start := sig.Get()
	go func() {
		defer a.picking.Store(false)
		a.log.Info("file dialog opened", "title", title)
		path, err := a.cfg.FilePicker(a.ctx, title, start, filters...)
		switch {
		case errors.Is(err, ErrPickCanceled):
			a.log.Info("file dialog canceled")
		case err != nil:
			a.log.Error("file dialog failed", "err", err)
			a.showError("Browse", err)
		default:
			a.log.Info("file selected", "path", path)
			sig.Set(path)
		}
	}()
}

// isoField is the ISO path row: editable text box plus Browse... and Clear buttons.
func (a *App) isoField(sig state.Signal[string]) widget.Widget {
	hasValue := state.NewComputed(func() bool { return strings.TrimSpace(sig.Get()) != "" }, sig)
	empty := state.NewComputed(func() bool { return !hasValue.Get() }, hasValue)
	browse := a.st.btn("Browse...", func() { a.pickInto("Select ISO image", sig, isoFilters...) })
	clear := a.st.btn("Clear", func() { sig.Set("") }, button.DisabledReadonlySignal(empty))
	return primitives.HBox(
		primitives.Expanded(a.input(sig, "path to .iso (optional)")), browse, clear,
	).Gap(6).CrossAlign(primitives.CrossAxisCenter)
}
