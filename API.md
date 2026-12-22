# gssh CLI v2 兼容性约定

`gssh help --json` 返回 `api_version: 2` 和当前功能清单。`gssh schema` 输出内嵌的 [JSON Schema Draft 2020-12](schemas/v2.json)，无须访问网络或启动 daemon。程序应按操作选择对应的 `$defs`，例如 `#/$defs/Result`。根定义允许多种响应，包括较精简的结果。

## v1 迁移

[旧版 Schema](schemas/v1.json) 保留供已有客户端查阅。v2 删除了 `local` 和 `use`，不再隐式选择会话。`exec` 和 `forward` 必须提供 `-n NAME`，本地执行统一使用 `run`。Session 增加随注册变化的 `session_id`，类型固定为 ssh。Task 仍可描述本地命令。请在同一 `--profile` 中查询和取消原任务。

## 响应类型

| 操作 | JSON 定义 |
| --- | --- |
| `exec`、`run`、SSH 简写、工作空间命令、`wait`、`logs` 的默认结果 | Result |
| 上述命令的 `--compact` 结果 | CompactResult |
| `--detach`、`--persist`、`task` | Task |
| `tasks`、`tasks --all` | History |
| `cancel`、`forget` | Action |
| `batch` 的每条 JSON Lines 记录 | BatchItem |
| `scp --json`、`sync --json` | Transfer |
| `prune` 的清理预览或逐项结果 | Prune |
| `reconnect NAME` | Reconnect |
| `connect`、只连接的 SSH 简写 | Session |
| `list --json`、`forwards --json` | Sessions、Forwards |
| `doctor`、`help --json` | Doctor、Help |
| `workspace list`、`workspace create/remove`、`skill install` | Workspaces、WorkspaceAction、SkillInstall |
| CLI 或 RPC 失败的 JSON 错误对象 | Error |

默认 JSON 使用 UTF-8。调用方读取 stdout 并检查进程退出码。CLI 参数或请求失败时，错误对象写到 stderr。命令执行后的非零退出状态仍有正常结构的结果，执行器错误可包含在 `error` 字段。批处理按完成顺序逐行返回，最终退出码反映整批成败。原始输出、实时流、补全脚本、人工可读状态和审计文件不遵循响应 Schema。传输和流式操作可在 stderr 混入任务 ID 或远程输出。

## 状态和游标

- `exit_code` 为整数或 null。前台命令和 `wait` 传播实际退出码。当没有退出码时，124 表示超时，125 表示未确认或执行器失败，130 表示取消。进程的数字可能与远端命令自己的退出码重合。
- 提交后台任务时保存 `task_id`。它在同一存储内唯一，直到显式删除。任务状态取值为 running、succeeded、failed、cancelled、timed_out、unknown。只在 `safe_to_retry` 为 true 时才有未执行的证据。`retryable` 指该次 RPC。等待超时可以重新等待，不意味着可以重交命令。
- `created_at` 和 `finished_at` 在任务中是 RFC 3339 时间，在会话中 `created_at` 是 Unix 秒。`duration_ms` 是本地提交到记录结束的毫秒数，可能包含离线时间。运行中为 0。
- `offset` 指向读窗口首字节，`next_offset` 指向第一个未扫描字节。`first_offset` 为最早可读位置，`total_bytes` 为累计保存的原始字节数，均合并两个流计数。过滤后游标仍按原始输入前进。检查 `log_error` 判断日志是否完整。
- `--compact` 允许省略空输出和默认值。需要状态证据或完整游标时优先使用完整结果。

- 历史分页使用 `tasks --all --limit N --before ID`，ID 为前一页最后一项，游标项不重复。与日志的字节游标相互独立。
- `remote_truncated` 表示持久任务远端输出超过配额。超额内容无法从缓存找回。`remote_cleaned` 表示已清理远端目录。清理不会释放本地任务 ID。

## 版本政策

同一主版本保留上述命令和参数的含义、必需字段、字段类型、已公布状态和错误码。兼容更新可增加可选字段、命令、能力和错误码。客户端应忽略未知字段，并保守处理未知错误。破坏性变更需要新主版本和迁移说明。

本约定覆盖 CLI。内部 RPC、磁盘格式和未声明的实现细节可独立升级。daemon 协议不兼容时会返回 -32008，请等普通任务完成后停止旧 daemon。持久任务允许在重启后同步。升级前请保留本机任务目录，避免在新旧版本间来回切换。

运行 `make build` 后，使用 `uv run --with jsonschema python scripts/contract_test.py` 对真实 CLI 输出做本地验证。该测试使用隔离的 HOME 和临时 socket。
