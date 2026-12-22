// Package task owns command lifetimes. Only metadata and output are durable.
// There is deliberately no persisted command that could be replayed.
package task

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gssh/internal/exec"
	"gssh/internal/protocol"
	"gssh/internal/remote"
	"gssh/internal/session"
	sshclient "gssh/internal/ssh"
)

type Manager struct {
	sessions *session.Manager
	limits   *limits
	stop     chan struct{}
	mu       sync.Mutex
	dir      string
	jobs     map[string]*Job
	closed   bool
	wg       sync.WaitGroup
	onFinish func(protocol.TaskInfo)
}

type Job struct {
	remote    *remote.Ref
	ready     chan struct{}
	private   *privateLog
	mu        sync.Mutex
	info      protocol.TaskInfo
	output    outputLog
	cancel    context.CancelFunc
	done      chan struct{}
	changed   chan struct{}
	forgotten bool
}

func jobPath(dir, id string) string {
	// Case-sensitive even on case-insensitive filesystems.
	return filepath.Join(dir, hex.EncodeToString([]byte(id)))
}

func Open(dir string, onFinish func(protocol.TaskInfo)) (*Manager, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	limits, err := readLimits()
	if err != nil {
		return nil, err
	}
	m := &Manager{limits: limits, stop: make(chan struct{}), dir: dir, jobs: make(map[string]*Job), onFinish: onFinish}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		root := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(filepath.Join(root, "task.json"))
		if os.IsNotExist(err) {
			continue
		} // interrupted reservation, never reuse
		if err != nil {
			return nil, err
		}
		var info checkpoint
		if err := json.Unmarshal(data, &info); err != nil || !protocol.ValidID(info.TaskID) || jobPath(dir, info.TaskID) != root {
			log.Printf("skipping invalid task metadata %q", root)
			continue
		}
		j := &Job{info: info.TaskInfo, remote: info.Remote, output: outputLog{dir: root}, done: make(chan struct{})}
		j.output.limits = limits
		paths, err := logFiles(root)
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			st, err := os.Stat(path)
			if err != nil {
				return nil, err
			}
			j.output.size += st.Size()
		}
		limits.used.Add(j.output.size)
		if info.Remote != nil && !info.Remote.Valid() {
			return nil, fmt.Errorf("invalid remote task reference")
		}
		if info.Status == protocol.Running && info.Remote != nil {
			if err := j.reopen(); err != nil {
				return nil, err
			}
			j.info.SyncPending = true
		} else if info.Status == protocol.Running {
			if err := j.output.recover(&j.info); err != nil {
				j.info.LogError = err.Error()
			}
			j.finish(exec.Outcome{Uncertain: true, Err: errors.New("daemon restarted without a recorded exit status")})
		} else {
			close(j.done)
		}
		m.jobs[info.TaskID] = j
	}
	m.prune(time.Now())
	m.wg.Add(1)
	go m.maintain()
	return m, nil
}

// save replaces metadata atomically. Persist a reservation before dispatch,
// and persist a final outcome before waking waiters.
func (j *Job) save() error {
	snapshot := j.info
	if snapshot.NoLog {
		snapshot.FirstOffset = snapshot.TotalBytes
	}
	b, err := json.Marshal(checkpoint{snapshot, j.remote})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(j.output.dir, ".task-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(b); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), filepath.Join(j.output.dir, "task.json"))
}

func (m *Manager) Submit(target session.Session, p protocol.ExecParams) (*Job, error) {
	if !protocol.ValidID(p.TaskID) || p.Command == "" || p.Timeout < 0 || p.Timeout > protocol.MaxSeconds ||
		(p.NoLog && (p.Stream || p.Detach)) || p.Detach && p.Stream || (target == nil) != p.Local || p.Offset != nil {
		return nil, protocol.Errorf(protocol.InvalidParams, "invalid task, command, execution mode or timeout")
	}
	if err := p.OutputOptions.Validate(); err != nil {
		return nil, err
	}
	kind, name := "local", ""
	if target != nil {
		kind, name = target.GetType(), target.GetName()
	}
	if p.Persist && (kind != "ssh" || m.sessions == nil || !p.Detach || p.NoLog || len(p.Stdin) > 0) {
		return nil, protocol.Errorf(protocol.InvalidParams, "--persist requires SSH without stdin")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("daemon stopping")
	}
	if _, exists := m.jobs[p.TaskID]; exists {
		return nil, protocol.Errorf(protocol.DuplicateTask, "task %q already exists, inspect it before submitting again", p.TaskID)
	}
	active := 0
	for _, job := range m.jobs {
		select {
		case <-job.done:
		default:
			active++
		}
	}
	if active >= m.limits.running {
		return nil, protocol.Errorf(protocol.TaskBusy, "concurrent task limit reached (%d)", m.limits.running)
	}
	if m.limits.used.Load() > m.limits.budget*3/4 {
		m.prune(time.Now())
	}
	dir := jobPath(m.dir, p.TaskID)
	if err := os.Mkdir(dir, 0700); err != nil {
		if os.IsExist(err) {
			return nil, protocol.Errorf(protocol.DuplicateTask, "task %q already exists, inspect it before submitting again", p.TaskID)
		}
		return nil, err
	}
	j := &Job{
		info:   protocol.TaskInfo{NoLog: p.NoLog, TaskID: p.TaskID, Session: name, Kind: kind, Status: protocol.Running, CreatedAt: time.Now().UTC()},
		output: outputLog{dir: dir, limits: m.limits}, done: make(chan struct{}), changed: make(chan struct{}),
	}
	if p.Persist {
		j.info.Persist = true
		j.remote = remote.New(target.(*session.SSHSession))
		j.ready = make(chan struct{})
	}
	if p.NoLog {
		n := p.MaxOutput
		if n == 0 {
			n = protocol.DefaultOutput
		}
		j.private = &privateLog{data: make([]byte, n), stderr: make([]bool, n)}
	}
	if err := j.save(); err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	ctx := context.Background()
	if p.Timeout > 0 && !p.Persist {
		ctx, j.cancel = context.WithTimeout(ctx, time.Duration(p.Timeout)*time.Second)
	} else {
		ctx, j.cancel = context.WithCancel(ctx)
	}
	m.jobs[p.TaskID] = j
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer j.cancel()
		if p.Persist {
			m.launch(ctx, j, target, p)
			return
		}
		outcome := exec.Run(ctx, target, p, j.started, j.writer(false), j.writer(true))
		j.finish(outcome)
		m.audit(j)
	}()
	return j, nil
}

func (m *Manager) Get(id string) (*Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[id]; ok {
		return j, nil
	}
	return nil, protocol.Errorf(protocol.TaskNotFound, "task %q not found", id)
}

func (m *Manager) List(all bool) []protocol.TaskInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	jobs := make([]protocol.TaskInfo, 0)
	for _, j := range m.jobs {
		info := j.Info()
		if all || info.Status == protocol.Running {
			jobs = append(jobs, info)
		}
	}
	return jobs
}

func (m *Manager) Forget(id string) error { return m.Delete(id, false) }

func (m *Manager) Delete(id string, localOnly bool) error {
	j, err := m.Get(id)
	if err != nil {
		return err
	}
	info := j.Info()
	if info.Status == protocol.Running {
		return protocol.Errorf(protocol.TaskBusy, "cannot forget a running task")
	}
	if !localOnly && info.Persist && !info.SafeToRetry {
		// No registry or job lock is held during the remote round trip.
		target, err := m.sessions.Get(info.Session)
		if err != nil {
			r := j.remote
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
		if err := j.remote.Cleanup(context.Background(), target); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.jobs[id] != j {
		return protocol.Errorf(protocol.TaskNotFound, "task was already forgotten")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := os.RemoveAll(j.output.dir); err != nil {
		return err
	}
	j.output.release(j.output.size)
	j.forgotten = true
	delete(m.jobs, id)
	return nil
}

func (m *Manager) Close() {
	m.mu.Lock()
	if !m.closed {
		close(m.stop)
	}
	m.closed = true
	for _, j := range m.jobs {
		if j.cancel != nil {
			j.cancel()
		}
	}
	m.mu.Unlock()
	m.wg.Wait()
}

func (j *Job) Info() protocol.TaskInfo {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.info
}

func (j *Job) Cancel() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.info.Status != protocol.Running {
		return false
	}
	if j.remote != nil {
		j.remote.Cancel = true
		if err := j.save(); err != nil {
			log.Printf("cancel checkpoint: %v", err)
		}
	} else {
		j.cancel()
	}
	return true
}

func (j *Job) Done() <-chan struct{} { return j.done }

// Page snapshots the cursor and notification channel under one lock so a
// follower cannot miss a write between checking the end and going to sleep.
func (j *Job) Page(opts protocol.OutputOptions) (protocol.Page, <-chan struct{}, error) {
	if opts.Offset == nil && (opts.Grep != "" || opts.StreamName != "" || opts.Since != 0) {
		searches <- struct{}{}
		defer func() { <-searches }()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.forgotten {
		return protocol.Page{}, nil, protocol.Errorf(protocol.TaskNotFound, "task was forgotten")
	}
	if j.info.NoLog {
		return protocol.Page{}, nil, protocol.Errorf(protocol.LogExpired, "output was not retained (--no-log)")
	}
	p, err := j.output.page(j.info, opts)
	return p, j.changed, err
}

func (j *Job) started() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.info.Status != protocol.Running {
		return
	}
	yes := true
	j.info.ExecutionStarted = &yes
	if err := j.save(); err != nil {
		log.Printf("save task start: %v", err)
	}
}

func (j *Job) finish(r exec.Outcome) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.output.close(); err != nil {
		j.info.LogError = err.Error()
	}
	now := time.Now().UTC()
	j.info.FinishedAt = &now
	j.info.SyncPending = false
	j.info.DurationMS = max(0, now.Sub(j.info.CreatedAt).Milliseconds())
	j.info.ExitCode = r.ExitCode
	if r.NotStarted {
		no := false
		j.info.ExecutionStarted = &no
		j.info.SafeToRetry = true
	}
	switch {
	case r.Uncertain:
		j.info.Status = protocol.Unknown
	case errors.Is(r.Err, context.DeadlineExceeded):
		j.info.Status = protocol.TimedOut
	case errors.Is(r.Err, context.Canceled):
		j.info.Status = protocol.Cancelled
	case r.ExitCode != nil && *r.ExitCode == 0:
		j.info.Status = protocol.Succeeded
	default:
		j.info.Status = protocol.Failed
	}
	if r.Err != nil {
		e := protocol.NewErrorPayload(r.Err, j.info.Session, j.info.TaskID)
		e.Code = protocol.TaskFailed
		if r.Uncertain {
			e.Code = protocol.Uncertain
		}
		e.Retryable = e.Retryable && j.info.SafeToRetry
		j.info.Error = &e
	}
	if err := j.save(); err != nil {
		j.info.LogError = fmt.Sprintf("cannot persist final status: %v", err)
		log.Print(j.info.LogError)
	}
	close(j.done)
	if j.changed != nil {
		close(j.changed)
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

func (j *Job) writer(stderr bool) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		j.mu.Lock()
		defer j.mu.Unlock()
		// Drain both pipes even if disk I/O fails. Never infer command failure
		// from a full log volume or let SSH block waiting on a closed reader.
		if j.info.Status == protocol.Running && j.info.LogError == "" && len(p) > 0 {
			if j.info.NoLog {
				if j.private != nil {
					j.private.append(&j.info, stderr, p)
				}
			} else if err := j.output.append(&j.info, stderr, p); err != nil {
				j.info.LogError = err.Error()
			}
			close(j.changed)
			j.changed = make(chan struct{})
		}
		return len(p), nil
	})
}
