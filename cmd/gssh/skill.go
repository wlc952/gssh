package main

import (
	"bytes"
	"crypto/sha256"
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
	upgrade := len(args) == 3 && args[2] == "--upgrade"
	if upgrade {
		args = args[:2]
	}
	if len(args) != 2 || args[0] != "install" {
		return fmt.Errorf("usage: gssh skill show | install codex|claude|opencode [--upgrade]")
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
			// Only an exact match for the unmodified v1 distribution may
			// be replaced. Keep user-edited skills and symlinks intact.
			if upgrade && file == "SKILL.md" && fmt.Sprintf("%x", sha256.Sum256(b)) == v1Skill {
				if err := replaceSkill(dest, data); err != nil {
					return err
				}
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

// SHA-256 of skills/gssh/SKILL.md at v1.0.0.
const v1Skill = "c10c739ea2a52319b9f7c4fe51e83e69d2870b91b89bfd9b5de76ff448ef701d"

func replaceSkill(path string, data []byte) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("expected regular file at %s", path)
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".skill-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
