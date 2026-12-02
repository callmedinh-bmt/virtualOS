package service

import (
	"sync"
	"time"

	"github.com/callmedinh-bmt/virtualOS/internal/model"
)

// Task status values.
const (
	taskRunning = "running"
	taskOK      = "ok"
	taskError   = "error"
)

// taskCapacity bounds memory: older tasks are overwritten.
const taskCapacity = 500

// taskLog is a fixed-size ring buffer. Task IDs are 1,2,3...; task id lives in
// slot (id-1)%taskCapacity, so lookup by ID needs no search.
type taskLog struct {
	mu    sync.Mutex
	now   func() time.Time
	buf   [taskCapacity]model.Task
	total int // number of tasks ever started == last assigned ID
}

func newTaskLog(now func() time.Time) *taskLog { return &taskLog{now: now} }

// begin records a running task and returns its ID.
func (t *taskLog) begin(vmID int, action string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.total++
	t.buf[(t.total-1)%taskCapacity] = model.Task{
		ID: t.total, Time: t.now(), VMID: vmID, Action: action, Status: taskRunning,
	}
	return t.total
}

// slot returns the live entry for id, or nil if it was already overwritten.
// Caller must hold t.mu.
func (t *taskLog) slot(id int) *model.Task {
	if id <= 0 || id > t.total || id <= t.total-taskCapacity {
		return nil
	}
	return &t.buf[(id-1)%taskCapacity]
}

// attach sets the VM of a task once it is known (e.g. after create assigns an ID).
func (t *taskLog) attach(id, vmID int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := t.slot(id); s != nil {
		s.VMID = vmID
	}
}

// finish marks the task ok or error.
func (t *taskLog) finish(id int, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.slot(id)
	if s == nil {
		return
	}
	if err != nil {
		s.Status, s.Message = taskError, err.Error()
		return
	}
	s.Status, s.Message = taskOK, "OK"
}

// list returns up to limit tasks, newest first (limit <= 0 means all).
func (t *taskLog) list(limit int) []model.Task {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := min(t.total, taskCapacity)
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]model.Task, 0, n)
	for id := t.total; id > t.total-n; id-- {
		out = append(out, *t.slot(id))
	}
	return out
}
