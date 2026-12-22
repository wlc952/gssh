package task

import (
	"context"
	"fmt"
	"log"
	"time"

	"gssh/internal/protocol"
	"gssh/internal/session"
	sshclient "gssh/internal/ssh"
)

// Serialize cleanup per UUID without holding the task registry during SSH I/O.
// Automatic expiry never initiates a connection or touches legacy jobs.
func (m *Manager) cleanRemote(j *Job, automatic bool) error {
	j.cleanup.Lock()
	defer j.cleanup.Unlock()
	j.mu.Lock()
	if j.info.RemoteCleaned || j.forgotten || j.remote == nil || j.info.SafeToRetry {
		j.mu.Unlock()
		return nil
	}
	info, r := j.info, *j.remote
	j.mu.Unlock()
	if info.Status == protocol.Running || info.FinishedAt == nil {
		return protocol.Errorf(protocol.TaskBusy, "remote task is running")
	}
	target, err := m.sessions.Get(info.Session)
	if automatic && (err != nil || !r.Matches(target) || target.GetStatus() != session.StatusConnected) {
		return fmt.Errorf("session unavailable")
	}
	if err != nil {
		if !r.Auto {
			return fmt.Errorf("reconnect session %q before cleanup", info.Session)
		}
		client, err := sshclient.Connect(r.User, r.Host, r.Port, sshclient.AuthConfig{KeyPath: r.KeyPath, ProxyJump: r.Jump})
		if err != nil {
			return err
		}
		defer client.Close()
		target = &session.SSHSession{Host: r.Host, User: r.User, Port: r.Port, ProxyJump: r.Jump, Client: client, Status: session.StatusConnected}
	}
	if err := r.Cleanup(context.Background(), target); err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.forgotten {
		return nil
	}
	j.info.RemoteCleaned = true
	if err := j.save(); err != nil {
		j.info.RemoteCleaned = false
		return err
	}
	return nil
}

// Select only terminal records tracked by this daemon. The remote host is
// never enumerated. An explicit ID scopes both the preview and the apply.
func (m *Manager) PruneRemote(q protocol.PruneParams, automatic bool) ([]protocol.PruneItem, error) {
	if q.OlderThan < 0 {
		return nil, protocol.Errorf(protocol.InvalidParams, "negative cleanup age")
	}
	age := m.limits.remoteAge
	if q.ExplicitAge {
		age = q.OlderThan
	}
	cutoff := time.Now().Add(-age)
	m.mu.Lock()
	if m.sessions == nil || m.closed {
		m.mu.Unlock()
		return nil, protocol.Errorf(protocol.TaskBusy, "task service unavailable")
	}
	var candidates []*Job
	for _, k := range m.order {
		j := m.jobs[k.id]
		if j == nil || j.remote == nil || q.TaskID != "" && k.id != q.TaskID {
			continue
		}
		info := j.Info()
		if info.FinishedAt == nil || info.FinishedAt.After(cutoff) || info.RemoteCleaned || info.SafeToRetry || info.Status == protocol.Unknown || info.Status == protocol.Running {
			continue
		}
		if automatic && (j.remote.CapBytes == 0 || info.LogError != "") {
			continue
		}
		candidates = append(candidates, j)
	}
	m.mu.Unlock()
	items := make([]protocol.PruneItem, 0, len(candidates))
	for _, j := range candidates {
		select {
		case <-m.stop:
			return items, nil
		default:
		}
		info := j.Info()
		item := protocol.PruneItem{TaskID: info.TaskID, Session: info.Session, Status: "eligible"}
		if q.Apply {
			item.Status = "cleaned"
			if err := m.cleanRemote(j, automatic); err != nil {
				item.Status = "failed"
				item.Error = err.Error()
			} else if automatic {
				log.Printf("expired remote output for %s", info.TaskID)
			}
		}
		items = append(items, item)
	}
	return items, nil
}
