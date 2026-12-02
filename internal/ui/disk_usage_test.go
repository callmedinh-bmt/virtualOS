package ui

import (
	"math"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

func diskRows(rows []kvRow) []string {
	var out []string
	for _, r := range rows {
		if strings.HasPrefix(r.key, "Hard Disk") {
			out = append(out, r.value)
		}
	}
	return out
}

func twoDiskVM() model.VM {
	return model.VM{Disks: []model.Disk{
		{Path: "/a.qcow2", SizeGB: 8, Bus: "virtio"}, {Path: "/b.qcow2", SizeGB: 4, Bus: "sata"}}}
}

func TestHardwareRowsUsageVariants(t *testing.T) {
	vm := twoDiskVM()
	cases := []struct {
		name  string
		usage []model.DiskUsage
		want  [2]bool // has "(using"
	}{
		{"nil", nil, [2]bool{false, false}},
		{"empty", []model.DiskUsage{}, [2]bool{false, false}},
		{"zero actual", []model.DiskUsage{{}, {}}, [2]bool{false, false}},
		{"negative actual", []model.DiskUsage{{ActualBytes: -5}, {ActualBytes: -1}}, [2]bool{false, false}},
		{"full", []model.DiskUsage{{ActualBytes: 1 << 30}, {ActualBytes: 2048}}, [2]bool{true, true}},
		{"shorter than disks", []model.DiskUsage{{ActualBytes: 1 << 30}}, [2]bool{true, false}},
		{"longer than disks", []model.DiskUsage{{ActualBytes: 1}, {ActualBytes: 1}, {ActualBytes: 1}}, [2]bool{true, true}},
	}
	for _, c := range cases {
		got := diskRows(hardwareRows(vm, c.usage))
		if len(got) != 2 {
			t.Fatalf("%s: %d disk rows", c.name, len(got))
		}
		for i := range got {
			if has := strings.Contains(got[i], "(using"); has != c.want[i] {
				t.Errorf("%s: disk %d row %q (using)=%v want %v", c.name, i, got[i], has, c.want[i])
			}
			if !strings.HasPrefix(got[i], vm.Disks[i].Path) {
				t.Errorf("%s: row lost its path: %q", c.name, got[i])
			}
		}
	}
	if got := diskRows(hardwareRows(model.VM{}, []model.DiskUsage{{ActualBytes: 1}})); len(got) != 0 {
		t.Fatalf("no disks -> rows %v", got)
	}
}

func TestHardwareRowsShowsFormattedBytes(t *testing.T) {
	got := diskRows(hardwareRows(twoDiskVM(), []model.DiskUsage{{ActualBytes: 1536}, {ActualBytes: 1023}}))
	if !strings.HasSuffix(got[0], "(using 1.5 KiB)") || !strings.HasSuffix(got[1], "(using 1023 B)") {
		t.Fatalf("rows = %q", got)
	}
}

func TestFmtBytesBoundaries(t *testing.T) {
	cases := map[int64]string{
		0: "0 B", 1: "1 B", 1023: "1023 B", 1024: "1.0 KiB", 1025: "1.0 KiB", 1 << 20: "1.0 MiB",
		1<<20 - 1: "1024.0 KiB", 1 << 30: "1.0 GiB", 1 << 40: "1.0 TiB", 1 << 50: "1.0 PiB", 1 << 60: "1.0 EiB",
		math.MaxInt64: "8.0 EiB",
	}
	for in, want := range cases {
		if got := fmtBytes(in); got != want {
			t.Errorf("fmtBytes(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestFmtBytesNeverPanicsProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		b := rapid.Int64Range(0, math.MaxInt64).Draw(rt, "b")
		if s := fmtBytes(b); s == "" || !strings.Contains(s, "B") {
			rt.Fatalf("fmtBytes(%d) = %q", b, s)
		}
	})
}

func TestDiskUsageCacheStaleResultsIgnored(t *testing.T) {
	var c diskUsageCache
	g1, ok := c.begin(1, false)
	if !ok {
		t.Fatal("first begin must fetch")
	}
	g2, ok := c.begin(2, false) // selection moved to VM 2
	if !ok {
		t.Fatal("other VM must fetch")
	}
	if c.finish(1, g1, []model.DiskUsage{{ActualBytes: 111}}) {
		t.Fatal("stale result of VM 1 accepted")
	}
	if got := c.get(2); got != nil {
		t.Fatalf("VM 1 data leaked into VM 2: %v", got)
	}
	if !c.finish(2, g2, []model.DiskUsage{{ActualBytes: 222}}) {
		t.Fatal("current result rejected")
	}
	if got := c.get(2); len(got) != 1 || got[0].ActualBytes != 222 {
		t.Fatalf("get(2) = %v", got)
	}
	if c.get(1) != nil {
		t.Fatal("get(1) must be nil while cache holds VM 2")
	}
}

func TestDiskUsageCacheSameIDOldGenerationLoses(t *testing.T) {
	var c diskUsageCache
	g1, _ := c.begin(1, false)
	g2, ok := c.begin(1, true) // forced refetch supersedes
	if !ok || g2 == g1 {
		t.Fatalf("force begin ok=%v g1=%d g2=%d", ok, g1, g2)
	}
	if c.finish(1, g1, []model.DiskUsage{{ActualBytes: 1}}) {
		t.Fatal("older generation accepted")
	}
	if !c.finish(1, g2, []model.DiskUsage{{ActualBytes: 2}}) {
		t.Fatal("newest generation rejected")
	}
}

func TestDiskUsageCacheTTLAndInvalidate(t *testing.T) {
	var c diskUsageCache
	g, _ := c.begin(1, false)
	c.finish(1, g, []model.DiskUsage{{ActualBytes: 1}})
	if _, ok := c.begin(1, false); ok {
		t.Fatal("fresh cache refetched within TTL")
	}
	c.invalidate()
	if _, ok := c.begin(1, false); !ok {
		t.Fatal("invalidate must force refetch")
	}
	// switching away and back drops old data
	c.begin(2, false)
	if _, ok := c.begin(1, false); !ok || c.get(1) != nil {
		t.Fatalf("returning to VM 1 must start empty, got %v", c.get(1))
	}
}

func TestDiskUsageCacheFinishNilClearsErrorCase(t *testing.T) {
	var c diskUsageCache
	g, _ := c.begin(7, false)
	if !c.finish(7, g, nil) || c.get(7) != nil {
		t.Fatal("nil usage (fetch error) must be storable and read back as nil")
	}
}

func TestDiskUsageCacheConcurrentRaceFree(t *testing.T) {
	var c diskUsageCache
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := i % 3
			g, ok := c.begin(id, i%2 == 0)
			if ok {
				c.finish(id, g, []model.DiskUsage{{ActualBytes: int64(id)}})
			}
			if u := c.get(id); u != nil && u[0].ActualBytes != int64(id) {
				t.Errorf("VM %d got usage of VM %d", id, u[0].ActualBytes)
			}
			c.invalidate()
		}()
	}
	wg.Wait()
}
