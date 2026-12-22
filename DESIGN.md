# gssh execution model

The CLI submits a command to a local daemon and reads task state or output. An SSH transport can carry multiple commands, file transfers and forwards. Each command uses a fresh shell and an independent SSH channel or local process group. No remote component needs installation. The stable external contract is documented in [API.md](API.md).

## Ownership and protocol

The CLI checks the Unix socket owner, permissions and peer credentials on supported platforms. The daemon acquires an exclusive file lock before replacing a stale socket or recovering task state. Startup and shutdown serialize access to the listener and task manager. A custom socket gets a separate task directory. Session snapshots, audit files and daemon logs are also isolated by endpoint.

Each connection carries a revision handshake followed by one operation, except for a standalone stop request during upgrades. The imsg header contains a version byte, a two-byte type and a four-byte big-endian length. The JSON payload has a 4 MiB ceiling. Commands use new request numbers so older daemons reject unfamiliar execution modes.

| Request | Reply |
| --- | --- |
| MsgSubmit (24) | Detached metadata, a foreground result page, or a live sequence |
| MsgTask (25) | Current metadata |
| MsgLogs (26) | A page or a live sequence |
| MsgWait (27) | A final page or a wait deadline error |
| MsgForget (28) | Confirmation of deletion for a terminal job |
| MsgCancel (22) | Cancellation request accepted, final state still pending |
| MsgTaskList (23) | Active commands and transfers, optionally completed commands |
| MsgHello (29) | Protocol revision |
| MsgPrune (30) | Remote cleanup preview or per-job results |
| MsgReconnectSession (31) | Explicit SSH reconnection acknowledgement |

A live sequence contains zero or more MsgPage frames followed by MsgResult or MsgError. Page bytes travel as base64 in JSON. The CLI writes raw bytes for streaming or renders UTF-8 text in JSON results. An offset can split a UTF-8 character. Use raw output for byte-exact processing. Ordering is preserved within each stream. The JSON fields do not encode interleaving between streams.

The client uses an independent connection deadline and no implicit ten-second command or transfer deadline. With a positive command, wait or transfer timeout, the RPC adds a response margin. Waiting has its own timer and never cancels the job. Disconnects cancel attached commands and transfers. Detached commands belong to the daemon. Log readers and waiters own only their socket.

## State and recovery

SSH operations require an explicit target. Connecting returns a registration UUID. Shorthand execution, batch jobs and workspace transfers carry it on the subsequent request. A replacement session under the same name fails the identity check. A named profile has its own socket, state directory and task namespace. The task manager reserves an ID by creating a private directory named after the hex-encoded ID. An exclusive reservation and a metadata snapshot precede dispatch. ID collisions are rejected even after completion and restart. Only explicit deletion releases an ID. This protects clients that use stable IDs while the record exists. It does not provide exactly-once execution across machines.

Each job owns its cancellation context, metadata, output and notifications. The manager lock protects the registry. A job mutex protects writes, snapshots and transitions. Output readers get a page and its corresponding change channel under the same job lock. They release it before socket writes. Slow readers can fall behind retention and receive an expired-offset error. A reader never holds a lock while waiting for the process to exit.

Local processes run in their own process group on Unix. Cancellation targets that group. SSH execution waits for the session manager's current transport, opens a channel and issues one exec request. The command runs via Bash located through PATH. The daemon tracks three pieces of evidence independently.

| Evidence | Meaning |
| --- | --- |
| execution_started is false | Failure occurred before the command could be dispatched |
| execution_started is null | No positive acknowledgement is available |
| execution_started is true | The process started locally or the SSH peer acknowledged exec |
| exit_code is an integer | The executor collected an exit status |
| safe_to_retry is true | The executor knows the command did not start |

When an SSH channel disappears without an exit status, the outcome is unknown. Cancellation requests a signal and channel closure. A successful write of either request cannot prove that a remote process tree has stopped. Reconnection serves future operations and never replays commands. A failed submission RPC preserves the task ID so callers can inspect it.

Metadata snapshots use a temporary file, sync and atomic rename. A daemon restart converts unfinished ordinary records to unknown and recovers the last complete log record. Completed jobs are immediately readable. Only the task ID, session, kind, timestamps, status, counters and error details are retained as metadata. Command strings, environment assignments and input payloads are omitted. Command audit entries carry task ID, session and outcome. Output may contain sensitive data.

Normal shutdown closes the listener, saves session descriptions, cancels workers, closes transports, drains connections and releases the task-store lock before acknowledging stop. The daemon process waits for shutdown completion. Restored password-only sessions need fresh authentication. Keys and SSH agent identities can support automatic reconnect.

## Output storage

Each task keeps at most 32 segments, each containing up to 1 MiB of output plus record headers. A record has a four-byte big-endian length with the high bit set for stderr. Payload offsets exclude headers. A segment number follows directly from an absolute offset. The writer removes the oldest segment as it rotates. A log write failure is recorded separately and the executor keeps draining both output streams to avoid a blocked process.

The default page is the latest 64 KiB. A request may raise its combined byte budget to 512 KiB. An explicit offset reads forward. Tail filtering operates independently on both streams after selecting the byte window. The response includes the window boundaries, earliest retained byte, total captured bytes and truncation flag. Task count is not capped. Operators can delete completed records with `forget`.

## Connections and transfers

SSH config resolution supports Host, HostName, User, Port, IdentityFile and a single ProxyJump. Explicit CLI options win. Host key verification uses known_hosts and defaults to rejecting unknown keys. All default signers and ssh-agent signers share one publickey authentication method because the Go SSH client skips methods it already tried. Agent connections close after the handshake. Session reconnects serialize dial and adoption, and callers await in-progress connections. Active forwards restart after reconnection.

Batch workers process a bounded number of hosts concurrently and publish results in completion order. The output consumer writes one JSON line at a time. Command results use the same task manager and logs as single-host execution.

SCP-style transfers use a dedicated SFTP channel on an existing SSH session. Directory sync checks content with SHA-256 before skipping size and whole-second mtime matches. A verified strict prefix permits resume. Downloads use platform-specific safe filesystem helpers. The `-t` or `--timeout` option, explicit cancellation and disconnect close the transfer channel independently of the shared transport. Transfer IDs share the active command namespace. Completed transfers do not create command history.

See [README.md](README.md) for usage and client workflows.

## Resource policy

Clients negotiate an RPC revision before sending a command on the same socket. An incompatible daemon can still receive a stop request. Foreground private output uses a bounded in-memory ring accessible only to the submitting request. The manager accounts for local log records including headers, rejects excess concurrency, and evicts old terminal output without freeing task identities. See README for defaults.

## Independent remote jobs

Explicit persistent mode uses a UUID directory under the remote user's home and an independent Bash supervisor launched via nohup and setsid. The supervisor owns one job group, its output files, a cancellation marker and an atomically published result. The daemon never kills a PID obtained from a remote file. It verifies the stored SSH destination before each operation. Only submission carries a command. Subsequent operations read the two streams from independent byte cursors in bounded pages or request cancellation. The remote files persist until cleanup.

A local checkpoint saves the destination, UUID, cancellation request and cursors alongside metadata. Recovery resumes polling without resubmitting the command. An inconsistent partial cache is rebuilt from the original remote files. The local shutdown context terminates polling only. Missing supervision without an exit record yields an unknown outcome. Connectivity failures leave synchronization pending. Ordinary detached jobs still follow the local daemon lifetime.

## Filtered snapshots

The log length word now reserves bit 30 for a following eight-byte Unix millisecond timestamp. Legacy records without this bit remain readable. Each stream is matched separately with Go regular expressions and merged context ranges. Search concurrency is bounded to limit memory pressure. An unpositioned search scans retained history before applying the output budget. A positioned search consumes at most one input page and returns its original byte cursor. The compact response omits empty streams and redundant metadata.

## Task index

Commands and active transfers share an ID registry, a bounded active set and a chronological index. An exclusive ID cursor uses binary search. Finished commands without remaining output can move to a cold metadata file. Startup indexes its filename, loading the record on demand. An archived ID remains unavailable until explicitly forgotten. Transfers leave the registry as soon as their RPC finishes.

## Remote retention

Persistent workers write to two private named pipes. Each reader saves a bounded prefix, captures a one-byte overflow marker and drains remaining bytes. The supervisor waits for capture completion before atomically publishing the command result. The daemon records the truncation flag independently of the exit status. Expiry uses only the registry of successfully synchronized terminal jobs with matching connected sessions. Explicit pruning is a preview unless requested with `--apply`.
