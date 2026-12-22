# Development notes

gssh is a single non-interactive CLI and local daemon for SSH and local tasks. The CLI auto-starts the daemon for operations that need it. See [DESIGN.md](DESIGN.md) for the protocol, state transitions, storage and shutdown semantics. README.md and API.md are in Chinese. DESIGN.md is in English.

## Checks

```sh
make build
uv run --with jsonschema python scripts/contract_test.py
go test -race ./...
go vet ./...
python3 scripts/profile_test.py
GOOS=windows GOARCH=amd64 go build ./...
GOOS=linux GOARCH=amd64 go build ./...
```

Use temporary HOME and socket paths for tests. The loopback SSH fixture in cmd/gssh/runtime_test.go creates its own identities, known_hosts file and empty agent. Tests should never depend on a user's real SSH configuration.

The v2 compatibility policy is in API.md. Keep schemas/v2.json, the CLI, help and contract checks consistent. The optional scripts under scripts/ that take host arguments use real SSH machines. Run those only with explicit test targets.

## Code map

- cmd/gssh contains CLI parsing, JSON results, RPC transport, daemon launch and shell completions generated from the help schema.
- internal/protocol defines request numbers, payloads and stable error fields. Retired message numbers stay vacant.
- internal/server owns the socket, routing, disconnect handling, session restore and shutdown. internal/task owns durable command state, log pages and cancellation. internal/exec handles process and SSH execution.
- internal/remote provides the persistent Bash supervisor and log reader. The local checkpoint in internal/task resumes queries without command replay. The skills package embeds the installable gssh skill.
- internal/session serializes reconnects and owns the session registry. Use AwaitClientCancelable when waiting for an SSH transport. internal/ssh handles configuration, authentication and host verification.
- internal/transfer and internal/portforward manage independent channels. internal/reconnect manages connection health. internal/persist saves session descriptions without passwords. internal/audit records task outcomes without raw command text.

Keep Unix socket ownership, peer credential checks, host verification, safe download paths and per-session reconnect serialization intact. A disconnected remote task can have an unknown outcome. Never replay commands automatically or equate channel closure with proof of termination.
