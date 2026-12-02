package service

import (
	"path/filepath"
	"testing"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/config"
	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

func TestQEMUInfoDelegatesToBackend(t *testing.T) {
	e := newEnv(t)
	want := model.QEMUInfo{Installed: true, Source: "path", Dir: "/d", SystemPath: "/s", ImgPath: "/i"}
	e.be.info = &want
	if got := e.svc.QEMUInfo(); got != want {
		t.Fatalf("QEMUInfo = %+v, want %+v", got, want)
	}
	e.be.info = nil
	e.be.installed = false
	if got := e.svc.QEMUInfo(); got.Installed || got.Source != "missing" {
		t.Fatalf("missing: %+v", got)
	}
}

func TestAppPathsLayout(t *testing.T) {
	e := newEnv(t)
	p := e.svc.AppPaths()
	want := model.AppPaths{
		DataDir:  e.data,
		DisksDir: filepath.Join(e.data, "disks"),
		VMsDir:   filepath.Join(e.data, "vms"),
		LogFile:  filepath.Join(e.data, "logs", "virtualos.log"),
	}
	if p != want {
		t.Fatalf("AppPaths = %+v, want %+v", p, want)
	}
}

// The service layout must stay identical to internal/config, which creates the dirs.
func TestPropertyAppPathsMatchConfig(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		seg := rapid.StringMatching("[a-zA-Z0-9_]{1,8}")
		data := filepath.Join("data", seg.Draw(t, "a"), seg.Draw(t, "b"))
		cfg := config.Config{DataDir: data}
		svc, err := New(Deps{Store: newFakeStore(), Backend: newFakeBackend(), Host: fakeHost{}, DataDir: data})
		if err != nil {
			t.Fatal(err)
		}
		p := svc.AppPaths()
		if p.DataDir != cfg.DataDir || p.DisksDir != cfg.DisksDir() || p.VMsDir != cfg.VMsDir() || p.LogFile != cfg.LogFile() {
			t.Fatalf("service %+v != config {%s %s %s %s}", p, cfg.DataDir, cfg.DisksDir(), cfg.VMsDir(), cfg.LogFile())
		}
	})
}
