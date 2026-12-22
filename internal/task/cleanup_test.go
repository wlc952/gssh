package task

import (
	"testing"
	"time"

	"gssh/internal/protocol"
	"gssh/internal/remote"
	"gssh/internal/session"
)

func TestRemotePruneScope(t *testing.T) {
	m := openTestManager(t, t.TempDir())
	m.sessions = session.NewManager()
	old := time.Now().Add(-8 * 24 * time.Hour)
	for _, status := range []string{protocol.Succeeded, protocol.Failed, protocol.Unknown, protocol.Running} {
		info := protocol.TaskInfo{TaskID: status, Session: "dev", Status: status, CreatedAt: old, FinishedAt: &old, Persist: true}
		if status == protocol.Running {
			info.FinishedAt = nil
		}
		j := &Job{info: info, remote: &remote.Ref{CapBytes: 1024}}
		m.register(j)
	}
	check := func(q protocol.PruneParams, auto bool, n int) []protocol.PruneItem {
		t.Helper()
		got, err := m.PruneRemote(q, auto)
		if err != nil || len(got) != n {
			t.Fatal(got, err)
		}
		return got
	}
	check(protocol.PruneParams{ExplicitAge: true, OlderThan: 9 * 24 * time.Hour}, false, 0)
	check(protocol.PruneParams{}, false, 2)
	q := protocol.PruneParams{TaskID: protocol.Failed}
	if got := check(q, false, 1); got[0].Status != "eligible" {
		t.Fatal(got)
	}
	m.jobs[protocol.Failed].remote.CapBytes = 0
	check(q, true, 0)
	q.Apply = true
	if got := check(q, false, 1); got[0].Status != "failed" || m.jobs[protocol.Failed].Info().RemoteCleaned {
		t.Fatal(got)
	}
}
