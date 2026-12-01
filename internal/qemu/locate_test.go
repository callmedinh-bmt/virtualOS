package qemu

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeInfo struct{ mode fs.FileMode }

func (f fakeInfo) Name() string       { return "f" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return nil }

func testLocator(goos, qemuDir string, files map[string]bool, pathHit string) locator {
	return locator{
		goos: goos, qemuDir: qemuDir,
		lookPath: func(n string) (string, error) {
			if pathHit != "" {
				return filepath.Join(pathHit, n), nil
			}
			return "", errors.New("not in PATH")
		},
		stat: func(p string) (os.FileInfo, error) {
			if files[p] {
				return fakeInfo{}, nil
			}
			if files[p+"/"] {
				return fakeInfo{mode: fs.ModeDir}, nil
			}
			return nil, os.ErrNotExist
		},
		getenv: func(k string) string {
			if k == "LOCALAPPDATA" {
				return `C:\Users\u\AppData\Local`
			}
			return ""
		},
	}
}

func TestLocatorPrecedence(t *testing.T) {
	qdir := filepath.Join("opt", "q")
	app := filepath.Join(qdir, "qemu-img")
	l := testLocator("linux", qdir, map[string]bool{app: true}, "/pathdir")
	if got, err := l.find("qemu-img"); err != nil || got != app {
		t.Fatalf("app dir must win: %q %v", got, err)
	}
	l = testLocator("linux", qdir, nil, "/pathdir")
	if got, _ := l.find("qemu-img"); got != filepath.Join("/pathdir", "qemu-img") {
		t.Fatalf("PATH second: %q", got)
	}
	l = testLocator("linux", "", map[string]bool{filepath.Join("/usr/bin", "qemu-img"): true}, "")
	if got, err := l.find("qemu-img"); err != nil || got != filepath.Join("/usr/bin", "qemu-img") {
		t.Fatalf("default dir third: %q %v", got, err)
	}
	l = testLocator("linux", "", nil, "")
	if _, err := l.find("qemu-img"); err == nil {
		t.Fatal("expected not-found error")
	}
}

func TestLocatorRejectsDirectoryNamedLikeBinary(t *testing.T) {
	qdir := filepath.Join("opt", "q")
	l := testLocator("linux", qdir, map[string]bool{filepath.Join(qdir, "qemu-img") + "/": true}, "")
	if _, err := l.find("qemu-img"); err == nil {
		t.Fatal("a directory must not count as the binary")
	}
}

func TestLocatorWindowsExeSuffix(t *testing.T) {
	qdir := `C:\q`
	want := filepath.Join(qdir, "qemu-img.exe")
	l := testLocator("windows", qdir, map[string]bool{want: true}, "")
	if got, err := l.find("qemu-img"); err != nil || got != want {
		t.Fatalf("got %q %v", got, err)
	}
	if got := l.exeName("qemu-img.exe"); strings.HasSuffix(got, ".exe.exe") {
		t.Fatalf("double suffix: %q", got)
	}
}

func TestSystemBinaryNameOnlyKnownArchs(t *testing.T) {
	for arch, ok := range map[string]bool{
		"x86_64": true, "aarch64": true, "": false, "../x86_64": false, "x86_64 ": false, "riscv64": false,
		"x86_64;rm": false, "X86_64": false,
	} {
		n, err := systemBinaryName(arch)
		if (err == nil) != ok {
			t.Errorf("arch %q: err=%v", arch, err)
		}
		if ok && n != "qemu-system-"+arch {
			t.Errorf("name = %q", n)
		}
	}
}

func TestFirmwareLookup(t *testing.T) {
	bin := filepath.Join("opt", "q")
	code := filepath.Join(bin, "share", "edk2-x86_64-code.fd")
	vars := filepath.Join(bin, "share", "edk2-i386-vars.fd")
	l := testLocator("linux", "", map[string]bool{code: true, vars: true}, "")
	c, v, err := l.firmware(bin, "x86_64")
	if err != nil || c != code || v != vars {
		t.Fatalf("c=%q v=%q err=%v", c, v, err)
	}
	if _, _, err := l.firmware(bin, "aarch64"); err == nil {
		t.Fatal("missing aarch64 firmware must error")
	}
	l = testLocator("linux", "", map[string]bool{code: true}, "")
	if _, _, err := l.firmware(bin, "x86_64"); err == nil {
		t.Fatal("missing vars template must error")
	}
}
