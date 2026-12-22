package session

import (
	"errors"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	sshclient "gssh/internal/ssh"
)

func TestNewManager(t *testing.T) {
	m := NewManager()
	if m == nil {
		t.Fatal("NewManager returned nil")
	}
	if len(m.sessions) != 0 {
		t.Errorf("expected empty sessions map")
	}
}

func TestAwaitClientCancelable(t *testing.T) {
	sess := &SSHSession{Name: "prod", Status: StatusReconnecting}
	cancel := make(chan struct{})
	time.AfterFunc(10*time.Millisecond, func() { close(cancel) })

	started := time.Now()
	if _, err := sess.AwaitClientCancelable(time.Second, cancel); err == nil {
		t.Fatal("expected cancellation error")
	}
	if elapsed := time.Since(started); elapsed >= 500*time.Millisecond {
		t.Fatalf("cancellation took %s", elapsed)
	}
}

func TestExplicitTargetLifecycle(t *testing.T) {
	m := NewManager()
	for _, name := range []string{"b", "a"} {
		m.RegisterOfflineSession(name, "user", "host", 22, "", time.Now())
	}
	list := m.List()
	if len(list) != 2 || list[0].Name != "a" || list[1].Name != "b" {
		t.Fatal(list)
	}
	if _, err := m.Get(""); err == nil {
		t.Fatal("implicit target accepted")
	}
	if err := m.Remove(&SSHSession{}); err == nil {
		t.Fatal("implicit kill accepted")
	}
	if err := m.Remove(list[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get("a"); err == nil {
		t.Fatal("removed session visible")
	}
	if _, err := m.Get("b"); err != nil {
		t.Fatal(err)
	}
	if err := m.EnsureConnected("unknown", "", ""); err == nil {
		t.Fatal("missing session connected")
	}
}

func TestStatusConstants(t *testing.T) {
	if StatusConnected != "connected" {
		t.Errorf("StatusConnected = %s", StatusConnected)
	}
	if StatusDisconnected != "disconnected" {
		t.Errorf("StatusDisconnected = %s", StatusDisconnected)
	}
	if StatusReconnecting != "reconnecting" {
		t.Errorf("StatusReconnecting = %s", StatusReconnecting)
	}
	if StatusOffline != "offline" {
		t.Errorf("StatusOffline = %s", StatusOffline)
	}
	if StatusConnecting != "connecting" {
		t.Errorf("StatusConnecting = %s", StatusConnecting)
	}
}

func TestAwaitClientTerminalStatesFailFast(t *testing.T) {
	sess := &SSHSession{Name: "s", Status: StatusOffline, CreatedAt: time.Now()}
	if _, err := sess.AwaitClient(5 * time.Second); err == nil {
		t.Fatal("expected immediate error for offline session")
	}

	sess.SetStatus(StatusDisconnected)
	if _, err := sess.AwaitClient(5 * time.Second); err == nil {
		t.Fatal("expected immediate error for disconnected session")
	}
}

func TestAwaitClientTimesOutWhileConnecting(t *testing.T) {
	sess := &SSHSession{Name: "s", Status: StatusConnecting, CreatedAt: time.Now()}
	start := time.Now()
	if _, err := sess.AwaitClient(150 * time.Millisecond); err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("returned too early: %v", elapsed)
	}
}

func TestAwaitClientReturnsWhenConnected(t *testing.T) {
	sess := &SSHSession{Name: "s", Status: StatusConnecting, CreatedAt: time.Now()}
	go func() {
		time.Sleep(50 * time.Millisecond)
		sess.mu.Lock()
		sess.Client = &sshclient.Client{GoClient: &ssh.Client{}}
		sess.Status = StatusConnected
		sess.mu.Unlock()
	}()

	if _, err := sess.AwaitClient(5 * time.Second); err != nil {
		t.Fatalf("expected client, got %v", err)
	}
}

func TestOfflineReconnectUsesRequestedTimeout(t *testing.T) {
	m := NewManager()
	sess := &SSHSession{Name: "u@host", User: "u", Host: "host", Port: 22, Status: StatusOffline, CreatedAt: time.Now()}
	m.sessions[sess.Name] = sess
	var got time.Duration
	m.SetConnectFuncWithTimeout(func(user, host string, port int, auth sshclient.AuthConfig, timeout time.Duration) (*sshclient.Client, error) {
		got = timeout
		return &sshclient.Client{}, nil
	})
	if _, err := m.ConnectSSHWithTimeout(sess.Name, sess.User, sess.Host, sess.Port, "", "", 3); err != nil {
		t.Fatalf("reconnect failed: %v", err)
	}
	if got != 3*time.Second {
		t.Fatalf("timeout = %v, want 3s", got)
	}
}

func TestStaleRegistrationCannotAffectReplacement(t *testing.T) {
	m := NewManager()
	m.RegisterOfflineSession("dev", "u", "one", 22, "", time.Now())
	first, _ := m.Get("dev")
	if err := m.Remove(first); err != nil {
		t.Fatal(err)
	}
	m.RegisterOfflineSession("dev", "u", "two", 22, "", time.Now())
	second, _ := m.Get("dev")
	if first.ID == "" || first.ID == second.ID {
		t.Fatal("missing generation")
	}
	if _, err := m.Resolve("dev", first.ID); err == nil {
		t.Fatal("stale request accepted")
	}
	if err := m.Remove(first); err == nil {
		t.Fatal("stale kill removed replacement")
	}
	if err := m.Refresh(first, nil); err == nil {
		t.Fatal("stale health probe accepted")
	}
	if current, err := m.Resolve("dev", second.ID); err != nil || current != second || current.Host != "two" {
		t.Fatal(current, err)
	}
}

func TestFailedDialAfterReplacement(t *testing.T) {
	m := NewManager()
	started, release := make(chan struct{}), make(chan struct{})
	m.SetConnectFuncWithTimeout(func(string, string, int, sshclient.AuthConfig, time.Duration) (*sshclient.Client, error) {
		close(started)
		<-release
		return nil, errors.New("dial ended")
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = m.ConnectSSHWithTimeout("dev", "u", "one", 22, "", "", 1)
	}()
	<-started
	first, _ := m.Get("dev")
	if err := m.Remove(first); err != nil {
		t.Fatal(err)
	}
	m.RegisterOfflineSession("dev", "u", "two", 22, "", time.Now())
	close(release)
	<-done
	if current, err := m.Get("dev"); err != nil || current.Host != "two" {
		t.Fatal(current, err)
	}
}
