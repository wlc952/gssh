package session

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	sshclient "gssh/internal/ssh"
)

// Status represents a session's lifecycle state.
type Status string

const (
	StatusConnected    Status = "connected"
	StatusDisconnected Status = "disconnected"
	StatusReconnecting Status = "reconnecting"
	StatusOffline      Status = "offline"
	StatusConnecting   Status = "connecting"
)

// SSHSession represents a remote SSH session.
type SSHSession struct {
	ID        string // immutable registration identity, renewed on name reuse
	Name      string
	Host      string
	User      string
	Port      int
	Password  string // in-memory only, not persisted
	KeyPath   string
	ProxyJump string
	Status    Status
	Client    *sshclient.Client
	CreatedAt time.Time
	mu        sync.RWMutex
	// reconnMu serializes dial-and-adopt cycles (initial connect excluded)
	// so concurrent reconnect attempts cannot double-dial and leak a client.
	reconnMu sync.Mutex
}

func (s *SSHSession) GetStatus() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Status
}

func (s *SSHSession) SetStatus(st Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Status = st
}

func (s *SSHSession) Close() error {
	s.mu.Lock()
	client := s.Client
	s.Client = nil
	s.Status = StatusDisconnected
	s.mu.Unlock()
	if client != nil {
		return client.Close()
	}
	return nil
}

func (s *SSHSession) GetSSHClient() *ssh.Client {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.Client == nil {
		return nil
	}
	return s.Client.Transport()
}

func (s *SSHSession) GetPassword() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Password
}

func (s *SSHSession) GetKeyPath() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.KeyPath
}

func (s *SSHSession) SetPassword(p string) {
	s.mu.Lock()
	s.Password = p
	s.mu.Unlock()
}

func (s *SSHSession) SetKeyPath(k string) {
	s.mu.Lock()
	s.KeyPath = k
	s.mu.Unlock()
}

func (s *SSHSession) GetClient() *sshclient.Client {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Client
}

// AwaitClient blocks until the session is connected and returns its SSH
// client. Terminal states (offline/disconnected) return an error immediately;
// in-flight states (connecting/reconnecting) are awaited up to timeout.
// Callers such as exec use this so a command fired while a connect or
// reconnect is still dialing waits for the outcome instead of failing.
func (s *SSHSession) AwaitClient(timeout time.Duration) (*ssh.Client, error) {
	return s.AwaitClientCancelable(timeout, nil)
}

// AwaitClientCancelable waits for a connected SSH client or returns when the
// caller cancels while the session is connecting or reconnecting.
func (s *SSHSession) AwaitClientCancelable(timeout time.Duration, cancel <-chan struct{}) (*ssh.Client, error) {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-cancel:
			return nil, fmt.Errorf("waiting for session %q was canceled", s.Name)
		default:
		}
		switch s.GetStatus() {
		case StatusConnected:
			if c := s.GetSSHClient(); c != nil {
				return c, nil
			}
		case StatusOffline, StatusDisconnected:
			return nil, fmt.Errorf("session %q is not connected (status: %s)", s.Name, s.GetStatus())
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for session %q to connect", s.Name)
		}
		select {
		case <-cancel:
			return nil, fmt.Errorf("waiting for session %q was canceled", s.Name)
		case <-ticker.C:
		}
	}
}

// --- Manager ---

// Manager manages explicitly named SSH sessions.
type Manager struct {
	sessions map[string]*SSHSession // keyed by Name
	mu       sync.RWMutex
	// connect dials SSH connections; replaceable in tests via SetConnectFuncWithTimeout.
	connect func(user, host string, port int, auth sshclient.AuthConfig, timeout time.Duration) (*sshclient.Client, error)
}

// NewManager creates a new session manager.
func NewManager() *Manager {
	return &Manager{
		sessions: make(map[string]*SSHSession),
		connect: func(user, host string, port int, auth sshclient.AuthConfig, timeout time.Duration) (*sshclient.Client, error) {
			return sshclient.ConnectWithTimeout(user, host, port, auth, timeout)
		},
	}
}

// SetConnectFuncWithTimeout overrides dialing for tests and custom transports.
func (m *Manager) SetConnectFuncWithTimeout(f func(user, host string, port int, auth sshclient.AuthConfig, timeout time.Duration) (*sshclient.Client, error)) {
	m.connect = f
}

// awaitTimeout bounds how long AwaitClient waits for an in-flight dial.
// The SSH dial timeout is 10s, so 20s gives ample headroom.
const awaitTimeout = 20 * time.Second

// ConnectSSHWithTimeout creates a session using the requested SSH handshake timeout.
func (m *Manager) ConnectSSHWithTimeout(name, user, host string, port int, password, keyPath string, timeoutSeconds int, proxyJump ...string) (*SSHSession, error) {
	jump := ""
	if len(proxyJump) > 0 {
		jump = proxyJump[0]
	}
	// Auto-generate name if not provided
	if name == "" {
		name = fmt.Sprintf("%s@%s", user, host)
	}

	m.mu.Lock()

	// Check if session already exists with the same name
	if sshSess, ok := m.sessions[name]; ok {
		if sshSess.Host == host && sshSess.User == user && sshSess.Port == port && sshSess.ProxyJump == jump {
			status := sshSess.GetStatus()
			switch status {
			case StatusConnected:
				m.mu.Unlock()
				return sshSess, nil

			case StatusConnecting, StatusReconnecting:
				// A connect/reconnect dial is already in flight (e.g. a
				// concurrent shorthand exec or the reconnect monitor).
				// Wait for its outcome instead of double-dialing.
				m.mu.Unlock()
				if _, err := sshSess.AwaitClient(awaitTimeout); err != nil {
					return nil, err
				}
				return sshSess, nil
			}

			// Existing session is offline — reconnect it. Caller's
			// credentials win; otherwise keep the stored ones.
			m.mu.Unlock()
			if password != "" {
				sshSess.SetPassword(password)
			}
			if keyPath != "" {
				sshSess.SetKeyPath(keyPath)
			}
			if err := m.dialAgain(sshSess, timeoutSeconds, nil); err != nil {
				return nil, err
			}
			return sshSess, nil
		}
		// Name collision with different host — reject
		m.mu.Unlock()
		return nil, fmt.Errorf("session name '%s' already exists for a different host", name)
	}

	// Create new session
	sess := &SSHSession{
		ID:        uuid.NewString(),
		Name:      name,
		Host:      host,
		User:      user,
		Port:      port,
		Password:  password,
		KeyPath:   keyPath,
		ProxyJump: jump,
		Status:    StatusConnecting,
		CreatedAt: time.Now(),
	}

	m.sessions[name] = sess
	m.mu.Unlock()

	// Connect outside of Manager lock
	client, err := m.connect(user, host, port, sshclient.AuthConfig{Password: password, KeyPath: keyPath, ProxyJump: jump}, time.Duration(timeoutSeconds)*time.Second)
	if err != nil {
		// Wake AwaitClient waiters before removing the session.
		sess.SetStatus(StatusOffline)
		m.mu.Lock()
		if m.sessions[name] == sess {
			delete(m.sessions, name)
		}
		m.mu.Unlock()
		return nil, err
	}

	sess.mu.Lock()
	if sess.Status != StatusConnecting {
		// Disconnect was requested while connecting
		sess.mu.Unlock()
		client.Close()
		return nil, fmt.Errorf("session was disconnected while connecting")
	}
	sess.Client = client
	sess.Status = StatusConnected
	sess.mu.Unlock()

	return sess, nil
}

// Remove closes a session's SSH connection and removes it from the registry.
func (m *Manager) Remove(target *SSHSession) error {
	if target == nil || target.Name == "" {
		return fmt.Errorf("session name required")
	}
	name := target.Name
	m.mu.Lock()
	sess, ok := m.sessions[name]
	if !ok || sess != target {
		m.mu.Unlock()
		return fmt.Errorf("session not found")
	}

	delete(m.sessions, name)
	m.mu.Unlock()

	return sess.Close()
}

// List returns all sessions.
func (m *Manager) List() []*SSHSession {
	m.mu.RLock()
	defer m.mu.RUnlock()

	result := make([]*SSHSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		result = append(result, s)
	}
	// Map iteration order is deliberately randomized. Stable ordering makes
	// `gssh list` readable and keeps JSON output deterministic for agents.
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

// EnsureConnected never switches the session used by another client.
func (m *Manager) EnsureConnected(name, password, keyPath string) error {
	if name == "" {
		return fmt.Errorf("session name required")
	}
	sess, err := m.Get(name)
	if err != nil {
		return err
	}
	status := sess.GetStatus()

	switch status {
	case StatusConnected:
		return nil
	case StatusConnecting, StatusReconnecting:
		_, err := sess.AwaitClient(awaitTimeout)
		return err
	case StatusOffline, StatusDisconnected:
		if password != "" {
			sess.SetPassword(password)
		}
		if keyPath != "" {
			sess.SetKeyPath(keyPath)
		}
		return m.dialAgain(sess, 0, nil)
	default:
		return fmt.Errorf("unexpected session status: %s", status)
	}
}

// Get returns a session by name.
func (m *Manager) Get(name string) (*SSHSession, error) { return m.Resolve(name, "") }

// Resolve optionally pins a two-request operation to the same registration.
func (m *Manager) Resolve(name, id string) (*SSHSession, error) {
	if name == "" {
		return nil, fmt.Errorf("session name required")
	}

	m.mu.RLock()
	sess, ok := m.sessions[name]
	m.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("session not found")
	}
	if id != "" && sess.ID != id {
		return nil, fmt.Errorf("session %q was replaced, command not dispatched", name)
	}
	return sess, nil
}

// KillAll closes all sessions (for graceful shutdown).
func (m *Manager) KillAll() {
	m.mu.Lock()
	sessions := m.sessions
	m.sessions = make(map[string]*SSHSession)
	m.mu.Unlock()

	for _, s := range sessions {
		s.Close()
	}
}

// RegisterOfflineSession adds an SSH session in offline state (for state restoration).
func (m *Manager) RegisterOfflineSession(name, user, host string, port int, keyPath string, createdAt time.Time, proxyJump ...string) {
	jump := ""
	if len(proxyJump) > 0 {
		jump = proxyJump[0]
	}
	sess := &SSHSession{
		ID:        uuid.NewString(),
		Name:      name,
		Host:      host,
		User:      user,
		Port:      port,
		KeyPath:   keyPath,
		ProxyJump: jump,
		Status:    StatusOffline,
		CreatedAt: createdAt,
	}

	m.mu.Lock()
	m.sessions[name] = sess
	m.mu.Unlock()
}

// Reconnect restores an offline registration after startup.
func (m *Manager) Reconnect(name string) (*SSHSession, error) {
	sess, err := m.Get(name)
	if err != nil {
		return nil, err
	}
	return sess, m.dialAgain(sess, 0, nil)
}

// Refresh checks the identity of both the session and the transport that
// failed its keepalive. A delayed probe must never close a newer connection.
func (m *Manager) Refresh(sess *SSHSession, previous *sshclient.Client) error {
	return m.dialAgain(sess, 0, previous)
}

func (m *Manager) dialAgain(sess *SSHSession, timeoutSeconds int, previous *sshclient.Client) error {
	// Serialize reconnect attempts: without this, two concurrent paths
	// (restore goroutine, monitor, reconnect, connect-dedup) could both dial and
	// the loser's client would be overwritten and leaked.
	sess.reconnMu.Lock()
	defer sess.reconnMu.Unlock()

	m.mu.RLock()
	registered := m.sessions[sess.Name] == sess
	m.mu.RUnlock()
	if !registered {
		return fmt.Errorf("session removed before reconnect")
	}
	sess.mu.Lock()
	if sess.Status == StatusDisconnected {
		sess.mu.Unlock()
		return fmt.Errorf("session disconnected")
	}
	if sess.Status == StatusConnected && (previous == nil || sess.Client != previous) {
		sess.mu.Unlock()
		return nil
	}
	sess.Status = StatusReconnecting
	oldClient := sess.Client
	sess.Client = nil
	sess.mu.Unlock()
	if oldClient != nil {
		oldClient.Close()
	}

	var timeout time.Duration
	if timeoutSeconds > 0 {
		timeout = time.Duration(timeoutSeconds) * time.Second
	}
	client, err := m.connect(sess.User, sess.Host, sess.Port, sshclient.AuthConfig{
		Password:  sess.GetPassword(),
		KeyPath:   sess.GetKeyPath(),
		ProxyJump: sess.ProxyJump,
	}, timeout)
	if err != nil {
		sess.SetStatus(StatusOffline)
		return err
	}

	// The dial happened outside any lock; re-validate before adopting the
	// client — a kill landing mid-dial must not leave a live connection
	// attached to a removed session.
	m.mu.RLock()
	current, stillRegistered := m.sessions[sess.Name]
	m.mu.RUnlock()
	if !stillRegistered || current != sess {
		client.Close()
		return fmt.Errorf("session was removed while reconnecting")
	}

	sess.mu.Lock()
	if sess.Status != StatusReconnecting {
		sess.mu.Unlock()
		client.Close()
		return fmt.Errorf("session state changed while reconnecting")
	}
	sess.Client = client
	sess.Status = StatusConnected
	sess.mu.Unlock()

	return nil
}
