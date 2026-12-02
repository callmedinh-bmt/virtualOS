// Package store persists VM configurations as one JSON file per VM.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// ErrNotFound is returned by Get and Delete for an unknown VM ID.
var ErrNotFound = errors.New("vm not found")

const (
	firstID = 100
	suffix  = ".conf.json"
)

var _ model.Store = (*JSONStore)(nil)

// JSONStore keeps <dir>/<id>.conf.json files. A single mutex serialises
// writers so ID assignment and atomic replace cannot interleave.
type JSONStore struct {
	dir    string
	log    *slog.Logger
	mu     sync.Mutex
	nextID int // highest ID handed out + 1; avoids reusing a just-deleted ID
}

// NewJSONStore creates the directory if needed.
func NewJSONStore(dir string, log *slog.Logger) (*JSONStore, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("store: create dir %q: %w", dir, err)
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &JSONStore{dir: dir, log: log}, nil
}

func (s *JSONStore) path(id int) string {
	return filepath.Join(s.dir, strconv.Itoa(id)+suffix)
}

// List returns all readable VMs sorted by ID; corrupt files are skipped with a warning.
func (s *JSONStore) List() ([]model.VM, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked()
}

func (s *JSONStore) listLocked() ([]model.VM, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("store: read dir %q: %w", s.dir, err)
	}
	vms := make([]model.VM, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		vm, err := s.readFile(filepath.Join(s.dir, e.Name()))
		if err != nil {
			s.log.Warn("skipping unreadable VM config", "file", e.Name(), "error", err)
			continue
		}
		// The file name is the source of truth: Get/Delete address files by ID.
		if e.Name() != strconv.Itoa(vm.ID)+suffix {
			s.log.Warn("skipping VM config whose id does not match its file name", "file", e.Name(), "id", vm.ID)
			continue
		}
		vms = append(vms, vm)
	}
	sort.Slice(vms, func(i, j int) bool { return vms[i].ID < vms[j].ID })
	return vms, nil
}

func (s *JSONStore) readFile(p string) (model.VM, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return model.VM{}, err
	}
	var vm model.VM
	if err := json.Unmarshal(data, &vm); err != nil {
		return model.VM{}, fmt.Errorf("decode: %w", err)
	}
	if vm.ID <= 0 {
		return model.VM{}, fmt.Errorf("invalid id %d", vm.ID)
	}
	return vm, nil
}

// Get returns the VM or ErrNotFound.
func (s *JSONStore) Get(id int) (model.VM, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vm, err := s.readFile(s.path(id))
	if errors.Is(err, os.ErrNotExist) {
		return model.VM{}, fmt.Errorf("store: get vm %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return model.VM{}, fmt.Errorf("store: get vm %d: %w", id, err)
	}
	return vm, nil
}

// Save inserts (ID == 0) or overwrites a VM and returns the stored value.
func (s *JSONStore) Save(vm model.VM) (model.VM, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if vm.ID < 0 {
		return model.VM{}, fmt.Errorf("store: save: negative id %d", vm.ID)
	}
	if vm.ID == 0 {
		id, err := s.allocIDLocked()
		if err != nil {
			return model.VM{}, err
		}
		vm.ID = id
	}
	if err := s.writeAtomic(vm); err != nil {
		return model.VM{}, fmt.Errorf("store: save vm %d: %w", vm.ID, err)
	}
	return vm, nil
}

// allocIDLocked picks max(existing)+1 (>= 100), also above any ID this process
// already handed out so a delete + create never reuses an ID within a run.
func (s *JSONStore) allocIDLocked() (int, error) {
	// Scan file names, not decoded VMs: a corrupt <id>.conf.json still occupies its ID
	// and must never be overwritten.
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, fmt.Errorf("store: read dir %q: %w", s.dir, err)
	}
	next := firstID
	for _, e := range entries {
		id, err := strconv.Atoi(strings.TrimSuffix(e.Name(), suffix))
		if e.IsDir() || !strings.HasSuffix(e.Name(), suffix) || err != nil {
			continue
		}
		if id+1 > next {
			next = id + 1
		}
	}
	if s.nextID > next {
		next = s.nextID
	}
	s.nextID = next + 1
	return next, nil
}

// writeAtomic writes to a temp file in the same directory then renames, so a
// crash never leaves a half-written config.
func (s *JSONStore) writeAtomic(vm model.VM) error {
	data, err := json.MarshalIndent(vm, "", "  ")
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	tmp, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpName := tmp.Name()
	if err := writeSync(tmp, data); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, s.path(vm.ID)); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

func writeSync(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp: %w", err)
	}
	return nil
}

// Delete removes the VM config or returns ErrNotFound.
func (s *JSONStore) Delete(id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.path(id))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: delete vm %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("store: delete vm %d: %w", id, err)
	}
	return nil
}
