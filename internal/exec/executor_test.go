package exec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"gssh/internal/protocol"
)

func TestLocalExecution(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		command, input, out, err string
		code                     int
	}{
		{"echo hello", "", "hello\n", "", 0},
		{"cat", "hello stdin\n", "hello stdin\n", "", 0},
		{"pwd", "", dir + "\n", "", 0},
		{"printf ok # trailing comment", "", "ok", "", 0},
		{"echo hello | tr h H", "", "Hello\n", "", 0},
		{"echo err >&2; exit 42", "", "", "err\n", 42},
		{"yes x | head -c 131072 >&2; echo ok", "", "ok\n", strings.Repeat("x\n", 65536), 0},
	} {
		t.Run(tc.command, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var out, stderr bytes.Buffer
			var started bool
			r := Run(ctx, nil, protocol.ExecParams{Command: tc.command, Cwd: dir, Stdin: []byte(tc.input)}, func() { started = true }, &out, &stderr)
			if !started || r.Err != nil || r.ExitCode == nil || *r.ExitCode != tc.code || out.String() != tc.out || stderr.String() != tc.err {
				t.Fatalf("outcome=%+v stdout=%q stderr length=%d", r, out.String(), stderr.Len())
			}
		})
	}
}

func TestLocalCancellation(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		start := time.Now()
		r := Run(ctx, nil, protocol.ExecParams{Command: "sleep 30 | cat"}, func() {
			if !timeout {
				cancel()
			}
		}, io.Discard, io.Discard)
		want := ctx.Err()
		cancel()
		if time.Since(start) > 2*time.Second || want == nil || !errors.Is(r.Err, want) || r.NotStarted || r.Uncertain {
			t.Fatalf("failed to stop process group: %+v", r)
		}
	}
}
