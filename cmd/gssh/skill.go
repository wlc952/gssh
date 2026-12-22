package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"gssh/skills"
)

func handleSkill(args []string) error {
	if len(args) == 1 && args[0] == "show" {
		b, err := skills.Files.ReadFile("gssh/SKILL.md")
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(b)
		return err
	}
	if len(args) != 2 || args[0] != "install" {
		return fmt.Errorf("usage: gssh skill show | install codex|claude|opencode")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	var base string
	files := []string{"SKILL.md"}
	switch args[1] {
	case "codex":
		base = os.Getenv("CODEX_HOME")
		if base == "" {
			base = filepath.Join(home, ".codex")
		}
		files = append(files, "agents/openai.yaml")
	case "claude":
		base = filepath.Join(home, ".claude")
	case "opencode":
		config := os.Getenv("XDG_CONFIG_HOME")
		if config == "" {
			config = filepath.Join(home, ".config")
		}
		base = filepath.Join(config, "opencode")
	default:
		return fmt.Errorf("unsupported agent %q", args[1])
	}
	dir := filepath.Join(base, "skills", "gssh")
	for _, file := range files {
		data, err := skills.Files.ReadFile("gssh/" + file)
		if err != nil {
			return err
		}
		dest := filepath.Join(dir, file)
		if b, err := os.ReadFile(dest); err == nil {
			if bytes.Equal(b, data) {
				continue
			}
			return fmt.Errorf("existing skill differs, refusing to overwrite %s", dest)
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		closeErr := f.Close()
		if err != nil {
			os.Remove(dest)
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return printJSON(map[string]string{"agent": args[1], "path": dir})
}
