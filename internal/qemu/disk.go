package qemu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

type imgInfo struct {
	ActualSize  int64             `json:"actual-size"`
	VirtualSize int64             `json:"virtual-size"`
	Snapshots   []json.RawMessage `json:"snapshots"`
}

func parseImgInfoFull(data []byte) (imgInfo, error) {
	var info imgInfo
	// Output is stdout+stderr combined, so a qemu-img warning may precede the JSON object.
	if i := bytes.IndexByte(data, '{'); i > 0 {
		data = data[i:]
	}
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&info); err != nil {
		return imgInfo{}, fmt.Errorf("parse qemu-img info output: %w", err)
	}
	if info.VirtualSize <= 0 {
		return imgInfo{}, fmt.Errorf("qemu-img info output has no valid virtual-size")
	}
	if info.ActualSize < 0 {
		return imgInfo{}, fmt.Errorf("qemu-img info output has negative actual-size")
	}
	return info, nil
}

// parseImgInfo extracts sizes from "qemu-img info --output=json". It is pure for testing.
func parseImgInfo(data []byte) (model.DiskUsage, error) {
	info, err := parseImgInfoFull(data)
	if err != nil {
		return model.DiskUsage{}, err
	}
	return model.DiskUsage{ActualBytes: info.ActualSize, VirtualBytes: info.VirtualSize}, nil
}

func (b *Backend) imgInfo(ctx context.Context, path string) (imgInfo, error) {
	if err := validateName("disk path", path); err != nil {
		return imgInfo{}, err
	}
	img, err := b.loc.find("qemu-img")
	if err != nil {
		return imgInfo{}, err
	}
	// -f qcow2 is forced so a corrupt header is an error instead of being probed as raw and rewrapped.
	// -U (force-share) lets it read the image while QEMU holds the write lock.
	out, err := b.runner.Output(ctx, img, "info", "-f", "qcow2", "--output=json", "-U", "--", path)
	if err != nil {
		return imgInfo{}, fmt.Errorf("qemu-img info %s: %w", path, err)
	}
	info, err := parseImgInfoFull(out)
	if err != nil {
		return imgInfo{}, fmt.Errorf("disk %s: %w", path, err)
	}
	return info, nil
}

// DiskUsage reports the on-host and virtual size of a qcow2 image.
func (b *Backend) DiskUsage(ctx context.Context, path string) (model.DiskUsage, error) {
	info, err := b.imgInfo(ctx, path)
	if err != nil {
		return model.DiskUsage{}, err
	}
	return model.DiskUsage{ActualBytes: info.ActualSize, VirtualBytes: info.VirtualSize}, nil
}

// CompactDisk rewrites the image compressed and without unallocated clusters.
// The original is only replaced (atomic rename) after the copy passes qemu-img check.
// The caller must make sure no VM is using the image.
func (b *Backend) CompactDisk(ctx context.Context, path string) (err error) {
	if _, statErr := os.Stat(path); statErr != nil {
		return fmt.Errorf("compact disk %s: %w", path, statErr)
	}
	info, err := b.imgInfo(ctx, path)
	if err != nil {
		return err
	}
	// convert does not carry internal snapshots over, so compacting would silently lose them.
	if len(info.Snapshots) > 0 {
		return fmt.Errorf("compact disk %s: image has %d snapshot(s); delete them first, compacting would lose them", path, len(info.Snapshots))
	}
	img, err := b.loc.find("qemu-img")
	if err != nil {
		return err
	}
	tmp := path + ".compact.tmp"
	// Any failure below must leave only the untouched original behind.
	defer func() {
		if err != nil {
			if rmErr := os.Remove(tmp); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				b.log.Warn("remove compact temp file", "path", tmp, "err", rmErr)
			}
		}
	}()
	b.log.Info("compact disk start", "path", path, "actual", info.ActualSize)
	if _, err = b.runner.Output(ctx, img, "convert", "-c", "-f", "qcow2", "-O", "qcow2", "--", path, tmp); err != nil {
		return fmt.Errorf("qemu-img convert %s: %w", path, err)
	}
	if _, err = b.runner.Output(ctx, img, "check", "--", tmp); err != nil {
		return fmt.Errorf("qemu-img check of compacted copy %s: %w", tmp, err)
	}
	if err = os.Rename(tmp, path); err != nil {
		return fmt.Errorf("replace %s with compacted copy: %w", path, err)
	}
	b.log.Info("compact disk done", "path", path)
	return nil
}
