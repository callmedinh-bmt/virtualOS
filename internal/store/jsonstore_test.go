package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

func newStore(t *testing.T) (*JSONStore, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "vms")
	s, err := NewJSONStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func mustJSON(t testing.TB, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSaveAssignsIDsFrom100(t *testing.T) {
	s, _ := newStore(t)
	for want := 100; want < 105; want++ {
		vm, err := s.Save(model.VM{Name: "n"})
		if err != nil || vm.ID != want {
			t.Fatalf("id = %d err=%v, want %d", vm.ID, err, want)
		}
	}
}

func TestSaveUpdatesInPlace(t *testing.T) {
	s, _ := newStore(t)
	vm, _ := s.Save(model.VM{Name: "a"})
	vm.Name = "b"
	if _, err := s.Save(vm); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(vm.ID)
	if err != nil || got.Name != "b" {
		t.Fatalf("got %+v err=%v", got, err)
	}
	if l, _ := s.List(); len(l) != 1 {
		t.Fatalf("update created a second record: %d", len(l))
	}
}

func TestNotFound(t *testing.T) {
	s, _ := newStore(t)
	if _, err := s.Get(123); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get err = %v", err)
	}
	if err := s.Delete(123); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete err = %v", err)
	}
	if _, err := s.Save(model.VM{ID: -1}); err == nil {
		t.Fatal("negative id must be rejected")
	}
}

func TestDeleteThenCreateDoesNotReuseID(t *testing.T) {
	s, _ := newStore(t)
	a, _ := s.Save(model.VM{Name: "a"})
	b, _ := s.Save(model.VM{Name: "b"})
	if err := s.Delete(b.ID); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Save(model.VM{Name: "c"})
	if c.ID <= b.ID || c.ID == a.ID {
		t.Fatalf("ids a=%d b=%d c=%d", a.ID, b.ID, c.ID)
	}
}

func TestConcurrentSaveUniqueIDsAtLeast100(t *testing.T) {
	s, dir := newStore(t)
	const n = 60
	ids := make(chan int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			vm, err := s.Save(model.VM{Name: "vm" + strconv.Itoa(i)})
			if err != nil {
				t.Errorf("save: %v", err)
				return
			}
			ids <- vm.ID
		}(i)
	}
	wg.Wait()
	close(ids)
	seen := map[int]bool{}
	for id := range ids {
		if id < 100 || seen[id] {
			t.Fatalf("bad or duplicate id %d", id)
		}
		seen[id] = true
	}
	list, err := s.List()
	if err != nil || len(list) != n {
		t.Fatalf("list has %d (err=%v), want %d: a record was overwritten", len(list), err, n)
	}
	assertNoTempFiles(t, dir)
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("leftover temp file %s", e.Name())
		}
	}
}

func TestConcurrentMixedOperations(t *testing.T) {
	s, dir := newStore(t)
	base, _ := s.Save(model.VM{Name: "base"})
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			switch i % 4 {
			case 0:
				_, _ = s.Save(model.VM{Name: "x"})
			case 1:
				vm := base
				vm.Notes = strconv.Itoa(i)
				_, _ = s.Save(vm)
			case 2:
				if _, err := s.Get(base.ID); err != nil {
					t.Errorf("Get during concurrent writes: %v", err)
				}
			case 3:
				if _, err := s.List(); err != nil {
					t.Errorf("List: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
	assertNoTempFiles(t, dir)
}

func TestCorruptFilesAreSkippedNotFatal(t *testing.T) {
	s, dir := newStore(t)
	good, _ := s.Save(model.VM{Name: "good"})
	files := map[string]string{
		"101.conf.json":  "{not json",
		"102.conf.json":  "",
		"103.conf.json":  `{"id":0,"name":"zero id"}`,
		"104.conf.json":  `{"id":-4}`,
		"105.conf.json":  `[1,2,3]`,
		"106.conf.json":  `{"id":"str"}`,
		"notes.txt":      `{"id":999}`,
		".tmp-leftover":  `{"id":998}`,
		"107.conf.json~": `{"id":997}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "dir.conf.json"), 0o750); err != nil {
		t.Fatal(err)
	}
	list, err := s.List()
	if err != nil {
		t.Fatalf("List must tolerate corrupt files: %v", err)
	}
	if len(list) != 1 || list[0].ID != good.ID {
		t.Fatalf("list = %+v", list)
	}
	if _, err := s.Get(101); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("corrupt file must be a decode error, not NotFound: %v", err)
	}
}

// Counterexample: Save(ID==0) allocates over the ID of an unreadable (corrupt) config
// and overwrites it, destroying data that could still be recovered by hand.
func TestCounterexampleSaveDoesNotOverwriteCorruptFile(t *testing.T) {
	s, dir := newStore(t)
	p := filepath.Join(dir, "100.conf.json")
	if err := os.WriteFile(p, []byte("{truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(model.VM{Name: "new"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(p)
	if string(data) != "{truncated" {
		t.Fatalf("corrupt file 100.conf.json was overwritten: %q", data)
	}
}

// Counterexample: List returns a VM from a file whose name does not match its id,
// but Get/Delete by that id then report ErrNotFound.
func TestCounterexampleFileNameMismatchConsistency(t *testing.T) {
	s, dir := newStore(t)
	if err := os.WriteFile(filepath.Join(dir, "foo.conf.json"), []byte(`{"id":7,"name":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	list, _ := s.List()
	for _, vm := range list {
		if _, err := s.Get(vm.ID); err != nil {
			t.Fatalf("List returned id %d but Get fails: %v", vm.ID, err)
		}
	}
}

func TestAtomicWriteSurvivesFailure(t *testing.T) {
	s, dir := newStore(t)
	vm, _ := s.Save(model.VM{Name: "orig"})
	// Make the destination a non-empty directory so the final rename must fail.
	bad := filepath.Join(dir, "555.conf.json")
	if err := os.MkdirAll(filepath.Join(bad, "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save(model.VM{ID: 555, Name: "x"}); err == nil {
		t.Fatal("expected rename failure")
	}
	assertNoTempFiles(t, dir)
	got, err := s.Get(vm.ID)
	if err != nil || got.Name != "orig" {
		t.Fatalf("existing record damaged: %+v %v", got, err)
	}
}

func TestPersistsAcrossInstances(t *testing.T) {
	s, dir := newStore(t)
	a, _ := s.Save(model.VM{Name: "a"})
	s2, err := NewJSONStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s2.Get(a.ID); err != nil || got.Name != "a" {
		t.Fatalf("got %+v %v", got, err)
	}
	b, _ := s2.Save(model.VM{Name: "b"})
	if b.ID != a.ID+1 {
		t.Fatalf("fresh instance id = %d, want %d", b.ID, a.ID+1)
	}
}

func genVM() *rapid.Generator[model.VM] {
	return rapid.Custom(func(t *rapid.T) model.VM {
		return model.VM{
			Name:     rapid.String().Draw(t, "name"),
			Notes:    rapid.String().Draw(t, "notes"),
			Cores:    rapid.IntRange(0, 1<<20).Draw(t, "cores"),
			MemoryMB: rapid.Int().Draw(t, "mem"),
			ISO:      rapid.StringMatching(`[ -~]{0,20}`).Draw(t, "iso"),
			Disks: rapid.SliceOfN(rapid.Custom(func(t *rapid.T) model.Disk {
				return model.Disk{Path: rapid.String().Draw(t, "p"), SizeGB: rapid.IntRange(0, 100).Draw(t, "g")}
			}), 0, 3).Draw(t, "disks"),
			NICs: rapid.SliceOfN(rapid.Custom(func(t *rapid.T) model.NIC {
				return model.NIC{MAC: rapid.String().Draw(t, "m"), HostFwd: rapid.SliceOfN(rapid.String(), 0, 2).Draw(t, "f")}
			}), 0, 3).Draw(t, "nics"),
			CreatedAt: time.Unix(rapid.Int64Range(0, 4e9).Draw(t, "ts"), 0).UTC(),
		}
	})
}

func TestSaveGetRoundTrip(t *testing.T) {
	s, _ := newStore(t)
	rapid.Check(t, func(rt *rapid.T) {
		in := genVM().Draw(rt, "vm")
		saved, err := s.Save(in)
		if err != nil {
			rt.Fatalf("save: %v", err)
		}
		got, err := s.Get(saved.ID)
		if err != nil {
			rt.Fatalf("get: %v", err)
		}
		if mustJSON(t, got) != mustJSON(t, saved) {
			rt.Fatalf("round trip mismatch:\n saved %s\n got   %s", mustJSON(t, saved), mustJSON(t, got))
		}
	})
}

// Model-based test: random Save/Update/Delete/Get/List against an in-memory map.
func TestStoreMatchesModel(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		s, _ := newStore(t)
		model1 := map[int]string{}
		maxID := 99
		rt.Repeat(map[string]func(*rapid.T){
			"create": func(rt *rapid.T) {
				name := rapid.String().Draw(rt, "name")
				vm, err := s.Save(model.VM{Name: name})
				if err != nil {
					rt.Fatalf("save: %v", err)
				}
				if vm.ID < 100 || vm.ID <= maxID {
					rt.Fatalf("id %d not above previous max %d", vm.ID, maxID)
				}
				maxID, model1[vm.ID] = vm.ID, name
			},
			"update": func(rt *rapid.T) {
				if len(model1) == 0 {
					rt.Skip("empty")
				}
				id := rapid.SampledFrom(keys(model1)).Draw(rt, "id")
				name := rapid.String().Draw(rt, "name")
				if _, err := s.Save(model.VM{ID: id, Name: name}); err != nil {
					rt.Fatalf("update: %v", err)
				}
				model1[id] = name
			},
			"delete": func(rt *rapid.T) {
				id := rapid.IntRange(95, maxID+3).Draw(rt, "id")
				_, exists := model1[id]
				err := s.Delete(id)
				if exists != (err == nil) || (!exists && !errors.Is(err, ErrNotFound)) {
					rt.Fatalf("delete %d exists=%v err=%v", id, exists, err)
				}
				delete(model1, id)
			},
			"get": func(rt *rapid.T) {
				id := rapid.IntRange(95, maxID+3).Draw(rt, "id")
				want, exists := model1[id]
				vm, err := s.Get(id)
				if exists && (err != nil || vm.Name != want) {
					rt.Fatalf("get %d: %+v %v want %q", id, vm, err, want)
				}
				if !exists && !errors.Is(err, ErrNotFound) {
					rt.Fatalf("get %d: err = %v, want ErrNotFound", id, err)
				}
			},
			"": func(rt *rapid.T) {
				list, err := s.List()
				if err != nil || len(list) != len(model1) {
					rt.Fatalf("list len %d err=%v, want %d", len(list), err, len(model1))
				}
				for i, vm := range list {
					if i > 0 && list[i-1].ID >= vm.ID {
						rt.Fatalf("list not sorted by ID")
					}
					if model1[vm.ID] != vm.Name {
						rt.Fatalf("list mismatch for %d", vm.ID)
					}
				}
			},
		})
	})
}

func keys(m map[int]string) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestNewJSONStoreFailsWhenDirIsAFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewJSONStore(filepath.Join(f, "sub"), nil); err == nil {
		t.Fatal("expected error")
	}
}

func TestListFailsWhenDirRemoved(t *testing.T) {
	s, dir := newStore(t)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := s.List(); err == nil {
		t.Fatal("expected error for a missing directory")
	}
	if _, err := s.Save(model.VM{Name: "x"}); err == nil {
		t.Fatal("Save must fail, not silently drop data")
	}
}
