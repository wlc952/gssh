package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConnectRPCDeadlineHonorsRequestedTimeout(t *testing.T) {
	if got := connectRPCDeadline(60); got < 60*time.Second {
		t.Fatalf("deadline = %s, want at least 60s", got)
	}
	if got := connectRPCDeadline(0); got != connectRPCTimeout {
		t.Fatalf("default deadline = %s, want %s", got, connectRPCTimeout)
	}
}

func TestTransferRPCDeadline(t *testing.T) {
	if got := transferRPCDeadline(0); got != 0 {
		t.Fatalf("unlimited transfer deadline = %s, want zero", got)
	}
	if got := transferRPCDeadline(60); got < 60*time.Second {
		t.Fatalf("deadline = %s, want at least 60s", got)
	}
}

func TestReadBatchHosts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(path, []byte("# inventory\nroot@a\n\n b.example # comment\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := readBatchHosts(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 2 || h[0] != "root@a" || h[1] != "b.example" {
		t.Fatalf("hosts = %#v", h)
	}
}

func TestReadBatchHostsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(path, []byte("# only comments\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBatchHosts(path); err == nil {
		t.Fatal("expected empty host file error")
	}
}

func TestReadPassword(t *testing.T) {
	got, err := readPassword(false)
	if err != nil || got != "" {
		t.Fatalf("unexpected password: %q %v", got, err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString("p a s s\r\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	old := os.Stdin
	os.Stdin = r
	got, err = readPassword(true)
	os.Stdin = old
	r.Close()
	if err != nil || got != "p a s s" {
		t.Fatalf("stdin password = %q, %v", got, err)
	}
}

func TestJoinCommandArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "empty", args: nil, want: ""},
		{name: "single", args: []string{"echo"}, want: "echo"},
		{name: "single full command string stays raw", args: []string{"echo hello | wc -c"}, want: "echo hello | wc -c"},
		{name: "multiple args are shell quoted", args: []string{"echo", "hello", "world"}, want: "'echo' 'hello' 'world'"},
		{name: "space in argument is preserved", args: []string{"touch", "a b"}, want: "'touch' 'a b'"},
		{name: "metacharacters stay literal", args: []string{"printf", "%s\n", "*"}, want: "'printf' '%s\n' '*'"},
		{name: "single quote is escaped safely", args: []string{"printf", "pa'ss"}, want: "'printf' 'pa'\"'\"'ss'"},
		{name: "empty arg is preserved", args: []string{"printf", ""}, want: "'printf' ''"},
	}

	for _, tt := range tests {
		if got := joinCommandArgs(tt.args); got != tt.want {
			t.Fatalf("%s: joinCommandArgs() = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestUsageJSONSchema(t *testing.T) {
	b, err := usageJSON()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Name     string `json:"name"`
		Commands []struct {
			Name  string `json:"name"`
			Usage string `json:"usage"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if doc.Name != "gssh" || len(doc.Commands) < 10 {
		t.Fatalf("unexpected help document: %#v", doc)
	}
	seen := map[string]bool{}
	for _, c := range doc.Commands {
		if c.Name == "exec" {
			seen[c.Name] = c.Usage != ""
		}
	}
	if !seen["exec"] {
		t.Fatal("exec command missing from JSON help")
	}
}

func TestBatchPublishesBeforeSlowHost(t *testing.T) {
	slow := make(chan struct{})
	results := batchResults([]string{"slow", "fast"}, 2, func(host string) batchItem {
		if host == "slow" {
			<-slow
		}
		return batchItem{Host: host}
	})
	select {
	case first := <-results:
		close(slow)
		if first.Host != "fast" {
			t.Fatalf("first result=%s", first.Host)
		}
	case <-time.After(time.Second):
		close(slow)
		t.Fatal("fast host was blocked by slow host")
	}
	if second := <-results; second.Host != "slow" {
		t.Fatalf("second result=%s", second.Host)
	}
	if _, ok := <-results; ok {
		t.Fatal("extra result")
	}
}

func TestCommandValidationBeforeDial(t *testing.T) {
	for _, args := range [][]string{
		{"--detach", "--stream", "echo hello"},
		{"--task-id", "../other", "true"},
		{"--max-output", "513K", "true"},
		{"--tail", "-1", "true"},
		{"--sudo", "true"},
		{"--stdin", "--stdin-file", "ignored", "cat"},
	} {
		if err := handleExecution("run", "", args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if err := handleExecution("ssh", "fixture@host", []string{"--stdin", "--password-stdin", "true"}); err == nil {
		t.Fatal("accepted two consumers of stdin")
	}
	if err := handleTask("logs", []string{"demo", "--offset", "0", "--tail", "1"}); err == nil {
		t.Fatal("accepted conflicting log cursors")
	}
}
