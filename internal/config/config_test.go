package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func cfgDir(dir string) func() (string, error) { return func() (string, error) { return dir, nil } }

func TestResolveDefaults(t *testing.T) {
	base := t.TempDir()
	c, err := Resolve(env(nil), cfgDir(base))
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != filepath.Join(base, "VirtualOS") || c.QEMUDir != filepath.Join(c.DataDir, "qemu") || c.LogLevel != "info" {
		t.Fatalf("cfg = %+v", c)
	}
	if c.VMsDir() != filepath.Join(c.DataDir, "vms") || c.DisksDir() != filepath.Join(c.DataDir, "disks") ||
		c.LogFile() != filepath.Join(c.DataDir, "logs", "virtualos.log") {
		t.Fatalf("derived paths wrong: %s %s %s", c.VMsDir(), c.DisksDir(), c.LogFile())
	}
}

func TestResolveEnvOverrides(t *testing.T) {
	data, q := t.TempDir(), t.TempDir()
	c, err := Resolve(env(map[string]string{EnvDataDir: data, EnvQEMUDir: q, EnvLogLevel: "debug"}),
		func() (string, error) {
			t.Fatal("userConfigDir must not be consulted when VIRTUALOS_DATA_DIR is set")
			return "", nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != data || c.QEMUDir != q || c.LogLevel != "debug" {
		t.Fatalf("cfg = %+v", c)
	}
}

func TestResolveQEMUDirFollowsDataDirOverride(t *testing.T) {
	data := t.TempDir()
	c, _ := Resolve(env(map[string]string{EnvDataDir: data}), cfgDir("/unused"))
	if c.QEMUDir != filepath.Join(data, "qemu") {
		t.Fatalf("QEMUDir = %s", c.QEMUDir)
	}
}

func TestResolveRelativePathsBecomeAbsolute(t *testing.T) {
	c, err := Resolve(env(map[string]string{EnvDataDir: "rel/data", EnvQEMUDir: "rel/q"}), cfgDir("/x"))
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(c.DataDir) || !filepath.IsAbs(c.QEMUDir) {
		t.Fatalf("not absolute: %+v", c)
	}
}

func TestResolveUserConfigDirError(t *testing.T) {
	boom := errors.New("no home")
	_, err := Resolve(env(nil), func() (string, error) { return "", boom })
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), EnvDataDir) {
		t.Fatalf("err = %v (must wrap cause and mention %s)", err, EnvDataDir)
	}
	// An explicit data dir must still work when the OS lookup is broken.
	if _, err := Resolve(env(map[string]string{EnvDataDir: t.TempDir()}), func() (string, error) { return "", boom }); err != nil {
		t.Fatalf("explicit dir must not need userConfigDir: %v", err)
	}
}

func TestResolveDoesNotTouchDisk(t *testing.T) {
	base := filepath.Join(t.TempDir(), "never-created")
	if _, err := Resolve(env(nil), cfgDir(base)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(base); err == nil {
		t.Fatal("Resolve created directories")
	}
}

func TestEnsureDirsCreatesAllAndIsIdempotent(t *testing.T) {
	c, _ := Resolve(env(map[string]string{EnvDataDir: filepath.Join(t.TempDir(), "d")}), cfgDir("/x"))
	for i := 0; i < 2; i++ {
		if err := c.EnsureDirs(); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{c.VMsDir(), c.DisksDir(), c.LogsDir()} {
		if st, err := os.Stat(d); err != nil || !st.IsDir() {
			t.Fatalf("%s missing", d)
		}
	}
}

func TestEnsureDirsErrorHasContext(t *testing.T) {
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := Config{DataDir: filepath.Join(f, "sub")}
	err := c.EnsureDirs()
	if err == nil || !strings.Contains(err.Error(), "create directory") || !strings.Contains(err.Error(), "vms") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadReadsProcessEnvironment(t *testing.T) {
	data := filepath.Join(t.TempDir(), "loaded")
	t.Setenv(EnvDataDir, data)
	t.Setenv(EnvQEMUDir, "")
	t.Setenv(EnvLogLevel, "warn")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != data || c.LogLevel != "warn" {
		t.Fatalf("cfg = %+v", c)
	}
	if _, err := os.Stat(c.LogsDir()); err != nil {
		t.Fatal("Load must create the directories")
	}
}

// Counterexample: a whitespace-only value is treated as a real directory name
// (a directory literally called " " is created) instead of "unset".
func TestCounterexampleBlankEnvTreatedAsUnset(t *testing.T) {
	base := t.TempDir()
	c, err := Resolve(env(map[string]string{EnvDataDir: "   "}), cfgDir(base))
	if err != nil {
		return
	}
	if c.DataDir != filepath.Join(base, "VirtualOS") {
		t.Fatalf("blank %s used literally: %q", EnvDataDir, c.DataDir)
	}
}

func TestResolveAlwaysAbsoluteProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		data := rapid.StringMatching(`[a-zA-Z0-9_./-]{0,20}`).Draw(rt, "data")
		qemu := rapid.StringMatching(`[a-zA-Z0-9_./-]{0,20}`).Draw(rt, "qemu")
		c, err := Resolve(env(map[string]string{EnvDataDir: data, EnvQEMUDir: qemu}), cfgDir(t.TempDir()))
		if err != nil {
			rt.Fatalf("err: %v", err)
		}
		for _, p := range []string{c.DataDir, c.QEMUDir, c.VMsDir(), c.DisksDir(), c.LogsDir(), c.LogFile()} {
			if !filepath.IsAbs(p) {
				rt.Fatalf("%q is not absolute", p)
			}
		}
		if !strings.HasPrefix(c.VMsDir(), c.DataDir) || !strings.HasPrefix(c.LogFile(), c.LogsDir()) {
			rt.Fatal("derived dirs escape the data dir")
		}
	})
}
