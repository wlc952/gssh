package task

import (
	"os"
	"regexp"
	"testing"
	"time"

	"gssh/internal/protocol"
)

func TestGrepLines(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		c        int
	}{
		{"x\na\nb\nerr1\nerr2\nc\nd", "b\nerr1\nerr2\nc\n", 1},
		{"x\nerr1\nx\nx\nerr2", "err1\nerr2", 0},
		{"abc", "", 1}, {"err", "err", 10},
		{"a\nb\nerr\nc\nd\ne\nf\nerr2\ng", "b\nerr\nc\nf\nerr2\ng", 1},
	} {
		got := grepLines([]byte(tc.in), regexp.MustCompile("err"), tc.c)
		if string(got) != tc.want {
			t.Errorf("got %q want %q", got, tc.want)
		}
	}
}

func TestSinceLegacyAndNewRecords(t *testing.T) {
	l := outputLog{dir: t.TempDir()}
	info := protocol.TaskInfo{CreatedAt: time.Now().Add(-time.Hour), TotalBytes: 3}
	if err := os.WriteFile(l.path(0), []byte("\x00\x00\x00\x03old"), 0600); err != nil {
		t.Fatal(err)
	}
	var err error
	l.file, err = os.OpenFile(l.path(0), os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.append(&info, false, []byte("new")); err != nil {
		t.Fatal(err)
	}
	l.close()
	p, err := l.page(info, protocol.OutputOptions{Since: time.Now().Add(-time.Minute).UnixMilli()})
	if err != nil || string(p.Stdout) != "new" || p.NextOffset != 6 {
		t.Fatal(p, err)
	}
	p, err = l.page(info, protocol.OutputOptions{})
	if err != nil || string(p.Stdout) != "oldnew" {
		t.Fatal(p, err)
	}
}
