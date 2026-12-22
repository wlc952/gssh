package server

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"time"

	"gssh/internal/audit"
	"gssh/internal/protocol"
	"gssh/internal/session"
	"gssh/internal/socketpath"
	"gssh/internal/task"
	"gssh/pkg/imsg"
)

// A different socket must never recover another live daemon's jobs.
func taskDir(socket string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	name := "tasks"
	if socket != socketpath.Default() {
		abs, err := filepath.Abs(socket)
		if err != nil {
			return "", err
		}
		name = fmt.Sprintf("tasks-%x", sha256.Sum256([]byte(abs)))
	}
	return filepath.Join(home, ".gssh", name), nil
}

func (s *Server) logExecAudit(info protocol.TaskInfo) {
	result := info.Status
	if info.ExitCode != nil && *info.ExitCode != 0 {
		result = fmt.Sprintf("exit_%d", *info.ExitCode)
	}
	s.audit.Log(audit.Entry{Session: info.Session, TaskID: info.TaskID, Action: "exec", Result: result})
}

func result(v any) (*imsg.Imsg, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return imsg.NewImsg(protocol.MsgResult, b), nil
}

func (s *Server) listTasks(data []byte) (*imsg.Imsg, error) {
	var p protocol.ListTasks
	if len(data) > 0 {
		if err := json.Unmarshal(data, &p); err != nil {
			return nil, err
		}
	}
	if p.Limit < 0 {
		return nil, protocol.Errorf(protocol.InvalidParams, "negative task limit")
	}
	jobs := s.jobs.List(p.All)
	s.taskMu.Lock()
	for _, handle := range s.activeTask {
		jobs = append(jobs, handle.info)
	}
	s.taskMu.Unlock()
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].CreatedAt.Equal(jobs[j].CreatedAt) {
			return jobs[i].TaskID < jobs[j].TaskID
		}
		return jobs[i].CreatedAt.After(jobs[j].CreatedAt)
	})
	if p.Limit > 0 && len(jobs) > p.Limit {
		jobs = jobs[:p.Limit]
	}
	return result(jobs)
}

func (s *Server) submit(p protocol.ExecParams) (*task.Job, error) {
	var target session.Session
	var err error
	if !p.Local {
		target, err = s.sessions.Get(p.Name)
		if err != nil {
			return nil, err
		}
	}
	// Reserve command and transfer IDs in the same namespace. Pin the
	// resolved session before launching so a later 'use' cannot retarget it.
	s.taskMu.Lock()
	defer s.taskMu.Unlock()
	if _, busy := s.activeTask[p.TaskID]; busy {
		return nil, protocol.Errorf(protocol.DuplicateTask, "task ID in use by transfer")
	}
	return s.jobs.Submit(target, p)
}

// Command requests own the connection until the final reply. A detached
// submission is independent of it. Losing a waiter or log reader never kills
// the underlying command.
func (s *Server) command(conn net.Conn, msg *imsg.Imsg) (*imsg.Imsg, error) {
	var q protocol.TaskQuery
	var j *task.Job
	var err error
	private := false
	wait := msg.Type == protocol.MsgWait
	if msg.Type == protocol.MsgSubmit {
		var p protocol.ExecParams
		if err = json.Unmarshal(msg.Payload, &p); err != nil {
			return nil, err
		}
		j, err = s.submit(p)
		if err != nil {
			return nil, err
		}
		if p.Detach {
			j.Ready()
			return result(j.Info())
		}
		defer j.Cancel()
		if p.NoLog {
			private = true
			defer j.DropPrivate()
		}
		q.OutputOptions = p.OutputOptions
		q.Follow = p.Stream
		if p.Stream {
			q.Offset = new(int64)
		}
		wait = !p.Stream
	} else {
		if err = json.Unmarshal(msg.Payload, &q); err != nil {
			return nil, err
		}
		if q.Timeout < 0 || q.Timeout > protocol.MaxSeconds {
			return nil, protocol.Errorf(protocol.InvalidParams, "invalid wait timeout")
		}
		if err = q.OutputOptions.Validate(); err != nil {
			return nil, err
		}
		j, err = s.jobs.Get(q.TaskID)
		if err != nil {
			return nil, err
		}
	}
	gone := make(chan struct{})
	if wait || q.Follow {
		go func() { var b [1]byte; _, _ = conn.Read(b[:]); close(gone) }()
	}
	if wait {
		var deadline <-chan time.Time
		if q.Timeout > 0 {
			timer := time.NewTimer(time.Duration(q.Timeout) * time.Second)
			defer timer.Stop()
			deadline = timer.C
		}
		select {
		case <-j.Done():
		case <-deadline:
			return nil, protocol.Errorf(protocol.WaitTimeout, "wait timed out, task was not cancelled")
		case <-gone:
			return nil, net.ErrClosed
		}
	}
	if private {
		return result(j.TakePrivate(q.OutputOptions))
	}
	for {
		page, changed, err := j.Page(q.OutputOptions)
		if err != nil {
			return nil, err
		}
		if !q.Follow || (page.Status != protocol.Running && page.NextOffset == page.TotalBytes) {
			return result(page)
		}
		if len(page.Stdout)+len(page.Stderr) > 0 {
			b, err := json.Marshal(page)
			if err != nil {
				return nil, err
			}
			if err := imsg.WriteMessage(conn, imsg.NewImsg(protocol.MsgPage, b)); err != nil {
				return nil, err
			}
		}
		offset := page.NextOffset
		q.Offset = &offset
		q.Tail = 0
		if offset < page.TotalBytes {
			continue
		}
		select {
		case <-changed:
		case <-gone:
			return nil, net.ErrClosed
		}
	}
}
