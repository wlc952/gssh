---
name: gssh
description: Use gssh to run authorized SSH commands, resume remote builds or tests, inspect task logs, or sync files in a configured workspace. Use when the user mentions gssh or the project uses gssh for remote work.
---

Use the user's chosen host and task scope. Check `gssh help --json` for installed capabilities. Use `gssh list --json` for sessions and `gssh workspace list` for project defaults. Check the host, directory and environment in project configuration before using a workspace shorthand.

In v2 use `gssh exec -n NAME COMMAND` for an existing session and `gssh run COMMAND` locally. Reauthenticate with `gssh reconnect NAME`. Preserve the same `--profile NAME` or `GSSH_PROFILE` for all operations on one task. Separate agent contexts can use independent profiles. A task ID belongs to one profile.

## Resume work

Look up the supplied ID with `gssh task ID`. If the user refers to a previous run, inspect `gssh tasks --all --limit 10` and match the session, time and ID. When ambiguous, clarify the target before cancelling, deleting or resubmitting anything.

- Use `gssh logs ID --tail 40 --max-output 8K` for a small snapshot. Try `--stderr` or `--grep '(?i)error|failed' -C 2` for diagnostics. Save `next_offset` and pass it as `--after N` to read new output. If the cursor expired, resume at `first_offset`.
- Use `gssh wait ID -t 30 --compact` for a bounded wait. Error -32004 ends only the wait. Inspect status and the actual command exit code.
- For `unknown`, missing acknowledgements or `sync_pending`, verify the remote state before taking further action. Avoid repeating a command with possible side effects. A fresh connection does not confirm a prior result.

## Start work

For a short command use `gssh HOST --compact 'command'`. Pass `--cwd` and `-e KEY=VALUE` before the command. A single string is Bash syntax. Multiple arguments are quoted individually.

For longer work use `gssh HOST --detach --task-id ID 'command'` and preserve the returned ID. Choose `--persist` when work must survive local shutdown and remote log storage is appropriate. Check `execution_started`. Persistent mode uses capped remote logs. Inspect `remote_truncated`, `output_truncated` and `log_error` before relying on a result. Use `gssh prune --task-id ID --older-than 0` to preview cleanup. Only apply cleanup within the authorized scope. For sensitive foreground output use `--no-log`, limit the result and avoid printing secrets.

Use `gssh sync ./src WORKSPACE:src` for a configured workspace or `gssh scp ./file SESSION:/path` for an existing session. Use OpenSSH for interactive terminals or unsupported connection settings. A submission failure with uncertain execution is not a reason to rerun the same action through another transport.
