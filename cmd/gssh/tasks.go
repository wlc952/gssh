package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gssh/internal/protocol"
)

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// Accept either "logs id --tail 10" or "logs --tail 10 id" for commands
// with exactly one positional argument. Never reorder command arguments.
func flagsFirst(args []string) []string {
	if len(args) > 1 && !strings.HasPrefix(args[0], "-") {
		return append(append([]string{}, args[1:]...), args[0])
	}
	return args
}

func parseSize(s string) (int, error) {
	s = strings.ToUpper(s)
	mult := 1
	if strings.HasSuffix(s, "K") {
		mult = 1024
		s = strings.TrimSuffix(s, "K")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || n > protocol.MaxOutput/mult {
		return 0, fmt.Errorf("expected 1..%d bytes or a K suffix", protocol.MaxOutput)
	}
	return n * mult, nil
}

func outputFlags(fs *flag.FlagSet, opts *protocol.OutputOptions) {
	fs.Func("max-output", "Output byte limit (default 64K, max 512K)", func(s string) error {
		n, err := parseSize(s)
		opts.MaxOutput = n
		return err
	})
	fs.IntVar(&opts.Tail, "tail", 0, "Return up to N final lines per stream")
}

type sshFlags struct {
	port, timeout   int
	key             string
	passwordStdin   bool
	portSet, keySet bool
}

func (f *sshFlags) bind(fs *flag.FlagSet) {
	fs.IntVar(&f.port, "p", 22, "SSH port")
	fs.StringVar(&f.key, "i", "", "SSH identity file")
	fs.BoolVar(&f.passwordStdin, "password-stdin", false, "Read SSH password from stdin")
	fs.IntVar(&f.timeout, "connect-timeout", 10, "SSH handshake timeout in seconds")
}

func (f *sshFlags) validate(fs *flag.FlagSet) error {
	f.portSet, f.keySet = flagWasSet(fs, "p"), flagWasSet(fs, "i")
	if err := validatePort(f.port); err != nil {
		return err
	}
	return validateTimeout(f.timeout)
}

func (f sshFlags) connect(dest, name, password string) (protocol.SessionInfo, error) {
	var info protocol.SessionInfo
	user, host, err := parseDestination(dest)
	if err != nil {
		return info, err
	}
	host, user, port, key, jump := applySSHConfig(host, user, f.port, f.key, strings.Contains(dest, "@"), f.portSet, f.keySet)
	if name == "" && !strings.Contains(dest, "@") && host != dest {
		name = dest
	}
	if key != "" && !strings.HasPrefix(key, "~") {
		key, err = filepath.Abs(key)
		if err != nil {
			return info, err
		}
	}
	params := protocol.ConnectParams{Name: name, User: user, Host: host, Port: port, Password: password, KeyPath: key, ProxyJump: jump, Timeout: f.timeout}
	data, err := sendRequestWithTimeout(protocol.MsgConnect, params, connectRPCDeadline(f.timeout))
	if err != nil {
		return info, err
	}
	err = json.Unmarshal(data, &info)
	return info, err
}

func handleExecution(mode, dest string, args []string) error {
	fs := newFlags(mode)
	var p protocol.ExecParams
	var ssh sshFlags
	var raw, stdin, compact bool
	var file string
	var env envFlags
	p.Local = mode == "run"
	if !p.Local {
		fs.StringVar(&p.Name, "n", "", "Session name")
	}
	if mode == "connect" || dest != "" {
		ssh.bind(fs)
	}
	if mode == "connect" {
		args = flagsFirst(args)
	} else {
		fs.StringVar(&p.TaskID, "task-id", "", "Stable user-provided task ID")
		fs.StringVar(&p.Cwd, "cwd", "", "Working directory")
		fs.IntVar(&p.Timeout, "t", 0, "Command timeout in seconds")
		if !p.Local {
			fs.BoolVar(&p.Persist, "persist", false, "Keep running independently on the remote host")
		}
		fs.BoolVar(&p.NoLog, "no-log", false, "Return one foreground result without retaining output")
		fs.BoolVar(&p.Detach, "detach", false, "Submit a background task")
		fs.BoolVar(&p.Stream, "stream", false, "Stream raw output")
		fs.BoolVar(&raw, "raw", false, "Raw output")
		fs.BoolVar(&compact, "compact", false, "Small JSON result")
		fs.Bool("json", false, "JSON output (default)")
		fs.BoolVar(&stdin, "stdin", false, "Read command stdin")
		fs.StringVar(&file, "stdin-file", "", "Read command stdin from file")
		fs.Var(&env, "e", "Environment KEY=VALUE")
		fs.Var(&env, "env", "Environment KEY=VALUE")
		outputFlags(fs, &p.OutputOptions)
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if mode == "connect" {
		if fs.NArg() != 1 {
			return fmt.Errorf("expected one SSH destination")
		}
		dest = fs.Arg(0)
	}
	if mode == "exec" {
		if err := requireTarget(p.Name); err != nil {
			return err
		}
	}
	connectOnly := mode == "connect" || (dest != "" && fs.NArg() == 0)
	if !connectOnly {
		if fs.NArg() == 0 || joinCommandArgs(fs.Args()) == "" {
			return fmt.Errorf("command required")
		}
		if p.Persist {
			if stdin || file != "" {
				return fmt.Errorf("--persist does not accept command stdin")
			}
			p.Detach = true
		}
		if compact && (p.Detach || p.Stream || raw) {
			return fmt.Errorf("--compact requires a foreground JSON result")
		}
		if p.NoLog && (p.Detach || p.Stream) {
			return fmt.Errorf("--no-log requires a foreground result")
		}
		if p.Detach && (raw || p.Stream || p.Tail != 0 || p.MaxOutput != 0) || p.Stream && (p.Tail != 0 || p.MaxOutput != 0) {
			return fmt.Errorf("use output limits with foreground results or logs, and --detach without --stream or --raw")
		}
		if ssh.passwordStdin && stdin {
			return fmt.Errorf("SSH password and command input cannot share stdin")
		}
		if err := validateTimeout(p.Timeout); err != nil {
			return err
		}
		if err := p.OutputOptions.Validate(); err != nil {
			return err
		}
		p.TaskID = taskOrNew(p.TaskID)
		if !protocol.ValidID(p.TaskID) {
			return fmt.Errorf("invalid task ID (1-96 letters, digits, dots, underscores or dashes, start with a letter or digit)")
		}
		input, err := readCommandStdin(stdin, file)
		if err != nil {
			return err
		}
		p.Stdin = input
		p.Command = withEnv(joinCommandArgs(fs.Args()), env)
		if p.Local {
			p.Cwd, err = filepath.Abs(p.Cwd)
			if err != nil {
				return err
			}
		}
	} else if p.Persist || p.Detach || p.Stream || p.TaskID != "" {
		return fmt.Errorf("command required")
	}
	if dest != "" {
		if err := ssh.validate(fs); err != nil {
			return err
		}
		password, err := readPassword(ssh.passwordStdin)
		if err != nil {
			return err
		}
		info, err := ssh.connect(dest, p.Name, password)
		if err != nil {
			return err
		}
		if connectOnly {
			return printJSON(info)
		}
		p.Name, p.SessionID = info.Name, info.SessionID
	}
	if p.Stream {
		fmt.Fprintf(os.Stderr, "Task ID: %s\n", p.TaskID)
	}
	// A raw pipe without a requested bound must not silently drop its prefix.
	if raw && !p.NoLog && p.Tail == 0 && p.MaxOutput == 0 {
		p.Stream = true
	}
	if p.Detach {
		data, err := sendRequestWithTimeout(protocol.MsgSubmit, p, connectRPCTimeout)
		if err != nil {
			return submissionError(err, p)
		}
		if err := printJSON(json.RawMessage(data)); err != nil {
			return err
		}
		var info protocol.TaskInfo
		if err := json.Unmarshal(data, &info); err != nil {
			return err
		}
		if p.Persist && info.ExecutionStarted == nil || info.SafeToRetry {
			return exitStatus(125)
		}
		return nil
	}
	page, err := requestPage(protocol.MsgSubmit, p, p.Stream, transferRPCDeadline(p.Timeout))
	if err != nil {
		return submissionError(err, p)
	}
	return showPage(page, raw || p.Stream, true, compact)
}

// When a submission reply is lost the daemon may have started the command.
// Preserve the client-generated ID and never suggest automatic resubmission.
func submissionError(err error, p protocol.ExecParams) error {
	var rpc *RPCError
	if errors.As(err, &rpc) {
		return err
	}
	payload := protocol.NewErrorPayload(err, p.Name, p.TaskID)
	payload.Code = protocol.Uncertain
	payload.Retryable = false
	payload.Message += " (submission unconfirmed, check gssh task " + p.TaskID + ")"
	return &RPCError{Payload: payload}
}

func handleTasks(args []string) error {
	fs := newFlags("tasks")
	var p protocol.ListTasks
	fs.Bool("json", false, "JSON output (default)")
	fs.StringVar(&p.Before, "before", "", "Return jobs created before this ID")
	fs.BoolVar(&p.All, "all", false, "Include completed commands")
	fs.IntVar(&p.Limit, "limit", 0, "Maximum entries, newest first")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || p.Limit < 0 {
		return fmt.Errorf("usage: gssh tasks [--all] [--limit N] [--before ID]")
	}
	data, err := sendRequest(protocol.MsgTaskList, p)
	if err != nil {
		return err
	}
	return printJSON(json.RawMessage(data))
}

func handleTask(mode string, args []string) error {
	fs := newFlags(mode)
	var p protocol.TaskQuery
	var raw, compact, stdout, stderr bool
	fs.Bool("json", false, "JSON output (default)")
	if mode == "forget" {
		fs.BoolVar(&p.LocalOnly, "local-only", false, "Keep remote files")
	}
	if mode == "logs" || mode == "wait" {
		outputFlags(fs, &p.OutputOptions)
		fs.BoolVar(&raw, "raw", false, "Raw output")
		fs.BoolVar(&compact, "compact", false, "Small JSON result")
	}
	if mode == "logs" {
		fs.BoolVar(&p.Follow, "follow", false, "Stream raw output until completion")
		fs.BoolVar(&stdout, "stdout", false, "Only stdout")
		fs.BoolVar(&stderr, "stderr", false, "Only stderr")
		fs.StringVar(&p.Grep, "grep", "", "Match lines with a Go regular expression")
		fs.IntVar(&p.Context, "C", 0, "Context lines per match")
		fs.Func("since", "Only records received within this duration", func(s string) error {
			d, err := time.ParseDuration(s)
			if err != nil || d <= 0 {
				return fmt.Errorf("expected positive duration, e.g. 5m")
			}
			p.Since = time.Now().Add(-d).UnixMilli()
			return nil
		})
		cursor := func(s string) error {
			if p.Offset != nil {
				return fmt.Errorf("supply one byte cursor")
			}
			n, err := strconv.ParseInt(s, 10, 64)
			p.Offset = &n
			return err
		}
		fs.Func("offset", "Start at this absolute byte offset", cursor)
		fs.Func("after", "Resume from next_offset", cursor)
	}
	if mode == "wait" {
		fs.IntVar(&p.Timeout, "timeout", 0, "Wait deadline in seconds, leaves task running")
		fs.IntVar(&p.Timeout, "t", 0, "Wait deadline in seconds")
	}
	if err := fs.Parse(flagsFirst(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return fmt.Errorf("expected one task ID")
	}
	if stdout && stderr {
		return fmt.Errorf("choose one output stream")
	}
	if stdout {
		p.StreamName = "stdout"
	}
	if stderr {
		p.StreamName = "stderr"
	}
	if p.Follow && p.Grep != "" {
		return fmt.Errorf("--grep requires a snapshot")
	}
	if compact && (p.Follow || raw) {
		return fmt.Errorf("--compact requires JSON output")
	}
	p.TaskID = fs.Arg(0)
	if err := p.OutputOptions.Validate(); err != nil {
		return err
	}
	if err := validateTimeout(p.Timeout); err != nil {
		return err
	}
	method := map[string]uint16{"task": protocol.MsgTask, "cancel": protocol.MsgCancel, "forget": protocol.MsgForget, "logs": protocol.MsgLogs, "wait": protocol.MsgWait}[mode]
	if mode == "logs" || mode == "wait" {
		deadline := rpcTimeout
		if p.Follow || mode == "wait" {
			deadline = transferRPCDeadline(p.Timeout)
		}
		page, err := requestPage(method, p, p.Follow, deadline)
		if err != nil {
			return err
		}
		return showPage(page, raw || p.Follow, mode == "wait", compact)
	}
	data, err := sendRequestWithTimeout(method, p, connectRPCTimeout)
	if err != nil {
		return err
	}
	return printJSON(json.RawMessage(data))
}

func requestPage(method uint16, p any, stream bool, deadline time.Duration) (protocol.Page, error) {
	var page protocol.Page
	conn, err := checkedDial(method)
	if err != nil {
		return page, err
	}
	defer conn.Close()
	var chunk func([]byte) error
	if stream {
		chunk = func(data []byte) error {
			var part protocol.Page
			if err := json.Unmarshal(data, &part); err != nil {
				return err
			}
			return writePage(part)
		}
	}
	data, err := exchange(conn, method, p, deadline, chunk)
	if err != nil {
		return page, err
	}
	err = json.Unmarshal(data, &page)
	return page, err
}

func writePage(p protocol.Page) error {
	if _, err := os.Stdout.Write(p.Stdout); err != nil {
		return err
	}
	_, err := os.Stderr.Write(p.Stderr)
	return err
}

func showPage(p protocol.Page, raw, propagate, compact bool) error {
	var err error
	if raw {
		err = writePage(p)
	} else if compact {
		fields := map[string]any{"task_id": p.TaskID, "status": p.Status, "exit_code": p.ExitCode, "duration_ms": p.DurationMS}
		if len(p.Stdout) > 0 {
			fields["stdout"] = string(p.Stdout)
		}
		if len(p.Stderr) > 0 {
			fields["stderr"] = string(p.Stderr)
		}
		if p.RemoteTruncated {
			fields["remote_truncated"] = true
		}
		if p.OutputTruncated {
			fields["output_truncated"] = true
		}
		if !propagate || p.OutputTruncated {
			fields["next_offset"] = p.NextOffset
		}
		if p.Error != nil {
			fields["error"] = p.Error
		}
		if p.LogError != "" {
			fields["log_error"] = p.LogError
		}
		if p.SyncPending {
			fields["sync_pending"] = true
		}
		if p.ExitCode == nil {
			fields["safe_to_retry"] = p.SafeToRetry
			fields["execution_started"] = p.ExecutionStarted
		}
		err = printJSON(fields)
	} else {
		err = printJSON(p.Text())
	}
	if err != nil || !propagate {
		return err
	}
	if p.Error != nil && raw {
		_ = json.NewEncoder(os.Stderr).Encode(p.Error)
	}
	if p.ExitCode != nil {
		if *p.ExitCode == 0 {
			return nil
		}
		return exitStatus(*p.ExitCode)
	}
	switch p.Status {
	case protocol.TimedOut:
		return exitStatus(124)
	case protocol.Cancelled:
		return exitStatus(130)
	default:
		return exitStatus(125)
	}
}

func printJSON(v any) error { return json.NewEncoder(os.Stdout).Encode(v) }

func handlePrune(args []string) error {
	fs := newFlags("prune")
	var q protocol.PruneParams
	fs.StringVar(&q.TaskID, "task-id", "", "Restrict to one completed remote task")
	fs.DurationVar(&q.OlderThan, "older-than", 0, "Age since completion, e.g. 48h")
	fs.BoolVar(&q.Apply, "apply", false, "Remove eligible remote files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	q.ExplicitAge = flagWasSet(fs, "older-than")
	if fs.NArg() != 0 || q.OlderThan < 0 || flagWasSet(fs, "task-id") && !protocol.ValidID(q.TaskID) {
		return fmt.Errorf("usage: gssh prune [--task-id ID] [--older-than 48h] [--apply]")
	}
	data, err := sendRequestWithTimeout(protocol.MsgPrune, q, 0)
	if err != nil {
		return err
	}
	var items []protocol.PruneItem
	if err = json.Unmarshal(data, &items); err != nil {
		return err
	}
	if err = printJSON(items); err != nil {
		return err
	}
	for _, item := range items {
		if item.Status == "failed" {
			return exitStatus(1)
		}
	}
	return nil
}
