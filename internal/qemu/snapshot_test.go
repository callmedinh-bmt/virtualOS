package qemu

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

const sampleList = `Snapshot list:
ID        TAG               VM SIZE                DATE     VM CLOCK     ICOUNT
1         snap1                0 B 2024-05-01 10:11:12 00:00:00.000          0
2         with-ram         1.2 GiB 2024-05-02 13:14:15 00:01:02.345      12345
`

func TestParseSnapshotListSample(t *testing.T) {
	snaps, err := parseSnapshotList(sampleList, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 {
		t.Fatalf("got %d snapshots: %+v", len(snaps), snaps)
	}
	if snaps[0].Name != "snap1" || snaps[0].SizeBytes != 0 ||
		!snaps[0].CreatedAt.Equal(time.Date(2024, 5, 1, 10, 11, 12, 0, time.UTC)) {
		t.Fatalf("snap0 = %+v", snaps[0])
	}
	f := 1.2 // runtime float: a constant expression would not be representable as int64
	if snaps[1].Name != "with-ram" || snaps[1].SizeBytes != int64(f*(1<<30)) {
		t.Fatalf("snap1 = %+v", snaps[1])
	}
}

func TestParseSnapshotListEdgeInputs(t *testing.T) {
	cases := []struct {
		name, in string
		n        int
		wantErr  bool
	}{
		{"empty", "", 0, false},
		{"whitespace", "\n  \n", 0, false},
		{"header only", "Snapshot list:\nID TAG VM SIZE DATE VM CLOCK ICOUNT\n", 0, false},
		{"no header ignores junk", "hello world\nfoo bar\n", 0, false},
		{"crlf", strings.ReplaceAll(sampleList, "\n", "\r\n"), 2, false},
		{"joined size", "ID TAG VM SIZE DATE VM CLOCK\n1 s 1.5M 2024-01-01 00:00:00 00:00:00.000\n", 1, false},
		{"garbage row", "ID TAG VM SIZE DATE\nnot a row\n", 0, true},
		{"bad date", "ID TAG VM SIZE DATE\n1 s 0 B 2024-13-45 99:99:99 0\n", 0, true},
		{"size no unit", "ID TAG VM SIZE DATE\n1 s 5 2024-01-01 00:00:00 0\n", 0, true},
		{"unknown unit", "ID TAG VM SIZE DATE\n1 s 5 XB 2024-01-01 00:00:00 0\n", 0, true},
		{"negative size", "ID TAG VM SIZE DATE\n1 s -5 MiB 2024-01-01 00:00:00 0\n", 0, true},
		{"date last field", "ID TAG VM SIZE DATE\n1 s 0 B 2024-01-01\n", 0, true},
		{"numeric tag", "ID TAG VM SIZE DATE\n1 123 0 B 2024-01-01 00:00:00 0\n", 1, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snaps, err := parseSnapshotList(c.in, time.UTC)
			if (err != nil) != c.wantErr || len(snaps) != c.n {
				t.Fatalf("n=%d err=%v, want n=%d wantErr=%v", len(snaps), err, c.n, c.wantErr)
			}
		})
	}
}

// Counterexample: a size far beyond int64 overflows silently (negative SizeBytes) instead of erroring.
func TestCounterexampleSnapshotSizeOverflow(t *testing.T) {
	in := "ID TAG VM SIZE DATE\n1 s 99999999999999 TiB 2024-01-01 00:00:00 0\n"
	snaps, err := parseSnapshotList(in, time.UTC)
	if err == nil && len(snaps) == 1 && snaps[0].SizeBytes < 0 {
		t.Fatalf("overflowed SizeBytes = %d", snaps[0].SizeBytes)
	}
}

func TestParseSnapshotListRoundTrip(t *testing.T) {
	units := []struct {
		label string
		mult  int64
	}{{"B", 1}, {"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40}}
	nameGen := rapid.StringMatching(`[A-Za-z0-9][A-Za-z0-9_.-]{0,20}`)
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 6).Draw(rt, "n")
		var sb strings.Builder
		sb.WriteString("Snapshot list:\nID        TAG               VM SIZE                DATE     VM CLOCK     ICOUNT\n")
		type want struct {
			name string
			size int64
			ts   time.Time
		}
		var wants []want
		for i := 0; i < n; i++ {
			name := nameGen.Draw(rt, "name")
			u := rapid.SampledFrom(units).Draw(rt, "unit")
			whole := rapid.Int64Range(0, 1023).Draw(rt, "whole")
			half := rapid.Bool().Draw(rt, "half")
			txt, size := fmt.Sprintf("%d %s", whole, u.label), whole*u.mult
			if half && u.mult > 1 {
				txt, size = fmt.Sprintf("%d.5 %s", whole, u.label), whole*u.mult+u.mult/2
			}
			ts := time.Date(2000+rapid.IntRange(0, 50).Draw(rt, "y"), time.Month(rapid.IntRange(1, 12).Draw(rt, "m")),
				rapid.IntRange(1, 28).Draw(rt, "d"), rapid.IntRange(0, 23).Draw(rt, "h"),
				rapid.IntRange(0, 59).Draw(rt, "mi"), rapid.IntRange(0, 59).Draw(rt, "s"), 0, time.UTC)
			fmt.Fprintf(&sb, "%-9d %-17s %9s %s 00:00:00.000 %10d\n", i+1, name, txt, ts.Format(time.DateTime), i)
			wants = append(wants, want{name, size, ts})
		}
		got, err := parseSnapshotList(sb.String(), time.UTC)
		if err != nil {
			rt.Fatalf("parse error: %v\ninput:\n%s", err, sb.String())
		}
		if len(got) != len(wants) {
			rt.Fatalf("got %d snapshots want %d\n%s", len(got), len(wants), sb.String())
		}
		for i, w := range wants {
			g := got[i]
			if g.Name != w.name || g.SizeBytes != w.size || !g.CreatedAt.Equal(w.ts) {
				rt.Fatalf("row %d: got %+v want %+v\n%s", i, g, w, sb.String())
			}
		}
	})
}

func TestParseSnapshotListNeverPanics(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		in := rapid.OneOf(rapid.String(), rapid.StringMatching(`(ID TAG |[0-9]+ [a-z]+ [0-9.]+ ?[KMGT]?i?B? 20[0-9]{2}-[0-9]{2}-[0-9]{2} [0-9:]+\n?)+`)).Draw(rt, "in")
		_, _ = parseSnapshotList(in, time.UTC)
	})
}
