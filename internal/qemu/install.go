package qemu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	powershell    = "powershell"
	nsisIndexURL  = "https://qemu.weilnetz.de/w64/"
	maxInstaller  = 1 << 30 // 1 GiB cap: guards against a runaway or hostile response
	maxIndexBytes = 2 << 20
	indexTimeout  = 30 * time.Second
	downloadLimit = 20 * time.Minute
)

var nsisRe = regexp.MustCompile(`qemu-w64-setup-(\d{8})\.exe`)

// Install installs QEMU using the platform's package manager and verifies the result.
func (b *Backend) Install(ctx context.Context, progress func(string)) error {
	if progress == nil {
		progress = func(string) {}
	}
	report := func(line string) {
		b.log.Info("qemu install", "step", line)
		progress(line)
	}
	var err error
	switch b.goos {
	case "windows":
		err = b.installWindows(ctx, report)
	case "linux":
		err = b.installLinux(ctx, report)
	case "darwin":
		err = b.installDarwin(ctx, report)
	default:
		err = fmt.Errorf("unsupported OS %q", b.goos)
	}
	if err != nil {
		b.log.Error("qemu install failed", "err", err)
		return fmt.Errorf("install qemu: %w", err)
	}
	if !b.Installed() {
		return errors.New("install qemu: installer finished but qemu-system/qemu-img were not found; restart the app or set VIRTUALOS_QEMU_DIR")
	}
	report("QEMU is installed")
	return nil
}

// runStep runs a command and forwards its output lines to progress.
func (b *Backend) runStep(ctx context.Context, report func(string), name string, args ...string) error {
	report("$ " + name + " " + strings.Join(args, " "))
	out, err := b.runner.Output(ctx, name, args...)
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			report(l)
		}
	}
	return err
}

// installWindows always installs into the app's own QEMUDir (never system-wide),
// so the app can link to it and uninstalling the app leaves no stray QEMU behind.
func (b *Backend) installWindows(ctx context.Context, report func(string)) error {
	return b.installNSIS(ctx, report)
}

// psQuote makes s a PowerShell single-quoted literal (no variable expansion).
// PowerShell also treats the curly quotes U+2018..U+201B as single quotes, so each is doubled too.
func psQuote(s string) string { return "'" + psQuoteEscaper.Replace(s) + "'" }

var psQuoteEscaper = strings.NewReplacer(
	"'", "''", "\u2018", "\u2018\u2018", "\u2019", "\u2019\u2019", "\u201a", "\u201a\u201a", "\u201b", "\u201b\u201b",
)

// maxInstallerTries bounds how many releases are attempted: upstream sometimes
// publishes a build whose DLLs do not match (e.g. libcrypto-4 shipped while
// libspice needs libcrypto-3), so we fall back to the previous release.
const maxInstallerTries = 4

func (b *Backend) installNSIS(ctx context.Context, report func(string)) error {
	if b.qemuDir == "" {
		return errors.New("VIRTUALOS_QEMU_DIR is not set; cannot choose a silent-install target")
	}
	names, err := b.listInstallers(ctx)
	if err != nil {
		return err
	}
	if len(names) > maxInstallerTries {
		names = names[:maxInstallerTries]
	}
	var failures []string
	for _, name := range names {
		err := b.installOne(ctx, report, name)
		if err == nil {
			err = b.smokeTest(ctx)
		}
		if err == nil {
			return nil
		}
		b.log.Warn("qemu installer unusable, trying an older release", "installer", name, "err", err)
		report(fmt.Sprintf("%s is not usable (%v); trying an older release", name, err))
		failures = append(failures, name+": "+err.Error())
		if ctx.Err() != nil {
			break
		}
	}
	return fmt.Errorf("no working QEMU release found (%s)", strings.Join(failures, "; "))
}

// smokeTest runs qemu-system once: a missing DLL surfaces here, at install time,
// instead of as an opaque "exited before QMP was ready" when a VM is started.
func (b *Backend) smokeTest(ctx context.Context) error {
	bin, err := b.loc.find("qemu-system-x86_64")
	if err != nil {
		return err
	}
	if _, err := b.runner.Output(ctx, bin, "--version"); err != nil {
		return fmt.Errorf("installed QEMU does not start: %w", err)
	}
	return nil
}

// installOne downloads one installer and runs it silently into qemuDir,
// replacing whatever a previous (rejected) attempt left there.
func (b *Backend) installOne(ctx context.Context, report func(string), name string) error {
	tmp, err := os.MkdirTemp("", "virtualos-qemu-")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, name)
	report("downloading " + nsisIndexURL + name)
	if err := b.download(ctx, nsisIndexURL+name, file, newDownloadReporter(name, report)); err != nil {
		return err
	}
	// Stale DLLs from a rejected release must not mix with the next one.
	if err := os.RemoveAll(b.qemuDir); err != nil {
		return fmt.Errorf("clean qemu dir %s: %w", b.qemuDir, err)
	}
	if err := os.MkdirAll(b.qemuDir, 0o755); err != nil {
		return fmt.Errorf("create qemu dir %s: %w", b.qemuDir, err)
	}
	// NSIS requires /D= to be last and unquoted.
	err = b.runStep(ctx, report, file, "/S", "/D="+b.qemuDir)
	if err == nil && b.Installed() {
		return nil
	}
	// The QEMU installer asks for admin rights even for a user-writable target;
	// a non-elevated CreateProcess fails with "requires elevation". Retry via UAC.
	report(fmt.Sprintf("direct install failed (%v); retrying with administrator prompt", err))
	script := fmt.Sprintf("Start-Process -FilePath %s -ArgumentList '/S',%s -Verb RunAs -Wait",
		psQuote(file), psQuote("/D="+b.qemuDir))
	return b.runStep(ctx, report, powershell, "-NoProfile", "-NonInteractive", "-Command", script)
}

// listInstallers returns installer file names, newest first.
func (b *Backend) listInstallers(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, indexTimeout)
	defer cancel()
	resp, err := b.get(ctx, nsisIndexURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxIndexBytes))
	if err != nil {
		return nil, fmt.Errorf("read installer index: %w", err)
	}
	seen := map[string]bool{}
	var names []string
	for _, m := range nsisRe.FindAllString(string(body), -1) {
		if !seen[m] {
			seen[m] = true
			names = append(names, m)
		}
	}
	if len(names) == 0 {
		return nil, errors.New("no qemu-w64-setup-*.exe found on the download page")
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names))) // fixed-width date stamps sort lexically
	return names, nil
}

func (b *Backend) get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build request %s: %w", url, err)
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("get %s: unexpected HTTP status %d", url, resp.StatusCode)
	}
	return resp, nil
}

// downloadReporter turns byte counts into "NN%" lines (the UI progress bar parses
// them), emitting one line per progressStep percent so the log is not flooded.
type downloadReporter struct {
	name   string
	report func(string)
	last   int
}

const progressStep = 5

func newDownloadReporter(name string, report func(string)) *downloadReporter {
	return &downloadReporter{name: name, report: report, last: -progressStep}
}

func (d *downloadReporter) update(done, total int64) {
	if total <= 0 {
		return // unknown size: no honest percentage to show
	}
	pct := int(min(done*100/total, 100))
	if pct < d.last+progressStep && pct < 100 || pct == d.last {
		return
	}
	d.last = pct
	d.report(fmt.Sprintf("downloading %s: %d%% (%.1f / %.1f MB)", d.name, pct, float64(done)/(1<<20), float64(total)/(1<<20)))
}

// progressReader reports bytes as they are read.
type progressReader struct {
	r     io.Reader
	done  int64
	total int64
	rep   *downloadReporter
}

func (p *progressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	p.done += int64(n)
	if p.rep != nil {
		p.rep.update(p.done, p.total)
	}
	return n, err
}

func (b *Backend) download(ctx context.Context, url, dest string, rep *downloadReporter) error {
	ctx, cancel := context.WithTimeout(ctx, downloadLimit)
	defer cancel()
	resp, err := b.get(ctx, url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o700)
	if err != nil {
		return fmt.Errorf("create %s: %w", dest, err)
	}
	n, copyErr := io.Copy(f, io.LimitReader(&progressReader{r: resp.Body, total: resp.ContentLength, rep: rep}, maxInstaller+1))
	if closeErr := f.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return fmt.Errorf("download %s: %w", url, copyErr)
	}
	if n > maxInstaller {
		return fmt.Errorf("download %s: exceeds %d byte limit", url, int64(maxInstaller))
	}
	return nil
}

// linuxInstallCmd picks the distro package manager.
func (b *Backend) linuxInstallCmd() ([]string, error) {
	cmds := []struct {
		bin  string
		args []string
	}{
		{"apt-get", []string{"install", "-y", "qemu-system-x86", "qemu-utils"}},
		{"dnf", []string{"install", "-y", "qemu-system-x86", "qemu-img"}},
		{"pacman", []string{"-S", "--noconfirm", "qemu-system-x86", "qemu-img"}},
	}
	for _, c := range cmds {
		if p, err := b.loc.lookPath(c.bin); err == nil {
			return append([]string{p}, c.args...), nil
		}
	}
	return nil, errors.New("no supported package manager (apt-get, dnf, pacman) found; install QEMU manually")
}

func (b *Backend) installLinux(ctx context.Context, report func(string)) error {
	cmd, err := b.linuxInstallCmd()
	if err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		sudo, err := b.loc.lookPath("sudo")
		if err != nil {
			return fmt.Errorf("root is required and sudo is missing; run manually: %s", strings.Join(cmd, " "))
		}
		// -n: never prompt, the app has no terminal to type a password into.
		if _, err := b.runner.Output(ctx, sudo, "-n", "true"); err != nil {
			return fmt.Errorf("passwordless sudo is not available; run manually in a terminal: sudo %s", strings.Join(cmd, " "))
		}
		cmd = append([]string{sudo, "-n"}, cmd...)
	}
	return b.runStep(ctx, report, cmd[0], cmd[1:]...)
}

func (b *Backend) installDarwin(ctx context.Context, report func(string)) error {
	brew, err := b.loc.lookPath("brew")
	if err != nil {
		for _, p := range []string{"/opt/homebrew/bin/brew", "/usr/local/bin/brew"} {
			if b.loc.isFile(p) {
				brew, err = p, nil
				break
			}
		}
	}
	if err != nil {
		return errors.New("Homebrew not found; install it from https://brew.sh then retry")
	}
	return b.runStep(ctx, report, brew, "install", "qemu")
}
