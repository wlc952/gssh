// Package remote implements explicit remote persistence using a detached
// Bash supervisor. Only Launch receives the command. Polling cannot replay it.
package remote

import (
	"bytes"
	"context"
	_ "embed"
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
	CapBytes                  int64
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

func (r Ref) Matches(t *session.SSHSession) bool {
	return t != nil && t.User == r.User && t.Host == r.Host && t.Port == r.Port && t.ProxyJump == r.Jump
}

//go:embed supervisor.sh
var supervisor string

func (r Ref) preamble() string {
	return `umask 077
dir="${HOME:?}/.gssh-job-"` + shellquote.Quote(r.Token) + "\n"
}

func (r Ref) launchScript(p protocol.ExecParams) string {
	capBytes := r.CapBytes
	if capBytes == 0 {
		capBytes = 32 << 20
	}
	cmd := p.Command
	if p.Cwd != "" {
		cmd = "cd -- " + shellquote.Quote(p.Cwd) + " || exit $?\n" + cmd
	}
	return r.preamble() + `
for tool in bash nohup setsid wc tail head cat mv mkfifo; do command -v "$tool" >/dev/null || exit 80; done
mkdir "$dir" || exit 81
if ! ( : >"$dir/out" && : >"$dir/err" && mkfifo "$dir/out.pipe" "$dir/err.pipe" ); then
    rm -f "$dir"/{out,err,out.pipe,err.pipe}
    rmdir "$dir"
    exit 82
fi
nohup setsid bash -c ` + shellquote.Quote(supervisor) + ` gssh "$dir" ` + strconv.Itoa(p.Timeout) + " " + shellquote.Quote(cmd) + " " + strconv.FormatInt(capBytes, 10) + ` </dev/null >/dev/null 2>&1 &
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
problem=0
[[ ! -e "$dir/io-error" ]] || problem=1
[[ ! -s "$dir/out.extra" && ! -s "$dir/err.extra" ]] || ((problem+=2))
printf 'gssh %%s %%d %%d %%d\n' "$state" "$out" "$err" "$problem"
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
	Truncated      bool
	IOError        bool
}

func (r Ref) parse(data []byte) (Snapshot, error) {
	var s Snapshot
	header, payload, ok := bytes.Cut(data, []byte("\n"))
	var out, stderr int64
	if !ok {
		return s, errors.New("missing remote task header")
	}
	n, err := fmt.Sscanf(string(header), "gssh %s %d %d %d %d", &s.State, &s.Code, &s.Seconds, &out, &stderr)
	fields := strings.Fields(string(header))
	if len(fields) != 6 && len(fields) != 7 {
		return s, errors.New("invalid remote task header")
	}
	if n == 5 && err == nil && len(fields) == 7 {
		flags, parseErr := strconv.Atoi(fields[6])
		if parseErr != nil || flags < 0 || flags > 3 {
			return s, errors.New("invalid remote capture flags")
		}
		s.IOError = flags&1 != 0
		s.Truncated = flags&2 != 0
	}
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

func (r Ref) request(ctx context.Context, target *session.SSHSession, script string) ([]byte, exec.Outcome) {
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

func (r Ref) Launch(ctx context.Context, target *session.SSHSession, p protocol.ExecParams) exec.Outcome {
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

func (r Ref) Poll(ctx context.Context, target *session.SSHSession) (Snapshot, error) {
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

func (r Ref) Cleanup(ctx context.Context, target *session.SSHSession) error {
	// Remove only files owned by the gssh wrapper for this UUID. Refuse a
	// live job, unexpected files or a symlink in place of the job directory.
	_, res := r.request(ctx, target, r.cleanupScript())
	if res.Err != nil {
		return res.Err
	}
	if res.ExitCode == nil || *res.ExitCode != 0 {
		return errors.New("cannot remove remote job directory")
	}
	return nil
}

// Check the entire directory before unlinking anything. An unexpected
// entry must leave both logs and the completion receipt available.
func (r Ref) cleanupScript() string {
	return r.preamble() + `
[[ ! -L "$dir" ]] || exit 87
[[ -e "$dir" ]] || exit 0
[[ -d "$dir" && -s "$dir/done" ]] || exit 87
shopt -s dotglob nullglob
for f in "$dir"/*; do
    [[ ! -L "$f" ]] || exit 87
    case "${f##*/}" in
        out|err|pid|done|cancel|out.extra|err.extra|io-error) [[ -f "$f" ]] || exit 87 ;;
        out.pipe|err.pipe) [[ -p "$f" ]] || exit 87 ;;
        *) exit 87 ;;
    esac
done
rm -f "$dir"/{out,err,pid,cancel,out.pipe,err.pipe,out.extra,err.extra,io-error} || exit 87
rm -f "$dir/done" && rmdir "$dir"
`
}
