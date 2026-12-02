package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/gogpu/ui/core/button"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/theme"
	"github.com/gogpu/ui/theme/devtools"
	"github.com/gogpu/ui/widget"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// Font sizes are kept small and uniform: Proxmox favours information density.
const (
	fontBody  float32 = 12
	fontSmall float32 = 11
	fontTitle float32 = 15
	keyWidth  float32 = 150 // width of the label column in key/value rows
)

// styles bundles the single dark theme (DevTools) so every screen looks the same.
type styles struct {
	dt *devtools.Theme
	cs devtools.ColorScheme
	p  devtools.Painters
}

func newStyles() *styles {
	dt := devtools.NewDarkTheme()
	return &styles{dt: dt, cs: dt.Colors, p: devtools.NewPainters(dt)}
}

// theme returns the toolkit theme handed to app.New.
func (s *styles) theme() *theme.Theme { return s.dt.AsTheme() }

// stateColor maps a VM state to the traffic-light colour used in tree and tables.
func (s *styles) stateColor(st model.State) widget.Color {
	switch st {
	case model.StateRunning:
		return s.cs.Success
	case model.StatePaused, model.StateStarting, model.StateStopping:
		return s.cs.Warning
	case model.StateError:
		return s.cs.Error
	default:
		return s.cs.OnSurfaceDisabled
	}
}

// taskColor maps a task status (running|ok|error) to a colour.
func (s *styles) taskColor(status string) widget.Color {
	switch status {
	case "ok":
		return s.cs.Success
	case "error":
		return s.cs.Error
	default:
		return s.cs.Warning
	}
}

func (s *styles) text(str string) *primitives.TextWidget {
	return primitives.Text(str).FontSize(fontBody).Color(s.cs.OnSurface)
}

func (s *styles) muted(str string) *primitives.TextWidget {
	return primitives.Text(str).FontSize(fontSmall).Color(s.cs.OnSurfaceSecondary)
}

func (s *styles) title(str string) *primitives.TextWidget {
	return primitives.Text(str).FontSize(fontTitle).Bold().Color(s.cs.OnSurface)
}

// bound is a text whose content follows a signal (safe to Set from any goroutine).
func (s *styles) bound(sig state.ReadonlySignal[string]) *primitives.TextWidget {
	return primitives.Text("").ContentSignal(sig).FontSize(fontBody).Color(s.cs.OnSurface)
}

// kv renders "Key    value" with a fixed-width key column.
func (s *styles) kv(key string, sig state.ReadonlySignal[string]) widget.Widget {
	k := primitives.Box(s.muted(key)).Width(keyWidth)
	return primitives.HBox(k, s.bound(sig)).Gap(8)
}

// card is a titled surface used for summary tiles.
func (s *styles) card(heading string, children ...widget.Widget) *primitives.BoxWidget {
	all := append([]widget.Widget{s.muted(strings.ToUpper(heading))}, children...)
	return primitives.VBox(all...).Gap(6).Padding(10).
		Background(s.cs.Surface).Rounded(4).BorderStyle(1, s.cs.Border)
}

// pane is a plain padded container on the main background.
func (s *styles) pane(children ...widget.Widget) *primitives.BoxWidget {
	return primitives.VBox(children...).Gap(10).Padding(12).Background(s.cs.Background)
}

// btn builds a compact outlined button; the caller supplies extra options.
func (s *styles) btn(label string, onClick func(), opts ...button.Option) *button.Widget {
	base := []button.Option{
		button.Text(label), button.OnClick(onClick),
		button.SizeOpt(button.Small), button.VariantOpt(button.Outlined),
		button.PainterOpt(s.p.Button),
	}
	return button.New(append(base, opts...)...)
}

// primaryBtn is the filled, high-emphasis variant.
func (s *styles) primaryBtn(label string, onClick func(), opts ...button.Option) *button.Widget {
	return s.btn(label, onClick, append([]button.Option{button.VariantOpt(button.Filled)}, opts...)...)
}

// buttonDisabled disables a button while sig is true.
func buttonDisabled(sig state.Signal[bool]) button.Option { return button.DisabledSignal(sig) }

// spacer expands to push following siblings to the far edge of an HBox.
func spacer() widget.Widget { return primitives.Expanded(primitives.Box()) }

// --- formatting helpers (pure functions, unit-testable) ---

// fmtDuration renders uptimes like Proxmox: "2d 03:15:42" or "03:15:42".
func fmtDuration(d time.Duration) string {
	if d <= 0 {
		return "-"
	}
	total := int64(d.Seconds())
	days, h, m, sec := total/86400, total/3600%24, total/60%60, total%60
	if days > 0 {
		return fmt.Sprintf("%dd %02d:%02d:%02d", days, h, m, sec)
	}
	return fmt.Sprintf("%02d:%02d:%02d", h, m, sec)
}

// fmtMB renders megabytes as MB or GiB.
func fmtMB(mb int) string {
	if mb >= 1024 {
		return fmt.Sprintf("%.1f GiB", float64(mb)/1024)
	}
	return fmt.Sprintf("%d MiB", mb)
}

// fmtBytes renders a byte count with binary units.
func fmtBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// fmtPct renders a 0-100 value with no decimals.
func fmtPct(v float64) string { return fmt.Sprintf("%.0f%%", v) }

// vmLabel is the tree/table caption "100 (name)".
func vmLabel(vm model.VM) string { return fmt.Sprintf("%d (%s)", vm.ID, vm.Name) }

// wrapText breaks s into lines of at most width runes at spaces; dialogs have no text wrapping.
func wrapText(s string, width int) []string {
	var lines []string
	for _, para := range strings.Split(s, "\n") {
		line := ""
		for _, word := range strings.Fields(para) {
			for len([]rune(word)) > width { // hard-split very long tokens such as paths
				if line != "" {
					lines, line = append(lines, line), ""
				}
				r := []rune(word)
				lines, word = append(lines, string(r[:width])), string(r[width:])
			}
			switch {
			case line == "":
				line = word
			case len([]rune(line))+1+len([]rune(word)) <= width:
				line += " " + word
			default:
				lines, line = append(lines, line), word
			}
		}
		lines = append(lines, line)
	}
	return lines
}
