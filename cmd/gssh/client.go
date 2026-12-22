package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"gssh/internal/protocol"
	"gssh/internal/socketpath"
	"gssh/pkg/imsg"
)

const rpcTimeout = 10 * time.Second

// connectRPCTimeout covers SSH dial (up to 10s) plus auth round-trips for
// commands that may establish a connection (connect, use-with-reconnect).
const connectRPCTimeout = 30 * time.Second

// connectRPCDeadline gives the RPC enough time for the requested SSH
// handshake plus a small response margin. A zero timeout retains the default.
func connectRPCDeadline(timeoutSeconds int) time.Duration {
	if timeoutSeconds <= 0 {
		return connectRPCTimeout
	}
	deadline := time.Duration(timeoutSeconds)*time.Second + socketDeadlineBuffer
	if deadline < connectRPCTimeout {
		return connectRPCTimeout
	}
	return deadline
}

// socketDeadlineBuffer is the extra time added on top of the user-specified
// command timeout to give the server room to finish and respond before the
// client socket deadline fires.
const socketDeadlineBuffer = 30 * time.Second

func transferRPCDeadline(timeoutSeconds int) time.Duration {
	if timeoutSeconds <= 0 {
		return 0
	}
	return time.Duration(timeoutSeconds)*time.Second + socketDeadlineBuffer
}

// daemonReadyTimeout is how long to wait for a freshly spawned daemon to
// accept connections.
const daemonReadyTimeout = 5 * time.Second

// RPCError preserves the daemon's structured error envelope while remaining
// printable through the existing CLI error path.
type RPCError struct{ Payload protocol.ErrorPayload }

func (e *RPCError) Error() string {
	if e == nil {
		return "RPC error"
	}
	return fmt.Sprintf("RPC error: %s", e.Payload.Message)
}

// dialOnce attempts one connection to the daemon, validating the socket and
// verifying peer credentials.
func dialOnce() (net.Conn, error) {
	if err := socketpath.Validate(socketPath); err != nil {
		return nil, err
	}
	conn, err := net.DialTimeout("unix", socketPath, rpcTimeout)
	if err != nil {
		return nil, err
	}
	if err := verifyDaemonPeer(conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// isRecoverableDialError reports whether the daemon is simply not running
// (missing or stale socket), as opposed to a security/permissions failure.
func isRecoverableDialError(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

// dialDaemon connects to the daemon, transparently starting it when allowed
// and the socket is missing or stale.
func dialDaemon() (net.Conn, error) {
	conn, err := dialOnce()
	if err == nil {
		return conn, nil
	}
	if !allowAutoStart {
		return nil, fmt.Errorf("failed to connect to daemon (is it running?): %w", err)
	}
	if !isRecoverableDialError(err) {
		return nil, err
	}

	if serr := startDaemon(); serr != nil {
		return nil, fmt.Errorf("failed to start daemon: %w", serr)
	}
	return waitForDaemon()
}

// startDaemon spawns `gssh server` as a detached process with output
// redirected to the daemon log file.
func startDaemon() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}

	logPath := daemonLogPath()
	if err := os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
		return err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer logFile.Close()

	devNull, err := os.OpenFile(os.DevNull, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()

	cmd := exec.Command(self, "server", "-S", socketPath)
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	setDetachAttrs(cmd)
	return cmd.Start()
}

// waitForDaemon polls until the daemon accepts connections.
func waitForDaemon() (net.Conn, error) {
	deadline := time.Now().Add(daemonReadyTimeout)
	var lastErr error
	for {
		conn, err := dialOnce()
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("daemon did not become ready (see %s): %w", daemonLogPath(), lastErr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func daemonLogPath() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".gssh", "server.log")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("gssh-%d-server.log", os.Getuid()))
}

// sendRequest sends an RPC request and waits for a response using the default
// rpcTimeout for both connection and response.
func sendRequest(method uint16, params interface{}) ([]byte, error) {
	return sendRequestWithTimeout(method, params, rpcTimeout)
}

func sendRequestWithTimeout(method uint16, params interface{}, deadline time.Duration) ([]byte, error) {
	conn, err := checkedDial(method)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return sendRequestOnConn(conn, method, params, deadline)
}

func sendRequestOnConn(conn net.Conn, method uint16, params interface{}, deadline time.Duration) ([]byte, error) {
	return exchange(conn, method, params, deadline, nil)
}

func exchange(conn net.Conn, method uint16, params any, deadline time.Duration, chunk func([]byte) error) ([]byte, error) {
	if deadline > 0 {
		if err := conn.SetDeadline(time.Now().Add(deadline)); err != nil {
			return nil, fmt.Errorf("failed to set RPC deadline: %w", err)
		}
	}

	var payload []byte
	var err error
	if params != nil {
		payload, err = protocol.EncodePayload(params)
		if err != nil {
			return nil, fmt.Errorf("failed to encode params: %w", err)
		}
	} else {
		payload = []byte{}
	}

	msg := imsg.NewImsg(method, payload)
	if err := imsg.WriteMessage(conn, msg); err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}

	for {
		resp, err := imsg.ReadMessage(conn)
		if err != nil {
			return nil, fmt.Errorf("failed to read response: %w", err)
		}

		if resp.Type == protocol.MsgError {
			var errPayload protocol.ErrorPayload
			if err := json.Unmarshal(resp.Payload, &errPayload); err != nil {
				return nil, fmt.Errorf("RPC error (unparseable)")
			}
			return nil, &RPCError{Payload: errPayload}
		}

		if resp.Type == protocol.MsgPage && chunk != nil {
			if err := chunk(resp.Payload); err != nil {
				return nil, err
			}
			continue
		}
		if resp.Type != protocol.MsgResult && resp.Type != protocol.MsgPong {
			return nil, fmt.Errorf("unexpected reply %d", resp.Type)
		}
		return resp.Payload, nil
	}
}

// Send no command payload until the daemon confirms the RPC revision on
// this connection. Stop stays available for replacing an older daemon.
func checkedDial(method uint16) (net.Conn, error) {
	conn, err := dialDaemon()
	if err != nil || method == protocol.MsgStop {
		return conn, err
	}
	if err = negotiate(conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func negotiate(conn net.Conn) error {
	b, err := sendRequestOnConn(conn, protocol.MsgHello, nil, rpcTimeout)
	var hello struct {
		Revision int `json:"revision"`
	}
	if err != nil || json.Unmarshal(b, &hello) != nil || hello.Revision != protocol.Revision {
		return &RPCError{Payload: protocol.ErrorPayload{Code: protocol.Incompatible, Message: "incompatible daemon, finish active work then run gssh stop and retry"}}
	}
	return conn.SetDeadline(time.Time{})
}
