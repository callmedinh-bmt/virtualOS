package service

import (
	"errors"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

func TestTaskLogRingKeeps500NewestFirst(t *testing.T) {
	tl := newTaskLog(time.Now)
	for i := 0; i < 1200; i++ {
		tl.finish(tl.begin(i, "a"), nil)
	}
	all := tl.list(0)
	if len(all) != 500 || all[0].ID != 1200 || all[499].ID != 701 {
		t.Fatalf("len=%d first=%d last=%d", len(all), all[0].ID, all[len(all)-1].ID)
	}
	if got := tl.list(10); len(got) != 10 || got[0].ID != 1200 || got[9].ID != 1191 {
		t.Fatalf("limit 10 = %+v", got)
	}
	if got := tl.list(9999); len(got) != 500 {
		t.Fatalf("limit above capacity returned %d", len(got))
	}
}

func TestTaskLogEmptyAndLimitEdges(t *testing.T) {
	tl := newTaskLog(time.Now)
	if got := tl.list(5); len(got) != 0 {
		t.Fatalf("empty list = %v", got)
	}
	tl.begin(1, "x")
	if got := tl.list(-3); len(got) != 1 {
		t.Fatalf("negative limit must mean all, got %d", len(got))
	}
}

func TestTaskLogFinishOfOverwrittenTaskIsIgnored(t *testing.T) {
	tl := newTaskLog(time.Now)
	first := tl.begin(1, "old")
	for i := 0; i < 500; i++ {
		tl.begin(2, "new")
	}
	tl.finish(first, errors.New("late"))
	tl.attach(first, 99)
	for _, task := range tl.list(0) {
		if task.Message == "late" || task.VMID == 99 {
			t.Fatalf("stale finish/attach corrupted task %+v", task)
		}
	}
	tl.finish(0, nil)
	tl.finish(-1, nil)
	tl.finish(1<<40, nil)
}

func TestTaskLogStatusAndMessage(t *testing.T) {
	tl := newTaskLog(time.Now)
	a, b := tl.begin(1, "a"), tl.begin(2, "b")
	tl.finish(a, nil)
	tl.finish(b, errors.New("bad"))
	got := tl.list(0)
	if got[1].Status != "ok" || got[1].Message != "OK" || got[0].Status != "error" || got[0].Message != "bad" {
		t.Fatalf("%+v", got)
	}
	if tl.list(0)[0].Status == "running" {
		t.Fatal("finished task still running")
	}
}

func TestTaskLogInvariantsProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		tl := newTaskLog(time.Now)
		n := rapid.IntRange(0, 1500).Draw(rt, "n")
		for i := 0; i < n; i++ {
			tl.begin(i, "a")
		}
		limit := rapid.IntRange(-2, 700).Draw(rt, "limit")
		got := tl.list(limit)
		want := min(n, 500)
		if limit > 0 && limit < want {
			want = limit
		}
		if len(got) != want {
			rt.Fatalf("n=%d limit=%d len=%d want %d", n, limit, len(got), want)
		}
		for i, tk := range got {
			if tk.ID != n-i {
				rt.Fatalf("position %d has ID %d, want %d (strictly descending, contiguous, newest first)", i, tk.ID, n-i)
			}
			if tk.VMID != tk.ID-1 {
				rt.Fatalf("task %d carries the data of another task: %+v", tk.ID, tk)
			}
		}
	})
}

func TestTaskLogConcurrent(t *testing.T) {
	tl := newTaskLog(time.Now)
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				id := tl.begin(1, "c")
				tl.attach(id, 2)
				tl.finish(id, nil)
				_ = tl.list(20)
			}
		}()
	}
	wg.Wait()
	got := tl.list(0)
	if len(got) != 500 || got[0].ID != 16*200 {
		t.Fatalf("len=%d first=%d", len(got), got[0].ID)
	}
	seen := map[int]bool{}
	for _, tk := range got {
		if seen[tk.ID] {
			t.Fatalf("duplicate task id %d", tk.ID)
		}
		seen[tk.ID] = true
	}
}
