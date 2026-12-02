package qemu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func setupName(date int) string { return fmt.Sprintf("qemu-w64-setup-%08d.exe", date) }

func indexOf(names ...string) string {
	var sb strings.Builder
	for _, n := range names {
		sb.WriteString("<a href=\"" + n + "\">" + n + "</a>\n")
	}
	return sb.String()
}

// scriptedRunner fakes the installer (drops a marker file naming the release) and the
// smoke test (fails when the marker names a broken release).
func scriptedRunner(t *testing.T, r *fakeRunner, qdir string, broken func(installer string) bool) {
	t.Helper()
	r.outputFn = func(name string, args []string) ([]byte, error) {
		if len(args) == 1 && args[0] == "--version" {
			entries, _ := os.ReadDir(qdir)
			for _, e := range entries {
				if rel := strings.TrimPrefix(e.Name(), "release-"); rel != e.Name() && broken(rel) {
					return []byte("missing DLL"), errors.New("exit status 0xc0000135")
				}
			}
			return nil, nil
		}
		fakeInstall(t, qdir)
		marker := filepath.Join(qdir, "release-"+filepath.Base(name))
		if err := os.WriteFile(marker, nil, 0o644); err != nil {
			t.Error(err)
		}
		return nil, nil
	}
}

// downloaded lists installer names fetched, in order (the index page is skipped).
func downloaded(srv *fakeServer) []string {
	var out []string
	for _, u := range srv.requested() {
		if u != nsisIndexURL {
			out = append(out, strings.TrimPrefix(u, nsisIndexURL))
		}
	}
	return out
}

func TestInstallFallsBackToOlderReleaseWhenNewestIsBroken(t *testing.T) {
	qdir := filepath.Join(t.TempDir(), "qemu")
	b, r, srv := newInstallBackend(t, qdir)
	scriptedRunner(t, r, qdir, func(n string) bool { return n == newInstaller })
	if err := b.Install(context.Background(), nil); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if got := strings.Join(downloaded(srv), ","); got != newInstaller+","+oldInstaller {
		t.Fatalf("downloads = %s", got)
	}
	if _, err := os.Stat(filepath.Join(qdir, "release-"+newInstaller)); !os.IsNotExist(err) {
		t.Fatalf("file of the broken release is still in qemuDir (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(qdir, "release-"+oldInstaller)); err != nil {
		t.Fatalf("older release not installed: %v", err)
	}
}

func TestInstallAllReleasesBrokenStopsAtMaxTries(t *testing.T) {
	qdir := filepath.Join(t.TempDir(), "qemu")
	b, r, srv := newInstallBackend(t, qdir)
	var names []string
	for i := 1; i <= 7; i++ {
		names = append(names, setupName(20240100+i))
	}
	srv.idx = indexOf(names...)
	scriptedRunner(t, r, qdir, func(string) bool { return true })
	err := b.Install(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "no working QEMU release found") {
		t.Fatalf("err = %v", err)
	}
	if n := len(downloaded(srv)); n != maxInstallerTries {
		t.Fatalf("downloads = %d, want %d", n, maxInstallerTries)
	}
	if want := setupName(20240107); downloaded(srv)[0] != want {
		t.Fatalf("first try = %s, want newest %s", downloaded(srv)[0], want)
	}
}

func TestInstallDuplicateAndUnorderedIndexTriesNewestFirst(t *testing.T) {
	qdir := filepath.Join(t.TempDir(), "qemu")
	b, r, srv := newInstallBackend(t, qdir)
	a, m, z := setupName(20230101), setupName(20240202), setupName(20250303)
	srv.idx = indexOf(m, a, z, m, a, z, z)
	scriptedRunner(t, r, qdir, func(string) bool { return false })
	if err := b.Install(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := downloaded(srv); len(got) != 1 || got[0] != z {
		t.Fatalf("downloads = %v, want only %s", got, z)
	}
	// With the newest broken, duplicates must not cause a repeat attempt.
	b, r, srv = newInstallBackend(t, qdir)
	srv.idx = indexOf(m, a, z, m, a, z, z)
	scriptedRunner(t, r, qdir, func(n string) bool { return n == z })
	if err := b.Install(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(downloaded(srv), ","); got != z+","+m {
		t.Fatalf("downloads = %s, want %s,%s", got, z, m)
	}
}

func TestInstallCancelledContextStopsFallback(t *testing.T) {
	qdir := filepath.Join(t.TempDir(), "qemu")
	b, r, srv := newInstallBackend(t, qdir)
	ctx, cancel := context.WithCancel(context.Background())
	r.outputFn = func(string, []string) ([]byte, error) {
		cancel() // user cancels while the first installer runs
		return nil, context.Canceled
	}
	err := b.Install(ctx, nil)
	if err == nil {
		t.Fatal("want error")
	}
	if got := downloaded(srv); len(got) != 1 {
		t.Fatalf("downloads after cancel = %v, want exactly 1", got)
	}
}

func TestInstallFallbackSelectionProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		dates := rapid.SliceOfNDistinct(rapid.IntRange(20000101, 20991231), 1, 8, func(i int) int { return i }).Draw(rt, "dates")
		brokenSet := map[string]bool{}
		for _, d := range dates {
			if rapid.Bool().Draw(rt, "broken") {
				brokenSet[setupName(d)] = true
			}
		}
		// Index: shuffled order plus extra duplicates.
		var listed []string
		for _, d := range dates {
			listed = append(listed, setupName(d))
		}
		for _, i := range rapid.SliceOfN(rapid.IntRange(0, len(dates)-1), 0, 5).Draw(rt, "dups") {
			listed = append(listed, setupName(dates[i]))
		}
		keys := rapid.SliceOfN(rapid.Int(), len(listed), len(listed)).Draw(rt, "order")
		sort.SliceStable(listed, func(i, j int) bool { return keys[i] < keys[j] }) // random order

		qdir := filepath.Join(t.TempDir(), "qemu")
		b, r, srv := newInstallBackend(t, qdir)
		srv.idx = indexOf(listed...)
		scriptedRunner(t, r, qdir, func(n string) bool { return brokenSet[n] })

		sorted := make([]string, 0, len(dates))
		for _, d := range dates {
			sorted = append(sorted, setupName(d))
		}
		sort.Sort(sort.Reverse(sort.StringSlice(sorted)))
		if len(sorted) > maxInstallerTries {
			sorted = sorted[:maxInstallerTries]
		}
		want := ""
		tried := 0
		for _, n := range sorted {
			tried++
			if !brokenSet[n] {
				want = n
				break
			}
		}

		err := b.Install(context.Background(), nil)
		got := downloaded(srv)
		if len(got) != tried {
			rt.Fatalf("downloads = %v, want %d tries from %v", got, tried, sorted)
		}
		if want == "" {
			if err == nil || !strings.Contains(err.Error(), "no working QEMU release found") {
				rt.Fatalf("err = %v, want no-working-release error (broken=%v)", err, brokenSet)
			}
			return
		}
		if err != nil {
			rt.Fatalf("err = %v, want success with %s", err, want)
		}
		if got[len(got)-1] != want {
			rt.Fatalf("installed %s, want newest non-broken %s", got[len(got)-1], want)
		}
		if _, serr := os.Stat(filepath.Join(qdir, "release-"+want)); serr != nil {
			rt.Fatalf("marker of %s missing: %v", want, serr)
		}
	})
}
