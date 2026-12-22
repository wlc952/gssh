// Package remote implements explicit remote persistence using a detached
// Bash supervisor. Only Launch receives the command. Polling cannot replay it.
package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gssh/internal/exec"
	"gssh/internal/protocol"
	"gssh/internal/session"
	"gssh/internal/shellquote"
)

type Ref struct {
	Token                     string
	Host, User, KeyPath, Jump string
	Port                      int
	Auto                      bool
	Out, Err                  int64
	Cancel                    bool
}

func New(s *session.SSHSession) *Ref {
	return &Ref{Token: uuid.NewString(), Host: s.Host, User: s.User, Port: s.Port,
		Jump: s.ProxyJump, KeyPath: s.GetKeyPath(), Auto: s.GetPassword() == "" || s.GetKeyPath() != ""}
}

func (r Ref) Valid() bool {
	id, err := uuid.Parse(r.Token)
	return err == nil && id.String() == r.Token && r.Out >= 0 && r.Err >= 0 && r.Host != "" && r.User != ""
}

func (r Ref) Matches(s session.Session) bool {
	t, ok := s.(*session.SSHSession)
	return ok && t.User == r.User && t.Host == r.Host && t.Port == r.Port && t.ProxyJump == r.Jump
}

// The supervisor addresses its own live job by Bash job ID. No local
// request ever sends a signal to a PID read from a remote file.
const supervisor = `
dir=$1
limit=$2
set -m
SECONDS=0
bash -c "$3" </dev/null >"$dir/out" 2>"$dir/err" &
worker=$!
printf '%s\n' "$$" >"$dir/pid.tmp" && mv "$dir/pid.tmp" "$dir/pid"
reason=exit
while kill -0 "$worker" 2>/dev/null; do
    if [[ -f "$dir/cancel" ]]; then
        reason=cancelled
    elif (( limit > 0 && SECONDS >= limit )); then
        reason=timed_out
    fi
    if [[ $reason != exit ]]; then
        kill -KILL %1 2>/dev/null || reason=exit
        break
    fi
    sleep 0.2
done
wait "$worker"
rc=$?
printf '%s %d %d\n' "$reason" "$rc" "$SECONDS" >"$dir/done.tmp" && mv "$dir/done.tmp" "$dir/done"
`

func (r Ref) preamble() string {
	return `umask 077
dir="${HOME:?}/.gssh-job-"` + shellquote.Quote(r.Token) + "\n"
}

func (r Ref) launchScript(p protocol.ExecParams) string {
	cmd := p.Command
	if p.Cwd != "" {
		cmd = "cd -- " + shellquote.Quote(p.Cwd) + " || exit $?\n" + cmd
	}
	return r.preamble() + `
for tool in bash nohup setsid wc tail head mv; do command -v "$tool" >/dev/null || exit 80; done
mkdir "$dir" || exit 81
: >"$dir/out" && : >"$dir/err" || exit 82
nohup setsid bash -c ` + shellquote.Quote(supervisor) + ` gssh "$dir" ` + strconv.Itoa(p.Timeout) + " " + shellquote.Quote(cmd) + ` </dev/null >/dev/null 2>&1 &
for ((i=0;i<100;i++)); do
    if [[ -s "$dir/pid" ]]; then printf 'ready\n'; exit 0; fi
    sleep 0.05
done
exit 83
`
}

const chunk = 256 << 10

func (r Ref) pollScript() string {
	script := r.preamble() + `
[[ -r "$dir/pid" ]] || exit 84
`
	if r.Cancel {
		script += `: >"$dir/cancel" || exit 85
`
	}
	return script + fmt.Sprintf(`
read -r pid <"$dir/pid"
state='running 0 0'
if [[ -s "$dir/done" ]]; then
    read -r state <"$dir/done"
elif ! kill -0 "$pid" 2>/dev/null; then
    if [[ -s "$dir/done" ]]; then read -r state <"$dir/done"; else state='unknown 0 0'; fi
fi
out=$(wc -c <"$dir/out") || exit 86
err=$(wc -c <"$dir/err") || exit 86
printf 'gssh %%s %%d %%d\n' "$state" "$out" "$err"
copy() {
    local n=$(( $2 - $3 ))
    (( n > 0 )) || return 0
    (( n <= %d )) || n=%d
    tail -c "+$(( $3 + 1 ))" "$1" | head -c "$n"
}
copy "$dir/out" "$out" %d
copy "$dir/err" "$err" %d
`, chunk, chunk, r.Out, r.Err)
}

type Snapshot struct {
	State          string
	Code           int
	Seconds        int64
	Stdout, Stderr []byte
	More           bool
}

func (r Ref) parse(data []byte) (Snapshot, error) {
	var s Snapshot
	header, payload, ok := bytes.Cut(data, []byte("\n"))
	var out, stderr int64
	if !ok {
		return s, errors.New("missing remote task header")
	}
	n, err := fmt.Sscanf(string(header), "gssh %s %d %d %d %d", &s.State, &s.Code, &s.Seconds, &out, &stderr)
	if err != nil || n != 5 || s.Code < 0 || s.Code > 255 || s.Seconds < 0 || out < r.Out || stderr < r.Err {
		return s, errors.New("invalid remote task header")
	}
	switch s.State {
	case "running", "exit", "unknown", "cancelled", "timed_out":
	default:
		return s, errors.New("invalid remote state")
	}
	a, b := min(chunk, out-r.Out), min(chunk, stderr-r.Err)
	if int64(len(payload)) != a+b {
		return s, errors.New("incomplete remote log page")
	}
	s.Stdout, s.Stderr = payload[:a], payload[a:]
	s.More = out-r.Out > a || stderr-r.Err > b
	return s, nil
}

type boundedBuffer struct{ data bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.data.Len()+len(p) > 2*chunk+1024 {
		return 0, errors.New("remote response too large")
	}
	return b.data.Write(p)
}

func (r Ref) request(ctx context.Context, target session.Session, script string) ([]byte, exec.Outcome) {
	if !r.Valid() || !r.Matches(target) {
		return nil, exec.Outcome{NotStarted: true, Err: errors.New("persistent task target mismatch")}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var out boundedBuffer
	res := exec.Run(ctx, target, protocol.ExecParams{Command: script}, func() {}, &out, io.Discard)
	if res.Err != nil {
		return nil, res
	}
	return out.data.Bytes(), res
}

func (r Ref) Launch(ctx context.Context, target session.Session, p protocol.ExecParams) exec.Outcome {
	data, res := r.request(ctx, target, r.launchScript(p))
	if res.Err != nil {
		return res
	}
	if res.ExitCode != nil && *res.ExitCode >= 80 && *res.ExitCode <= 82 {
		return exec.Outcome{NotStarted: true, Err: errors.New("remote persistence prerequisites or job directory unavailable")}
	}
	if res.ExitCode == nil || *res.ExitCode != 0 || strings.TrimSpace(string(data)) != "ready" {
		return exec.Outcome{Uncertain: true, Err: errors.New("remote supervisor did not confirm startup")}
	}
	return exec.Outcome{}
}

var ErrMissing = errors.New("remote supervisor record missing")

func (r Ref) Poll(ctx context.Context, target session.Session) (Snapshot, error) {
	data, res := r.request(ctx, target, r.pollScript())
	if res.Err != nil {
		return Snapshot{}, res.Err
	}
	if res.ExitCode != nil && *res.ExitCode == 84 {
		return Snapshot{}, ErrMissing
	}
	if res.ExitCode == nil || *res.ExitCode != 0 {
		return Snapshot{}, errors.New("remote task query failed")
	}
	return r.parse(data)
}

func (r Ref) Cleanup(ctx context.Context, target session.Session) error {
	// Remove only files owned by the gssh wrapper for this UUID. Refuse a
	// live job, unexpected files or a symlink in place of the job directory.
	_, res := r.request(ctx, target, r.preamble()+`
[[ -d "$dir" ]] || exit 0
[[ ! -L "$dir" && -s "$dir/done" ]] || exit 87
rm -f "$dir"/{out,err,pid,done,cancel} && rmdir "$dir"
`)
	if res.Err != nil {
		return res.Err
	}
	if res.ExitCode == nil || *res.ExitCode != 0 {
		return errors.New("cannot remove remote job directory")
	}
	return nil
}
