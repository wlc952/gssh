package main

import (
	"encoding/json"
	"fmt"

	"gssh/internal/socketpath"
)

// helpDocument is intentionally made up of plain data. Keeping the schema
// stable makes `gssh help --json` useful to shell scripts and AI agents while
// allowing the human help text to evolve independently.
type helpDocument struct {
	APIVersion int           `json:"api_version"`
	Name       string        `json:"name"`
	Version    string        `json:"version"`
	Synopsis   string        `json:"synopsis"`
	Globals    []helpFlag    `json:"global_flags"`
	Commands   []helpCommand `json:"commands"`
	// Capabilities lets integrations discover intentional protocol boundaries.
	// In particular, interactive TTY is false because gssh commands are
	// structured/non-interactive; callers should use OpenSSH/tmux for a human
	// terminal instead of trying to infer support from an exec failure.
	Capabilities map[string]bool `json:"capabilities"`
}

type helpCommand struct {
	Name        string     `json:"name"`
	Aliases     []string   `json:"aliases,omitempty"`
	Usage       string     `json:"usage"`
	Description string     `json:"description"`
	Flags       []helpFlag `json:"flags,omitempty"`
}

type helpFlag struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Default     string `json:"default,omitempty"`
	Description string `json:"description"`
}

func help() helpDocument {
	sock := socketPath
	if sock == "" {
		sock = socketpath.Default()
	}
	session := helpFlag{"-n", "string", "", "Session name"}
	jsonOut := helpFlag{"--json", "bool", "", "JSON output"}
	raw := helpFlag{"--raw", "bool", "", "Raw output"}
	deadline := helpFlag{"-t", "int", "0", "Execution timeout in seconds"}
	id := helpFlag{"--task-id", "string", "", "Unique task identifier"}
	identity := helpFlag{"-i", "string", "", "SSH identity file"}
	password := helpFlag{"--password-stdin", "bool", "", "Read SSH password from standard input"}
	ssh := []helpFlag{
		{"-p", "int", "22", "SSH port"}, identity, password,
		{"--connect-timeout", "int", "10", "SSH handshake timeout in seconds"},
	}
	limits := []helpFlag{
		{"--max-output", "size", "64K", "Combined output budget in bytes, up to 512K"},
		{"--tail", "int", "", "Final lines per stream within the byte budget"},
	}
	results := append([]helpFlag{jsonOut, raw}, limits...)
	execution := append([]helpFlag{
		deadline, {"-e, --env", "KEY=VALUE", "", "Environment setting, repeatable"},
		{"--cwd", "string", "", "Working directory"},
	}, results...)
	compact := helpFlag{"--compact", "bool", "", "Small JSON result"}
	command := append([]helpFlag{compact,
		id, {"--no-log", "bool", "", "Do not retain foreground output"}, {"--detach", "bool", "", "Submit a background task"},
		{"--stream", "bool", "", "Stream raw output while attached"},
		{"--stdin", "bool", "", "Pass standard input to the command"},
		{"--stdin-file", "string", "", "Read command input from a file"},
	}, execution...)
	named := append([]helpFlag{session, {"--persist", "bool", "", "Start an independent remote job"}}, command...)
	batch := append([]helpFlag{
		{"-f", "string", "", "Host inventory file"}, {"--parallel", "int", "4", "Maximum concurrent hosts"},
	}, ssh...)
	return helpDocument{
		Name: "gssh", APIVersion: 1, Version: version, Synopsis: "Remote task execution for agents",
		Capabilities: map[string]bool{
			"no_log": true, "agent_skill": true, "compact_output": true, "log_search": true, "profiles": true, "workspace": true, "doctor": true, "streaming_exec": true, "detached_exec": true, "task_history": true, "task_cancel": true,
			"log_pagination": true, "log_follow": true, "structured_errors": true, "batch_exec": true,
			"sftp_resume": true, "transfer_cancel": true, "transfer_timeout": true, "sync_content_check": true,
			"ssh_config_alias": true, "proxy_jump": true, "interactive_tty": false, "remote_log_limits": true, "remote_prune": true, "remote_process_recovery": true,
		},
		Globals: []helpFlag{
			{"--profile", "string", "", "Separate SSH sessions, task store and logs"},
			{"-S, --socket", "string", sock, "Unix socket path for the daemon"},
			{"-v, --version", "bool", "", "Print version"},
			{"-h, --help", "bool", "", "Print help"},
		},
		Commands: []helpCommand{
			{Name: "exec", Usage: "gssh exec [-n session] [flags] command", Description: "Execute in a session", Flags: named},
			{Name: "run", Usage: "gssh run [flags] command", Description: "Execute locally", Flags: command},
			{Name: "ssh-style", Usage: "gssh user@host|alias [flags] [command]", Description: "Connect and optionally execute", Flags: append(named, ssh...)},
			{Name: "tasks", Usage: "gssh tasks [--all] [--limit N] [--before ID]", Description: "List active jobs or recent history", Flags: []helpFlag{
				jsonOut, {"--before", "string", "", "Exclusive history ID cursor"}, {"--all", "bool", "", "Include finished commands"}, {"--limit", "int", "0", "Maximum entries, newest first"},
			}},
			{Name: "task", Usage: "gssh task ID", Description: "Inspect task status", Flags: []helpFlag{jsonOut}},
			{Name: "logs", Usage: "gssh logs ID [flags]", Description: "Read task output", Flags: append([]helpFlag{
				compact, {"--grep", "string", "", "Go regular expression"}, {"-C", "int", "", "Context lines"}, {"--since", "duration", "", "Recent output, e.g. 5m"},
				{"--stdout", "bool", "", "Only stdout"}, {"--stderr", "bool", "", "Only stderr"}, {"--after", "int", "", "Resume from next_offset"},
				{"--offset", "int", "", "Start at this absolute byte offset"}, {"--follow", "bool", "", "Follow raw logs to completion"},
			}, results...)},
			{Name: "wait", Usage: "gssh wait ID [flags]", Description: "Wait for the exit status", Flags: append([]helpFlag{
				compact, {"-t, --timeout", "int", "0", "Wait deadline in seconds, leaves task running"},
			}, results...)},
			{Name: "prune", Usage: "gssh prune [--task-id ID] [--older-than 48h] [--apply]", Description: "Preview or remove completed persistent job files", Flags: []helpFlag{id, {"--older-than", "duration", "", "Age since completion"}, {"--apply", "bool", "", "Remove remote files"}}},
			{Name: "cancel", Usage: "gssh cancel ID", Description: "Request command or transfer cancellation"},
			{Name: "forget", Usage: "gssh forget ID", Description: "Delete a finished command and its logs", Flags: []helpFlag{{"--local-only", "bool", "", "Keep remote files"}}},
			{Name: "batch", Usage: "gssh batch -f hosts [flags] -- command", Description: "Emit one JSON line per host as results arrive", Flags: append(batch, execution...)},
			{Name: "schema", Usage: "gssh schema", Description: "Print JSON Schema for API v1"},
			{Name: "skill", Usage: "gssh skill show | install codex|claude|opencode", Description: "Inspect or install the bundled Agent Skill"},
			{Name: "workspace", Usage: "gssh workspace create NAME --host HOST --cwd DIR | list | remove NAME | exec NAME [flags] command", Description: "Define remote project contexts"},
			{Name: "doctor", Usage: "gssh doctor destination", Description: "Check fresh SSH authentication and latency", Flags: ssh},
			{Name: "connect", Usage: "gssh connect [flags] user@host", Description: "Create or reuse an SSH session", Flags: append([]helpFlag{session}, ssh...)},
			{Name: "local", Usage: "gssh local [-n name]", Description: "Create a local session", Flags: []helpFlag{session}},
			{Name: "reconnect", Usage: "gssh reconnect NAME [flags]", Description: "Reconnect without changing the default session", Flags: []helpFlag{identity, password}},
			{Name: "use", Usage: "gssh use [flags] name", Description: "Select or reconnect a session", Flags: []helpFlag{identity, password}},
			{Name: "list", Aliases: []string{"ls", "status"}, Usage: "gssh list [--json]", Description: "List sessions", Flags: []helpFlag{jsonOut}},
			{Name: "kill", Usage: "gssh kill name", Description: "Close a session", Flags: []helpFlag{session}},
			{Name: "scp", Aliases: []string{"sync"}, Usage: "gssh scp [flags] src dst", Description: "Copy files over SFTP", Flags: []helpFlag{
				{"-t, --timeout", "int", "0", "Transfer deadline in seconds"}, id,
			}},
			{Name: "forward", Usage: "gssh forward [flags]", Description: "Create a port forward", Flags: []helpFlag{
				session, {"-L", "string", "", "Local port to remote port"}, {"-R", "string", "", "Remote port to local port"},
				{"--bind", "string", "127.0.0.1", "Remote bind address"}, {"--public", "bool", "", "Allow public bind"},
			}},
			{Name: "forwards", Usage: "gssh forwards [--json]", Description: "List port forwards", Flags: []helpFlag{jsonOut}},
			{Name: "forward-close", Usage: "gssh forward-close ID", Description: "Close a port forward"},
			{Name: "start", Usage: "gssh start", Description: "Start daemon"},
			{Name: "stop", Usage: "gssh stop", Description: "Stop daemon and cancel active commands"},
			{Name: "ping", Usage: "gssh ping", Description: "Check daemon availability"},
			{Name: "server", Usage: "gssh server", Description: "Run daemon in foreground"},
			{Name: "completion", Usage: "gssh completion bash|zsh|fish", Description: "Generate shell completion"},
			{Name: "help", Usage: "gssh help [--json]", Description: "Print command help", Flags: []helpFlag{jsonOut}},
		},
	}
}

func usageJSON() ([]byte, error) { return json.MarshalIndent(help(), "", "  ") }

func printJSONUsage() {
	b, err := usageJSON()
	if err != nil {
		return
	}
	fmt.Println(string(b))
}
