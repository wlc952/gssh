package main

import (
	"fmt"
	"strings"
	"time"

	"gssh/internal/protocol"
	transport "gssh/internal/ssh"
)

// Use a fresh connection to avoid changing the default session or reporting
// a healthy cached transport when new authentication would fail.
func handleDoctor(args []string) error {
	fs := newFlags("doctor")
	var f sshFlags
	f.bind(fs)
	if err := fs.Parse(flagsFirst(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: gssh doctor [flags] destination")
	}
	if err := f.validate(fs); err != nil {
		return err
	}
	dest := fs.Arg(0)
	user, host, err := parseDestination(dest)
	if err != nil {
		return err
	}
	host, user, port, key, jump := applySSHConfig(host, user, f.port, f.key, strings.Contains(dest, "@"), f.portSet, f.keySet)
	password, err := readPassword(f.passwordStdin)
	if err != nil {
		return err
	}
	auth := "agent_or_default"
	if key != "" {
		auth = "identity_file"
	}
	if password != "" {
		auth = "password_first"
	}
	start := time.Now()
	client, err := transport.ConnectWithTimeout(user, host, port, transport.AuthConfig{Password: password, KeyPath: key, ProxyJump: jump}, time.Duration(f.timeout)*time.Second)
	report := map[string]any{"connected": err == nil, "auth_config": auth, "proxy_jump": jump != "", "port": port, "alias": host != dest && !strings.Contains(dest, "@"), "connect_ms": time.Since(start).Milliseconds(), "protocol": protocol.Revision}
	if err != nil {
		category := "connection"
		switch msg := strings.ToLower(err.Error()); {
		case strings.Contains(msg, "host key") || strings.Contains(msg, "knownhosts"):
			category = "host_key"
		case strings.Contains(msg, "authenticat") || strings.Contains(msg, "private key") || strings.Contains(msg, "passphrase"):
			category = "authentication"
		case strings.Contains(msg, "timeout"):
			category = "timeout"
		}
		report["failure"] = category
		if err := printJSON(report); err != nil {
			return err
		}
		return exitStatus(1)
	}
	defer client.Close()
	report["healthy"] = client.IsAlive()
	if err := printJSON(report); err != nil {
		return err
	}
	if report["healthy"] != true {
		return exitStatus(1)
	}
	return nil
}
