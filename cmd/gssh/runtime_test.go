//go:build unix

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
	"gssh/internal/protocol"
	"gssh/internal/server"
	"gssh/pkg/imsg"
)

func testDaemon(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("XDG_RUNTIME_DIR", "")
	oldPath, oldStart := socketPath, allowAutoStart
	dir, err := os.MkdirTemp("/tmp", "gssh-test-")
	if err != nil {
		t.Fatal(err)
	}
	socketPath = filepath.Join(dir, "daemon.sock")
	allowAutoStart = false
	srv := server.NewServer(socketPath)
	done := make(chan error, 1)
	go func() { done <- srv.Start() }()
	t.Cleanup(func() {
		srv.Stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
		os.RemoveAll(dir)
		socketPath, allowAutoStart = oldPath, oldStart
	})
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := sendRequest(protocol.MsgPing, nil); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("test daemon not ready")
		}
		time.Sleep(time.Millisecond * 10)
	}
}

func runTestCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return captureStdout(func() error {
		return runCLI(append([]string{"-S", socketPath}, args...))
	})
}

func TestCommandLifecycleCLI(t *testing.T) {
	testDaemon(t)
	data, err := runTestCLI(t, "run", "--task-id", "build", "--detach", "-e", "BUILD=42", "echo zero; echo $BUILD; echo warning >&2; exit 7")
	var info protocol.TaskInfo
	if err != nil || json.Unmarshal([]byte(data), &info) != nil || info.Kind != "local" || info.TaskID != "build" {
		t.Fatalf("submit: %s %v", data, err)
	}
	data, err = runTestCLI(t, "wait", "build", "--tail", "1")
	var page protocol.ExecResult
	if !errors.Is(err, exitStatus(7)) || json.Unmarshal([]byte(data), &page) != nil || page.Stdout != "42\n" || page.Stderr != "warning\n" || !page.OutputTruncated {
		t.Fatalf("wait: %s %v", data, err)
	}
	data, err = runTestCLI(t, "logs", "--offset", "0", "--max-output", "4", "build")
	if err != nil || json.Unmarshal([]byte(data), &page) != nil || page.NextOffset != 4 {
		t.Fatalf("logs: %s %v", data, err)
	}
	_, err = runTestCLI(t, "run", "--task-id", "build", "true")
	if err == nil {
		t.Fatal("duplicate ran")
	}
	e := cliError(err)
	if e.TaskID != "build" || e.Session != "" || e.Code != protocol.DuplicateTask || e.Retryable {
		t.Fatalf("lost error fields: %+v", e)
	}
	data, err = runTestCLI(t, "tasks", "--all", "--limit", "1")
	if err != nil || !strings.Contains(data, `"task_id":"build"`) {
		t.Fatalf("history: %s %v", data, err)
	}
	if _, err = runTestCLI(t, "forget", "build"); err != nil {
		t.Fatal(err)
	}
	if _, err = runTestCLI(t, "task", "build"); err == nil || cliError(err).Code != protocol.TaskNotFound {
		t.Fatalf("forgotten task: %v", err)
	}
}

func TestWaitAndFollowerDisconnectDoNotCancel(t *testing.T) {
	testDaemon(t)
	if _, err := runTestCLI(t, "run", "--detach", "--task-id", "quiet", "echo ready; sleep 30"); err != nil {
		t.Fatal(err)
	}
	conn, err := checkedDial(protocol.MsgLogs)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(4 * time.Second))
	data, _ := json.Marshal(protocol.TaskQuery{TaskID: "quiet", Follow: true})
	if err = imsg.WriteMessage(conn, imsg.NewImsg(protocol.MsgLogs, data)); err != nil {
		t.Fatal(err)
	}
	msg, err := imsg.ReadMessage(conn)
	if err != nil || msg.Type != protocol.MsgPage {
		t.Fatalf("follower: %v %v", msg, err)
	}
	conn.Close()
	_, err = runTestCLI(t, "wait", "quiet", "--timeout", "1")
	if err == nil || cliError(err).Code != protocol.WaitTimeout || !cliError(err).Retryable {
		t.Fatalf("wait: %v", err)
	}
	if _, err = runTestCLI(t, "cancel", "quiet"); err != nil {
		t.Fatal(err)
	}
	out, err := runTestCLI(t, "wait", "quiet")
	if !errors.Is(err, exitStatus(130)) || !strings.Contains(out, `"status":"cancelled"`) {
		t.Fatalf("cancel: %q %v", out, err)
	}
}

func TestStreamClientDisconnectStopsCommand(t *testing.T) {
	testDaemon(t)
	conn, err := checkedDial(protocol.MsgSubmit)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(4 * time.Second))
	data, _ := json.Marshal(protocol.ExecParams{TaskID: "attached", Local: true, Command: "echo ready; sleep 30", Stream: true})
	if err = imsg.WriteMessage(conn, imsg.NewImsg(protocol.MsgSubmit, data)); err != nil {
		t.Fatal(err)
	}
	if _, err = imsg.ReadMessage(conn); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	out, err := runTestCLI(t, "wait", "attached", "--timeout", "3")
	if !errors.Is(err, exitStatus(130)) {
		t.Fatalf("stream: %s %v", out, err)
	}
}

// The peer acknowledges two SSH exec requests over one connection. It
// reports a real non-zero exit status for the first, then drops the transport
// after accepting the second. No external sshd or account is required.
func TestSSHDetachedAndLostExitStatus(t *testing.T) {
	testDaemon(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	// A reachable but empty ssh-agent used to suppress the default key.
	// Use an isolated agent, a generated test identity and a Host alias.
	agentSocket := filepath.Join(filepath.Dir(socketPath), "empty-agent")
	agentListener, err := net.Listen("unix", agentSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer agentListener.Close()
	t.Setenv("SSH_AUTH_SOCK", agentSocket)
	go func() {
		conn, err := agentListener.Accept()
		if err == nil {
			defer conn.Close()
			_ = agent.ServeAgent(agent.NewKeyring(), conn)
		}
	}()
	pub, identity, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if meta.User() != "fixture" || !bytes.Equal(k.Marshal(), expected.Marshal()) {
			return nil, fmt.Errorf("unexpected test identity")
		}
		return nil, nil
	}}
	config.AddHostKey(key)
	dir := filepath.Join(os.Getenv("HOME"), ".ssh")
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	line := knownhosts.Line([]string{ln.Addr().String()}, key.PublicKey())
	if err = os.WriteFile(filepath.Join(dir, "known_hosts"), []byte(line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	peerDone := make(chan error, 1)
	go func() { peerDone <- serveSSHTest(ln, config) }()
	port := ln.Addr().(*net.TCPAddr).Port
	block, err := ssh.MarshalPrivateKey(identity, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "id_ed25519"), pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}
	alias := fmt.Sprintf("Host remote\n  HostName 127.0.0.1\n  User fixture\n  Port %d\n", port)
	if err = os.WriteFile(filepath.Join(dir, "config"), []byte(alias), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := runTestCLI(t, "remote", "--detach", "--task-id", "one", "--cwd", "/tmp/a b", "echo hello")
	if err != nil {
		t.Fatalf("submit: %s %v", out, err)
	}
	out, err = runTestCLI(t, "wait", "one", "-t", "3")
	var page protocol.ExecResult
	if !errors.Is(err, exitStatus(23)) || json.Unmarshal([]byte(out), &page) != nil || page.Stdout != "hello\n" || page.Stderr != "warning\n" || page.ExecutionStarted == nil || !*page.ExecutionStarted {
		t.Fatalf("remote exit: %q %v", out, err)
	}
	out, err = runTestCLI(t, "exec", "-n", "remote", "--task-id", "lost", "-t", "3", "echo second")
	if !errors.Is(err, exitStatus(125)) || json.Unmarshal([]byte(out), &page) != nil || page.Status != protocol.Unknown || page.SafeToRetry || page.ExitCode != nil || page.Error == nil || page.Error.Code != protocol.Uncertain || page.Error.Retryable || page.ExecutionStarted == nil || !*page.ExecutionStarted {
		t.Fatalf("lost status: %q %v", out, err)
	}
	if err := <-peerDone; err != nil {
		t.Fatal(err)
	}
}

func serveSSHTest(ln net.Listener, config *ssh.ServerConfig) error {
	conn, err := ln.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(8 * time.Second))
	_, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return err
	}
	go ssh.DiscardRequests(requests)
	for i := range 2 {
		next, ok := <-channels
		if !ok {
			return io.ErrUnexpectedEOF
		}
		ch, reqs, err := next.Accept()
		if err != nil {
			return err
		}
		request, ok := <-reqs
		if !ok || request.Type != "exec" {
			return fmt.Errorf("expected ssh exec request")
		}
		if i == 0 && !strings.Contains(string(request.Payload), "/tmp/a b") {
			return fmt.Errorf("missing cwd")
		}
		if err = request.Reply(true, nil); err != nil {
			return err
		}
		if i == 1 {
			return nil
		}
		io.WriteString(ch, "hello\n")
		io.WriteString(ch.Stderr(), "warning\n")
		_, err = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{23}))
		if err != nil {
			return err
		}
		ch.Close()
	}
	return nil
}

func TestNoLogAndProtocol(t *testing.T) {
	testDaemon(t)
	out, err := runTestCLI(t, "run", "--task-id", "private", "--no-log", "--max-output", "5", "printf hello-world")
	if err != nil || !strings.Contains(out, `"stdout":"world"`) {
		t.Fatal(out, err)
	}
	if _, err := runTestCLI(t, "logs", "private"); err == nil || cliError(err).Code != protocol.LogExpired {
		t.Fatal(err)
	}
	filepath.WalkDir(filepath.Join(os.Getenv("HOME"), ".gssh"), func(path string, e os.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		if e.Type().IsRegular() {
			b, _ := os.ReadFile(path)
			if bytes.Contains(b, []byte("world")) {
				t.Fatal("private output on disk")
			}
		}
		return nil
	})
	c, s := net.Pipe()
	defer c.Close()
	go func() {
		defer s.Close()
		imsg.ReadMessage(s)
		imsg.WriteMessage(s, imsg.NewImsg(protocol.MsgResult, []byte(`{"revision":0}`)))
	}()
	if err := negotiate(c); err == nil || cliError(err).Code != protocol.Incompatible {
		t.Fatal(err)
	}
}

func TestFilteredLogs(t *testing.T) {
	testDaemon(t)
	out, err := runTestCLI(t, "run", "--compact", "--task-id", "filter", "echo hidden; printf 'x\\nbefore\\nfail\\nafter\\ny\\n' >&2")
	if err != nil || strings.Contains(out, "created_at") || !strings.Contains(out, "duration_ms") {
		t.Fatal(out, err)
	}
	out, err = runTestCLI(t, "logs", "filter", "--stderr", "--since", "5m", "--grep", "fail", "-C", "1", "--compact")
	if err != nil || !strings.Contains(out, `"stderr":"before\nfail\nafter\n"`) || strings.Contains(out, "hidden") {
		t.Fatal(out, err)
	}
	var page protocol.ExecResult
	if err = json.Unmarshal([]byte(out), &page); err != nil {
		t.Fatal(err)
	}
	out, err = runTestCLI(t, "logs", "filter", "--after", fmt.Sprint(page.NextOffset))
	if err != nil || !strings.Contains(out, `"stderr":""`) {
		t.Fatal(out, err)
	}
	if _, err = runTestCLI(t, "logs", "filter", "--grep", "["); err == nil {
		t.Fatal("invalid regex accepted")
	}
}

func TestNoLegacyExecutionFallback(t *testing.T) {
	testDaemon(t)
	for _, args := range [][]string{{"local"}, {"use", "dev"}, {"exec", "true"}, {"kill"}, {"forward", "-L", "8000:80"}} {
		if _, err := runTestCLI(t, args...); err == nil || cliError(err).Code != protocol.InvalidParams {
			t.Fatalf("unexpected legacy command: %v, %v", args, err)
		}
	}
	c, err := dialOnce()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = sendRequestOnConn(c, protocol.MsgSubmit, protocol.ExecParams{Local: true, Command: "true", TaskID: "legacy"}, time.Second)
	if err == nil || cliError(err).Code != protocol.Incompatible {
		t.Fatal(err)
	}
	if _, err = runTestCLI(t, "task", "legacy"); err == nil || cliError(err).Code != protocol.TaskNotFound {
		t.Fatal(err)
	}
}
