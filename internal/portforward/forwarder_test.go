package portforward

import (
	"fmt"
	"gssh/internal/session"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestNewForwarderRejectsInvalidType(t *testing.T) {
	if _, err := NewForwarder(nil, "invalid", 1000, 2000, ""); err == nil {
		t.Fatal("expected invalid forward type error")
	}
}

func TestNewForwarderDefaultsRemoteBindToLoopback(t *testing.T) {
	forwarder, err := NewForwarder(nil, "remote", 3000, 9000, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if forwarder.BindAddr != "127.0.0.1" {
		t.Fatalf("BindAddr = %q, want 127.0.0.1", forwarder.BindAddr)
	}
}

func TestStartRemoteForwardReturnsErrorWhenClientMissing(t *testing.T) {
	forwarder := &Forwarder{
		Type:       "remote",
		LocalPort:  3000,
		RemotePort: 9000,
		conns:      make(map[net.Conn]bool),
	}

	if err := forwarder.startRemoteForward(defaultRemoteListenerFactory); err == nil {
		t.Fatal("expected nil ssh client error")
	}
}

func TestStartRemoteForwardPropagatesFactoryError(t *testing.T) {
	forwarder := &Forwarder{
		Type:       "remote",
		LocalPort:  3000,
		RemotePort: 9000,
		conns:      make(map[net.Conn]bool),
		sshClient:  &ssh.Client{},
	}

	err := forwarder.startRemoteForward(func(_ *ssh.Client, addr string) (net.Listener, error) {
		return nil, fmt.Errorf("listen failed on %s", addr)
	})
	if err == nil {
		t.Fatal("expected startup error")
	}
}

func TestStartRemoteForwardUsesJoinHostPortForIPv6(t *testing.T) {
	forwarder := &Forwarder{
		Type:       "remote",
		LocalPort:  3000,
		RemotePort: 9000,
		BindAddr:   "::1",
		conns:      make(map[net.Conn]bool),
		sshClient:  &ssh.Client{},
	}

	var gotAddr string
	_ = forwarder.startRemoteForward(func(_ *ssh.Client, addr string) (net.Listener, error) {
		gotAddr = addr
		return nil, fmt.Errorf("stop")
	})

	if gotAddr != "[::1]:9000" {
		t.Fatalf("remote address = %q, want [::1]:9000", gotAddr)
	}
}

func TestRemoteForwardCloseUnblocksIdleConnection(t *testing.T) {
	localListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer localListener.Close()
	localPort := localListener.Addr().(*net.TCPAddr).Port
	localConnCh := make(chan net.Conn, 1)
	go func() {
		conn, err := localListener.Accept()
		if err == nil {
			localConnCh <- conn
		}
	}()

	remoteListener := &testForwardListener{
		connections: make(chan net.Conn, 1),
		closed:      make(chan struct{}),
	}
	forwarder := &Forwarder{
		Type:       "remote",
		LocalPort:  localPort,
		RemotePort: 9000,
		BindAddr:   "127.0.0.1",
		sshClient:  &ssh.Client{},
		conns:      make(map[net.Conn]bool),
	}
	if err := forwarder.startRemoteForward(func(_ *ssh.Client, _ string) (net.Listener, error) {
		return remoteListener, nil
	}); err != nil {
		t.Fatalf("startRemoteForward failed: %v", err)
	}

	remotePeer, remoteConn := net.Pipe()
	defer remotePeer.Close()
	remoteListener.connections <- remoteConn

	var localConn net.Conn
	select {
	case localConn = <-localConnCh:
		defer localConn.Close()
	case <-time.After(time.Second):
		remotePeer.Close()
		forwarder.Close()
		t.Fatal("forward did not connect to the local listener")
	}

	closeDone := make(chan struct{})
	go func() {
		forwarder.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("Close blocked on an idle forwarded connection")
	}

	forwarder.mu.RLock()
	remaining := len(forwarder.conns)
	forwarder.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("tracked connections = %d, want 0", remaining)
	}

	if _, err := localConn.Read(make([]byte, 1)); err == nil {
		t.Fatal("local side remained open after Close")
	}
	if _, err := remotePeer.Read(make([]byte, 1)); err == nil {
		t.Fatal("remote side remained open after Close")
	}
}

type testForwardListener struct {
	connections chan net.Conn
	closed      chan struct{}
	once        sync.Once
}

func (l *testForwardListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *testForwardListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *testForwardListener) Addr() net.Addr {
	return testForwardAddr("remote")
}

type testForwardAddr string

func (a testForwardAddr) Network() string { return "test" }
func (a testForwardAddr) String() string  { return string(a) }

func newStubForwarder(id string) *Forwarder {
	return &Forwarder{ID: id, Type: "local", conns: make(map[net.Conn]bool)}
}

func TestServiceCloseByFullID(t *testing.T) {
	svc := &Service{forwards: map[string]*Forwarder{"abcd1234-full-uuid": newStubForwarder("abcd1234-full-uuid")}}

	if err := svc.Close("abcd1234-full-uuid"); err != nil {
		t.Fatalf("Close(full ID) failed: %v", err)
	}
	if len(svc.forwards) != 0 {
		t.Fatal("forwarder was not removed")
	}
}

func TestServiceCloseByUniquePrefix(t *testing.T) {
	svc := &Service{forwards: map[string]*Forwarder{
		"aaaa1111-full-uuid": newStubForwarder("aaaa1111-full-uuid"),
		"bbbb2222-full-uuid": newStubForwarder("bbbb2222-full-uuid"),
	}}

	if err := svc.Close("aaaa1111"); err != nil {
		t.Fatalf("Close(prefix) failed: %v", err)
	}
	if _, ok := svc.forwards["bbbb2222-full-uuid"]; !ok {
		t.Fatal("unrelated forwarder was removed")
	}
}

func TestServiceCloseAmbiguousPrefix(t *testing.T) {
	svc := &Service{forwards: map[string]*Forwarder{
		"aaaa1111-full-uuid": newStubForwarder("aaaa1111-full-uuid"),
		"aaaa2222-full-uuid": newStubForwarder("aaaa2222-full-uuid"),
	}}

	if err := svc.Close("aaaa"); err == nil {
		t.Fatal("expected ambiguous prefix error")
	}
	if len(svc.forwards) != 2 {
		t.Fatal("forwarders were removed despite ambiguity")
	}
}

func TestServiceCloseRejectsEmptyAndUnknownID(t *testing.T) {
	svc := &Service{forwards: map[string]*Forwarder{"abcd1234-full-uuid": newStubForwarder("abcd1234-full-uuid")}}

	if err := svc.Close(""); err == nil {
		t.Fatal("expected error for empty ID")
	}
	if err := svc.Close("ffff"); err == nil {
		t.Fatal("expected error for unknown ID")
	}
}

func TestCloseSessionDoesNotCloseReplacement(t *testing.T) {
	first := &session.SSHSession{Name: "same"}
	next := &session.SSHSession{Name: "same"}
	svc := NewService(session.NewManager())
	for _, s := range []*session.SSHSession{first, next} {
		f, err := NewForwarder(nil, "local", 0, 80, "")
		if err != nil {
			t.Fatal(err)
		}
		f.owner = s
		svc.forwards[f.ID] = f
	}
	svc.CloseSession(first)
	if len(svc.List()) != 1 {
		t.Fatal("incorrect listener count")
	}
	for _, f := range svc.forwards {
		if f.owner != next {
			t.Fatal("wrong listener survived")
		}
	}
	svc.CloseSession(nil)
	if len(svc.List()) != 0 {
		t.Fatal("listener leak")
	}
}
