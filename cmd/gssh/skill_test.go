package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSkillInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	for agent, base := range map[string]string{"codex": "codex", "claude": ".claude", "opencode": "config/opencode"} {
		install := func() error { return handleSkill([]string{"install", agent}) }
		for range 2 {
			if _, err := captureStdout(install); err != nil {
				t.Fatal(err)
			}
		}
		file := filepath.Join(home, base, "skills", "gssh", "SKILL.md")
		data, err := os.ReadFile(file)
		if err != nil || len(data) < 100 {
			t.Fatal(agent, err)
		}
		if err := os.WriteFile(file, []byte("custom"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := install(); err == nil {
			t.Fatal("overwrote existing skill")
		}
		if err := handleSkill([]string{"install", agent, "--upgrade"}); err == nil {
			t.Fatal("upgraded modified skill")
		}
		if b, _ := os.ReadFile(file); string(b) != "custom" {
			t.Fatal("file changed")
		}
	}
}
