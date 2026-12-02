package fake

import (
	"errors"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

func diskVM(t testing.TB, s *Service, gbs ...int) model.VM {
	t.Helper()
	vm := okVM("dv")
	vm.Disks = nil
	for _, g := range gbs {
		vm.Disks = append(vm.Disks, model.Disk{SizeGB: g, Bus: "virtio"})
	}
	got, err := s.CreateVM(ctx, vm)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestFakeCompactDisksRefusedWhileRunning(t *testing.T) {
	s := newEmpty()
	vm := diskVM(t, s, 4)
	if err := s.StartVM(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	before, _ := s.DiskUsages(ctx, vm.ID)
	if err := s.CompactDisks(ctx, vm.ID); !errors.Is(err, ErrState) {
		t.Fatalf("err = %v, want ErrState", err)
	}
	after, _ := s.DiskUsages(ctx, vm.ID)
	if before[0] != after[0] {
		t.Fatalf("usage changed on refused compact: %v -> %v", before, after)
	}
}

func TestFakeCompactDisksShrinksWhenStopped(t *testing.T) {
	s := newEmpty()
	vm := diskVM(t, s, 4, 8)
	before, err := s.DiskUsages(ctx, vm.ID)
	if err != nil || len(before) != 2 {
		t.Fatalf("usage %v err %v", before, err)
	}
	if err := s.CompactDisks(ctx, vm.ID); err != nil {
		t.Fatal(err)
	}
	after, _ := s.DiskUsages(ctx, vm.ID)
	for i := range before {
		if after[i].ActualBytes >= before[i].ActualBytes {
			t.Errorf("disk %d: %d -> %d, want smaller", i, before[i].ActualBytes, after[i].ActualBytes)
		}
		if after[i].VirtualBytes != before[i].VirtualBytes {
			t.Errorf("disk %d virtual changed", i)
		}
	}
	tasks := s.Tasks(1)
	if len(tasks) != 1 || tasks[0].Status != "ok" || tasks[0].VMID != vm.ID {
		t.Fatalf("task = %+v", tasks)
	}
}

func TestFakeCompactDisksUnknownVMFaultAndNoQEMU(t *testing.T) {
	s := newEmpty()
	if err := s.CompactDisks(ctx, 12345); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if _, err := s.DiskUsages(ctx, 12345); !errors.Is(err, ErrNotFound) {
		t.Fatalf("usage err = %v", err)
	}
	vm := diskVM(t, s, 2)
	boom := errors.New("boom")
	s.SetFault("CompactDisks", boom)
	if err := s.CompactDisks(ctx, vm.ID); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	s.SetFault("DiskUsages", boom)
	if _, err := s.DiskUsages(ctx, vm.ID); !errors.Is(err, boom) {
		t.Fatalf("usage err = %v", err)
	}
}

// Invariant: actual <= virtual, never negative, and repeated compaction never grows a disk.
func TestFakeCompactNeverGrowsProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		s := newEmpty()
		gbs := rapid.SliceOfN(rapid.IntRange(1, 512), 1, 4).Draw(rt, "gbs")
		vm := diskVM(t, s, gbs...)
		prev, err := s.DiskUsages(ctx, vm.ID)
		if err != nil {
			rt.Fatal(err)
		}
		for round := 0; round < rapid.IntRange(1, 6).Draw(rt, "rounds"); round++ {
			if err := s.CompactDisks(ctx, vm.ID); err != nil {
				rt.Fatal(err)
			}
			cur, _ := s.DiskUsages(ctx, vm.ID)
			for i := range cur {
				if cur[i].ActualBytes > prev[i].ActualBytes || cur[i].ActualBytes < 0 || cur[i].ActualBytes > cur[i].VirtualBytes {
					rt.Fatalf("disk %d (%d GiB): %+v -> %+v", i, gbs[i], prev[i], cur[i])
				}
			}
			prev = cur
		}
	})
}

func TestFakeCompactConcurrentRaceFree(t *testing.T) {
	s := newEmpty()
	vm := diskVM(t, s, 4)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _ = s.CompactDisks(ctx, vm.ID) }()
		go func() { defer wg.Done(); _, _ = s.DiskUsages(ctx, vm.ID) }()
	}
	wg.Wait()
}
