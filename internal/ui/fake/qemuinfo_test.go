package fake

import (
	"path/filepath"
	"testing"
)

func TestQEMUInfoMatchesInstalledFlag(t *testing.T) {
	for _, installed := range []bool{true, false} {
		s := New(WithoutSeed(), WithQEMUInstalled(installed))
		info := s.QEMUInfo()
		if info.Installed != installed || info.Installed != s.QEMUInstalled() {
			t.Fatalf("installed=%v info=%+v", installed, info)
		}
		if installed && (info.Source != "app" || info.SystemPath == "" || info.ImgPath == "") {
			t.Fatalf("installed info incomplete: %+v", info)
		}
		if !installed && (info.Source != "missing" || info.SystemPath != "" || info.ImgPath != "") {
			t.Fatalf("missing info must have no binaries: %+v", info)
		}
		if info.Dir == "" {
			t.Fatal("Dir must always be set (install target)")
		}
	}
}

func TestQEMUInfoFollowsInstall(t *testing.T) {
	s := New(WithoutSeed(), WithQEMUInstalled(false))
	if s.QEMUInfo().Installed {
		t.Fatal("should start missing")
	}
	if err := s.InstallQEMU(ctx, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if info := s.QEMUInfo(); !info.Installed || info.Source != "app" {
		t.Fatalf("after install: %+v", info)
	}
}

func TestAppPathsLayout(t *testing.T) {
	p := newEmpty().AppPaths()
	if p.DisksDir != filepath.Join(p.DataDir, "disks") || p.VMsDir != filepath.Join(p.DataDir, "vms") ||
		p.LogFile != filepath.Join(p.DataDir, "logs", "virtualos.log") {
		t.Fatalf("layout differs from internal/config: %+v", p)
	}
}
