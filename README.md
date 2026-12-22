# gssh

[最新版本](https://github.com/wlc952/gssh/releases/latest) · [v2 接口](API.md) · [版本记录](CHANGELOG.md)

gssh 让脚本和 AI Agent 在 SSH 主机上提交命令，离开终端后再回来读日志、等待结果或请求取消。一个 Go 二进制同时提供 CLI 和按需启动的本地 daemon。远端需要标准 SSH 服务和 PATH 中的 Bash，文件传输还需要 SFTP。全程非交互，无需安装远端常驻程序。

## 从 v1 升级

1. 用旧版 `gssh tasks` 确认普通任务和传输已结束，再执行 `gssh stop`。保留 `~/.gssh`，随后安装新版本。新版也能停止旧 daemon。
2. 本地直接使用 `gssh run '命令'`。旧的具名本地会话会被跳过，已完成的任务记录、日志和去重 ID 仍然可读。
3. 远端使用 `gssh dev '命令'` 或 `gssh exec -n dev '命令'`。不再需要 `use`。密码会话可执行 `gssh reconnect dev --password-stdin` 重新认证。以前的独立持久任务会继续同步。
4. 更新脚本读取 [v2 接口](API.md)。已经安装官方 v1 Skill 时，可执行 `gssh skill install codex --upgrade`。同样适用于 claude 和 opencode，修改过的 Skill 不会被替换。

## 快速开始

使用 Go 1.26.2 或更新版本构建。默认安装到 `~/.local/bin`，请确保此目录已加入 PATH。

```sh
make install

# 先在本机体验任务流程
gssh run --detach --task-id demo-1 'echo start; sleep 2; echo done'
gssh logs demo-1 --follow
gssh wait demo-1
gssh tasks --all --limit 10
gssh forget demo-1
```

如果 `~/.ssh/config` 中有配置了 `HostName` 的别名 `dev`，可以直接执行 `gssh dev 'pwd'`。也可以显式给连接起名。

```sh
gssh connect -n dev user@host
gssh exec -n dev --cwd /srv/project --detach --task-id build-42 'make -j4'
gssh task build-42
gssh logs build-42 --tail 50 --max-output 16K
gssh wait build-42 -t 30
```

`--detach` 返回提交时的状态，退出码 0 表示 daemon 已接受任务。用 `wait` 获取命令退出码。等待超过 30 秒时，上例只会结束等待，构建继续运行。

## 命令和任务

| 操作 | 行为 |
| --- | --- |
| `gssh user@host [flags] command` | 建立或复用连接并执行 |
| `gssh exec -n dev [flags] command` | 在指定会话执行，必须提供 `-n` |
| `gssh run [flags] command` | 在 daemon 所在机器执行，默认使用 CLI 当前目录 |
| `gssh tasks` | 列出活动命令和文件传输，默认 JSON 数组 |
| `gssh tasks --all --limit 20` | 按创建时间倒序，包含已完成的命令 |
| `gssh task ID` | 只读状态、时间、退出码和日志范围 |
| `gssh logs ID [--follow]` | 读取日志，跟随模式持续输出原始字节直到任务结束 |
| `gssh wait ID [-t 秒]` | 返回结果和命令退出码，不限时为默认值 |
| `gssh cancel ID` | 请求取消活动命令或传输，用 `task` 核实命令最终状态 |
| `gssh forget ID` | 删除已结束任务的记录和日志，持久任务默认同时清理远端 |
| `gssh help --json` | 获取命令、参数和能力清单 |

执行参数放在命令前。一个命令字符串由 Bash 解析，传入多个参数时 gssh 会逐项做 shell 引号转义。每个命令都启动独立的 shell。使用 `--cwd`、可重复的 `-e KEY=VALUE` 或 `--env` 指定上下文。

```sh
gssh dev -t 120 --cwd /srv/project -e MODE=test 'echo "$MODE"; make test'
printf 'input\n' | gssh exec -n dev --stdin 'cat'
gssh run --stdin-file input.txt --stream 'wc -l'
```

`-t` 在执行时限制任务时长，在 `wait` 时只限制等待时长，在 `scp` 时限制传输时长。0 表示不限时。SSH 连接使用独立的 `--connect-timeout`。输入由 CLI 一次性读取并随请求发送，当前命令输入上限为 2 MiB。大文件请用 `scp`。

### 输出预算和日志

默认返回 JSON，包含 `task_id`、`status`、`stdout`、`stderr`、`exit_code`、`total_bytes`、`output_truncated` 和游标等字段。输出预算按两个流合计的原始字节计算，默认取最后 64 KiB，单页至多 512 KiB。支持字节数或 K 后缀。JSON 转义和元数据会增加实际响应大小。

```sh
gssh logs build-42 --max-output 8K --tail 30
gssh task build-42
gssh logs build-42 --offset 0 --max-output 16K
gssh logs build-42 --offset 16384 --follow
```

- 省略 `--offset` 时从末尾取一页，`--tail N` 再分别取该页 stdout 和 stderr 的最后 N 行。很长的首行可能只剩后半段。
- 从 `first_offset` 开始分页，将响应的 `next_offset` 传给下一次 `--offset`。两个流共用字节游标。`--tail` 与 `--offset` 互斥。已轮转的偏移返回错误码 `-32007`，重新查询 `task` 获取可读范围。
- `output_truncated` 为真表示当前页没有覆盖完整输出，或保存日志时发生错误。若有 `log_error`，请先检查本机磁盘。
- `--raw` 保留原始字节，适合二进制或切分 UTF-8 字符的页。前台执行时单用 `--raw` 会从头流式输出，避免管道静默丢失前缀。`--stream` 还会向 stderr 打印任务 ID。日志快照与 `wait` 的 `--raw` 仍遵守单页预算。
- `logs --follow` 先读指定范围，然后跟随新增输出。关闭跟随或等待客户端不会取消任务。前台命令客户端断开时 daemon 会请求取消，需要继续运行的命令请显式加 `--detach`。

### 失败处理

命令状态为 `running`、`succeeded`、`failed`、`cancelled`、`timed_out` 或 `unknown`。成功启动的命令即使以非零值退出，也会保留 stdout、stderr 和退出码。没有可靠退出码时，`exit_code` 为 `null`。前台执行和 `wait` 在这种情况下用 124 表示超时、130 表示取消、125 表示其他执行错误或结果未知。命令本身也可能返回这些数字，请结合 JSON 状态判断。

**普通任务的 SSH 重连只能恢复后续通信。** 如果远端确认启动后连接丢失，gssh 会记录 `execution_started: true`、`status: "unknown"` 和 `safe_to_retry: false`。缺少启动确认时 `execution_started` 可以为 `null`。仅在确认没有发出命令时，任务才可能标为 `safe_to_retry: true`。gssh 不会自动重放命令。

对于有副作用的操作，提交前指定业务唯一的 `--task-id`。可用 1 到 96 个 ASCII 字母、数字、点、下划线或短横线，首字符为字母或数字。记录仍在时重复提交会被拒绝。答复丢失时先查原 ID。删除历史后该 ID 可以复用。

CLI 参数错误和 RPC 错误通过 stderr 输出 JSON，包含 `code`、`message`、`retryable` 和已知的 `task_id`、`session`。已提交任务的执行错误保存在结果的 `error` 字段中。`retryable` 只针对该请求，例如 `wait` 超时可以重新等待。

| 错误码 | 含义 |
| --- | --- |
| -32001 | 找不到任务 |
| -32002 | ID 已占用 |
| -32003 | 当前状态不允许该操作 |
| -32004 | 等待超时，原任务不受影响 |
| -32005 | 执行器出错、取消或超时 |
| -32006 | 提交或执行结果无法确认 |
| -32007 | 请求的日志范围已轮转 |

## 连接、传输和批量执行

默认使用 ssh-agent 和本机默认密钥。`-i` 指定密钥，`-p` 指定端口。支持 SSH 配置中的 Host、HostName、User、Port、IdentityFile 和单跳 ProxyJump。首次连接要求已有可信的 `known_hosts` 记录。密码可用 `--password-stdin` 输入，不能与命令的 `--stdin` 共用。

```sh
gssh connect -p 2222 -i ~/.ssh/id_ed25519 -n dev user@host
gssh list --json
gssh reconnect dev
gssh run 'pwd'
gssh scp --timeout 300 ./archive.zip dev:/srv/project/
gssh sync ./dist dev:/srv/project/dist
gssh scp dev:/var/log/app.log ./logs/
gssh forward -n dev -L 8080:80
gssh forward -n dev -R 9000:3000
gssh forwards --json
gssh batch -f hosts.txt --parallel 4 -t 30 --tail 20 -- 'uname -a'
```

- `scp` 和 `sync` 共用 SFTP 传输实现，支持严格前缀续传。目录同步跳过大小和时间相同的文件前会再校验内容。传输 ID 默认打印到 stderr。添加 `--json` 可获取任务 ID、传输字节数、耗时和结果。可用 `cancel` 取消。传输只在运行期间可查，断开客户端会取消传输。
- `forward-close ID` 支持唯一前缀。远程转发默认绑定回环地址。会话重连时尝试恢复转发。
- 主机文件每行一个 SSH 别名或 `user@host`，支持空行和 # 注释。批量结果按完成顺序输出 JSON Lines，每台都有 host 字段。任一主机失败时整批返回非零。
- `kill name` 关闭会话。对应的转发也会被关闭。

## 存储和早期版本迁移

daemon 按需启动，`gssh ping` 检查运行状态。`gssh stop` 取消普通运行中的命令、暂停持久任务同步并保存会话。正常停止后可以查询历史。daemon 崩溃后，缺少结束记录的普通任务会在重启时标为 `unknown`。普通模式无法接管失联的远端进程，远程取消也无法保证其所有子进程都已退出。

默认任务目录为 `~/.gssh/tasks`，自定义 `-S socket` 使用按路径区分的任务目录。任务文件权限为 0600，目录为 0700。每个任务按 1 MiB 输出分段，最多保留 32 段，另有帧头开销。命令元数据保留到主动删除，可用 `forget` 清理。命令元数据和执行审计省略原始命令、环境变量及输入。**命令打印的内容会留在本地日志中，包括命令主动输出的秘密。** SSH 密码不持久化，重启后密码会话需重新认证。

如果从 v0.3 或更早版本迁移，还需要更新以下用法。

- 移除 `--pswd`、`--sudo`、`--sudo-user`、`--sudo-login` 以及独立的 `sftp ls/mkdir/rm`。SSH 密码改用 `--password-stdin`。文件复制和同步保留。
- `tasks` 和连接结果默认返回 JSON。批处理按完成顺序返回。命令默认按预算截取结果，之前依赖全部文本的管道可用 `--raw`。
- `-S` 放在子命令之前。可用 `gssh completion bash|zsh|fish` 重新生成补全脚本。

实现见 [DESIGN.md](DESIGN.md)。开发检查使用 `go test -race ./...` 和 `go vet ./...`。

## 实机验证

常规 CI 使用回环 SSH 和临时目录。涉及远端的脚本需要明确指定可用的测试主机。

| 命令 | 验证内容 |
| --- | --- |
| `python3 scripts/upgrade_test.py /path/to/v1/gssh --host dev` | 使用独立 HOME 测试旧 daemon 拒绝执行、历史恢复、Skill 升级和远端持久任务接管 |
| `python3 scripts/retention_test.py dev` | 限额、清理预览、实际清理与本地结果保留 |
| `python3 scripts/profile_test.py` | 仅在本地并发检查配置隔离，无需 SSH |

`make build` 后，可选执行 `python3 scripts/platform_test.py host-a host-b`。请传入允许测试的 SSH 别名。脚本用临时 HOME 隔离 daemon 和任务记录，通过本机 SSH 配置连接，验证后台任务、退出码、日志分页、标准输入、批量执行和历史恢复。常规 CI 只使用本机回环测试环境。版本记录见 [CHANGELOG.md](CHANGELOG.md)。

## 运行限制和诊断

`gssh doctor dev` 使用独立的新连接进行 SSH 握手和健康检查，保持已有会话不变。输出包含端口、配置的认证来源、跳板使用情况和连接耗时，不展示用户名、实际地址、密钥路径或密码。失败时按连接、主机密钥、认证、超时分类。普通 RPC 在发送命令前检查协议版本。若报 `-32008`，请在任务结束后执行 `gssh stop`，下次调用会启动匹配的 daemon。

`gssh exec -n dev --no-log --max-output 8K 'command'` 只把最后一页保存在内存，返回给本次调用。仍保留任务元数据和执行结果状态，后续读取输出会报 `-32007`。仅用于前台单次结果，不能结合后台或流式执行。它无法控制命令本身写出的文件。

以下环境变量在启动 daemon 时读取，取正整数。

| 变量 | 默认值 | 用途 |
| --- | --- | --- |
| GSSH_MAX_TASKS | 32 | 此 daemon 的并发命令与传输总上限 |
| GSSH_LOG_MIB | 512 | 本地任务输出文件的总 MiB 配额，包含帧头，不含元数据和审计 |
| GSSH_LOG_DAYS | 7 | 完成任务的输出保留天数 |

启动时及每小时清理到期输出。超过配额的 75% 时也会在下一次提交前从最早完成的任务开始清理。活动任务不会被自动清理，达到硬上限后继续执行并在结果里标明 `log_error`。自动清理保留任务 ID 和结果状态。

## 远端持久任务

本地电脑可能断网、休眠或关机时，可以显式选择 `--persist`。它隐含后台执行，要求远端有 Bash、nohup、setsid、wc、tail、head、cat、mkfifo、mv 和可写的 HOME。可在 Android 的 Termux 或 Linux 上使用。普通 `--detach` 仍由本地 daemon 托管。

```sh
gssh dev --persist --task-id build-105 --cwd /srv/project -t 3600 'make -j4'
# 等 execution_started 为 true 后，即可离开本地终端
gssh task build-105
gssh wait build-105 -t 60
gssh logs build-105 --tail 20
gssh forget build-105
```

- 远端 Bash 进程负责执行、计时、响应取消并原子写入退出记录。终止本地 daemon 只停止同步。远端重启、系统清理后台进程或磁盘故障仍可能导致结果未知。请保留本机的任务目录，换电脑或删除记录后无法凭 ID 找回。
- 每次重启后，daemon 从上一次读取位置同步两个输出流。状态为 `running` 且 `sync_pending: true` 表示最近无法确认远端状态。需要密码时请重新连接原会话。取消请求也会等到恢复通信后才送达。建议使用 `wait -t` 定期检查。
- 远端输出保存在专用的 `~/.gssh-job-<UUID>` 私有目录。远端和本地的输出配额分别设置。 推荐设置执行时限并及时执行 `forget`，它会在退出记录存在时清理两端。只删除本地记录可以加 `--local-only`，此后需自行管理远端文件。持久模式不支持标准输入、前台流式模式或 `--no-log`。
- `python3 scripts/persist_test.py host-a host-b` 在指定的测试主机启动短任务，强制退出隔离的本地 daemon，再检查恢复、取消、超时和清理。

## 工作空间

```sh
gssh workspace create backend --host dev --cwd /srv/project -e MODE=test
gssh backend 'pwd'
gssh backend --detach -e MODE=ci 'make test'
gssh sync ./src backend:src
gssh workspace list
gssh workspace remove backend
```

个人配置保存在 `~/.gssh/workspaces/名称.yaml`，重复创建会报错。也可以在项目的当前工作目录编写 `.gssh.yaml`，执行前请核对项目中的目标和环境变量。环境配置会以明文保存，避免写入秘密。列表只显示环境变量名称。

```yaml
workspaces:
  backend:
    host: dev
    cwd: /srv/project
    env:
      MODE: test
```

个人配置优先于项目配置。内置子命令及已有 HostName 别名优先于工作空间简写，重名时使用 `gssh workspace exec backend 'pwd'`。命令行 `--cwd`、`-e` 覆盖工作空间默认值。`sync` 自动建立工作空间连接，远端路径相对其 cwd 解析，拒绝绝对路径和越出目录的相对路径。普通 `scp` 继续只使用已有会话。配置不提供远端文件系统隔离。

可用 `python3 scripts/workspace_test.py host-a host-b` 在远端临时目录测试环境覆盖和 SFTP 上传下载。

## Agent 集成与日志搜索

```sh
gssh skill show
gssh skill install codex
gssh skill install claude
gssh skill install opencode
```

根据使用的客户端选择一个安装命令。Skill 随二进制分发，安装时无需联网。默认写入 `~/.codex/skills/gssh`、`~/.claude/skills/gssh` 或 `~/.config/opencode/skills/gssh`。支持 CODEX_HOME 和 XDG_CONFIG_HOME。遇到不同内容的已有文件会停止，不会直接覆盖。

```sh
gssh dev --compact 'uname -m'
gssh logs build-42 --stderr --grep '(?i)error|failed' -C 2 --compact
gssh logs build-42 --since 5m --stdout --max-output 8K
gssh logs build-42 --after 8192
```

`--compact` 精简前台结果、日志快照和等待结果，保留退出码、状态、耗时和必要的错误信息。日志游标 `--after` 与 `--offset` 等价，使用前一次返回的 `next_offset`。

默认搜索所有本地保留的日志，再裁剪到输出预算。指定游标后只搜索该页的原始字节范围，跨页的行可能被切断。正则表达式采用 Go 语法，按每个流独立匹配，`-C` 保留匹配行附近的上下文。正则检索只支持快照。`--since` 按 daemon 接收日志的时间过滤，远端持久任务离线期间的输出按同步时间计算。旧版无时间戳的记录使用任务创建时间。

## v2 接口与性能

`gssh schema` 打印内嵌的 [v2 Schema](schemas/v2.json)。[接口约定](API.md) 说明响应类型、游标语义、版本兼容和自动化验证。GitHub Release 同时分发 Schema、各平台压缩包和 SHA256SUMS。

以下为一次 macOS arm64 客户端对局域网 Linux RISC-V 主机的实测。每种方式预热一次，再轮流串行执行 100 次 `true`，每次启动独立 CLI。计时包括启动、执行和退出。gssh 使用 v0.8.0 的 `--compact`，包含本地任务记录开销。

| 调用方式 | 中位耗时 | P95 |
| --- | ---: | ---: |
| OpenSSH 每次新连接 | 478.95 ms | 538.21 ms |
| OpenSSH ControlMaster | 87.16 ms | 97.33 ms |
| gssh 复用会话 | 98.57 ms | 112.74 ms |

在该环境中 ControlMaster 的短命令延迟最低。网络、认证方式、磁盘和远端负载都会影响结果。可用 `python3 scripts/benchmark.py host-alias -n 100` 在允许测试的主机上复测。

## 安装和卸载

`make install` 默认安装到 `~/.local/bin/gssh`，可通过 `make install PREFIX="$HOME/.venv"` 自定义。Fish 用户可以执行 `make install-fish`，默认写入 `~/.local/share/fish/vendor_completions.d/gssh.fish`。可分别使用 `make uninstall` 和 `make uninstall-fish` 删除安装的文件。自定义安装时请使用相同的 PREFIX。卸载会保留任务记录和用户配置。

## 任务历史与归档

`gssh tasks --all --limit 20` 从最新任务开始列出。将最后一条的 ID 传给 `gssh tasks --all --limit 20 --before ID` 继续读取，不包含游标所在记录。游标被删除时重新查询第一页。传输和命令共享活动任务上限，传输结束后释放 ID。

设置 daemon 环境变量 `GSSH_ARCHIVE_DAYS` 可调整普通任务元数据归档期限，默认 30 天。已完成、无剩余日志且无存储错误的普通命令会移动到归档目录，历史查询按需读取，仍需 `forget` 释放 ID。持久任务保留远端清理信息。

## 远端日志保留和清理

- 新的持久任务按 stdout、stderr 分别保留最初的 32 MiB，可在启动 daemon 前通过 `GSSH_REMOTE_LOG_MIB` 设置每条流的 MiB 上限。超出部分会持续读出并丢弃，任务的退出码仍然有效。查看 `remote_truncated` 和 `output_truncated` 判断是否缺少输出。任务自行创建的文件不受此限制。
- `gssh prune` 默认只列出已完成至少 7 天的持久任务。`gssh prune --older-than 24h --task-id build-105` 可以限定范围。核对预览后加 `--apply` 清理远端专用目录，保留本地日志和任务 ID。`--older-than 0` 包含刚结束的任务。若有失败，逐条报告并返回非零状态。
- daemon 每小时尝试清理已到期的新任务，默认 7 天，可通过 `GSSH_REMOTE_LOG_DAYS` 调整。自动清理只使用已连接且匹配原目标的会话，跳过旧版任务、状态未知和日志异常的任务。离线时不会自动连接清理。按任务计时，远端没有后台清理服务。主动 `forget` 可同时清理本地记录。

## 多 Agent 隔离

```sh
gssh --profile agent-a dev --detach --task-id build 'make test'
gssh --profile agent-b dev --detach --task-id build 'make test'
gssh --profile agent-a wait build
gssh --profile agent-b wait build
```

可以在同一个终端或 Agent 进程里设置 `GSSH_PROFILE`，Fish 示例为 `set -gx GSSH_PROFILE agent-a`。命令行 `--profile NAME` 或自选 `-S socket` 优先。每个配置有独立的 daemon、SSH 会话、任务、审计和运行日志。配置共享当前用户的 SSH 凭据和工作空间，不提供操作系统级访问隔离。默认端点保留原有 SSH 会话和历史。自定义 socket 升级后会话快照独立存储，首次使用请重新连接。

所有端点都要求 `exec`、`forward` 和 `kill` 显式指定目标。在同一配置内复用会话名时，SSH 简写、工作空间传输和端口转发会核对其所属的会话注册，防止并发替换造成目标混淆。
