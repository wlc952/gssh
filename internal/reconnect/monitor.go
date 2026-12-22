package reconnect

import (
	"log"
	"sync"
	"time"

	"gssh/internal/portforward"
	"gssh/internal/session"
)

// Monitor watches SSH sessions for disconnection and reconnects with exponential backoff.
type Monitor struct {
	sessions *session.Manager
	forwards *portforward.Service
	watched  map[string]watchCtx
	mu       sync.Mutex
}

type watchCtx struct {
	owner   *session.SSHSession
	cancel  chan struct{}
	backoff time.Duration
}

const (
	monitorInterval = 5 * time.Second
	initialBackoff  = 5 * time.Second
	maxBackoff      = 5 * time.Minute
	backoffFactor   = 2
)

// NewMonitor creates a new reconnect monitor.
func NewMonitor(sessions *session.Manager, forwards *portforward.Service) *Monitor {
	return &Monitor{
		sessions: sessions,
		forwards: forwards,
		watched:  make(map[string]watchCtx),
	}
}

// Watch starts monitoring an SSH session for disconnection.
func (m *Monitor) Watch(sess *session.SSHSession) {
	m.mu.Lock()
	if current, err := m.sessions.Get(sess.Name); err != nil || current != sess {
		m.mu.Unlock()
		return
	}
	if prior, ok := m.watched[sess.Name]; ok {
		if prior.owner == sess {
			m.mu.Unlock()
			return
		}
		close(prior.cancel)
	}
	ctx := watchCtx{
		owner:   sess,
		cancel:  make(chan struct{}),
		backoff: initialBackoff,
	}
	m.watched[sess.Name] = ctx
	m.mu.Unlock()

	go m.monitorLoop(sess, ctx)
}

// StopWatch stops monitoring a session.
func (m *Monitor) StopWatch(sess *session.SSHSession) {
	name := sess.Name
	m.mu.Lock()
	ctx, ok := m.watched[name]
	if ok && (ctx.owner == sess || ctx.owner == nil) {
		close(ctx.cancel)
		delete(m.watched, name)
	}
	m.mu.Unlock()
}

func (m *Monitor) monitorLoop(sess *session.SSHSession, ctx watchCtx) {
	delay := monitorInterval

	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.cancel:
			timer.Stop()
			return
		case <-timer.C:
			delay = m.checkAndReconnect(sess, &ctx)
		}
	}
}

func (m *Monitor) checkAndReconnect(sess *session.SSHSession, ctx *watchCtx) time.Duration {
	status := sess.GetStatus()
	if status == session.StatusDisconnected {
		m.StopWatch(sess)
		return monitorInterval
	}
	if status == session.StatusConnecting || status == session.StatusReconnecting {
		return monitorInterval
	}

	client := sess.GetClient()
	if client != nil && client.IsAlive() {
		ctx.backoff = initialBackoff
		return monitorInterval
	}

	name := sess.Name
	log.Printf("[reconnect] Session %s appears dead, reconnecting", name)

	// Delegate to the manager's serialized reconnect path: it closes the old
	// client, dials with stored credentials, and re-validates registration
	// before adopting the new one.
	if err := m.sessions.Refresh(sess, client); err != nil {
		log.Printf("[reconnect] Failed to reconnect %s: %v (backoff: %v)", name, err, ctx.backoff)
		delay := ctx.backoff
		ctx.backoff = min(ctx.backoff*time.Duration(backoffFactor), maxBackoff)
		return delay
	}

	ctx.backoff = initialBackoff

	if m.forwards != nil {
		m.forwards.RestartAll(sess, sess.GetSSHClient())
	}

	log.Printf("[reconnect] Session %s reconnected successfully", name)
	return monitorInterval
}
