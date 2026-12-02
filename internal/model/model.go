// Package model defines the shared types and interfaces of VirtualOS.
// Every other package depends on this one; it depends on nothing internal.
package model

import (
	"context"
	"time"
)

// State is the lifecycle state of a VM.
type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StatePaused   State = "paused"
	StateStopping State = "stopping"
	StateError    State = "error"
)

// Disk is a virtual disk image (qcow2) attached to a VM.
type Disk struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	SizeGB int    `json:"sizeGb"`
	Bus    string `json:"bus"` // virtio | sata | ide
}

// NIC is a virtual network card using QEMU user-mode (NAT) networking.
type NIC struct {
	Model   string   `json:"model"`   // virtio-net-pci | e1000 | rtl8139
	MAC     string   `json:"mac"`     // empty = auto-generate on create
	HostFwd []string `json:"hostFwd"` // e.g. "tcp::2222-:22"
}

// VM is the persisted configuration of a virtual machine.
type VM struct {
	ID          int       `json:"id"` // assigned by Store.Save when 0 (starts at 100, like Proxmox)
	Name        string    `json:"name"`
	OS          string    `json:"os"`   // linux | windows | other
	Arch        string    `json:"arch"` // x86_64 | aarch64
	Sockets     int       `json:"sockets"`
	Cores       int       `json:"cores"`
	MemoryMB    int       `json:"memoryMb"`
	BIOS        string    `json:"bios"`    // seabios | uefi
	Machine     string    `json:"machine"` // q35 | pc
	Accel       string    `json:"accel"`   // auto | whpx | kvm | hvf | tcg
	Display     string    `json:"display"` // embedded | sdl | gtk | vnc | none (embedded = shown inside the app via a loopback VNC)
	VNCPort     int       `json:"vncPort"` // used when Display == vnc (5900+N)
	ISO         string    `json:"iso"`     // optional boot CD image path
	Disks       []Disk    `json:"disks"`
	NICs        []NIC     `json:"nics"`
	StartOnBoot bool      `json:"startOnBoot"`
	Notes       string    `json:"notes"`
	CreatedAt   time.Time `json:"createdAt"`
}

// DiskUsage is the size of a qcow2 image: ActualBytes is what it occupies on the host,
// VirtualBytes is the size the guest sees.
type DiskUsage struct {
	ActualBytes  int64
	VirtualBytes int64
}

// Status is the live runtime status of a VM.
type Status struct {
	State     State
	PID       int
	Uptime    time.Duration
	CPUPct    float64 // 0-100 of one host-process-normalised CPU
	MemUsedMB int
	Err       string // last error message when State == StateError
}

// Snapshot is a qcow2 internal snapshot of a VM disk.
type Snapshot struct {
	Name      string
	CreatedAt time.Time
	SizeBytes int64
}

// HostInfo is a sample of host resource usage for the Datacenter dashboard.
type HostInfo struct {
	Hostname    string
	OS          string
	CPUModel    string
	CPUCores    int
	CPUPct      float64 // 0-100
	MemTotalMB  int
	MemUsedMB   int
	DiskTotalGB int
	DiskUsedGB  int
	Uptime      time.Duration
}

// Task is an entry in the task/event log (like Proxmox "Tasks").
type Task struct {
	ID      int
	Time    time.Time
	VMID    int // 0 = datacenter-level
	Action  string
	Status  string // running | ok | error
	Message string
}

// QEMUInfo describes where the app found (or would install) QEMU.
type QEMUInfo struct {
	Installed  bool
	Source     string // "app" (QEMUDir) | "path" (PATH) | "default" (OS default dir) | "missing"
	Dir        string // app-managed QEMU directory (VIRTUALOS_QEMU_DIR); install target
	SystemPath string // resolved qemu-system-<arch> binary, empty if missing
	ImgPath    string // resolved qemu-img binary, empty if missing
}

// AppPaths lists the directories the app reads and writes, for the Settings tab.
type AppPaths struct {
	DataDir  string
	DisksDir string
	VMsDir   string
	LogFile  string
}

// Store persists VM configurations. Implementations must be safe for concurrent use.
type Store interface {
	List() ([]VM, error)
	Get(id int) (VM, error)
	// Save inserts (ID==0 -> assigns next free ID >= 100) or updates; returns the stored VM.
	Save(vm VM) (VM, error)
	Delete(id int) error
}

// Backend controls the hypervisor (QEMU). Implementations must be safe for concurrent use.
type Backend interface {
	// Installed reports whether qemu-system and qemu-img are usable.
	Installed() bool
	// Info reports where the binaries were resolved from.
	Info() QEMUInfo
	Version(ctx context.Context) (string, error)
	// Install downloads/installs QEMU; progress receives human-readable lines.
	Install(ctx context.Context, progress func(string)) error

	Start(ctx context.Context, vm VM) error
	// Stop requests ACPI shutdown; force kills the process.
	Stop(ctx context.Context, id int, force bool) error
	Pause(ctx context.Context, id int) error
	Resume(ctx context.Context, id int) error
	Reset(ctx context.Context, id int) error
	Status(id int) Status
	// ConsoleAddr returns the loopback "host:port" of the VM's VNC server while it runs
	// (Display == embedded or vnc); an error if the VM is not running or has no VNC display.
	ConsoleAddr(id int) (string, error)

	CreateDisk(ctx context.Context, path string, sizeGB int) error
	// DiskUsage reports the real (on-host) and virtual size of a qcow2 image.
	DiskUsage(ctx context.Context, path string) (DiskUsage, error)
	// CompactDisk rewrites a qcow2 image without unused blocks (offline only). It must refuse
	// images with internal snapshots, because qemu-img convert would silently drop them.
	CompactDisk(ctx context.Context, path string) error
	ListSnapshots(ctx context.Context, vm VM) ([]Snapshot, error)
	CreateSnapshot(ctx context.Context, vm VM, name string) error
	RestoreSnapshot(ctx context.Context, vm VM, name string) error
	DeleteSnapshot(ctx context.Context, vm VM, name string) error
}

// HostMonitor samples host resource usage.
type HostMonitor interface {
	Sample() (HostInfo, error)
}

// Service is the facade the UI uses. It composes Store + Backend + HostMonitor,
// records Tasks, and validates input. Safe for concurrent use.
type Service interface {
	ListVMs() ([]VM, error)
	GetVM(id int) (VM, error)
	// CreateVM validates, creates disk images, and persists.
	CreateVM(ctx context.Context, vm VM) (VM, error)
	UpdateVM(ctx context.Context, vm VM) (VM, error)
	// CloneVM copies config and disk images under a new ID/name.
	CloneVM(ctx context.Context, id int, newName string) (VM, error)
	DeleteVM(ctx context.Context, id int, purgeDisks bool) error

	StartVM(ctx context.Context, id int) error
	StopVM(ctx context.Context, id int, force bool) error
	PauseVM(ctx context.Context, id int) error
	ResumeVM(ctx context.Context, id int) error
	ResetVM(ctx context.Context, id int) error
	VMStatus(id int) Status
	// ConsoleAddr: see Backend.ConsoleAddr.
	ConsoleAddr(id int) (string, error)

	// DiskUsages returns one entry per disk of the VM, in VM.Disks order.
	DiskUsages(ctx context.Context, id int) ([]DiskUsage, error)
	// CompactDisks shrinks every disk of a stopped VM; fails without touching a disk that has snapshots.
	CompactDisks(ctx context.Context, id int) error

	ListSnapshots(ctx context.Context, id int) ([]Snapshot, error)
	CreateSnapshot(ctx context.Context, id int, name string) error
	RestoreSnapshot(ctx context.Context, id int, name string) error
	DeleteSnapshot(ctx context.Context, id int, name string) error

	Host() (HostInfo, error)
	Tasks(limit int) []Task

	QEMUInstalled() bool
	QEMUInfo() QEMUInfo
	AppPaths() AppPaths
	QEMUVersion(ctx context.Context) (string, error)
	InstallQEMU(ctx context.Context, progress func(string)) error
}
