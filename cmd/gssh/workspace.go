package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
	"gssh/internal/protocol"
	sshconfig "gssh/internal/ssh"
)

type workspace struct {
	Host string            `yaml:"host"`
	Cwd  string            `yaml:"cwd"`
	Env  map[string]string `yaml:"env,omitempty"`
}

func (w workspace) validate(name string) error {
	if !protocol.ValidID(name) || w.Host == "" || strings.ContainsAny(w.Host, " \t\n\r\x00") || strings.HasPrefix(w.Host, "-") {
		return fmt.Errorf("invalid workspace name or host %q", name)
	}
	if w.Cwd == "" || strings.ContainsRune(w.Cwd, 0) || (!path.IsAbs(w.Cwd) && !localRelative(w.Cwd)) {
		return fmt.Errorf("invalid workspace cwd for %q", name)
	}
	for k, v := range w.Env {
		if !envNamePattern.MatchString(k) || strings.ContainsRune(v, 0) {
			return fmt.Errorf("invalid environment name or value for %q", k)
		}
	}
	return nil
}

func localRelative(s string) bool {
	clean := path.Clean(s)
	return !path.IsAbs(clean) && clean != ".." && !strings.HasPrefix(clean, "../")
}

func workspaceDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gssh", "workspaces"), nil
}

func decodeConfig(file string, out any) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err := d.Decode(out); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("expected one document in %s", file)
	}
	return nil
}

func allWorkspaces() (map[string]workspace, error) {
	dir, err := workspaceDir()
	if err != nil {
		return nil, err
	}
	var project struct {
		Workspaces map[string]workspace `yaml:"workspaces"`
	}
	if err := decodeConfig(".gssh.yaml", &project); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	all := project.Workspaces
	if all == nil {
		all = map[string]workspace{}
	}
	files, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, e := range files {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		var w workspace
		if err := decodeConfig(filepath.Join(dir, e.Name()), &w); err != nil {
			return nil, err
		}
		all[strings.TrimSuffix(e.Name(), ".yaml")] = w
	}
	for k, w := range all {
		if err := w.validate(k); err != nil {
			return nil, err
		}
	}
	return all, nil
}

func lookupWorkspace(name string) (workspace, bool, error) {
	if !protocol.ValidID(name) {
		return workspace{}, false, nil
	}
	if cfg, _ := sshconfig.ResolveHostConfig(name); cfg.HostName != "" {
		return workspace{}, false, nil
	}
	all, err := allWorkspaces()
	w, ok := all[name]
	return w, ok, err
}

func handleWorkspace(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: gssh workspace create|list|remove|exec")
	}
	if args[0] == "list" && len(args) == 1 {
		all, err := allWorkspaces()
		if err != nil {
			return err
		}
		result := map[string]any{}
		for k, w := range all {
			names := make([]string, 0, len(w.Env))
			for key := range w.Env {
				names = append(names, key)
			}
			sort.Strings(names)
			result[k] = map[string]any{"host": w.Host, "cwd": w.Cwd, "env_keys": names}
		}
		return printJSON(result)
	}
	if len(args) < 2 || !protocol.ValidID(args[1]) {
		return fmt.Errorf("workspace name required")
	}
	name := args[1]
	dir, err := workspaceDir()
	if err != nil {
		return err
	}
	file := filepath.Join(dir, name+".yaml")
	switch args[0] {
	case "exec":
		all, err := allWorkspaces()
		if err != nil {
			return err
		}
		w, ok := all[name]
		if !ok {
			return fmt.Errorf("unknown workspace %q", name)
		}
		return w.run(name, args[2:])
	case "remove":
		if len(args) != 2 {
			return fmt.Errorf("expected one user workspace name")
		}
		if err := os.Remove(file); err != nil {
			return err
		}
	case "create":
		fs := newFlags("workspace create")
		w := workspace{Env: map[string]string{}}
		fs.StringVar(&w.Host, "host", "", "SSH destination")
		fs.StringVar(&w.Cwd, "cwd", ".", "Remote working directory")
		var env envFlags
		fs.Var(&env, "env", "KEY=VALUE")
		fs.Var(&env, "e", "KEY=VALUE")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("unexpected workspace arguments")
		}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			w.Env[k] = v
		}
		if err := w.validate(name); err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		data, err := yaml.Marshal(w)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		closeErr := f.Close()
		if err = errors.Join(err, closeErr); err != nil {
			os.Remove(file)
			return err
		}
	default:
		return fmt.Errorf("unknown workspace operation %q", args[0])
	}
	return printJSON(map[string]string{"workspace": name, "operation": args[0]})
}

func (w workspace) run(name string, args []string) error {
	defaults := []string{"-n", name, "--cwd", w.Cwd}
	for k, v := range w.Env {
		defaults = append(defaults, "-e", k+"="+v)
	}
	// CLI assignments and scalar options come last, so they override defaults.
	return handleExecution("ssh", w.Host, append(defaults, args...))
}

func resolveSync(name, remotePath string) (string, string, error) {
	w, ok, err := lookupWorkspace(name)
	if err != nil || !ok {
		return remotePath, "", err
	}
	if !localRelative(remotePath) {
		return "", "", fmt.Errorf("workspace paths must be relative to the configured directory")
	}
	f := sshFlags{port: 22, timeout: 10}
	info, err := f.connect(w.Host, name, "")
	if err != nil {
		return "", "", err
	}
	return path.Join(w.Cwd, remotePath), info.SessionID, nil
}
