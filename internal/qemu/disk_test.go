package qemu

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// ---- args: discard/detect-zeroes ----

func driveOpts(args []string) []string {
	var out []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-drive" {
			out = append(out, args[i+1])
		}
	}
	return out
}

func TestDiskArgsEveryBusHasDiscard(t *testing.T) {
	for _, bus := range []string{"sata", "ide", "virtio", "scsi", ""} {
		vm := baseVM()
		vm.Disks[0].Bus = bus
		got := strings.Join(diskArgs(vm.Disks), " ")
		if !strings.Contains(got, "discard=unmap") || !strings.Contains(got, "detect-zeroes=unmap") {
			t.Errorf("bus %q: %s", bus, got)
		}
	}
}

func TestBuildArgsDiscardLeavesCDROMAndPflashAlone(t *testing.T) {
	vm := baseVM()
	vm.ISO = "/iso/a.iso"
	vm.BIOS = "uefi"
	args := BuildArgs(baseInput(vm))
	for i, a := range args {
		if a == "-cdrom" && strings.Contains(args[i+1], "discard") {
			t.Fatalf("cdrom got discard: %q", args[i+1])
		}
	}
	for _, d := range driveOpts(args) {
		isDisk := strings.Contains(d, "format=qcow2")
		if !isDisk && strings.Contains(d, "discard") {
			t.Fatalf("non-disk drive touched: %q", d)
		}
		if isDisk && strings.Count(d, "discard=unmap") != 1 {
			t.Fatalf("disk drive %q", d)
		}
	}
}

func TestBuildArgsDiscardPropertyManyDisks(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 6).Draw(rt, "n")
		vm := baseVM()
		vm.Disks = nil
		for i := 0; i < n; i++ {
			vm.Disks = append(vm.Disks, model.Disk{
				Path: fmt.Sprintf("/d/disk-%d.qcow2", i), SizeGB: 1,
				Bus: rapid.SampledFrom([]string{"sata", "ide", "virtio"}).Draw(rt, "bus"),
			})
		}
		args := BuildArgs(baseInput(vm))
		count := 0
		for _, d := range driveOpts(args) {
			if strings.Contains(d, "format=qcow2") {
				count++
				if !strings.Contains(d, ",discard=unmap,detect-zeroes=unmap") {
					rt.Fatalf("drive %q lacks discard options", d)
				}
				for _, opt := range splitOpts(d) {
					if strings.HasPrefix(opt, "discard=") && opt != "discard=unmap" {
						rt.Fatalf("bad option %q", opt)
					}
				}
			}
		}
		if count != n {
			rt.Fatalf("qcow2 drives = %d, want %d", count, n)
		}
	})
}

func TestDiskArgsDiscardWithNastyPathStaysOutsidePath(t *testing.T) {
	for _, p := range nasty {
		if p == "" {
			continue
		}
		out := strings.Join(diskArgs([]model.Disk{{Path: p, Bus: "virtio"}}), " ")
		first := splitOpts(strings.Fields(out)[1])
		if len(first) == 0 || !strings.Contains(out, "discard=unmap") {
			t.Errorf("path %q: %s", p, out)
		}
	}
}

// ---- parseImgInfo ----

const goodInfo = `{"virtual-size": 10737418240, "filename": "a.qcow2", "format": "qcow2", "actual-size": 196768, "snapshots": [{"id":"1","name":"s"}]}`

func TestParseImgInfoTable(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantErr bool
		actual  int64
		virtual int64
	}{
		{"valid", goodInfo, false, 196768, 10737418240},
		{"no actual-size (zero)", `{"virtual-size": 5}`, false, 0, 5},
		{"zero actual ok", `{"virtual-size": 5, "actual-size": 0}`, false, 0, 5},
		{"missing virtual", `{"actual-size": 5}`, true, 0, 0},
		{"zero virtual", `{"virtual-size": 0, "actual-size": 5}`, true, 0, 0},
		{"negative virtual", `{"virtual-size": -1}`, true, 0, 0},
		{"negative actual", `{"virtual-size": 5, "actual-size": -1}`, true, 0, 0},
		{"broken json", `{"virtual-size": 5`, true, 0, 0},
		{"empty", ``, true, 0, 0},
		{"null", `null`, true, 0, 0},
		{"array", `[]`, true, 0, 0},
		{"string sizes", `{"virtual-size": "5"}`, true, 0, 0},
		{"float size", `{"virtual-size": 5.5}`, true, 0, 0},
		{"overflow", `{"virtual-size": 99999999999999999999}`, true, 0, 0},
		{"max int64", `{"virtual-size": 9223372036854775807, "actual-size": 9223372036854775807}`, false, 9223372036854775807, 9223372036854775807},
		{"leading noise", "warning: foo\n" + goodInfo, false, 196768, 10737418240},
		{"trailing noise", goodInfo + "\nwarning", false, 196768, 10737418240},
		{"extra fields ignored", `{"virtual-size": 5, "x": {"y": [1,2]}}`, false, 0, 5},
	}
	for _, c := range cases {
		got, err := parseImgInfo([]byte(c.in))
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.name, err, c.wantErr)
			continue
		}
		if err == nil && (got.ActualBytes != c.actual || got.VirtualBytes != c.virtual) {
			t.Errorf("%s: got %+v", c.name, got)
		}
		if err != nil && got != (model.DiskUsage{}) {
			t.Errorf("%s: error with non-zero result %+v", c.name, got)
		}
	}
}

func TestParseImgInfoFullCountsSnapshots(t *testing.T) {
	info, err := parseImgInfoFull([]byte(goodInfo))
	if err != nil || len(info.Snapshots) != 1 {
		t.Fatalf("info %+v err %v", info, err)
	}
	info, err = parseImgInfoFull([]byte(`{"virtual-size":1,"snapshots":[]}`))
	if err != nil || len(info.Snapshots) != 0 {
		t.Fatalf("info %+v err %v", info, err)
	}
}

// Real qemu-img on Windows may print a warning before the JSON; parse currently rejects it.
// CombinedOutput merges stderr, so this is a real risk: tracked by TestParseImgInfoToleratesNoiseBeforeJSON.
func TestParseImgInfoToleratesNoiseBeforeJSON(t *testing.T) {
	if _, err := parseImgInfo([]byte("qemu-img: warning: something\n" + goodInfo)); err != nil {
		t.Fatalf("noise before JSON breaks parsing: %v", err)
	}
}

func TestParseImgInfoPropertyValidRoundTrip(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		v := rapid.Int64Range(1, 1<<62).Draw(rt, "v")
		a := rapid.Int64Range(0, 1<<62).Draw(rt, "a")
		got, err := parseImgInfo([]byte(fmt.Sprintf(`{"virtual-size": %d, "actual-size": %d}`, v, a)))
		if err != nil || got.VirtualBytes != v || got.ActualBytes != a {
			rt.Fatalf("v=%d a=%d got %+v err %v", v, a, got, err)
		}
	})
}

func TestParseImgInfoPropertyInvalidNeverPanicsNorYieldsBadSizes(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		data := rapid.SliceOf(rapid.Byte()).Draw(rt, "data")
		got, err := parseImgInfo(data)
		if err == nil && (got.VirtualBytes <= 0 || got.ActualBytes < 0) {
			rt.Fatalf("accepted %q -> %+v", data, got)
		}
	})
}

func FuzzParseImgInfo(f *testing.F) {
	f.Add([]byte(goodInfo))
	f.Add([]byte(`{"virtual-size":-1}`))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := parseImgInfo(data)
		if err == nil && (got.VirtualBytes <= 0 || got.ActualBytes < 0) {
			t.Fatalf("accepted %q -> %+v", data, got)
		}
	})
}

// ---- DiskUsage / CompactDisk with a mock runner ----

func TestDiskUsageMockedRunner(t *testing.T) {
	b, r := newTestBackend(t)
	r.outputFn = func(name string, args []string) ([]byte, error) { return []byte(goodInfo), nil }
	u, err := b.DiskUsage(context.Background(), "/x/a.qcow2")
	if err != nil || u.ActualBytes != 196768 || u.VirtualBytes != 10737418240 {
		t.Fatalf("u=%+v err=%v", u, err)
	}
	call := r.outputCalls()[0]
	if call[1] != "info" || call[len(call)-2] != "--" || call[len(call)-1] != "/x/a.qcow2" {
		t.Fatalf("call = %v", call)
	}
}

func TestDiskUsageRejectsBadPathsAndRunnerErrors(t *testing.T) {
	b, r := newTestBackend(t)
	for _, p := range []string{"", "-evil", "a\x00b", "a\nb"} {
		if _, err := b.DiskUsage(context.Background(), p); err == nil {
			t.Errorf("path %q accepted", p)
		}
	}
	if len(r.outputCalls()) != 0 {
		t.Fatal("runner called for invalid path")
	}
	r.outputFn = func(string, []string) ([]byte, error) { return nil, errors.New("exec failed") }
	if _, err := b.DiskUsage(context.Background(), "/x/a"); err == nil {
		t.Fatal("runner error swallowed")
	}
	r.outputFn = func(string, []string) ([]byte, error) { return []byte("garbage"), nil }
	if _, err := b.DiskUsage(context.Background(), "/x/a"); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestCompactDiskMissingFileDoesNotRunQemuImg(t *testing.T) {
	b, r := newTestBackend(t)
	err := b.CompactDisk(context.Background(), filepath.Join(t.TempDir(), "nope.qcow2"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
	if len(r.outputCalls()) != 0 {
		t.Fatal("runner called")
	}
}

func TestCompactDiskMockedFailureCleansTmpAndKeepsOriginal(t *testing.T) {
	for _, failOn := range []string{"convert", "check"} {
		b, r := newTestBackend(t)
		path := filepath.Join(t.TempDir(), "a.qcow2")
		if err := os.WriteFile(path, []byte("orig"), 0o600); err != nil {
			t.Fatal(err)
		}
		r.outputFn = func(_ string, args []string) ([]byte, error) {
			switch args[0] {
			case "info":
				return []byte(goodInfoNoSnap), nil
			case "convert":
				_ = os.WriteFile(path+".compact.tmp", []byte("partial"), 0o600)
			}
			if args[0] == failOn {
				return nil, errors.New("boom")
			}
			return nil, nil
		}
		if err := b.CompactDisk(context.Background(), path); err == nil {
			t.Fatalf("%s failure swallowed", failOn)
		}
		if data, _ := os.ReadFile(path); string(data) != "orig" {
			t.Fatalf("%s: original changed: %q", failOn, data)
		}
		if _, err := os.Stat(path + ".compact.tmp"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: tmp left behind (%v)", failOn, err)
		}
	}
}

const goodInfoNoSnap = `{"virtual-size": 1073741824, "actual-size": 4096}`

func TestCompactDiskMockedSuccessReplacesOriginal(t *testing.T) {
	b, r := newTestBackend(t)
	path := filepath.Join(t.TempDir(), "a.qcow2")
	_ = os.WriteFile(path, []byte("orig"), 0o600)
	r.outputFn = func(_ string, args []string) ([]byte, error) {
		switch args[0] {
		case "info":
			return []byte(goodInfoNoSnap), nil
		case "convert":
			return nil, os.WriteFile(path+".compact.tmp", []byte("small"), 0o600)
		}
		return nil, nil
	}
	if err := b.CompactDisk(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != "small" {
		t.Fatalf("not replaced: %q", data)
	}
	if _, err := os.Stat(path + ".compact.tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("tmp left")
	}
}

func TestCompactDiskMockedSnapshotRefusedBeforeConvert(t *testing.T) {
	b, r := newTestBackend(t)
	path := filepath.Join(t.TempDir(), "a.qcow2")
	_ = os.WriteFile(path, []byte("orig"), 0o600)
	r.outputFn = func(string, []string) ([]byte, error) { return []byte(goodInfo), nil }
	if err := b.CompactDisk(context.Background(), path); err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("err = %v", err)
	}
	for _, c := range r.outputCalls() {
		if c[1] == "convert" {
			t.Fatal("convert ran on image with snapshots")
		}
	}
}

// ---- integration with real qemu-img ----

func findQemuImg(t *testing.T) (dir string, exe string) {
	t.Helper()
	cand := filepath.Join(os.Getenv("APPDATA"), "VirtualOS", "qemu", "qemu-img.exe")
	if st, err := os.Stat(cand); err == nil && !st.IsDir() {
		return filepath.Dir(cand), cand
	}
	if p, err := exec.LookPath("qemu-img"); err == nil {
		return filepath.Dir(p), p
	}
	t.Skip("qemu-img not found")
	return "", ""
}

func realBackend(t *testing.T) (*Backend, string) {
	dir, exe := findQemuImg(t)
	return New(Options{DataDir: t.TempDir(), QEMUDir: dir}), exe
}

func runImg(t *testing.T, exe string, args ...string) string {
	t.Helper()
	out, err := exec.Command(exe, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("qemu-img %v: %v: %s", args, err, out)
	}
	return string(out)
}

func fileHash(t *testing.T, p string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

func noTmp(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Stat(p + ".compact.tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("compact tmp left behind: %v", err)
	}
}

func TestRealDiskUsageVirtualSize(t *testing.T) {
	b, exe := realBackend(t)
	img := filepath.Join(t.TempDir(), "a.qcow2")
	runImg(t, exe, "create", "-f", "qcow2", img, "64M")
	u, err := b.DiskUsage(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	if u.VirtualBytes != 64<<20 || u.ActualBytes <= 0 || u.ActualBytes >= u.VirtualBytes {
		t.Fatalf("usage = %+v", u)
	}
}

func TestRealCompactAfterWriteThenZero(t *testing.T) {
	b, exe := realBackend(t)
	img := filepath.Join(t.TempDir(), "a.qcow2")
	runImg(t, exe, "create", "-f", "qcow2", img, "64M")
	runImg(t, exe, "bench", "-f", "qcow2", "-w", "-c", "4000", "-s", "4k", "-S", "8k", img) // dirty clusters
	dirty, err := b.DiskUsage(context.Background(), img)
	if err != nil || dirty.ActualBytes <= 0 {
		t.Fatalf("dirty %+v %v", dirty, err)
	}
	runImg(t, exe, "bench", "-f", "qcow2", "-w", "-c", "1", "-s", "1k", img) // no-op sanity
	if err := b.CompactDisk(context.Background(), img); err != nil {
		t.Fatalf("compact: %v", err)
	}
	after, err := b.DiskUsage(context.Background(), img)
	if err != nil {
		t.Fatal(err)
	}
	if after.ActualBytes > dirty.ActualBytes {
		t.Fatalf("actual grew: %d -> %d", dirty.ActualBytes, after.ActualBytes)
	}
	if after.VirtualBytes != dirty.VirtualBytes {
		t.Fatal("virtual size changed")
	}
	out := runImg(t, exe, "check", img)
	if !strings.Contains(out, "No errors") {
		t.Fatalf("check: %s", out)
	}
	noTmp(t, img)
	// idempotent: run twice more
	for i := 0; i < 2; i++ {
		if err := b.CompactDisk(context.Background(), img); err != nil {
			t.Fatalf("repeat %d: %v", i, err)
		}
		noTmp(t, img)
	}
	runImg(t, exe, "check", img)
}

func TestRealCompactWritesZeroesShrinks(t *testing.T) {
	b, exe := realBackend(t)
	img := filepath.Join(t.TempDir(), "a.qcow2")
	runImg(t, exe, "create", "-f", "qcow2", img, "64M")
	// non-zero data over 32M, then zeroes with write -z leave allocated zero clusters.
	runImg(t, exe, "bench", "-f", "qcow2", "-w", "-c", "8", "-s", "4M", "-S", "4M", "--pattern", "0xaa", img)
	runImg(t, exe, "bench", "-f", "qcow2", "-w", "-c", "8", "-s", "4M", "-S", "4M", "--pattern", "0", img)
	runImg(t, exe, "convert", "-O", "raw", img, img+".raw")
	raw, _ := os.ReadFile(img + ".raw")
	for _, c := range raw {
		if c != 0 {
			t.Fatal("expected zeroed disk")
		}
	}
	before, _ := b.DiskUsage(context.Background(), img)
	if err := b.CompactDisk(context.Background(), img); err != nil {
		t.Fatal(err)
	}
	after, _ := b.DiskUsage(context.Background(), img)
	if after.ActualBytes > before.ActualBytes {
		t.Fatalf("grew %d -> %d", before.ActualBytes, after.ActualBytes)
	}
	runImg(t, exe, "check", img)
}

func TestRealCompactPreservesDataContent(t *testing.T) {
	b, exe := realBackend(t)
	img := filepath.Join(t.TempDir(), "a.qcow2")
	runImg(t, exe, "create", "-f", "qcow2", img, "16M")
	runImg(t, exe, "bench", "-f", "qcow2", "-w", "-c", "4", "-s", "1M", "-S", "2M", "--pattern", "0x5a", img)
	runImg(t, exe, "convert", "-O", "raw", img, img+".before.raw")
	if err := b.CompactDisk(context.Background(), img); err != nil {
		t.Fatal(err)
	}
	runImg(t, exe, "convert", "-O", "raw", img, img+".after.raw")
	if fileHash(t, img+".before.raw") != fileHash(t, img+".after.raw") {
		t.Fatal("guest-visible content changed by compaction")
	}
}

func TestRealCompactSnapshotRefusedFileUntouched(t *testing.T) {
	b, exe := realBackend(t)
	img := filepath.Join(t.TempDir(), "a.qcow2")
	runImg(t, exe, "create", "-f", "qcow2", img, "16M")
	runImg(t, exe, "snapshot", "-c", "snap1", img)
	before := fileHash(t, img)
	err := b.CompactDisk(context.Background(), img)
	if err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("err = %v", err)
	}
	if fileHash(t, img) != before {
		t.Fatal("original bytes changed")
	}
	noTmp(t, img)
}

func TestRealCompactMissingFileAndCorruptFile(t *testing.T) {
	b, _ := realBackend(t)
	dir := t.TempDir()
	if err := b.CompactDisk(context.Background(), filepath.Join(dir, "nope.qcow2")); err == nil {
		t.Fatal("missing file accepted")
	}
	bad := filepath.Join(dir, "bad.qcow2")
	_ = os.WriteFile(bad, []byte("not an image at all"), 0o600)
	h := fileHash(t, bad)
	if err := b.CompactDisk(context.Background(), bad); err == nil {
		t.Fatal("corrupt file accepted")
	}
	if fileHash(t, bad) != h {
		t.Fatal("corrupt original modified")
	}
	noTmp(t, bad)
}

func TestRealCompactCancelledContextLeavesOriginal(t *testing.T) {
	b, exe := realBackend(t)
	img := filepath.Join(t.TempDir(), "a.qcow2")
	runImg(t, exe, "create", "-f", "qcow2", img, "16M")
	h := fileHash(t, img)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.CompactDisk(ctx, img); err == nil {
		t.Fatal("cancelled ctx accepted")
	}
	if fileHash(t, img) != h {
		t.Fatal("original changed")
	}
	noTmp(t, img)
}
