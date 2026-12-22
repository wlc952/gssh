package server

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gssh/internal/audit"
	"gssh/internal/protocol"
	"gssh/internal/session"
	"gssh/internal/socketpath"
	sshclient "gssh/internal/ssh"
	"gssh/internal/task"

	"gssh/pkg/imsg"
)

func TestStopIsIdempotent(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	srv := NewServer(filepath.Join(t.TempDir(), "gssh.sock"))

	srv.sessions.RegisterOfflineSession("dev", "fixture", "example.org", 22, "", time.Now())
	if err := srv.Stop(); err != nil {
		t.Fatalf("first Stop failed: %v", err)
	}

	if err := srv.Stop(); err != nil {
		t.Fatalf("second Stop failed: %v", err)
	}
}

func TestSCPTaskTimeoutCancelsTransfer(t *testing.T) {
	srv, releaseDial, connectDone := newServerWithConnectingSession(t)
	defer func() {
		close(releaseDial)
		<-connectDone
		srv.audit.Close()
	}()

	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	params := protocol.SCPParams{
		TaskID:  "timeout-transfer",
		Name:    "prod",
		Source:  "/remote/file",
		Dest:    "local-file",
		Timeout: 1,
	}
	payload, err := protocol.EncodePayload(params)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		srv.handleSCPRequest(serverConn, imsg.NewImsg(protocol.MsgSCP, payload), params.Name, params.TaskID)
		serverConn.Close()
		close(done)
	}()

	response, err := imsg.ReadMessage(clientConn)
	if err != nil {
		t.Fatalf("read timeout response: %v", err)
	}
	if response.Type != protocol.MsgError {
		t.Fatalf("response type = %d, want MsgError", response.Type)
	}
	var rpcErr protocol.ErrorPayload
	if err := json.Unmarshal(response.Payload, &rpcErr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rpcErr.Message, "timed out") {
		t.Fatalf("error message = %q, want timeout", rpcErr.Message)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed-out transfer handler did not finish")
	}
	if _, err := srv.jobs.Get(params.TaskID); err == nil {
		t.Fatal("timed-out transfer remained registered")
	}
}

func TestCancelSCPTaskStopsTransfer(t *testing.T) {
	srv, releaseDial, connectDone := newServerWithConnectingSession(t)
	defer func() {
		close(releaseDial)
		<-connectDone
		srv.audit.Close()
	}()

	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	params := protocol.SCPParams{TaskID: "cancel-transfer", Name: "prod", Source: "/remote/file", Dest: "local-file"}
	payload, err := protocol.EncodePayload(params)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		srv.handleSCPRequest(serverConn, imsg.NewImsg(protocol.MsgSCP, payload), params.Name, params.TaskID)
		serverConn.Close()
		close(done)
	}()
	waitForRegisteredTask(t, srv, params.TaskID)

	cancelPayload, err := protocol.EncodePayload(protocol.CancelParams{TaskID: params.TaskID})
	if err != nil {
		t.Fatal(err)
	}
	response, err := srv.dispatch(imsg.NewImsg(protocol.MsgCancel, cancelPayload))
	if err != nil {
		t.Fatalf("cancel task failed: %v", err)
	}
	if response.Type != protocol.MsgResult {
		t.Fatalf("cancel response type = %d, want MsgResult", response.Type)
	}
	if err := clientConn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	reply, err := imsg.ReadMessage(clientConn)
	if err != nil || reply.Type != protocol.MsgError || !strings.Contains(string(reply.Payload), "transfer cancelled") {
		t.Fatal(reply, err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("canceled transfer handler did not finish")
	}
	if _, err := srv.jobs.Get(params.TaskID); err == nil {
		t.Fatal("canceled transfer remained registered")
	}
}

func TestSCPClientDisconnectCancelsTransfer(t *testing.T) {
	srv, releaseDial, connectDone := newServerWithConnectingSession(t)
	defer func() {
		close(releaseDial)
		<-connectDone
		srv.audit.Close()
	}()

	serverConn, clientConn := net.Pipe()
	params := protocol.SCPParams{TaskID: "disconnect-transfer", Name: "prod", Source: "/remote/file", Dest: "local-file"}
	payload, err := protocol.EncodePayload(params)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		srv.handleSCPRequest(serverConn, imsg.NewImsg(protocol.MsgSCP, payload), params.Name, params.TaskID)
		serverConn.Close()
		close(done)
	}()
	waitForRegisteredTask(t, srv, params.TaskID)
	clientConn.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("disconnected transfer handler did not finish")
	}
	if _, err := srv.jobs.Get(params.TaskID); err == nil {
		t.Fatal("disconnected transfer remained registered")
	}
}

func newServerWithConnectingSession(t *testing.T) (*Server, chan struct{}, <-chan error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	srv := NewServer(filepath.Join(t.TempDir(), "gssh.sock"))
	manager := session.NewManager()
	releaseDial := make(chan struct{})
	dialStarted := make(chan struct{})
	manager.SetConnectFuncWithTimeout(func(string, string, int, sshclient.AuthConfig, time.Duration) (*sshclient.Client, error) {
		close(dialStarted)
		<-releaseDial
		return nil, fmt.Errorf("test dial released")
	})
	jobs, err := task.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobs.Close)
	srv.jobs = jobs
	srv.sessions = manager

	connectDone := make(chan error, 1)
	go func() {
		_, err := manager.ConnectSSHWithTimeout("prod", "user", "host", 22, "", "", 0)
		connectDone <- err
	}()
	select {
	case <-dialStarted:
	case <-time.After(time.Second):
		t.Fatal("SSH connect did not start")
	}
	return srv, releaseDial, connectDone
}

func waitForRegisteredTask(t *testing.T, srv *Server, taskID string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := srv.jobs.Get(taskID); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("task %q was not registered", taskID)
}

func TestLogExecAuditRecordsExitCode(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	srv := NewServer(filepath.Join(t.TempDir(), "gssh.sock"))
	defer srv.audit.Close()

	code := 7
	srv.logExecAudit(protocol.TaskInfo{Session: "local", TaskID: "job-7", ExitCode: &code})

	entry := readLastAuditEntry(t, socketpath.StateDir(srv.socketPath))
	if entry.Action != "exec" || entry.Result != "exit_7" || entry.TaskID != "job-7" || entry.Command != "" {
		t.Fatalf("unexpected audit entry: %+v", entry)
	}
}

func TestLogTransferAuditRecordsBusinessFailure(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	srv := NewServer(filepath.Join(t.TempDir(), "gssh.sock"))
	defer srv.audit.Close()

	srv.logTransferAudit("prod", "scp", "a -> b", nil, &protocol.TransferResult{
		Success: false,
		Message: "partial failure",
	})

	entry := readLastAuditEntry(t, socketpath.StateDir(srv.socketPath))
	if entry.Action != "scp" || entry.Result != "error" || entry.Detail != "partial failure" {
		t.Fatalf("unexpected audit entry: %+v", entry)
	}
}

func readLastAuditEntry(t *testing.T, homeDir string) audit.Entry {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(homeDir, "audit.log"))
	if err != nil {
		t.Fatalf("read audit log failed: %v", err)
	}

	var entry audit.Entry
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatalf("unmarshal audit entry failed: %v", err)
	}

	return entry
}

func TestStaleCommandAndTransferCannotReachReusedName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := NewServer(filepath.Join(t.TempDir(), "test.sock"))
	defer srv.audit.Close()
	srv.sessions.RegisterOfflineSession("dev", "u", "old", 22, "", time.Now())
	old, _ := srv.sessions.Get("dev")
	if err := srv.sessions.Remove(old); err != nil {
		t.Fatal(err)
	}
	srv.sessions.RegisterOfflineSession("dev", "u", "new", 22, "", time.Now())
	if _, err := srv.submit(protocol.ExecParams{Name: "dev", SessionID: old.ID, Command: "true"}); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatal(err)
	}
	if _, err := srv.transferSCP(protocol.SCPParams{Name: "dev", SessionID: old.ID}, t.Context()); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatal(err)
	}
}
