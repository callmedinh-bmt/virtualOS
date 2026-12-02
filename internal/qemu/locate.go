package qemu

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// locator finds QEMU binaries and firmware. OS access is injected for tests.
type locator struct {
	goos     string
	qemuDir  string
	lookPath func(string) (string, error)
	stat     func(string) (os.FileInfo, error)
	getenv   func(string) string
}

func newLocator(goos, qemuDir string) locator {
	return locator{goos: goos, qemuDir: qemuDir, lookPath: exec.LookPath, stat: os.Stat, getenv: os.Getenv}
}

// defaultDirs are the well-known install locations per OS.
func (l locator) defaultDirs() []string {
	switch l.goos {
	case "windows":
		dirs := []string{`C:\Program Files\qemu`}
		if la := l.getenv("LOCALAPPDATA"); la != "" {
			dirs = append(dirs, filepath.Join(la, "Programs", "qemu"))
		}
		return dirs
	case "darwin":
		return []string{"/opt/homebrew/bin", "/usr/local/bin"}
	default:
		return []string{"/usr/bin", "/usr/local/bin"}
	}
}

func (l locator) exeName(name string) string {
	if l.goos == "windows" && !strings.HasSuffix(name, ".exe") {
		return name + ".exe"
	}
	return name
}

func (l locator) isFile(path string) bool {
	fi, err := l.stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// find resolves a binary: app QEMU dir first (so a bundled/installed copy wins),
// then PATH, then default directories.
func (l locator) find(name string) (string, error) {
	p, _, err := l.findWithSource(name)
	return p, err
}

// samePath compares paths after Clean; Windows paths are case-insensitive.
func (l locator) samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if l.goos == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// findWithSource is find plus where the binary came from: "app", "path" or "default".
func (l locator) findWithSource(name string) (path, source string, err error) {
	exe := l.exeName(name)
	if l.qemuDir != "" {
		if p := filepath.Join(l.qemuDir, exe); l.isFile(p) {
			return p, "app", nil
		}
	}
	if p, lerr := l.lookPath(name); lerr == nil {
		// PATH may itself contain the app dir; report that as "app".
		if l.qemuDir != "" && l.samePath(filepath.Dir(p), l.qemuDir) {
			return p, "app", nil
		}
		return p, "path", nil
	}
	for _, d := range l.defaultDirs() {
		if p := filepath.Join(d, exe); l.isFile(p) {
			return p, "default", nil
		}
	}
	return "", "", fmt.Errorf("%s not found in %q, PATH or default locations", name, l.qemuDir)
}

// systemBinaryName maps a VM arch to its qemu-system binary; unknown archs are
// rejected so the name can never be attacker-controlled.
func systemBinaryName(arch string) (string, error) {
	switch arch {
	case "x86_64", "aarch64":
		return "qemu-system-" + arch, nil
	}
	return "", fmt.Errorf("unsupported arch %q", arch)
}

func (l locator) shareDirs(binDir string) []string {
	dirs := []string{filepath.Join(binDir, "share"), filepath.Join(binDir, "..", "share", "qemu")}
	switch l.goos {
	case "linux":
		dirs = append(dirs, "/usr/share/qemu", "/usr/share/OVMF", "/usr/share/edk2/ovmf", "/usr/share/edk2/x64", "/usr/share/edk2-ovmf/x64")
	case "darwin":
		dirs = append(dirs, "/opt/homebrew/share/qemu", "/usr/local/share/qemu")
	case "windows":
		for _, d := range l.defaultDirs() {
			dirs = append(dirs, filepath.Join(d, "share"))
		}
	}
	return dirs
}

func (l locator) findFirmware(binDir string, names ...string) (string, error) {
	for _, d := range l.shareDirs(binDir) {
		for _, n := range names {
			if p := filepath.Join(d, n); l.isFile(p) {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("firmware %v not found in QEMU share directories", names)
}

// firmware returns the UEFI code and variable-store templates for an arch.
func (l locator) firmware(binDir, arch string) (code, vars string, err error) {
	codeNames, varNames := []string{"edk2-x86_64-code.fd", "OVMF_CODE.fd"}, []string{"edk2-i386-vars.fd", "OVMF_VARS.fd"}
	if arch == "aarch64" {
		codeNames, varNames = []string{"edk2-aarch64-code.fd", "AAVMF_CODE.fd"}, []string{"edk2-arm-vars.fd", "AAVMF_VARS.fd"}
	}
	if code, err = l.findFirmware(binDir, codeNames...); err != nil {
		return "", "", err
	}
	if vars, err = l.findFirmware(binDir, varNames...); err != nil {
		return "", "", err
	}
	return code, vars, nil
}
