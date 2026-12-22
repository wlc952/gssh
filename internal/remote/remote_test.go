package remote

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"gssh/internal/protocol"
	"gssh/internal/session"
)

func TestParse(t *testing.T) {
	ref := Ref{Out: 3, Err: 5}
	snap, err := ref.parse([]byte("gssh exit 9 3 5 6\na\x00b"))
	if err != nil || snap.Code != 9 || !bytes.Equal(snap.Stdout, []byte{'a', 0}) || string(snap.Stderr) != "b" {
		t.Fatal(snap, err)
	}
	for _, s := range []string{"", "gssh exit 0 0 4 5\n", "gssh exit 0 0 1 3\n", "gssh garbage 0 0 3 5\n"} {
		if _, err := ref.parse([]byte(s)); err == nil {
			t.Fatalf("accepted %q", s)
		}
	}
}

func TestSupervisor(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid needed on test host")
	}
	t.Setenv("HOME", t.TempDir())
	dir := filepath.Join(os.Getenv("HOME"), "a 'quoted' dir")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	shell := func(s string) []byte {
		b, err := exec.Command("bash", "-c", s).Output()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	r := Ref{Token: uuid.NewString()}
	launch := r.launchScript(protocol.ExecParams{Cwd: dir, Command: "echo 'hi'; echo err >&2; exit 7"})
	if string(shell(launch)) != "ready\n" {
		t.Fatal("launch failed")
	}
	if err := exec.Command("bash", "-c", launch).Run(); err == nil {
		t.Fatal("duplicate launch succeeded")
	}
	for range 30 {
		snap, err := r.parse(shell(r.pollScript()))
		if err != nil {
			t.Fatal(err)
		}
		if snap.State == "exit" {
			if snap.Code != 7 || string(snap.Stdout) != "hi\n" || string(snap.Stderr) != "err\n" {
				t.Fatal(snap)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("no exit status")
}

func TestTargetIdentity(t *testing.T) {
	s := &session.SSHSession{Host: "a", User: "u", Port: 22}
	r := New(s)
	if !r.Valid() || !r.Matches(s) {
		t.Fatal("valid ref rejected")
	}
	s.Port++
	r.Token = "../other"
	if r.Valid() || r.Matches(s) || r.Matches(nil) {
		t.Fatal("invalid reference")
	}
}

func TestCaptureFlags(t *testing.T) {
	var ref Ref
	s, err := ref.parse([]byte("gssh exit 17 1 2 1 3\nabc"))
	if err != nil || !s.Truncated || !s.IOError || s.Code != 17 || string(s.Stderr) != "c" {
		t.Fatal(s, err)
	}
	if _, err := ref.parse([]byte("gssh exit 17 1 2 1 99\nabc")); err == nil {
		t.Fatal("invalid flags accepted")
	}
}

func TestCleanupChecksAllEntriesBeforeRemoval(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ref := Ref{Token: uuid.NewString()}
	dir := filepath.Join(home, ".gssh-job-"+ref.Token)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	run := func() error { return exec.Command("bash", "-c", ref.cleanupScript()).Run() }
	file := func(name string) string { return filepath.Join(dir, name) }
	write := func(name string) {
		if err := os.WriteFile(file(name), []byte("saved"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("out")
	if run() == nil {
		t.Fatal("live job removed")
	}
	write("done")
	write(".keep")
	if run() == nil {
		t.Fatal("unknown entry accepted")
	}
	if b, err := os.ReadFile(file("out")); err != nil || string(b) != "saved" {
		t.Fatal("partial cleanup", err)
	}
	if err := os.Remove(file(".keep")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("out", file("err")); err != nil {
		t.Fatal(err)
	}
	if run() == nil {
		t.Fatal("accepted symlink")
	}
	if err := os.Remove(file("err")); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("directory survived cleanup")
	}
	if err := run(); err != nil {
		t.Fatal("repeated cleanup", err)
	}
}
