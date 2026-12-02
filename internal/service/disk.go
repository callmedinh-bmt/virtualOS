package service

import (
	"context"
	"fmt"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// DiskUsages reports the on-host and guest-visible size of each disk, in VM.Disks order.
// It takes the VM lock so it never reads an image that CompactDisks is rewriting.
func (s *Service) DiskUsages(ctx context.Context, id int) ([]model.DiskUsage, error) {
	defer s.lockVM(id)()
	vm, err := s.d.Store.Get(id)
	if err != nil {
		return nil, fmt.Errorf("disk usages of vm %d: %w", id, err)
	}
	ctx, cancel := context.WithTimeout(ctx, s.d.OpTimeout)
	defer cancel()
	out := make([]model.DiskUsage, 0, len(vm.Disks))
	for _, d := range vm.Disks {
		u, err := s.d.Backend.DiskUsage(ctx, d.Path)
		if err != nil {
			return nil, fmt.Errorf("disk usages of vm %d: disk %q: %w", id, d.Path, err)
		}
		out = append(out, u)
	}
	return out, nil
}

// CompactDisks shrinks every disk of a stopped VM. It stops at the first failure: disks
// before it stay compacted, the failing one is named in the error, and the rest are untouched.
func (s *Service) CompactDisks(ctx context.Context, id int) error {
	return s.track(id, "compact-disk", func(int) error {
		defer s.lockVM(id)()
		vm, err := s.d.Store.Get(id)
		if err != nil {
			return fmt.Errorf("compact disks of vm %d: %w", id, err)
		}
		if err := requireState("compact", s.d.Backend.Status(id), model.StateStopped, model.StateError); err != nil {
			return fmt.Errorf("compact disks of vm %d: %w", id, err)
		}
		ctx, cancel := context.WithTimeout(ctx, s.d.SlowTimeout)
		defer cancel()
		for _, d := range vm.Disks {
			if err := s.compactDisk(ctx, id, d.Path); err != nil {
				return fmt.Errorf("compact disks of vm %d: %w", id, err)
			}
		}
		return nil
	})
}

// compactDisk rewrites one image and logs its on-host size before and after.
func (s *Service) compactDisk(ctx context.Context, id int, path string) error {
	before, err := s.d.Backend.DiskUsage(ctx, path)
	if err != nil {
		return fmt.Errorf("disk %q: usage before compact: %w", path, err)
	}
	s.d.Logger.Info("compact disk started", "vmid", id, "path", path, "actualBytesBefore", before.ActualBytes)
	if err := s.d.Backend.CompactDisk(ctx, path); err != nil {
		return fmt.Errorf("disk %q: %w", path, err)
	}
	after, err := s.d.Backend.DiskUsage(ctx, path)
	if err != nil {
		return fmt.Errorf("disk %q: usage after compact: %w", path, err)
	}
	s.d.Logger.Info("compact disk finished", "vmid", id, "path", path,
		"actualBytesBefore", before.ActualBytes, "actualBytesAfter", after.ActualBytes)
	return nil
}
