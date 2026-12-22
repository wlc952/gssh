package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gssh/internal/protocol"
	"gssh/internal/socketpath"
)

// A profile always uses a separate socket. Hash the name to keep it inside
// Unix path length limits and distinguish names on case-insensitive disks.
func endpoint(args []string) (string, []string, error) {
	profile := os.Getenv("GSSH_PROFILE")
	if len(args) > 0 {
		switch args[0] {
		case "-S", "--socket":
			if len(args) < 2 || args[1] == "" {
				return "", nil, fmt.Errorf("missing socket path")
			}
			abs, err := filepath.Abs(args[1])
			return abs, args[2:], err
		case "--profile":
			if len(args) < 2 || args[1] == "" {
				return "", nil, fmt.Errorf("missing profile name")
			}
			profile, args = args[1], args[2:]
		}
	}
	if profile == "" {
		return socketpath.Default(), args, nil
	}
	if !protocol.ValidID(profile) {
		return "", nil, fmt.Errorf("invalid profile name")
	}
	sum := sha256.Sum256([]byte(profile))
	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil, err
	}
	return filepath.Join(home, ".gssh", "run", fmt.Sprintf("p-%x.sock", sum[:12])), args, nil
}

func requireTarget(name string) error {
	if strings.TrimSpace(name) == "" && (os.Getenv("GSSH_REQUIRE_TARGET") == "1" || socketPath != "" && socketPath != socketpath.Default() && strings.HasPrefix(filepath.Base(socketPath), "p-")) {
		return protocol.Errorf(protocol.InvalidParams, "explicit SSH target required, use -n NAME or gssh HOST command")
	}
	return nil
}
