package socketpath

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
)

// Default returns a per-user socket path.
func Default() string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return filepath.Join(runtimeDir, "gssh", "gssh.sock")
	}

	if homeDir, err := os.UserHomeDir(); err == nil && homeDir != "" {
		return filepath.Join(homeDir, ".gssh", "run", "gssh.sock")
	}

	return filepath.Join(os.TempDir(), fmt.Sprintf("gssh-%d.sock", os.Getuid()))
}

// EnsureParentDir ensures the socket parent directory exists.
func EnsureParentDir(socketPath string) error {
	dir := filepath.Dir(socketPath)
	if info, err := os.Stat(dir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("socket parent path is not a directory: %s", dir)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}

	return os.MkdirAll(dir, 0700)
}

// Validate ensures the socket file is a Unix socket owned by the current user and not group/world accessible.
func Validate(socketPath string) error {
	info, err := os.Lstat(socketPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to use %s: not a unix socket", socketPath)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("refusing to use %s: permissions are too broad (%#o)", socketPath, info.Mode().Perm())
	}

	uid, err := fileOwnerUID(info)
	if err != nil {
		return fmt.Errorf("failed to inspect owner for %s: %w", socketPath, err)
	}
	if uid != currentUID() {
		return fmt.Errorf("refusing to use %s: owned by uid %d, expected %d", socketPath, uid, currentUID())
	}
	return nil
}

// RemoveIfOwnedSocket removes an existing socket file when it is a socket owned by the current user.
func RemoveIfOwnedSocket(socketPath string) error {
	info, err := os.Lstat(socketPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to remove %s: existing path is not a unix socket", socketPath)
	}

	uid, err := fileOwnerUID(info)
	if err != nil {
		return fmt.Errorf("failed to inspect owner for %s: %w", socketPath, err)
	}
	if uid != currentUID() {
		return fmt.Errorf("refusing to remove %s: owned by uid %d, expected %d", socketPath, uid, currentUID())
	}
	return os.Remove(socketPath)
}

// StateDir keeps session state and operational logs private to a socket.
// Preserve the historical locations for the default endpoint.
func StateDir(socket string) string {
	home, err := os.UserHomeDir()
	root := filepath.Join(home, ".gssh")
	if err != nil {
		root = filepath.Join(os.TempDir(), fmt.Sprintf("gssh-%d", currentUID()))
	}
	if socket == Default() {
		return root
	}
	abs, err := filepath.Abs(socket)
	if err != nil {
		abs = socket
	}
	return filepath.Join(root, "instances", fmt.Sprintf("%x", sha256.Sum256([]byte(abs))))
}
