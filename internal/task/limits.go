package task

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"gssh/internal/protocol"
)

type limits struct {
	remoteBytes int64
	remoteAge   time.Duration
	archiveAge  time.Duration
	running     int
	age         time.Duration
	budget      int64
	used        atomic.Int64
}

func readLimits() (*limits, error) {
	values := []struct {
		name       string
		value, max int64
	}{
		{"GSSH_MAX_TASKS", 32, 100000},
		{"GSSH_LOG_MIB", 512, 1 << 30},
		{"GSSH_LOG_DAYS", 7, 100000},
		{"GSSH_ARCHIVE_DAYS", 30, 100000},
		{"GSSH_REMOTE_LOG_MIB", 32, 1 << 20},
		{"GSSH_REMOTE_LOG_DAYS", 7, 100000},
	}
	for i, v := range values {
		if s := os.Getenv(v.name); s != "" {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil || n < 1 || n > v.max {
				return nil, fmt.Errorf("%s must be between 1 and %d", v.name, v.max)
			}
			values[i].value = n
		}
	}
	return &limits{
		running:     int(values[0].value),
		budget:      values[1].value << 20,
		age:         time.Duration(values[2].value) * 24 * time.Hour,
		archiveAge:  time.Duration(values[3].value) * 24 * time.Hour,
		remoteBytes: values[4].value << 20,
		remoteAge:   time.Duration(values[5].value) * 24 * time.Hour,
	}, nil
}

func (l *limits) reserve(n int64) bool {
	if l == nil {
		return true
	}
	for {
		used := l.used.Load()
		if used+n > l.budget {
			return false
		}
		if l.used.CompareAndSwap(used, used+n) {
			return true
		}
	}
}

func (l *outputLog) release(n int64) {
	if l.limits != nil {
		l.limits.used.Add(-n)
	}
	l.size -= n
}

func (l *outputLog) remove(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err = os.Remove(path); err == nil {
		l.release(st.Size())
	}
	return err
}

func (m *Manager) maintain() {
	defer m.wg.Done()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case now := <-ticker.C:
			m.mu.Lock()
			m.prune(now)
			m.mu.Unlock()
			_, _ = m.PruneRemote(protocol.PruneParams{Apply: true}, true)
		}
	}
}

// Caller holds m.mu. Keep metadata and deduplication IDs even after the
// output expires. Readers see either the old window or the new empty window.
func (m *Manager) prune(now time.Time) {
	var finished []*Job
	for _, j := range m.jobs {
		info := j.Info()
		if info.FinishedAt != nil && info.Status != protocol.Running {
			finished = append(finished, j)
		}
	}
	sort.Slice(finished, func(i, j int) bool { return finished[i].info.FinishedAt.Before(*finished[j].info.FinishedAt) })
	for _, j := range finished {
		if now.Sub(*j.info.FinishedAt) < min(m.limits.age, m.limits.archiveAge) && m.limits.used.Load() <= m.limits.budget*3/4 {
			break
		}
		age := now.Sub(*j.info.FinishedAt)
		if age >= m.limits.age || m.limits.used.Load() > m.limits.budget*3/4 {
			if err := j.expire(); err != nil {
				log.Printf("expire task logs: %v", err)
				continue
			}
		}
		if age >= m.limits.archiveAge {
			if err := m.archive(j); err != nil {
				log.Printf("archive task: %v", err)
			}
		}
	}
}

func (j *Job) expire() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.output.size == 0 {
		return nil
	}
	j.info.FirstOffset = j.info.TotalBytes
	if err := j.save(); err != nil {
		return err
	}
	paths, err := logFiles(j.output.dir)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if err := j.output.remove(path); err != nil {
			return err
		}
	}
	return nil
}

func logFiles(dir string) ([]string, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, e := range files {
		if e.Type().IsRegular() && filepath.Ext(e.Name()) == ".log" {
			paths = append(paths, filepath.Join(dir, e.Name()))
		}
	}
	return paths, nil
}
