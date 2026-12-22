package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	if err := os.WriteFile(".gssh.yaml", []byte("workspaces:\n  api:\n    host: dev\n    cwd: /srv/a b\n    env:\n      TEST: project\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w, ok, err := lookupWorkspace("api")
	if err != nil || !ok || w.Cwd != "/srv/a b" || w.Env["TEST"] != "project" {
		t.Fatal(w, err)
	}
	create := func() error {
		return handleWorkspace([]string{"create", "api", "--host", "user@build", "--cwd", "/tmp/x", "-e", "TEST=private-value"})
	}
	if _, err := captureStdout(create); err != nil {
		t.Fatal(err)
	}
	if err := create(); err == nil {
		t.Fatal("overwrote existing profile")
	}
	st, err := os.Stat(filepath.Join(home, ".gssh", "workspaces", "api.yaml"))
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, err)
	}
	out, err := captureStdout(func() error { return handleWorkspace([]string{"list"}) })
	if err != nil || strings.Contains(out, "private-value") || !strings.Contains(out, "user@build") {
		t.Fatal(out, err)
	}
	if _, _, err := resolveSync("api", "../outside"); err == nil {
		t.Fatal("allowed parent escape")
	}
	if _, err := captureStdout(func() error { return handleWorkspace([]string{"remove", "api"}) }); err != nil {
		t.Fatal(err)
	}
	if w, _, _ := lookupWorkspace("api"); w.Host != "dev" {
		t.Fatal(w)
	}
}

func TestWorkspaceValidation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	for _, body := range []string{"host: dev, cwwd: /srv", "host: dev, cwd: ../x", "host: dev, cwd: /srv, env: {1A: test}", "host: dev, cwd: /srv, host: other"} {
		if err := os.WriteFile(".gssh.yaml", []byte("workspaces: {example: {"+body+"}}"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := allWorkspaces(); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
	if err := handleWorkspace([]string{"remove", "../other"}); err == nil {
		t.Fatal("invalid name accepted")
	}
}
