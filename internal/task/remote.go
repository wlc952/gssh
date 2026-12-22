package task

import (
	"context"
	"errors"

	"log"
	"os"
	"time"

	"gssh/internal/exec"
	"gssh/internal/protocol"
	"gssh/internal/remote"
	"gssh/internal/session"
)

// The local checkpoint deliberately excludes credentials and the command.
type checkpoint struct {
	protocol.TaskInfo
	Remote *remote.Ref `json:"remote_ref,omitempty"`
}

// Resume is called after normal SSH session restoration, before accepting
// clients. A crash may have left a task checkpoint but no session snapshot.
func (m *Manager) Resume(sessions *session.Manager, watch func(*session.SSHSession)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions = sessions
	for _, j := range m.jobs {
		if j.remote == nil || j.info.Status != protocol.Running {
			continue
		}
		r := j.remote
		name := j.info.Session
		if _, err := sessions.Get(name); err != nil {
			sessions.RegisterOfflineSession(name, r.User, r.Host, r.Port, r.KeyPath, time.Now(), r.Jump)
			if r.Auto {
				go func() { _, _ = sessions.Reconnect(name) }()
			}
		}
		if r.Auto {
			if target, err := sessions.Get(name); err == nil && r.Matches(target) {
				watch(target.(*session.SSHSession))
			}
		}
		j.changed = make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		j.cancel = cancel
		m.wg.Go(func() {
			defer cancel()
			m.track(ctx, j)
		})
	}
}

// If the daemon stopped between a segment write and the checkpoint rename,
// rebuild the cache from the remote files. Never append a duplicate prefix.
func (j *Job) reopen() error {
	recovered := j.info
	recovered.TotalBytes, recovered.FirstOffset = 0, 0
	err := j.output.recover(&recovered)
	if err != nil || recovered.TotalBytes != j.info.TotalBytes || recovered.FirstOffset != j.info.FirstOffset {
		if err := j.expire(); err != nil {
			return err
		}
		j.remote.Out, j.remote.Err = 0, 0
		j.info.TotalBytes, j.info.FirstOffset = 0, 0
		return j.save()
	}
	if recovered.TotalBytes%segmentBytes != 0 {
		j.output.file, err = os.OpenFile(j.output.path(recovered.TotalBytes/segmentBytes), os.O_APPEND|os.O_WRONLY, 0600)
	}
	return err
}

func (m *Manager) launch(ctx context.Context, j *Job, target session.Session, p protocol.ExecParams) {
	j.mu.Lock()
	ref := *j.remote
	j.mu.Unlock()
	res := ref.Launch(ctx, target, p)
	if res.Err != nil && res.NotStarted {
		m.finish(j, res)
		close(j.ready)
		m.audit(j)
		return
	}
	if res.Err == nil {
		j.started()
	} else {
		j.mu.Lock()
		j.info.SyncPending = true
		j.mu.Unlock()
	}
	close(j.ready)
	m.track(ctx, j)
}

func (m *Manager) audit(j *Job) {
	if m.onFinish != nil {
		m.onFinish(j.Info())
	}
}

func (m *Manager) track(ctx context.Context, j *Job) {
	defer func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		_ = j.output.close()
	}()
	delay := time.Duration(0)
	missing := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		j.mu.Lock()
		ref, name := *j.remote, j.info.Session
		j.mu.Unlock()
		target, err := m.sessions.Get(name)
		var snap remote.Snapshot
		if err == nil {
			snap, err = ref.Poll(ctx, target)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if errors.Is(err, remote.ErrMissing) {
				missing++
				if missing >= 3 {
					m.finish(j, exec.Outcome{Err: err, Uncertain: true})
					m.audit(j)
					return
				}
			}
			j.mu.Lock()
			j.info.SyncPending = true
			j.mu.Unlock()
			delay = 2 * time.Second
			continue
		}
		missing = 0
		j.accept(snap)
		if snap.More {
			delay = 0
			continue
		}
		var outcome exec.Outcome
		switch snap.State {
		case "running":
			delay = time.Second
			continue
		case "cancelled":
			outcome.Err = context.Canceled
		case "timed_out":
			outcome.Err = context.DeadlineExceeded
		case "exit":
			outcome.ExitCode = &snap.Code
		default:
			outcome.Err = errors.New("remote supervisor lost before exit status")
			outcome.Uncertain = true
		}
		m.finish(j, outcome)
		m.audit(j)
		return
	}
}

func (j *Job) accept(s remote.Snapshot) {
	j.mu.Lock()
	defer j.mu.Unlock()
	changed := len(s.Stdout)+len(s.Stderr) > 0 || j.info.ExecutionStarted == nil || j.info.SyncPending
	yes := true
	j.info.ExecutionStarted = &yes
	j.info.SyncPending = false
	if s.Truncated && !j.info.RemoteTruncated {
		changed = true
		j.info.RemoteTruncated = true
	}
	if s.IOError && j.info.LogError == "" {
		changed = true
		j.info.LogError = "remote output capture incomplete"
	}
	if !changed {
		return
	}
	for i, b := range [][]byte{s.Stdout, s.Stderr} {
		if len(b) > 0 && (j.info.LogError == "" || j.info.LogError == "remote output capture incomplete") {
			if err := j.output.append(&j.info, i == 1, b); err != nil {
				j.info.LogError = err.Error()
			}
		}
	}
	j.remote.Out += int64(len(s.Stdout))
	j.remote.Err += int64(len(s.Stderr))
	if err := j.save(); err != nil {
		log.Printf("persistent checkpoint: %v", err)
	}
	close(j.changed)
	j.changed = make(chan struct{})
}

func (j *Job) Ready() {
	if j.ready != nil {
		<-j.ready
	}
}
