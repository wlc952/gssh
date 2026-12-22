package server

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"gssh/internal/audit"
	"gssh/internal/persist"
	"gssh/internal/portforward"
	"gssh/internal/protocol"
	"gssh/internal/reconnect"
	"gssh/internal/session"
	"gssh/internal/socketpath"
	"gssh/internal/task"
	"gssh/internal/transfer"

	"gssh/pkg/imsg"
)

func requestContext(payload []byte) (sessionName, taskID string) {
	var v struct {
		Name   string `json:"name"`
		TaskID string `json:"task_id"`
	}
	_ = json.Unmarshal(payload, &v)
	return v.Name, v.TaskID
}

func marshalRPCError(err error, sessionName, taskID string) []byte {
	payload, _ := json.Marshal(protocol.NewErrorPayload(err, sessionName, taskID))
	return payload
}

// Server is the core daemon that listens on a Unix socket and dispatches commands.
type Server struct {
	socketPath string
	listener   net.Listener
	sessions   *session.Manager
	jobs       *task.Manager
	storeLock  *os.File
	forwards   *portforward.Service
	transfer   *transfer.Service
	reconnect  *reconnect.Monitor
	persist    *persist.Store
	audit      *audit.Logger
	wg         sync.WaitGroup
	shutdown   chan struct{}
	stopOnce   sync.Once
	connMu     sync.Mutex
	activeConn map[net.Conn]struct{}
	taskMu     sync.Mutex
	activeTask map[string]taskHandle
	acceptMu   sync.Mutex
	stopping   bool
}

type taskHandle struct {
	info   protocol.TaskInfo
	conn   net.Conn
	cancel chan struct{}
}

// NewServer creates a new server instance.
func NewServer(socketPath string) *Server {
	sessions := session.NewManager()

	s := &Server{
		socketPath: socketPath,
		sessions:   sessions,
		forwards:   portforward.NewService(sessions),
		transfer:   transfer.NewService(sessions),
		persist:    persist.NewStore(),
		audit:      audit.NewLogger(),
		shutdown:   make(chan struct{}),
		activeConn: make(map[net.Conn]struct{}),
		activeTask: make(map[string]taskHandle),
	}

	// Reconnect monitor uses the actual forwards service.
	s.reconnect = reconnect.NewMonitor(sessions, s.forwards)

	return s
}

// Serialize startup with Stop and hold the store lock through the final
// task writes. Multiple clients may try to auto-start a daemon at once.
func (s *Server) startListening() (net.Listener, error) {
	s.acceptMu.Lock()
	defer s.acceptMu.Unlock()
	if s.stopping {
		return nil, net.ErrClosed
	}
	if err := socketpath.EnsureParentDir(s.socketPath); err != nil {
		return nil, err
	}
	dir, err := taskDir(s.socketPath)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	defer func() {
		if s.storeLock == nil {
			lock.Close()
		}
	}()
	if err = lockStore(lock); err != nil {
		return nil, fmt.Errorf("lock task store: %w", err)
	}
	if conn, err := net.DialTimeout("unix", s.socketPath, time.Second); err == nil {
		conn.Close()
		return nil, fmt.Errorf("daemon already listening at %s", s.socketPath)
	}
	if err = socketpath.RemoveIfOwnedSocket(s.socketPath); err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(s.socketPath, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	jobs, err := task.Open(dir, s.logExecAudit)
	if err != nil {
		listener.Close()
		return nil, err
	}
	s.listener, s.jobs, s.storeLock = listener, jobs, lock
	s.restoreState()
	s.jobs.Resume(s.sessions, s.reconnect.Watch)
	return listener, nil
}

func (s *Server) Start() error {
	listener, err := s.startListening()
	if err != nil {
		return err
	}
	for {
		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-s.shutdown:
				return nil // graceful shutdown
			default:
				log.Printf("[server] Accept error: %v", err)
				continue
			}
		}
		select {
		case <-s.shutdown:
			conn.Close()
			return nil
		default:
		}
		s.acceptMu.Lock()
		if s.stopping {
			s.acceptMu.Unlock()
			conn.Close()
			return nil
		}
		s.addConn(conn)
		s.wg.Add(1)
		s.acceptMu.Unlock()
		go s.handleConn(conn)
	}
}

// Stop performs graceful shutdown.
func (s *Server) Stop() error { return s.stop(nil) }

// Reply only after releasing the store lock. A client can immediately
// restart the daemon and observe the last committed task records.
func (s *Server) stop(reply net.Conn) error {
	s.stopOnce.Do(func() {
		log.Println("[server] Shutting down...")

		close(s.shutdown)
		s.acceptMu.Lock()
		s.stopping = true
		s.acceptMu.Unlock()

		// 1. Close listener
		if s.listener != nil {
			s.listener.Close()
		}

		// 2. Persist state
		states := persist.CollectState(s.sessions.List())
		if err := s.persist.Save(states); err != nil {
			log.Printf("[server] Failed to persist state: %v", err)
		}

		// 3. Stop command workers before tearing down their transports.
		if s.jobs != nil {
			s.jobs.Close()
		}
		s.sessions.KillAll()

		// 4. Drain active handlers. Connections can appear while shutdown is in progress,
		// so keep closing tracked conns until all handlers exit.
		waitDone := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(waitDone)
		}()
	drainLoop:
		for {
			s.closeActiveConns()
			select {
			case <-waitDone:
				break drainLoop
			case <-time.After(50 * time.Millisecond):
			}
		}

		// 5. Cleanup
		if s.storeLock != nil {
			s.storeLock.Close()
		}
		s.audit.Close()

		if reply != nil {
			_ = reply.SetWriteDeadline(time.Now().Add(time.Second))
			_ = imsg.WriteMessage(reply, imsg.NewImsg(protocol.MsgResult, []byte(`{"status":"stopped"}`)))
		}
		log.Println("[server] Shutdown complete")
	})

	return nil
}

func (s *Server) handleConn(conn net.Conn) {
	var stop bool
	defer func() {
		s.removeConn(conn)
		s.wg.Done()
		if stop {
			s.stop(conn)
		}
		conn.Close()
	}()

	msg, err := imsg.ReadMessage(conn)
	if err != nil {
		return
	}
	if msg.Type == protocol.MsgHello {
		hello, _ := result(map[string]int{"revision": protocol.Revision})
		if err := imsg.WriteMessage(conn, hello); err != nil {
			return
		}
		msg, err = imsg.ReadMessage(conn)
		if err != nil {
			return
		}
	}
	sessionName, taskID := requestContext(msg.Payload)
	var response *imsg.Imsg
	switch msg.Type {
	case protocol.MsgStop:
		stop = true
		return
	case protocol.MsgSCP:
		s.handleSCPRequest(conn, msg, sessionName, taskID)
		return
	case protocol.MsgSubmit, protocol.MsgLogs, protocol.MsgWait:
		response, err = s.command(conn, msg)
	default:
		response, err = s.dispatch(msg)
	}
	if err == nil && len(response.Payload) > imsg.MaxPayloadSize {
		err = fmt.Errorf("response exceeds %d bytes, narrow the request", imsg.MaxPayloadSize)
	}
	if err != nil {
		response = imsg.NewImsg(protocol.MsgError, marshalRPCError(err, sessionName, taskID))
	}
	_ = imsg.WriteMessage(conn, response)
}

func (s *Server) handleSCPRequest(conn net.Conn, msg *imsg.Imsg, sessionName, taskID string) {
	var params protocol.SCPParams
	if err := protocol.DecodePayload(msg.Payload, &params); err != nil {
		errPayload := marshalRPCError(err, sessionName, taskID)
		_ = imsg.WriteMessage(conn, imsg.NewImsg(protocol.MsgError, errPayload))
		return
	}
	if params.Timeout < 0 || params.Timeout > protocol.MaxSeconds {
		err := fmt.Errorf("invalid transfer timeout %d: must be zero or positive seconds", params.Timeout)
		errPayload := marshalRPCError(err, sessionName, taskID)
		_ = imsg.WriteMessage(conn, imsg.NewImsg(protocol.MsgError, errPayload))
		return
	}

	cancel, err := s.registerTask(params.TaskID, conn, params.Name)
	if err != nil {
		errPayload := marshalRPCError(err, sessionName, taskID)
		_ = imsg.WriteMessage(conn, imsg.NewImsg(protocol.MsgError, errPayload))
		return
	}
	done := make(chan struct{})
	monitorDone := make(chan struct{})
	go monitorConnDisconnect(conn, cancel, done, monitorDone)

	response, err := s.transferSCP(params, cancel)
	close(done)
	<-monitorDone
	s.unregisterTask(params.TaskID, conn)
	if err != nil {
		errPayload := marshalRPCError(err, sessionName, taskID)
		response = imsg.NewImsg(protocol.MsgError, errPayload)
	}
	if response == nil {
		return
	}
	if len(response.Payload) > imsg.MaxPayloadSize {
		errPayload := marshalRPCError(fmt.Errorf("response exceeds %d bytes", imsg.MaxPayloadSize), sessionName, taskID)
		response = imsg.NewImsg(protocol.MsgError, errPayload)
	}
	_ = imsg.WriteMessage(conn, response)
}

func (s *Server) transferSCP(params protocol.SCPParams, cancel chan struct{}) (*imsg.Imsg, error) {
	var timedOut atomic.Bool
	var timer *time.Timer
	if params.Timeout > 0 {
		timer = time.AfterFunc(time.Duration(params.Timeout)*time.Second, func() {
			timedOut.Store(true)
			closeCancel(cancel)
		})
	}

	var result *protocol.TransferResult
	var err error
	if params.IsUpload {
		result, err = s.transfer.UploadCancelable(params.Name, params.Source, params.Dest, cancel)
	} else {
		result, err = s.transfer.DownloadCancelable(params.Name, params.Source, params.Dest, cancel)
	}
	if timer != nil && !timer.Stop() {
		timedOut.Store(true)
	}
	if timedOut.Load() {
		timeoutErr := fmt.Errorf("transfer timed out after %d seconds", params.Timeout)
		if result == nil {
			err = timeoutErr
		} else {
			result.Success = false
			result.Message = timeoutErr.Error()
		}
	}
	if err != nil {
		s.logTransferAudit(params.Name, "scp", params.Source+" -> "+params.Dest, err, nil)
		return nil, err
	}
	s.logTransferAudit(params.Name, "scp", params.Source+" -> "+params.Dest, nil, result)
	payload, err := protocol.EncodePayload(result)
	if err != nil {
		return nil, fmt.Errorf("failed to encode transfer result: %w", err)
	}
	return imsg.NewImsg(protocol.MsgResult, payload), nil
}

func (s *Server) dispatch(msg *imsg.Imsg) (*imsg.Imsg, error) {
	switch msg.Type {
	case protocol.MsgCancel:
		var params protocol.CancelParams
		if err := protocol.DecodePayload(msg.Payload, &params); err != nil {
			return nil, fmt.Errorf("invalid params: %w", err)
		}
		if params.TaskID == "" {
			return nil, fmt.Errorf("task_id is required")
		}
		if s.cancelTask(params.TaskID) {
			return result(map[string]string{"task_id": params.TaskID, "status": "cancelling"})
		}
		if s.jobs != nil {
			j, err := s.jobs.Get(params.TaskID)
			if err != nil {
				return nil, err
			}
			if !j.Cancel() {
				return nil, protocol.Errorf(protocol.TaskBusy, "task has already finished")
			}
			return result(map[string]string{"task_id": params.TaskID, "status": "cancelling"})
		}
		return nil, protocol.Errorf(protocol.TaskNotFound, "task not found")
	case protocol.MsgTaskList:
		return s.listTasks(msg.Payload)
	case protocol.MsgTask, protocol.MsgForget:
		var q protocol.TaskQuery
		if err := json.Unmarshal(msg.Payload, &q); err != nil {
			return nil, err
		}
		if msg.Type == protocol.MsgForget {
			if err := s.jobs.Delete(q.TaskID, q.LocalOnly); err != nil {
				return nil, err
			}
			return result(map[string]string{"task_id": q.TaskID, "status": "forgotten"})
		}
		s.taskMu.Lock()
		transfer, active := s.activeTask[q.TaskID]
		s.taskMu.Unlock()
		if active {
			return result(transfer.info)
		}
		j, err := s.jobs.Get(q.TaskID)
		if err != nil {
			return nil, err
		}
		return result(j.Info())
	case protocol.MsgPing:
		return imsg.NewImsg(protocol.MsgPong, []byte(`{"status":"ok"}`)), nil

	case protocol.MsgConnect:
		var params protocol.ConnectParams
		if err := protocol.DecodePayload(msg.Payload, &params); err != nil {
			return nil, fmt.Errorf("invalid params: %w", err)
		}
		if params.Timeout < 0 || params.Timeout > protocol.MaxSeconds {
			return nil, fmt.Errorf("invalid connection timeout %d: must be zero or positive seconds", params.Timeout)
		}
		sess, err := s.sessions.ConnectSSHWithTimeout(params.Name, params.User, params.Host, params.Port, params.Password, params.KeyPath, params.Timeout, params.ProxyJump)
		if err != nil {
			s.audit.Log(audit.Entry{Action: "connect", Result: "error", Detail: err.Error()})
			return nil, err
		}
		// Start reconnect monitor for SSH sessions
		s.reconnect.Watch(sess)
		s.audit.Log(audit.Entry{Session: sess.GetName(), Action: "connect", Result: "success"})
		info := sessionToInfo(sess)
		payload, _ := protocol.EncodePayload(info)
		return imsg.NewImsg(protocol.MsgResult, payload), nil

	case protocol.MsgLocal:
		var params protocol.LocalParams
		if err := protocol.DecodePayload(msg.Payload, &params); err != nil {
			return nil, fmt.Errorf("invalid params: %w", err)
		}
		sess, err := s.sessions.ConnectLocal(params.Name)
		if err != nil {
			return nil, err
		}
		info := sessionToInfo(sess)
		payload, _ := protocol.EncodePayload(info)
		return imsg.NewImsg(protocol.MsgResult, payload), nil

	case protocol.MsgKill:
		var params protocol.KillParams
		if err := protocol.DecodePayload(msg.Payload, &params); err != nil {
			return nil, fmt.Errorf("invalid params: %w", err)
		}
		s.reconnect.StopWatch(params.Name)
		err := s.sessions.Kill(params.Name)
		if err != nil {
			return nil, err
		}
		s.audit.Log(audit.Entry{Session: params.Name, Action: "kill", Result: "success"})
		return imsg.NewImsg(protocol.MsgResult, []byte(`{"status":"killed"}`)), nil

	case protocol.MsgList:
		sessions := s.sessions.List()
		infos := make([]protocol.SessionInfo, len(sessions))
		for i, sess := range sessions {
			infos[i] = sessionToInfo(sess)
		}
		payload, _ := protocol.EncodePayload(infos)
		return imsg.NewImsg(protocol.MsgResult, payload), nil

	case protocol.MsgUse:
		var params protocol.UseParams
		if err := protocol.DecodePayload(msg.Payload, &params); err != nil {
			return nil, fmt.Errorf("invalid params: %w", err)
		}
		// Check status before Use to decide if reconnect monitor is needed
		sess, _ := s.sessions.Get(params.Name)
		wasOffline := false
		if sess != nil && !sess.IsLocal() {
			status := sess.(*session.SSHSession).GetStatus()
			wasOffline = status == session.StatusOffline || status == session.StatusDisconnected
		}

		err := s.sessions.Use(params.Name, params.Password, params.KeyPath)
		if err != nil {
			return nil, err
		}
		// Only register reconnect monitor if session was offline/disconnected before Use
		if wasOffline {
			sess, _ = s.sessions.Get(params.Name)
			if sess != nil && !sess.IsLocal() {
				s.reconnect.Watch(sess.(*session.SSHSession))
			}
		}
		return imsg.NewImsg(protocol.MsgResult, []byte(`{"status":"ok"}`)), nil

	case protocol.MsgForward:
		var params protocol.ForwardParams
		if err := protocol.DecodePayload(msg.Payload, &params); err != nil {
			return nil, fmt.Errorf("invalid params: %w", err)
		}
		info, err := s.forwards.Add(params.Name, params.Type, params.LocalPort, params.RemotePort, params.BindAddr)
		if err != nil {
			return nil, err
		}
		payload, _ := protocol.EncodePayload(info)
		return imsg.NewImsg(protocol.MsgResult, payload), nil

	case protocol.MsgForwards:
		forwards := s.forwards.List()
		payload, _ := protocol.EncodePayload(forwards)
		return imsg.NewImsg(protocol.MsgResult, payload), nil

	case protocol.MsgForwardClose:
		var params protocol.ForwardCloseParams
		if err := protocol.DecodePayload(msg.Payload, &params); err != nil {
			return nil, fmt.Errorf("invalid params: %w", err)
		}
		err := s.forwards.Close(params.ID)
		if err != nil {
			return nil, err
		}
		return imsg.NewImsg(protocol.MsgResult, []byte(`{"status":"closed"}`)), nil

	default:
		return nil, fmt.Errorf("unknown message type: %d", msg.Type)
	}
}

func (s *Server) logTransferAudit(sessionName, action, command string, err error, result *protocol.TransferResult) {
	if err != nil {
		s.audit.Log(audit.Entry{Session: sessionName, Action: action, Command: command, Result: "error", Detail: err.Error()})
		return
	}

	resultStr := "success"
	detail := ""
	if result != nil && !result.Success {
		resultStr = "error"
		detail = result.Message
	}
	s.audit.Log(audit.Entry{Session: sessionName, Action: action, Command: command, Result: resultStr, Detail: detail})
}

func sessionToInfo(sess session.Session) protocol.SessionInfo {
	port := 0
	if !sess.IsLocal() {
		sshSess := sess.(*session.SSHSession)
		port = sshSess.Port
	}

	return protocol.SessionInfo{
		Name:      sess.GetName(),
		Type:      sess.GetType(),
		Host:      sess.GetHost(),
		User:      sess.GetUser(),
		Port:      port,
		Status:    string(sess.GetStatus()),
		CreatedAt: sess.GetCreatedAt().Unix(),
	}
}

func (s *Server) restoreState() {
	states, err := s.persist.Load()
	if err != nil {
		log.Printf("[server] Failed to load state: %v", err)
		return
	}

	if len(states) == 0 {
		return
	}

	log.Printf("[server] Restoring %d sessions from state", len(states))
	for _, state := range states {
		if state.Type == "local" {
			s.sessions.ConnectLocal(state.Name)
			continue
		}

		// SSH sessions: register as offline, then auto-reconnect in the
		// background when non-interactive auth is available (explicit key,
		// or default key material via agent/default key files). Password-only
		// sessions stay offline (passwords are never persisted) until the
		// agent runs `gssh use <name> --password-stdin`.
		s.sessions.RegisterOfflineSession(
			state.Name, state.User, state.Host, state.Port,
			state.KeyPath, time.Unix(state.CreatedAt, 0), state.ProxyJump,
		)
		// state.KeyPath check keeps pre-auto_reconnect state files working.
		if state.AutoReconnect || state.KeyPath != "" {
			go func(name string) {
				sess, err := s.sessions.Reconnect(name)
				if err != nil {
					log.Printf("[server] Auto-reconnect of restored session %s failed: %v", name, err)
					return
				}
				s.reconnect.Watch(sess)
				log.Printf("[server] Restored session %s via key auth", name)
			}(state.Name)
		}
	}
}

func (s *Server) addConn(conn net.Conn) {
	s.connMu.Lock()
	s.activeConn[conn] = struct{}{}
	s.connMu.Unlock()
}

func (s *Server) removeConn(conn net.Conn) {
	s.connMu.Lock()
	delete(s.activeConn, conn)
	s.connMu.Unlock()
}

func (s *Server) closeActiveConns() {
	s.connMu.Lock()
	conns := make([]net.Conn, 0, len(s.activeConn))
	for conn := range s.activeConn {
		conns = append(conns, conn)
	}
	s.connMu.Unlock()

	for _, conn := range conns {
		conn.Close()
	}
}

func (s *Server) registerTask(id string, conn net.Conn, name string) (chan struct{}, error) {
	cancel := make(chan struct{})
	if id == "" {
		return cancel, nil
	}
	s.taskMu.Lock()
	if s.jobs != nil {
		if _, err := s.jobs.Get(id); err == nil {
			s.taskMu.Unlock()
			return nil, protocol.Errorf(protocol.DuplicateTask, "task ID %q is already reserved", id)
		}
	}
	if _, exists := s.activeTask[id]; exists {
		s.taskMu.Unlock()
		return nil, fmt.Errorf("task ID %q is already active", id)
	}
	s.activeTask[id] = taskHandle{conn: conn, cancel: cancel, info: protocol.TaskInfo{
		TaskID: id, Session: name, Kind: "transfer", Status: protocol.Running, CreatedAt: time.Now().UTC(),
	}}
	s.taskMu.Unlock()
	return cancel, nil
}

func (s *Server) unregisterTask(id string, conn net.Conn) {
	if id == "" {
		return
	}
	s.taskMu.Lock()
	if current, ok := s.activeTask[id]; ok && current.conn == conn {
		delete(s.activeTask, id)
	}
	s.taskMu.Unlock()
}

func (s *Server) cancelTask(id string) bool {
	s.taskMu.Lock()
	handle, ok := s.activeTask[id]
	s.taskMu.Unlock()
	if !ok {
		return false
	}
	// Keep the ID reserved until the transfer handler releases its channel.
	closeCancel(handle.cancel)
	_ = handle.conn.Close()
	return true
}

// monitorConnDisconnect watches an otherwise idle task connection for client
// closure. Task handlers are busy executing and do not read from the connection;
// without this watcher a quiet operation could outlive its client.
// Short read deadlines let us poll for completion without permanently
// affecting the connection's normal read loop.
func monitorConnDisconnect(conn net.Conn, cancel chan struct{}, done <-chan struct{}, monitorDone chan<- struct{}) {
	defer func() {
		_ = conn.SetReadDeadline(time.Time{})
		close(monitorDone)
	}()
	buf := make([]byte, 1)
	for {
		select {
		case <-done:
			return
		default:
		}
		_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		_, err := conn.Read(buf)
		if err == nil {
			// No request is expected while a stream is active. Ignore any
			// incidental byte and continue watching for closure.
			continue
		}
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			continue
		}
		closeCancel(cancel)
		return
	}
}

// closeCancel closes a task cancellation channel exactly once. Cancellation
// may race between an explicit gssh cancel request and connection teardown.
func closeCancel(ch chan struct{}) {
	defer func() { _ = recover() }()
	close(ch)
}
