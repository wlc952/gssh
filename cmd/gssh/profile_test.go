package main

import (
	"testing"

	"gssh/internal/socketpath"
)

func TestProfiles(t *testing.T) {
	oldSocket, oldAuto := socketPath, allowAutoStart
	t.Cleanup(func() { socketPath, allowAutoStart = oldSocket, oldAuto })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("GSSH_PROFILE", "one")
	a, _, err := endpoint(nil)
	if err != nil {
		t.Fatal(err)
	}
	b, rest, err := endpoint([]string{"--profile", "two", "list"})
	if err != nil || len(rest) != 1 || rest[0] != "list" || socketpath.StateDir(a) == socketpath.StateDir(b) {
		t.Fatal(a, b, rest, err)
	}
	if _, _, err := endpoint([]string{"--profile", "../other"}); err == nil {
		t.Fatal("invalid name accepted")
	}
	for _, args := range [][]string{{"exec", "true"}, {"kill"}, {"forward", "-L", "8000:80"}} {
		if err := runCLI(args); err == nil || cliError(err).Code != -32602 {
			t.Fatalf("implicit target accepted: %v, %v", args, err)
		}
	}
}
