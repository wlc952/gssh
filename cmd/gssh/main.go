package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"gssh/internal/protocol"

	sshconfig "gssh/internal/ssh"
	"gssh/schemas"
)

var (
	socketPath string
	version    = "v2.0.0"

	// allowAutoStart controls whether CLI commands transparently spawn the
	// daemon when its socket is missing or stale. Lifecycle commands
	// (start/stop/ping/server) disable it.
	allowAutoStart = true
)

type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", e) }

func cliError(err error) protocol.ErrorPayload {
	var rpc *RPCError
	if errors.As(err, &rpc) {
		return rpc.Payload
	}
	return protocol.NewErrorPayload(err, "", "")
}

func main() {
	if err := runCLI(os.Args[1:]); err != nil {
		var status exitStatus
		if errors.As(err, &status) {
			os.Exit(int(status))
		}
		if errors.Is(err, flag.ErrHelp) {
			printUsage()
			return
		}
		payload := cliError(err)
		_ = json.NewEncoder(os.Stderr).Encode(payload)
		if payload.Code == protocol.WaitTimeout {
			os.Exit(124)
		}
		os.Exit(1)
	}
}

func runCLI(args []string) error {
	var err error
	socketPath, args, err = endpoint(args)
	if err != nil {
		return err
	}
	allowAutoStart = true
	if len(args) > 0 && (args[0] == "-v" || args[0] == "--version") {
		fmt.Printf("gssh version %s\n", version)
		return nil
	}

	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		for _, arg := range args[1:] {
			if arg == "--json" {
				printJSONUsage()
				return nil
			}
		}
		printUsage()
		return nil
	}

	if len(args) < 1 {
		printUsage()
		return nil
	}

	cmd := args[0]
	subArgs := args[1:]

	// Lifecycle commands must not implicitly start the daemon.
	switch cmd {
	case "start", "stop", "ping", "server":
		allowAutoStart = false
	}

	switch cmd {
	case "start":
		err = handleStart()
	case "server":
		err = runDaemon(subArgs)
	case "schema":
		if len(subArgs) > 0 {
			return fmt.Errorf("usage: gssh schema")
		}
		_, err = os.Stdout.Write(schemas.V2)
	case "skill":
		err = handleSkill(subArgs)
	case "workspace":
		err = handleWorkspace(subArgs)
	case "doctor":
		err = handleDoctor(subArgs)
	case "connect":
		err = handleExecution("connect", "", subArgs)
	case "local":
		return protocol.Errorf(protocol.InvalidParams, "local sessions were removed in v2, use gssh run COMMAND")
	case "use":
		return protocol.Errorf(protocol.InvalidParams, "use was removed in v2, use gssh reconnect NAME or gssh exec -n NAME COMMAND")
	case "kill":
		err = handleKill(subArgs)
	case "cancel", "task", "logs", "wait", "forget":
		err = handleTask(cmd, subArgs)
	case "prune":
		err = handlePrune(subArgs)
	case "tasks":
		err = handleTasks(subArgs)
	case "batch":
		err = handleBatch(subArgs)
	case "exec", "run":
		err = handleExecution(cmd, "", subArgs)
	case "list", "ls", "status":
		err = handleList(subArgs)
	case "reconnect":
		err = handleReconnect(subArgs)
	case "forward":
		err = handleForward(subArgs)
	case "forwards":
		err = handleForwards(subArgs)
	case "forward-close":
		err = handleForwardClose(subArgs)
	case "scp", "sync":
		err = handleSCP(subArgs, cmd == "sync")
	case "ping":
		err = handlePing()
	case "stop":
		err = handleStop()
	case "help":
		for _, arg := range subArgs {
			if arg == "--json" {
				printJSONUsage()
				return nil
			}
		}
		printUsage()
	case "completion":
		// Completion only emits a script and must never auto-start the daemon.
		allowAutoStart = false
		err = handleCompletion(subArgs)
	default:
		// ssh-style shorthand: `gssh user@host [flags] [command...]`
		cfg, _ := sshconfig.ResolveHostConfig(cmd)
		if strings.Contains(cmd, "@") || cfg.HostName != "" {
			err = handleExecution("ssh", cmd, subArgs)
			break
		}
		w, ok, err := lookupWorkspace(cmd)
		if err != nil {
			return err
		}
		if ok {
			return w.run(cmd, subArgs)
		}
		return fmt.Errorf("unknown command %q", cmd)
	}
	return err
}

func printUsage() {
	fmt.Printf(`gssh %s | Remote tasks for agents

  gssh user@host [flags] [command]       Connect or execute over SSH
  gssh workspace create NAME --host HOST --cwd DIR [-e KEY=VALUE]
  gssh workspace list | remove NAME | exec NAME [flags] command
  gssh doctor destination                 Test a fresh SSH connection
  gssh alias [flags] [command]           Use a configured HostName alias
  gssh connect [-p port] [-i key] [-n name] [--password-stdin] user@host
  gssh exec -n session [flags] command
  gssh run [flags] command               Run on this machine
  gssh batch -f hosts [--parallel N] [flags] -- command

  gssh tasks [--all] [--limit N] [--before ID]         Active tasks or recent history
  gssh task ID                           Status and exit code
  gssh logs ID [--tail N | --offset N] [--max-output 64K] [--raw | --follow]
  gssh logs ID [--grep REGEX -C N] [--since 5m] [--stderr|--stdout] [--after N]
  gssh wait ID [-t seconds] [--tail N] [--max-output 64K] [--raw]
  gssh prune [--task-id ID] [--older-than 48h] [--apply]   Preview or remove completed remote logs
  gssh cancel ID                         Request cancellation
  gssh forget ID [--local-only]          Delete finished task and logs

  gssh list [--json] | kill name
  gssh scp|sync [--json] [-t seconds] [--task-id ID] source destination
  gssh forward -n name -L local:remote | -R remote:local [--bind addr|--public]
  gssh forwards [--json] | forward-close ID
  gssh start | stop | ping | server
  gssh schema                            Print the v2 response schema
  gssh skill show | install codex|claude|opencode [--upgrade]
  gssh completion bash|zsh|fish | help --json | --version
  gssh --profile NAME ...                Independent agent daemon and history
  gssh reconnect NAME [-i key | --password-stdin]
  gssh -S socket ...                     Default %s

Execution flags
  --no-log                 Return a bounded foreground result without saving output
  --persist                Start an independent remote job (SSH only)
  --detach                 Submit and return a task ID immediately
  --task-id ID             Reserve a unique ID until explicitly forgotten
  --stream                 Follow raw output, cancel on disconnect
  --compact                Small JSON result for exec, run, logs or wait
  --raw                    Raw output instead of JSON
  --max-output SIZE        Result byte limit, default 64K and maximum 512K
  --tail N                 Last N lines of each stream within the byte limit
  -t seconds               Command deadline, zero means unlimited
  --cwd directory          Working directory
  -e KEY=VALUE             Repeatable environment setting
  --stdin | --stdin-file path
  --connect-timeout seconds   SSH connection deadline (default 10)

Example
  gssh exec -n dev --detach --task-id build-42 'make -j4'
  gssh logs build-42 --tail 50
  gssh wait build-42
`, version, socketPath)
}
