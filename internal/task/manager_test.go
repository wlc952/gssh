package task

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gssh/internal/protocol"
	"gssh/internal/remote"
	"gssh/internal/session"
)

func openTestManager(t *testing.T, dir string) *Manager {
	t.Helper()
	m, err := Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func waitJob(t *testing.T, j *Job) protocol.TaskInfo {
	t.Helper()
	select {
	case <-j.Done():
		return j.Info()
	case <-time.After(5 * time.Second):
		t.Fatal("task did not finish")
	}
	return protocol.TaskInfo{}
}

func TestLifecycle(t *testing.T) {
	dir := t.TempDir()
	m := openTestManager(t, dir)
	p := protocol.ExecParams{TaskID: "build", Local: true, Detach: true, Command: "echo zero; echo one; echo two; echo warning >&2; exit 7 # private-command", Stdin: []byte("private-input")}
	j, err := m.Submit(nil, p)
	if err != nil {
		t.Fatal(err)
	}
	info := waitJob(t, j)
	if info.ExitCode == nil || *info.ExitCode != 7 || info.SafeToRetry || info.Status != protocol.Failed || info.ExecutionStarted == nil || !*info.ExecutionStarted {
		t.Fatalf("unexpected result: %+v", info)
	}
	active, _ := m.List(protocol.ListTasks{})
	history, _ := m.List(protocol.ListTasks{All: true})
	if len(active) != 0 || len(history) != 1 {
		t.Fatal("active/history filtering failed")
	}
	if _, err = m.Submit(nil, p); err == nil {
		t.Fatal("reused completed id")
	}
	m.Close()
	root := jobPath(dir, "build")
	data, err := os.ReadFile(filepath.Join(root, "task.json"))
	if err != nil || bytes.Contains(data, []byte("private-")) {
		t.Fatalf("unexpected metadata %s: %v", data, err)
	}
	for _, path := range []string{root, filepath.Join(root, "task.json"), j.output.path(0)} {
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm()&0077 != 0 {
			t.Fatalf("permissions: %s %v", path, err)
		}
	}
	m = openTestManager(t, dir)
	if _, err = m.Submit(nil, p); err == nil {
		t.Fatal("reused id after restart")
	}
	j, err = m.Get(p.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	page, _, err := j.Page(protocol.OutputOptions{Tail: 2})
	if err != nil || string(page.Stdout) != "one\ntwo\n" || string(page.Stderr) != "warning\n" || !page.OutputTruncated || *page.ExitCode != 7 {
		t.Fatalf("bad tail: %+v %v", page, err)
	}
	if err = m.Delete("build", false); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("log directory still exists")
	}
	if _, err = m.Get("build"); err == nil {
		t.Fatal("forgotten id exists")
	}
	if _, _, err = j.Page(protocol.OutputOptions{}); err == nil {
		t.Fatal("stale reader still active")
	}
}

func TestSimultaneousSubmissions(t *testing.T) {
	m := openTestManager(t, t.TempDir())
	p := protocol.ExecParams{TaskID: "unique", Local: true, Command: "sleep 30"}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if _, err := m.Submit(nil, p); err == nil {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d duplicate executions", wins.Load())
	}
	j, err := m.Get(p.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Delete(p.TaskID, false); err == nil {
		t.Fatal("deleted running command")
	}
	if !j.Cancel() {
		t.Fatal("cancel failed")
	}
	if info := waitJob(t, j); info.Status != protocol.Cancelled {
		t.Fatalf("cancel: %+v", info)
	}
}

func TestDeadlineAndPreStartFailure(t *testing.T) {
	m := openTestManager(t, t.TempDir())
	j, err := m.Submit(nil, protocol.ExecParams{TaskID: "timeout", Local: true, Command: "echo partial; sleep 30", Timeout: 1})
	if err != nil {
		t.Fatal(err)
	}
	info := waitJob(t, j)
	if info.Status != protocol.TimedOut || info.SafeToRetry || info.ExitCode != nil || info.Error == nil || info.Error.Retryable {
		t.Fatalf("timeout: %+v", info)
	}
	page, _, err := j.Page(protocol.OutputOptions{})
	if err != nil || string(page.Stdout) != "partial\n" {
		t.Fatalf("lost partial output: %+v %v", page, err)
	}
	j, err = m.Submit(nil, protocol.ExecParams{TaskID: "missing", Local: true, Command: "echo not-run", Cwd: filepath.Join(t.TempDir(), "missing")})
	if err != nil {
		t.Fatal(err)
	}
	info = waitJob(t, j)
	if info.Status != protocol.Failed || !info.SafeToRetry || info.ExecutionStarted == nil || *info.ExecutionStarted {
		t.Fatalf("before start: %+v", info)
	}
}

func TestRecoverInterruptedCommand(t *testing.T) {
	dir := t.TempDir()
	root := jobPath(dir, "lost")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	started := true
	j := Job{output: outputLog{dir: root}, info: protocol.TaskInfo{TaskID: "lost", Status: protocol.Running, ExecutionStarted: &started}}
	if err := j.save(); err != nil {
		t.Fatal(err)
	}
	if err := j.output.append(&j.info, false, []byte("partial")); err != nil {
		t.Fatal(err)
	}
	j.output.close()
	for range 2 {
		m := openTestManager(t, dir)
		job, err := m.Get("lost")
		if err != nil {
			t.Fatal(err)
		}
		info := waitJob(t, job)
		page, _, err := job.Page(protocol.OutputOptions{})
		if err != nil || info.Status != protocol.Unknown || info.SafeToRetry || info.ExitCode != nil || info.Error.Code != protocol.Uncertain || string(page.Stdout) != "partial" {
			t.Fatalf("recovery: %+v %v", page, err)
		}
		m.Close()
	}
}

func TestLogPaginationAndRetention(t *testing.T) {
	l := outputLog{dir: t.TempDir()}
	var info protocol.TaskInfo
	a := bytes.Repeat([]byte{'a'}, segmentBytes-2)
	for i, b := range [][]byte{a, []byte("WARN"), []byte("end")} {
		if err := l.append(&info, i == 1, b); err != nil {
			t.Fatal(err)
		}
	}
	offset := int64(segmentBytes - 3)
	page, err := l.page(info, protocol.OutputOptions{Offset: &offset, MaxOutput: 6})
	if err != nil || string(page.Stdout) != "ae" || string(page.Stderr) != "WARN" || page.NextOffset != offset+6 {
		t.Fatalf("cross-segment cursor: %+v %v", page, err)
	}
	page, err = l.page(info, protocol.OutputOptions{Offset: &page.NextOffset})
	if err != nil || string(page.Stdout) != "nd" || page.NextOffset != info.TotalBytes {
		t.Fatalf("last page: %+v %v", page, err)
	}
	for range maxSegments {
		if err := l.append(&info, false, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.close(); err != nil {
		t.Fatal(err)
	}
	if info.FirstOffset != segmentBytes {
		t.Fatalf("first offset=%d", info.FirstOffset)
	}
	_, err = l.page(info, protocol.OutputOptions{Offset: new(int64)})
	var e protocol.TaskError
	if !errors.As(err, &e) || e.Code != protocol.LogExpired {
		t.Fatalf("missing expiration: %v", err)
	}
	page, err = l.page(info, protocol.OutputOptions{})
	if err != nil || len(page.Stdout) != protocol.DefaultOutput || !page.OutputTruncated {
		t.Fatalf("bad default page: %v", err)
	}
	if entries, err := os.ReadDir(l.dir); err != nil || len(entries) != maxSegments {
		t.Fatalf("unexpected file count: %d, %v", len(entries), err)
	}
}

func TestInvalidIDsAndOptions(t *testing.T) {
	m := openTestManager(t, t.TempDir())
	for _, id := range []string{"", "..", "../other", "a/b", "a:b", strings.Repeat("a", 97)} {
		if _, err := m.Submit(nil, protocol.ExecParams{Local: true, TaskID: id, Command: "true"}); err == nil {
			t.Fatalf("accepted id %q", id)
		}
	}
	for _, o := range []protocol.OutputOptions{{Tail: -1}, {MaxOutput: protocol.MaxOutput + 1}, {Offset: new(int64), Tail: 1}} {
		if err := o.Validate(); err == nil {
			t.Fatalf("accepted output options %+v", o)
		}
	}
}

func TestBoundedLargeResult(t *testing.T) {
	m := openTestManager(t, t.TempDir())
	j, err := m.Submit(nil, protocol.ExecParams{TaskID: "large", Local: true, Command: "head -c 5000000 /dev/zero; printf last"})
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, j)
	p, _, err := j.Page(protocol.OutputOptions{MaxOutput: 16})
	b, _ := json.Marshal(p)
	if err != nil || p.TotalBytes != 5000004 || !p.OutputTruncated || len(p.Stdout) != 16 || !bytes.HasSuffix(p.Stdout, []byte("last")) || len(b) > 1024 {
		t.Fatalf("large output: %s %v", b, err)
	}
}

func TestResourceLimits(t *testing.T) {
	t.Setenv("GSSH_MAX_TASKS", "1")
	t.Setenv("GSSH_LOG_MIB", "1")
	m := openTestManager(t, t.TempDir())
	p := protocol.ExecParams{TaskID: "first", Local: true, Command: "sleep 30"}
	j, err := m.Submit(nil, p)
	if err != nil {
		t.Fatal(err)
	}
	p.TaskID = "second"
	if _, err = m.Submit(nil, p); err == nil {
		t.Fatal("concurrency limit ignored")
	}
	j.Cancel()
	waitJob(t, j)
	p.Command = "head -c 2000000 /dev/zero"
	j, err = m.Submit(nil, p)
	if err != nil {
		t.Fatal(err)
	}
	if info := waitJob(t, j); info.LogError == "" || m.limits.used.Load() > 1<<20 {
		t.Fatal(info)
	}
	m.mu.Lock()
	m.prune(time.Now().Add(8 * 24 * time.Hour))
	m.mu.Unlock()
	if m.limits.used.Load() != 0 || j.Info().FirstOffset != j.Info().TotalBytes {
		t.Fatal(j.Info())
	}
	if _, err = m.Submit(nil, p); err == nil {
		t.Fatal("expired logs released ID")
	}
}

func TestRemoteCheckpointResume(t *testing.T) {
	dir := t.TempDir()
	root := jobPath(dir, "persist")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	j := &Job{info: protocol.TaskInfo{Status: protocol.Running, Persist: true, TaskID: "persist"}, remote: remote.New(&session.SSHSession{Host: "fixture", User: "tester", Port: 22}), changed: make(chan struct{}), output: outputLog{dir: root}}
	j.accept(remote.Snapshot{Stdout: []byte("abc"), Stderr: []byte("def")})
	j.output.close()
	m := openTestManager(t, dir)
	j, err := m.Get("persist")
	if err != nil || j.remote.Out != 3 || j.remote.Err != 3 || !j.Info().SyncPending {
		t.Fatal(err)
	}
	j.changed = make(chan struct{})
	j.accept(remote.Snapshot{Stdout: []byte("xyz")})
	page, _, err := j.Page(protocol.OutputOptions{})
	if err != nil || string(page.Stdout) != "abcxyz" || string(page.Stderr) != "def" {
		t.Fatal(page, err)
	}
	j.output.close()
	if _, err := m.Submit(nil, protocol.ExecParams{Local: true, Persist: true, Detach: true, TaskID: "bad", Command: "true"}); err == nil {
		t.Fatal("accepted local persistence")
	}
}
