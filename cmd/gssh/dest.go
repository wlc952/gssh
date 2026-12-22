package main

import (
	"fmt"
	"os/user"
	"strconv"
	"strings"

	"gssh/internal/protocol"
)

// parseDestination splits an ssh-style destination "user@host" or "host".
// A missing user defaults to the current OS user (like ssh).
func parseDestination(dest string) (string, string, error) {
	u, h := "", dest
	if i := strings.LastIndex(dest, "@"); i >= 0 {
		u, h = dest[:i], dest[i+1:]
	}
	if u == "" {
		current, err := user.Current()
		if err != nil {
			return "", "", fmt.Errorf("no user in destination %q and cannot determine current user: %w", dest, err)
		}
		u = current.Username
	}
	if h == "" {
		return "", "", fmt.Errorf("empty host in destination %q", dest)
	}
	return u, h, nil
}

// validatePort validates TCP ports accepted by the CLI. Keeping this check at
// the boundary avoids confusing connection errors from the daemon for values
// that can never be valid on the wire.
func validatePort(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("invalid port %d: must be between 1 and 65535", port)
	}
	return nil
}

// validateTimeout accepts zero for an unlimited command and positive values
// in seconds. Negative values are almost always a typo and must be rejected
// instead of silently becoming unlimited.
func validateTimeout(timeout int) error {
	if timeout < 0 || timeout > protocol.MaxSeconds {
		return fmt.Errorf("invalid timeout %d: must be zero (unlimited) or positive seconds", timeout)
	}
	return nil
}

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

// splitRemoteSpec parses a scp-style endpoint "session:path". Session names
// never contain ':' or path separators, so any prefix containing '/' or '\'
// is treated as a local path, as is the Windows drive form "X:\". A
// single-letter prefix followed by something else (e.g. "a:/dst") is a
// session named "a" — only the backslash form counts as a drive letter.
// An empty path after the colon means the remote home directory (".").
func splitRemoteSpec(s string) (sessionName, path string, ok bool) {
	i := strings.Index(s, ":")
	if i < 1 {
		return "", "", false
	}
	prefix := s[:i]
	if strings.ContainsAny(prefix, `/\`) {
		return "", "", false
	}
	if len(prefix) == 1 && strings.HasPrefix(s[i+1:], `\`) {
		return "", "", false // Windows drive path, e.g. C:\data
	}
	path = s[i+1:]
	if path == "" {
		path = "."
	}
	return prefix, path, true
}

// parseForwardSpec parses an ssh-style forward spec "portA:portB".
// For -L the order is localPort:remotePort; for -R it is remotePort:localPort
// (matching ssh exactly).
func parseForwardSpec(spec string) (int, int, error) {
	parts := strings.Split(spec, ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid forward spec %q: want <port>:<port>", spec)
	}
	a, errA := strconv.Atoi(parts[0])
	b, errB := strconv.Atoi(parts[1])
	if errA != nil || errB != nil || a < 1 || a > 65535 || b < 1 || b > 65535 {
		return 0, 0, fmt.Errorf("invalid forward spec %q: both ports must be 1-65535", spec)
	}
	return a, b, nil
}
