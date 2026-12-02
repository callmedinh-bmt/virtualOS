package qemu

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

var dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

var sizeUnits = map[string]float64{
	"B": 1, "K": 1 << 10, "KB": 1 << 10, "KIB": 1 << 10,
	"M": 1 << 20, "MB": 1 << 20, "MIB": 1 << 20,
	"G": 1 << 30, "GB": 1 << 30, "GIB": 1 << 30,
	"T": 1 << 40, "TB": 1 << 40, "TIB": 1 << 40,
}

// parseSize understands "0 B", "1.5 MiB" (split) and "1.5M" (joined).
func parseSize(fields []string) (int64, error) {
	s := strings.Join(fields, "")
	i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	if i <= 0 {
		return 0, fmt.Errorf("bad size %q", s)
	}
	n, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0, fmt.Errorf("bad size %q: %w", s, err)
	}
	mult, ok := sizeUnits[strings.ToUpper(s[i:])]
	if !ok {
		return 0, fmt.Errorf("unknown size unit in %q", s)
	}
	size := n * mult
	// float64(MaxInt64) rounds up to 2^63, so >= also catches the overflow edge.
	if size >= math.MaxInt64 || size < 0 || math.IsNaN(size) {
		return 0, fmt.Errorf("size %q out of range", s)
	}
	return int64(size), nil
}

// parseSnapshotList parses the output of "qemu-img snapshot -l". Timestamps are
// interpreted in loc (qemu-img prints local time). It is pure for testing.
func parseSnapshotList(out string, loc *time.Location) ([]model.Snapshot, error) {
	var snaps []model.Snapshot
	inTable := false
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if !inTable {
			inTable = fields[0] == "ID" && len(fields) > 1 && fields[1] == "TAG"
			continue
		}
		s, err := parseSnapshotLine(fields, loc)
		if err != nil {
			return nil, fmt.Errorf("parse snapshot line %q: %w", line, err)
		}
		snaps = append(snaps, s)
	}
	return snaps, nil
}

func parseSnapshotLine(fields []string, loc *time.Location) (model.Snapshot, error) {
	di := -1
	for i := 2; i < len(fields)-1; i++ {
		if dateRe.MatchString(fields[i]) {
			di = i
			break
		}
	}
	if di < 0 {
		return model.Snapshot{}, fmt.Errorf("no date column")
	}
	// Size is one field ("1.5M") or two ("1.5 MiB"); decide by whether the one before the date is a bare number.
	sizeStart := di - 1
	if _, err := strconv.ParseFloat(fields[sizeStart], 64); err != nil && sizeStart-1 >= 2 {
		if _, err := strconv.ParseFloat(fields[sizeStart-1], 64); err == nil {
			sizeStart--
		}
	} else if err == nil {
		return model.Snapshot{}, fmt.Errorf("size without unit")
	}
	size, err := parseSize(fields[sizeStart:di])
	if err != nil {
		return model.Snapshot{}, err
	}
	ts, err := time.ParseInLocation(time.DateTime, fields[di]+" "+fields[di+1], loc)
	if err != nil {
		return model.Snapshot{}, fmt.Errorf("bad date: %w", err)
	}
	return model.Snapshot{Name: strings.Join(fields[1:sizeStart], " "), CreatedAt: ts, SizeBytes: size}, nil
}

func (b *Backend) snapshotDisks(vm model.VM) ([]string, error) {
	if len(vm.Disks) == 0 {
		return nil, fmt.Errorf("vm %d has no disks", vm.ID)
	}
	paths := make([]string, 0, len(vm.Disks))
	for _, d := range vm.Disks {
		if err := validateName("disk path", d.Path); err != nil {
			return nil, err
		}
		paths = append(paths, d.Path)
	}
	return paths, nil
}

// ListSnapshots lists snapshots of the VM's first disk. -U (force-share) lets it
// read the image even while QEMU holds the write lock.
func (b *Backend) ListSnapshots(ctx context.Context, vm model.VM) ([]model.Snapshot, error) {
	paths, err := b.snapshotDisks(vm)
	if err != nil {
		return nil, err
	}
	img, err := b.loc.find("qemu-img")
	if err != nil {
		return nil, err
	}
	out, err := b.runner.Output(ctx, img, "snapshot", "-l", "-U", paths[0])
	if err != nil {
		return nil, fmt.Errorf("list snapshots of vm %d: %w", vm.ID, err)
	}
	return parseSnapshotList(string(out), time.Local)
}

// CreateSnapshot saves a snapshot: via HMP savevm (RAM + disk) while the VM is
// active, via qemu-img on every disk when it is off.
func (b *Backend) CreateSnapshot(ctx context.Context, vm model.VM, name string) error {
	return b.snapshotOp(ctx, vm, name, "savevm", "-c")
}

// RestoreSnapshot reverts to a snapshot (loadvm online, qemu-img -a offline).
func (b *Backend) RestoreSnapshot(ctx context.Context, vm model.VM, name string) error {
	return b.snapshotOp(ctx, vm, name, "loadvm", "-a")
}

// DeleteSnapshot removes a snapshot (delvm online, qemu-img -d offline).
func (b *Backend) DeleteSnapshot(ctx context.Context, vm model.VM, name string) error {
	return b.snapshotOp(ctx, vm, name, "delvm", "-d")
}

func (b *Backend) snapshotOp(ctx context.Context, vm model.VM, name, hmp, imgFlag string) error {
	if err := ValidateSnapshotName(name); err != nil {
		return err
	}
	paths, err := b.snapshotDisks(vm)
	if err != nil {
		return err
	}
	b.log.Info("snapshot op", "vm", vm.ID, "op", hmp, "name", name)
	if v, ok := b.view(vm.ID); ok && isActive(v.state) {
		return b.onlineSnapshot(ctx, v, hmp+" "+name)
	}
	img, err := b.loc.find("qemu-img")
	if err != nil {
		return err
	}
	for _, p := range paths {
		if _, err := b.runner.Output(ctx, img, "snapshot", imgFlag, name, p); err != nil {
			return fmt.Errorf("%s snapshot %q on %s: %w", hmp, name, p, err)
		}
	}
	return nil
}

func (b *Backend) onlineSnapshot(ctx context.Context, v vmView, line string) error {
	return b.withQMP(ctx, v.qmp, func(c *qmpClient) error {
		out, err := c.HumanCommand(ctx, line)
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) != "" {
			return fmt.Errorf("hmp %q: %s", line, strings.TrimSpace(out))
		}
		return nil
	})
}
