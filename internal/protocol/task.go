package protocol

import (
	"fmt"
	"regexp"
	"time"
)

const (
	Running   = "running"
	Succeeded = "succeeded"
	Failed    = "failed"
	Cancelled = "cancelled"
	TimedOut  = "timed_out"
	Unknown   = "unknown"

	DefaultOutput = 64 << 10
	MaxOutput     = 512 << 10
	MaxSeconds    = 1<<31 - 1
)

const (
	InvalidParams = -32602
	TaskNotFound  = -32001
	DuplicateTask = -32002
	TaskBusy      = -32003
	WaitTimeout   = -32004
	TaskFailed    = -32005
	Uncertain     = -32006
	LogExpired    = -32007
)

type TaskError struct {
	Code    int
	Message string
}

func (e TaskError) Error() string   { return e.Message }
func (e TaskError) ErrorCode() int  { return e.Code }
func (e TaskError) Retryable() bool { return e.Code == WaitTimeout }

func Errorf(code int, format string, args ...any) error {
	return TaskError{code, fmt.Sprintf(format, args...)}
}

var taskIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,95}$`)

func ValidID(id string) bool { return taskIDPattern.MatchString(id) }

type OutputOptions struct {
	Grep       string `json:"grep,omitempty"`
	Context    int    `json:"context,omitempty"`
	Since      int64  `json:"since_unix_ms,omitempty"`
	StreamName string `json:"stream_name,omitempty"`
	MaxOutput  int    `json:"max_output,omitempty"`
	Tail       int    `json:"tail,omitempty"`
	Offset     *int64 `json:"offset,omitempty"`
}

func (o OutputOptions) Validate() error {
	if o.Context < 0 || o.Context > 1000 || o.Context > 0 && o.Grep == "" || len(o.Grep) > 4096 || o.StreamName != "" && o.StreamName != "stdout" && o.StreamName != "stderr" {
		return Errorf(InvalidParams, "invalid log filters (use -C 0..1000 with --grep)")
	}
	if o.MaxOutput < 0 || o.MaxOutput > MaxOutput || o.Tail < 0 || (o.Offset != nil && (*o.Offset < 0 || o.Tail > 0)) {
		return Errorf(InvalidParams, "invalid output range (max %d bytes, --tail and --offset are exclusive)", MaxOutput)
	}
	return nil
}

type ExecParams struct {
	SessionID string `json:"session_id,omitempty"`
	Persist   bool   `json:"persist,omitempty"`
	NoLog     bool   `json:"no_log,omitempty"`
	TaskID    string `json:"task_id"`
	Name      string `json:"name,omitempty"`
	Local     bool   `json:"local,omitempty"`
	Command   string `json:"command"`
	Cwd       string `json:"cwd,omitempty"`
	Timeout   int    `json:"timeout,omitempty"`
	Stdin     []byte `json:"stdin,omitempty"`
	Detach    bool   `json:"detach,omitempty"`
	Stream    bool   `json:"stream,omitempty"`
	OutputOptions
}

type TaskQuery struct {
	LocalOnly bool   `json:"local_only,omitempty"`
	TaskID    string `json:"task_id"`
	Timeout   int    `json:"timeout,omitempty"`
	Follow    bool   `json:"follow,omitempty"`
	OutputOptions
}

type ListTasks struct {
	Before string `json:"before,omitempty"`
	All    bool   `json:"all"`
	Limit  int    `json:"limit,omitempty"`
}

// ExecutionStarted is tri-state. A missing SSH acknowledgement must not
// be mistaken for confirmation that the command never ran.
type TaskInfo struct {
	RemoteTruncated  bool          `json:"remote_truncated,omitempty"`
	RemoteCleaned    bool          `json:"remote_cleaned,omitempty"`
	Persist          bool          `json:"persist,omitempty"`
	SyncPending      bool          `json:"sync_pending,omitempty"`
	DurationMS       int64         `json:"duration_ms"`
	NoLog            bool          `json:"no_log,omitempty"`
	TaskID           string        `json:"task_id"`
	Session          string        `json:"session,omitempty"`
	Kind             string        `json:"kind"`
	Status           string        `json:"status"`
	CreatedAt        time.Time     `json:"created_at"`
	FinishedAt       *time.Time    `json:"finished_at,omitempty"`
	ExecutionStarted *bool         `json:"execution_started"`
	SafeToRetry      bool          `json:"safe_to_retry"`
	ExitCode         *int          `json:"exit_code"`
	Error            *ErrorPayload `json:"error,omitempty"`
	TotalBytes       int64         `json:"total_bytes"`
	FirstOffset      int64         `json:"first_offset"`
	LogError         string        `json:"log_error,omitempty"`
}

type PageInfo struct {
	TaskInfo
	Offset          int64 `json:"offset"`
	NextOffset      int64 `json:"next_offset"`
	OutputTruncated bool  `json:"output_truncated"`
}

// Bytes on the wire preserve arbitrary data for raw output.
type Page struct {
	PageInfo
	Stdout []byte `json:"stdout"`
	Stderr []byte `json:"stderr"`
}

type ExecResult struct {
	PageInfo
	Stdout string `json:"stdout"`
	Stderr string `json:"stderr"`
}

func (p Page) Text() ExecResult {
	return ExecResult{p.PageInfo, string(p.Stdout), string(p.Stderr)}
}

type PruneParams struct {
	TaskID      string        `json:"task_id,omitempty"`
	Apply       bool          `json:"apply"`
	OlderThan   time.Duration `json:"older_than_ns,omitempty"`
	ExplicitAge bool          `json:"explicit_age,omitempty"`
}

type PruneItem struct {
	TaskID  string `json:"task_id"`
	Session string `json:"session"`
	Status  string `json:"status"`
	Error   string `json:"error,omitempty"`
}
