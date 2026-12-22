package task

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gssh/internal/protocol"
)

// Keys sort oldest first for cheap append on submission. The ID breaks
// equal timestamps deterministically across restarts.
type key struct {
	at int64
	id string
}

func keyOf(info protocol.TaskInfo) key { return key{info.CreatedAt.UnixNano(), info.TaskID} }
func compare(a, b key) int {
	if a.at != b.at {
		return cmp.Compare(a.at, b.at)
	}
	return cmp.Compare(b.id, a.id)
}

func (m *Manager) register(j *Job) {
	k := keyOf(j.Info())
	m.jobs[k.id] = j
	m.active[k.id] = j
	n := len(m.order)
	if n > 0 && compare(m.order[n-1], k) > 0 {
		n, _ = slices.BinarySearchFunc(m.order, k, compare)
	}
	m.order = slices.Insert(m.order, n, k)
}

func (m *Manager) remove(k key) {
	delete(m.jobs, k.id)
	delete(m.active, k.id)
	delete(m.archived, k.id)
	if n, ok := slices.BinarySearchFunc(m.order, k, compare); ok {
		m.order = slices.Delete(m.order, n, n+1)
	}
}

func (m *Manager) admit(id string) error {
	if m.closed {
		return protocol.Errorf(protocol.TaskBusy, "daemon stopping")
	}
	if _, reserved := m.archived[id]; reserved || m.jobs[id] != nil {
		return protocol.Errorf(protocol.DuplicateTask, "task %q already exists, inspect it before submitting again", id)
	}
	if len(m.active) >= m.limits.running {
		return protocol.Errorf(protocol.TaskBusy, "concurrent task limit reached (%d)", m.limits.running)
	}
	return nil
}

// Transfers have the same admission, status and cancellation path as
// commands. Their records last only until the attached RPC completes.
func (m *Manager) BeginTransfer(p protocol.SCPParams) (context.Context, func(), error) {
	if p.TaskID == "" || p.Timeout < 0 || p.Timeout > protocol.MaxSeconds {
		return nil, nil, protocol.Errorf(protocol.InvalidParams, "invalid transfer ID or timeout")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.admit(p.TaskID); err != nil {
		return nil, nil, err
	}
	ctx, cancel := deadline(p.Timeout)
	j := &Job{info: protocol.TaskInfo{TaskID: p.TaskID, Kind: "transfer", Session: p.Name, CreatedAt: time.Now().UTC(), Status: protocol.Running}, cancel: cancel, done: make(chan struct{})}
	m.register(j)
	return ctx, func() {
		cancel()
		m.mu.Lock()
		m.remove(keyOf(j.Info()))
		close(j.done)
		m.mu.Unlock()
	}, nil
}

func deadline(seconds int) (context.Context, context.CancelFunc) {
	if seconds == 0 {
		return context.WithCancel(context.Background())
	}
	return context.WithTimeout(context.Background(), time.Duration(seconds)*time.Second)
}

// History pages use an exclusive ID cursor. New submissions on the first
// page do not move the boundary for subsequent pages.
func (m *Manager) List(q protocol.ListTasks) ([]protocol.TaskInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if q.Limit < 0 {
		return nil, protocol.Errorf(protocol.InvalidParams, "negative task limit")
	}
	keys := m.order
	if !q.All {
		keys = make([]key, 0, len(m.active))
		for _, j := range m.active {
			keys = append(keys, keyOf(j.Info()))
		}
		slices.SortFunc(keys, compare)
	}
	end := len(keys)
	if q.Before != "" {
		k, exists := m.archived[q.Before]
		if j, ok := m.jobs[q.Before]; ok {
			k, exists = keyOf(j.Info()), true
		}
		if !exists {
			return nil, protocol.Errorf(protocol.TaskNotFound, "unknown history cursor %q", q.Before)
		}
		end, _ = slices.BinarySearchFunc(keys, k, compare)
	}
	n := end
	if q.Limit > 0 {
		n = min(n, q.Limit)
	}
	result := make([]protocol.TaskInfo, 0, n)
	for i := end - 1; i >= end-n; i-- {
		j, err := m.lookup(keys[i].id)
		if err != nil {
			return nil, err
		}
		result = append(result, j.Info())
	}
	return result, nil
}

func (m *Manager) archivePath(k key) string {
	return filepath.Join(m.dir, "archive", fmt.Sprintf("%d-%s.json", k.at, hex.EncodeToString([]byte(k.id))))
}

func (m *Manager) loadArchive() error {
	dir := filepath.Join(m.dir, "archive")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		ts, id, ok := strings.Cut(strings.TrimSuffix(e.Name(), ".json"), "-")
		t, err := strconv.ParseInt(ts, 10, 64)
		raw, decodeErr := hex.DecodeString(id)
		k := key{t, string(raw)}
		if !ok || err != nil || decodeErr != nil || !protocol.ValidID(k.id) || filepath.Base(m.archivePath(k)) != e.Name() {
			continue
		}
		if _, exists := m.archived[k.id]; exists || m.jobs[k.id] != nil {
			return fmt.Errorf("duplicate archived ID %q", k.id)
		}
		m.archived[k.id] = k
		m.order = append(m.order, k)
	}
	return nil
}

// Move only metadata with no remaining local output. The rename commits
// the archive before dropping the live directory. Persistent jobs keep
// their remote cleanup references in the primary store.
func (m *Manager) archive(j *Job) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.remote != nil || j.output.size != 0 || j.info.LogError != "" || j.info.Status == protocol.Running {
		return nil
	}
	k := keyOf(j.info)
	dest := m.archivePath(k)
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(j.output.dir, "task.json"), dest); err != nil {
		return err
	}
	delete(m.jobs, k.id)
	m.archived[k.id] = k
	_ = os.Remove(j.output.dir)
	return nil
}

func (m *Manager) lookup(id string) (*Job, error) {
	if j := m.jobs[id]; j != nil {
		return j, nil
	}
	k, ok := m.archived[id]
	if !ok {
		return nil, protocol.Errorf(protocol.TaskNotFound, "task %q not found", id)
	}
	data, err := os.ReadFile(m.archivePath(k))
	if err != nil {
		return nil, err
	}
	var info protocol.TaskInfo
	if err = json.Unmarshal(data, &info); err != nil || keyOf(info) != k || info.Status == protocol.Running || info.Persist {
		return nil, fmt.Errorf("invalid archived record for %q", id)
	}
	done := make(chan struct{})
	close(done)
	return &Job{info: info, done: done, output: outputLog{dir: jobPath(m.dir, id)}}, nil
}
