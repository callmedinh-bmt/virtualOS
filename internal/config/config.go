// Package config loads VirtualOS runtime configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Environment variable names. Kept as constants so docs and tests share one source.
const (
	EnvDataDir  = "VIRTUALOS_DATA_DIR"
	EnvQEMUDir  = "VIRTUALOS_QEMU_DIR"
	EnvLogLevel = "VIRTUALOS_LOG_LEVEL"

	dataDirName     = "data"
	defaultLogLevel = "info"
	dirPerm         = 0o750
)

// Config holds resolved settings. All paths are absolute.
type Config struct {
	DataDir  string
	QEMUDir  string
	LogLevel string
}

// VMsDir is where per-VM <id>.conf.json files live.
func (c Config) VMsDir() string { return filepath.Join(c.DataDir, "vms") }

// DisksDir is where qcow2 images live.
func (c Config) DisksDir() string { return filepath.Join(c.DataDir, "disks") }

// LogsDir is where virtualos.log lives.
func (c Config) LogsDir() string { return filepath.Join(c.DataDir, "logs") }

// LogFile is the path of the main log file.
func (c Config) LogFile() string { return filepath.Join(c.LogsDir(), "virtualos.log") }

// Load reads the process environment and creates the data directories.
// Default data dir is <folder of the executable>/data, so the app stays portable.
func Load() (Config, error) {
	cfg, err := Resolve(os.Getenv, executableDir)
	if err != nil {
		return Config{}, err
	}
	if err := cfg.EnsureDirs(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// executableDir returns the folder containing the running binary.
func executableDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Dir(exe), nil
}

// Resolve computes the config without touching the disk. getenv and appDir
// are injected so tests do not depend on the real environment.
func Resolve(getenv func(string) string, appDir func() (string, error)) (Config, error) {
	dataDir := strings.TrimSpace(getenv(EnvDataDir))
	if dataDir == "" {
		base, err := appDir()
		if err != nil {
			return Config{}, fmt.Errorf("config: resolve default data dir (set %s to override): %w", EnvDataDir, err)
		}
		dataDir = filepath.Join(base, dataDirName)
	}
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return Config{}, fmt.Errorf("config: make data dir %q absolute: %w", dataDir, err)
	}

	qemuDir := getenv(EnvQEMUDir)
	if qemuDir == "" {
		qemuDir = filepath.Join(dataDir, "qemu")
	}
	qemuDir, err = filepath.Abs(qemuDir)
	if err != nil {
		return Config{}, fmt.Errorf("config: make qemu dir %q absolute: %w", qemuDir, err)
	}

	level := getenv(EnvLogLevel)
	if level == "" {
		level = defaultLogLevel
	}
	return Config{DataDir: dataDir, QEMUDir: qemuDir, LogLevel: level}, nil
}

// EnsureDirs creates data/{vms,disks,logs}.
func (c Config) EnsureDirs() error {
	for _, d := range []string{c.VMsDir(), c.DisksDir(), c.LogsDir()} {
		if err := os.MkdirAll(d, dirPerm); err != nil {
			return fmt.Errorf("config: create directory %q: %w", d, err)
		}
	}
	return nil
}
