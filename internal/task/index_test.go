package task

import (
	"fmt"
	"testing"
	"time"

	"gssh/internal/protocol"
)

func TestSharedAdmissionAndCancel(t *testing.T) {
	t.Setenv("GSSH_MAX_TASKS", "1")
	m := openTestManager(t, t.TempDir())
	p := protocol.SCPParams{TaskID: "upload", Name: "dev"}
	ctx, release, err := m.BeginTransfer(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = m.BeginTransfer(p); err == nil {
		t.Fatal("duplicate transfer")
	}
	cmd := protocol.ExecParams{Local: true, TaskID: p.TaskID, Command: "true"}
	if _, err = m.Submit(nil, cmd); err == nil {
		t.Fatal("transfer ID reused by command")
	}
	cmd.TaskID = "other"
	if _, err = m.Submit(nil, cmd); err == nil {
		t.Fatal("transfer didn't count towards limit")
	}
	j, err := m.Get(p.TaskID)
	if err != nil || j.Info().Kind != "transfer" || !j.Cancel() || ctx.Err() == nil {
		t.Fatal(err)
	}
	release()
	if _, err = m.Get(p.TaskID); err == nil {
		t.Fatal("retained completed transfer")
	}
	cmd.TaskID = p.TaskID
	j, err = m.Submit(nil, cmd)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, j)
	if _, _, err = m.BeginTransfer(p); err == nil {
		t.Fatal("completed command ID reused by transfer")
	}
}

func TestHistoryPagesAndColdStorage(t *testing.T) {
	dir := t.TempDir()
	m := openTestManager(t, dir)
	for _, id := range []string{"a", "b", "c"} {
		j, err := m.Submit(nil, protocol.ExecParams{TaskID: id, Local: true, Command: "echo test"})
		if err != nil {
			t.Fatal(err)
		}
		waitJob(t, j)
	}
	check := func(m *Manager) {
		t.Helper()
		first, err := m.List(protocol.ListTasks{All: true, Limit: 2})
		if err != nil || len(first) != 2 || first[0].TaskID != "c" || first[1].TaskID != "b" {
			t.Fatal(first, err)
		}
		second, err := m.List(protocol.ListTasks{All: true, Before: "b", Limit: 2})
		if err != nil || len(second) != 1 || second[0].TaskID != "a" {
			t.Fatal(second, err)
		}
		if _, err = m.List(protocol.ListTasks{All: true, Before: "missing"}); err == nil {
			t.Fatal("bad cursor accepted")
		}
	}
	check(m)
	m.mu.Lock()
	m.prune(time.Now().Add(40 * 24 * time.Hour))
	m.mu.Unlock()
	if len(m.jobs) != 0 || len(m.archived) != 3 {
		t.Fatal("archive did not evict metadata")
	}
	m.Close()
	m = openTestManager(t, dir)
	check(m)
	if _, err := m.Submit(nil, protocol.ExecParams{TaskID: "b", Local: true, Command: "true"}); err == nil {
		t.Fatal("reused archived ID")
	}
	if err := m.Delete("b", false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get("b"); err == nil {
		t.Fatal("still archived")
	}
}

func BenchmarkHistoryPage(b *testing.B) {
	for _, n := range []int{1000, 100000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			m := &Manager{jobs: map[string]*Job{}, active: map[string]*Job{}, limits: &limits{running: 32}}
			for i := range n {
				j := &Job{info: protocol.TaskInfo{TaskID: fmt.Sprint(i), CreatedAt: time.Unix(int64(i), 0)}}
				m.register(j)
				delete(m.active, j.info.TaskID)
			}
			for b.Loop() {
				if err := m.admit("new"); err != nil {
					b.Fatal(err)
				}
				if page, err := m.List(protocol.ListTasks{All: true, Limit: 20}); err != nil || len(page) != 20 {
					b.Fatal(err)
				}
			}
		})
	}
}
