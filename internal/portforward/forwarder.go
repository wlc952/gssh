package portforward

import (
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"gssh/internal/protocol"
	"gssh/internal/session"

	"golang.org/x/crypto/ssh"
)

// Forwarder handles SSH port forwarding for a single forward entry.
type Forwarder struct {
	owner      *session.SSHSession
	ID         string
	Session    string // session name
	Type       string // "local" or "remote"
	LocalPort  int
	RemotePort int
	BindAddr   string // remote bind address (for remote forwards)

	sshClient   *ssh.Client
	listener    net.Listener
	conns       map[net.Conn]bool
	closed      bool
	wg          sync.WaitGroup
	lifecycleMu sync.Mutex
	mu          sync.RWMutex
}

type remoteListenerFactory func(client *ssh.Client, addr string) (net.Listener, error)

// NewForwarder creates a new port forwarder.
func NewForwarder(sshClient *ssh.Client, forwardType string, localPort, remotePort int, bindAddr string) (*Forwarder, error) {
	if bindAddr == "" {
		bindAddr = "127.0.0.1"
	}

	f := &Forwarder{
		ID:         uuid.New().String(),
		Type:       forwardType,
		LocalPort:  localPort,
		RemotePort: remotePort,
		BindAddr:   bindAddr,
		sshClient:  sshClient,
		conns:      make(map[net.Conn]bool),
	}

	switch forwardType {
	case "local":
		addr := fmt.Sprintf("localhost:%d", localPort)
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("failed to listen on %s: %w", addr, err)
		}
		f.listener = listener
		log.Printf("[portforward] Local forward: localhost:%d -> remote:%d", localPort, remotePort)
	case "remote":
		log.Printf("[portforward] Remote forward: %s:%d -> localhost:%d", bindAddr, remotePort, localPort)
	default:
		return nil, fmt.Errorf("invalid forward type: %s", forwardType)
	}

	return f, nil
}

// Start begins accepting connections for the forwarder.
func (f *Forwarder) Start() error {
	f.lifecycleMu.Lock()
	defer f.lifecycleMu.Unlock()

	f.mu.RLock()
	if f.closed {
		f.mu.RUnlock()
		return fmt.Errorf("forwarder is closed")
	}
	f.mu.RUnlock()

	if f.Type == "local" {
		f.startLocalForward()
		return nil
	}

	return f.startRemoteForward(defaultRemoteListenerFactory)
}

func (f *Forwarder) startLocalForward() {
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			f.mu.RLock()
			if f.closed {
				f.mu.RUnlock()
				return
			}
			listener := f.listener
			f.mu.RUnlock()

			if listener == nil {
				time.Sleep(1 * time.Second)
				continue
			}

			if tcpListener, ok := listener.(*net.TCPListener); ok {
				tcpListener.SetDeadline(time.Now().Add(5 * time.Second))
			}

			conn, err := listener.Accept()
			if err != nil {
				if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					continue
				}
				f.mu.RLock()
				closed := f.closed
				f.mu.RUnlock()
				if closed {
					return
				}
				log.Printf("[portforward] Accept error: %v", err)
				continue
			}

			if !f.trackConn(conn) {
				conn.Close()
				return
			}

			f.wg.Add(1)
			go func(conn net.Conn) {
				defer f.wg.Done()
				f.handleLocalConnection(conn)
			}(conn)
		}
	}()
}

func (f *Forwarder) handleLocalConnection(localConn net.Conn) {
	defer func() {
		localConn.Close()
		f.untrackConn(localConn)
	}()

	remoteAddr := fmt.Sprintf("127.0.0.1:%d", f.RemotePort)

	f.mu.RLock()
	client := f.sshClient
	f.mu.RUnlock()

	if client == nil {
		log.Printf("[portforward] SSH client is nil")
		return
	}

	remoteConn, err := client.Dial("tcp", remoteAddr)
	if err != nil {
		log.Printf("[portforward] Failed to connect to remote %s: %v", remoteAddr, err)
		return
	}
	if !f.trackConn(remoteConn) {
		remoteConn.Close()
		return
	}
	defer remoteConn.Close()
	defer f.untrackConn(remoteConn)

	proxyConnections(localConn, remoteConn)
}

func (f *Forwarder) startRemoteForward(factory remoteListenerFactory) error {
	f.mu.RLock()
	client := f.sshClient
	f.mu.RUnlock()

	if client == nil {
		return fmt.Errorf("SSH client is nil, cannot start remote forward")
	}

	remoteAddr := net.JoinHostPort(f.BindAddr, strconv.Itoa(f.RemotePort))
	listener, err := factory(client, remoteAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on remote port %d: %w", f.RemotePort, err)
	}

	f.mu.Lock()
	f.listener = listener
	f.mu.Unlock()

	log.Printf("[portforward] Remote forward: listening on %s:%d", f.BindAddr, f.RemotePort)

	f.wg.Add(1)
	go func() {
		defer f.wg.Done()

		for {
			f.mu.RLock()
			if f.closed {
				f.mu.RUnlock()
				return
			}
			currentListener := f.listener
			f.mu.RUnlock()

			if currentListener == nil {
				time.Sleep(1 * time.Second)
				continue
			}

			remoteConn, err := currentListener.Accept()
			if err != nil {
				f.mu.RLock()
				closed := f.closed
				f.mu.RUnlock()
				if closed {
					return
				}
				log.Printf("[portforward] Accept error: %v", err)
				return
			}
			if !f.trackConn(remoteConn) {
				remoteConn.Close()
				return
			}

			localAddr := fmt.Sprintf("127.0.0.1:%d", f.LocalPort)
			localConn, err := net.DialTimeout("tcp", localAddr, 5*time.Second)
			if err != nil {
				log.Printf("[portforward] Failed to connect to local %s: %v", localAddr, err)
				remoteConn.Close()
				f.untrackConn(remoteConn)
				continue
			}
			if !f.trackConn(localConn) {
				localConn.Close()
				remoteConn.Close()
				f.untrackConn(remoteConn)
				return
			}

			f.wg.Add(1)
			go func(remoteConn, localConn net.Conn) {
				defer f.wg.Done()
				defer func() {
					remoteConn.Close()
					localConn.Close()
					f.untrackConn(remoteConn)
					f.untrackConn(localConn)
				}()
				proxyConnections(localConn, remoteConn)
			}(remoteConn, localConn)
		}
	}()

	return nil
}

func (f *Forwarder) trackConn(conn net.Conn) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false
	}
	f.conns[conn] = true
	return true
}

func (f *Forwarder) untrackConn(conn net.Conn) {
	f.mu.Lock()
	delete(f.conns, conn)
	f.mu.Unlock()
}

func proxyConnections(localConn, remoteConn net.Conn) {
	done := make(chan struct{})
	go func() {
		io.Copy(localConn, remoteConn)
		localConn.Close()
		remoteConn.Close()
		close(done)
	}()
	io.Copy(remoteConn, localConn)
	localConn.Close()
	remoteConn.Close()
	<-done
}

// Close shuts down the forwarder.
func (f *Forwarder) Close() {
	f.lifecycleMu.Lock()
	defer f.lifecycleMu.Unlock()

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true

	if f.listener != nil {
		f.listener.Close()
	}
	for conn := range f.conns {
		conn.Close()
	}
	f.mu.Unlock()

	f.wg.Wait()
}

// Restart restarts the forwarder with a new SSH client after reconnect.
func (f *Forwarder) Restart(sshClient *ssh.Client) {
	f.lifecycleMu.Lock()
	defer f.lifecycleMu.Unlock()

	// Stop existing goroutines
	f.mu.Lock()
	if !f.closed {
		f.closed = true
		if f.listener != nil {
			f.listener.Close()
		}
		for conn := range f.conns {
			conn.Close()
		}
	}
	f.conns = make(map[net.Conn]bool)
	f.mu.Unlock()

	f.wg.Wait()

	// Reset state
	f.mu.Lock()
	f.sshClient = sshClient
	f.closed = false
	f.listener = nil

	if f.Type == "local" {
		addr := fmt.Sprintf("localhost:%d", f.LocalPort)
		listener, err := net.Listen("tcp", addr)
		if err == nil {
			f.listener = listener
		} else {
			log.Printf("[portforward] Failed to recreate listener: %v", err)
		}
	}
	f.mu.Unlock()

	if f.Type == "local" {
		f.startLocalForward()
	} else if f.Type == "remote" {
		if err := f.startRemoteForward(defaultRemoteListenerFactory); err != nil {
			log.Printf("[portforward] Failed to restart remote forward: %v", err)
		}
	}
}

// --- Service layer ---

// Service manages all port forwarders.
type Service struct {
	sessions *session.Manager
	forwards map[string]*Forwarder // keyed by Forwarder.ID
	mu       sync.RWMutex
}

// NewService creates a new port forward service.
func NewService(sessions *session.Manager) *Service {
	return &Service{
		sessions: sessions,
		forwards: make(map[string]*Forwarder),
	}
}

// sessionReadyTimeout bounds how long Add waits for an in-flight
// connect/reconnect dial before giving up.
const sessionReadyTimeout = 20 * time.Second

// Add creates a new port forward for the given session.
func (s *Service) Add(sessionName, forwardType string, localPort, remotePort int, bindAddr string) (*protocol.ForwardInfo, error) {
	sess, err := s.sessions.Get(sessionName)
	if err != nil {
		return nil, err
	}

	sshClient, err := sess.AwaitClient(sessionReadyTimeout)
	if err != nil {
		return nil, err
	}

	forwarder, err := NewForwarder(sshClient, forwardType, localPort, remotePort, bindAddr)
	if err != nil {
		return nil, err
	}

	forwarder.Session = sess.Name
	forwarder.owner = sess

	s.mu.Lock()
	if _, err := s.sessions.Resolve(sess.Name, sess.ID); err != nil {
		s.mu.Unlock()
		forwarder.Close()
		return nil, err
	}
	s.forwards[forwarder.ID] = forwarder
	s.mu.Unlock()

	if err := forwarder.Start(); err != nil {
		s.mu.Lock()
		delete(s.forwards, forwarder.ID)
		s.mu.Unlock()
		return nil, err
	}

	return &protocol.ForwardInfo{
		ID:         forwarder.ID,
		Session:    forwarder.Session,
		Type:       forwarder.Type,
		LocalPort:  forwarder.LocalPort,
		RemotePort: forwarder.RemotePort,
		BindAddr:   forwarder.BindAddr,
	}, nil
}

func defaultRemoteListenerFactory(client *ssh.Client, addr string) (net.Listener, error) {
	return client.Listen("tcp", addr)
}

// List returns all active port forwards.
func (s *Service) List() []*protocol.ForwardInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make([]*protocol.ForwardInfo, 0, len(s.forwards))
	for _, f := range s.forwards {
		result = append(result, &protocol.ForwardInfo{
			ID:         f.ID,
			Session:    f.Session,
			Type:       f.Type,
			LocalPort:  f.LocalPort,
			RemotePort: f.RemotePort,
			BindAddr:   f.BindAddr,
		})
	}
	return result
}

// Close shuts down a specific port forward. The ID may be a full UUID or an
// unambiguous prefix (the CLI displays 8-char prefixes).
func (s *Service) Close(forwardID string) error {
	if forwardID == "" {
		return fmt.Errorf("forward ID required")
	}

	s.mu.Lock()
	forwarder, ok := s.forwards[forwardID]
	if !ok {
		var matches []string
		for id := range s.forwards {
			if strings.HasPrefix(id, forwardID) {
				matches = append(matches, id)
			}
		}
		switch len(matches) {
		case 0:
			s.mu.Unlock()
			return fmt.Errorf("forward not found")
		case 1:
			forwardID = matches[0]
			forwarder = s.forwards[forwardID]
		default:
			s.mu.Unlock()
			return fmt.Errorf("forward ID %q is ambiguous (%d matches)", forwardID, len(matches))
		}
	}
	delete(s.forwards, forwardID)
	s.mu.Unlock()

	forwarder.Close()
	return nil
}

// RestartAll restarts all forwards belonging to a session after reconnect.
func (s *Service) RestartAll(owner *session.SSHSession, sshClient *ssh.Client) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, f := range s.forwards {
		if f.owner == owner {
			f.Restart(sshClient)
		}
	}
}

// CloseSession detaches listeners before closing them outside the registry
// lock. A later registration with the same name has a different owner.
func (s *Service) CloseSession(owner *session.SSHSession) {
	s.mu.Lock()
	var closing []*Forwarder
	for id, f := range s.forwards {
		if owner == nil || f.owner == owner {
			delete(s.forwards, id)
			closing = append(closing, f)
		}
	}
	s.mu.Unlock()
	for _, f := range closing {
		f.Close()
	}
}
