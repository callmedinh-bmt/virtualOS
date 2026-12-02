package qemu

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// infoBackend builds a Backend whose locator is fully faked (no real FS/PATH).
func infoBackend(t *testing.T, goos, qdir string, files map[string]bool, pathHit string) *Backend {
	t.Helper()
	b := New(Options{DataDir: t.TempDir(), QEMUDir: qdir, Runner: &fakeRunner{t: t}, GOOS: goos})
	b.loc = testLocator(goos, qdir, files, pathHit)
	return b
}

func TestInfoSourceApp(t *testing.T) {
	qdir := filepath.Join(string(filepath.Separator)+"opt", "q")
	sys, img := filepath.Join(qdir, "qemu-system-x86_64"), filepath.Join(qdir, "qemu-img")
	b := infoBackend(t, "linux", qdir, map[string]bool{sys: true, img: true}, "/pathdir")
	info := b.Info()
	if !info.Installed || info.Source != "app" || info.Dir != qdir || info.SystemPath != sys || info.ImgPath != img {
		t.Fatalf("info = %+v", info)
	}
	if b.Installed() != info.Installed {
		t.Fatal("Installed() and Info().Installed disagree")
	}
}

func TestInfoDirKeepsUncleanQEMUDirVerbatim(t *testing.T) {
	sep := string(filepath.Separator)
	clean := filepath.Join(sep+"opt", "q")
	unclean := sep + "opt" + sep + "x" + sep + ".." + sep + "q"
	files := map[string]bool{filepath.Join(clean, "qemu-system-x86_64"): true, filepath.Join(clean, "qemu-img"): true}
	info := infoBackend(t, "linux", unclean, files, "").Info()
	if !info.Installed || info.Source != "app" || info.Dir != unclean {
		t.Fatalf("info = %+v", info)
	}
}

func TestInfoPathDirEqualsQEMUDirReportsApp(t *testing.T) {
	sep := string(filepath.Separator)
	qdir := filepath.Join(sep+"opt", "q")
	for _, tc := range []struct {
		name, goos, pathDir, want string
	}{
		{"windows case-insensitive", "windows", strings.ToUpper(qdir), "app"},
		{"linux case-sensitive", "linux", strings.ToUpper(qdir), "path"},
		{"unclean dir", "linux", sep + "opt" + sep + "x" + sep + ".." + sep + "q", "app"},
		{"other dir", "linux", sep + "opt" + sep + "other", "path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := infoBackend(t, tc.goos, qdir, nil, "")
			b.loc.lookPath = func(n string) (string, error) {
				return tc.pathDir + sep + b.loc.exeName(n), nil // not Join: keep the dir unclean
			}
			info := b.Info()
			if !info.Installed || info.Source != tc.want || info.Dir != qdir {
				t.Fatalf("info = %+v, want source %q", info, tc.want)
			}
		})
	}
}

func TestInfoSourcePathAndDefault(t *testing.T) {
	b := infoBackend(t, "linux", "", nil, "/pathdir")
	if info := b.Info(); !info.Installed || info.Source != "path" || info.Dir != "" {
		t.Fatalf("path: %+v", info)
	}
	files := map[string]bool{
		filepath.Join("/usr/bin", "qemu-system-x86_64"): true, filepath.Join("/usr/bin", "qemu-img"): true,
	}
	b = infoBackend(t, "linux", "/opt/q", files, "")
	info := b.Info()
	if !info.Installed || info.Source != "default" || info.Dir != "/opt/q" {
		t.Fatalf("default: %+v", info)
	}
}

func TestInfoMissing(t *testing.T) {
	qdir := filepath.Join("opt", "q")
	sysOnly := filepath.Join(qdir, "qemu-system-x86_64")
	imgOnly := filepath.Join(qdir, "qemu-img")
	for _, tc := range []struct {
		name     string
		files    map[string]bool
		wantSys  string
		wantImg  string
		wantInst bool
	}{
		{"nothing", nil, "", "", false},
		{"system without img", map[string]bool{sysOnly: true}, sysOnly, "", false},
		{"img without system", map[string]bool{imgOnly: true}, "", imgOnly, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := infoBackend(t, "linux", qdir, tc.files, "")
			info := b.Info()
			if info.Installed != tc.wantInst || info.Source != "missing" || info.Dir != qdir ||
				info.SystemPath != tc.wantSys || info.ImgPath != tc.wantImg {
				t.Fatalf("info = %+v", info)
			}
			if b.Installed() != info.Installed {
				t.Fatal("Installed() and Info().Installed disagree")
			}
		})
	}
}

func TestInfoLookPathErrorIsMissing(t *testing.T) {
	b := infoBackend(t, "linux", "/opt/q", nil, "")
	b.loc.lookPath = func(string) (string, error) { return "", errors.New("boom") }
	if info := b.Info(); info.Installed || info.Source != "missing" || info.Dir != "/opt/q" {
		t.Fatalf("info = %+v", info)
	}
}

// genPath builds paths from segments that stress Clean: ".", "..", empty, mixed case.
func genPath() *rapid.Generator[string] {
	seg := rapid.SampledFrom([]string{"a", "A", "b", "B", "..", ".", "", "opt", "OPT", "q"})
	return rapid.Map(rapid.SliceOfN(seg, 0, 6), func(s []string) string {
		return strings.Join(s, "/")
	})
}

func TestPropertySamePath(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		goos := rapid.SampledFrom([]string{"windows", "linux", "darwin"}).Draw(t, "goos")
		l := locator{goos: goos}
		a, b := genPath().Draw(t, "a"), genPath().Draw(t, "b")
		if !l.samePath(a, a) {
			t.Fatalf("not reflexive for %q", a)
		}
		if l.samePath(a, b) != l.samePath(b, a) {
			t.Fatalf("asymmetric for %q, %q", a, b)
		}
		if l.samePath(a, b) != l.samePath(filepath.Clean(a), b) || l.samePath(a, b) != l.samePath(a, filepath.Clean(b)) {
			t.Fatalf("not invariant under Clean for %q, %q", a, b)
		}
		if got, want := l.samePath(a, strings.ToUpper(a)), goos == "windows" || strings.ToUpper(filepath.Clean(a)) == filepath.Clean(a); got != want {
			t.Fatalf("case handling goos=%s a=%q got %v want %v", goos, a, got, want)
		}
	})
}
