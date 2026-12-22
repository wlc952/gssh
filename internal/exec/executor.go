// Package exec runs a command once on a pinned session. The task manager
// owns the deadline, cancellation, output storage and durable state.
package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"

	"golang.org/x/crypto/ssh"
	"gssh/internal/protocol"
	"gssh/internal/session"
	"gssh/internal/shellquote"
)

type Outcome struct {
	ExitCode   *int
	Err        error
	NotStarted bool // proven failure before dispatch
	Uncertain  bool // SSH may have accepted the command, no exit status
}

func beforeStart(err error) Outcome { return Outcome{Err: err, NotStarted: true} }
func exited(code int) Outcome       { return Outcome{ExitCode: &code} }

// A nil target is an explicit one-shot local command.
func Run(ctx context.Context, target session.Session, p protocol.ExecParams, started func(), stdout, stderr io.Writer) Outcome {
	if target == nil || target.IsLocal() {
		cmd := exec.CommandContext(ctx, "/bin/bash", "-c", p.Command)
		cmd.Dir = p.Cwd
		cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(p.Stdin), stdout, stderr
		configureProcessGroup(cmd)
		cmd.Cancel = func() error { killProcessGroup(cmd); return nil }
		cmd.WaitDelay = time.Second
		if err := cmd.Start(); err != nil {
			return beforeStart(err)
		}
		started()
		err := cmd.Wait()
		if err == nil {
			return exited(0)
		}
		var status *exec.ExitError
		if errors.As(err, &status) && status.ExitCode() >= 0 {
			return exited(status.ExitCode())
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return Outcome{Err: err}
	}

	client, err := target.(*session.SSHSession).AwaitClientCancelable(20*time.Second, ctx.Done())
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return beforeStart(err)
	}
	return remote(ctx, client, p, started, stdout, stderr)
}

// NewSession can block on a stalled connection. Give ownership of a late
// channel to the opener so it can never start a command after cancellation.
func openSession(ctx context.Context, client *ssh.Client) (*ssh.Session, error) {
	type result struct {
		s   *ssh.Session
		err error
	}
	ready := make(chan result)
	go func() {
		s, err := client.NewSession()
		select {
		case ready <- result{s, err}:
		case <-ctx.Done():
			if s != nil {
				_ = s.Close()
			}
		}
	}()
	select {
	case r := <-ready:
		return r.s, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func remote(ctx context.Context, client *ssh.Client, p protocol.ExecParams, started func(), stdout, stderr io.Writer) Outcome {
	s, err := openSession(ctx, client)
	if err != nil {
		return beforeStart(err)
	}
	command := p.Command
	if p.Cwd != "" {
		command = "cd -- " + shellquote.Quote(p.Cwd) + " || exit $?\n" + command
	}
	s.Stdin, s.Stdout, s.Stderr = bytes.NewReader(p.Stdin), stdout, stderr
	done := make(chan Outcome, 1)
	go func() {
		defer s.Close()
		if ctx.Err() != nil {
			done <- beforeStart(ctx.Err())
			return
		}
		// Resolve bash via PATH, including hosts with a nonstandard prefix.
		if err := s.Start("bash -c " + shellquote.Quote(command)); err != nil {
			// x/crypto/ssh can include the whole command in its rejection error.
			// Never persist command strings or environment values in task.json.
			done <- Outcome{Err: errors.New("SSH start acknowledgement unavailable"), Uncertain: true}
			return
		}
		started()
		err := s.Wait()
		var status *ssh.ExitError
		switch {
		case err == nil:
			done <- exited(0)
		case errors.As(err, &status) && status.ExitStatus() >= 0:
			done <- exited(status.ExitStatus())
		default:
			done <- Outcome{Err: fmt.Errorf("SSH exit status unavailable: %w", err), Uncertain: true}
		}
	}()
	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		// A signal or a channel close alone does not prove remote termination.
		go func() { _ = s.Signal(ssh.SIGKILL); _ = s.Close() }()
		select {
		case result := <-done:
			if !result.Uncertain {
				return result
			}
		case <-time.After(500 * time.Millisecond):
		}
		return Outcome{Err: fmt.Errorf("%w, remote termination unconfirmed", ctx.Err()), Uncertain: true}
	}
}
