# gssh 使用场景

## 跨终端跟进一次构建

假设 `builder` 是 `~/.ssh/config` 中设置了 HostName 的主机，项目目录已存在。把任务 ID 保存在工单或 CI 记录里，后续客户端只需 ID 即可找回结果。

```sh
gssh builder --detach --task-id build-104 --cwd /srv/project -t 1800 'make -j4'
gssh logs build-104 --tail 20 --follow
```

关闭日志窗口后，下一次终端或 Agent 对话仍可使用同一用户的 daemon。

```sh
gssh tasks --all --limit 10
gssh task build-104
gssh wait build-104 --timeout 60 --max-output 16K
```

如果 `wait` 的错误码为 `-32004`，可以继续等待。若任务状态为 `unknown`，先核对构建产物或业务记录。连接恢复后 gssh 不会重新提交该命令。

## 小预算读取大量输出

一次只读取 8 KiB，脚本根据字节游标继续，不依赖日志行长度。下面的例子用 Python 标准库读取一个已结束任务的所有保留页。两条流分别输出，逐页 JSON 适合文本，处理二进制时使用 CLI 的 `--raw`。

```python
import json
import subprocess
import sys

def gssh(*args):
    return json.loads(subprocess.check_output(["gssh", *args]))

task_id = "build-104"
info = gssh("task", task_id)
offset = info["first_offset"]
while offset < info["total_bytes"]:
    page = gssh("logs", task_id, "--offset", str(offset), "--max-output", "8K")
    sys.stdout.write(page["stdout"])
    sys.stderr.write(page["stderr"])
    offset = page["next_offset"]
```

`first_offset` 大于 0 表示较旧输出已轮转。下载完整构建产物时应使用 `gssh scp`。

## 多台主机的检查

```sh
printf '%s\n' web-a web-b web-c > hosts.txt
gssh batch -f hosts.txt --parallel 3 --connect-timeout 8 -t 20 -- 'uname -a'
```

每台主机结束就输出一行。调用方按 `host` 关联检查结果，可用该行的 `result.task_id` 查询历史。连接或提交失败时该行包含 `error`。批量命令的退出码只反映整批是否成功。

## 复制文件与取消

```sh
gssh connect -n dev user@host
gssh sync --timeout 300 --task-id upload-104 ./dist dev:/srv/project/dist
```

在另一个终端用 `gssh tasks` 查看进度中的传输，必要时执行 `gssh cancel upload-104`。传输通过独立 SFTP 通道进行。断开或取消不会主动关闭共享 SSH 连接。重新传输时，严格前缀文件可以续传，目录跳过候选文件前还会比对内容。

## 使用边界

交互式 shell、需要 PTY 的程序或依赖复杂 OpenSSH 配置时直接使用 ssh。需要在本机 daemon 消失后仍能接管远端进程时，可以使用 `--persist`，适合需要独立运行且输出量可控的 SSH 命令。普通 `--detach` 后台任务由本机 daemon 管理，历史记录能恢复到最近一次持久化状态。
