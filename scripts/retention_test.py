"""Exercise log budgets and explicit cleanup on the supplied SSH hosts."""
import concurrent.futures
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import uuid


def check(host):
    with tempfile.TemporaryDirectory(prefix="gssh-limits-", dir="/tmp") as home:
        Path(home, ".ssh").symlink_to(Path.home()/".ssh")
        env = dict(os.environ, HOME=home, GSSH_PROFILE="", XDG_RUNTIME_DIR="", GSSH_REMOTE_LOG_MIB="1",
                   GSSH_INSECURE_ACCEPT_NEW_HOST_KEYS="0")
        tid = "cap-" + uuid.uuid4().hex

        def cli(*args, code=0):
            p = subprocess.run(["bin/gssh", *args], capture_output=True, text=True,
                               env=env, timeout=160)
            if p.returncode != code:
                raise RuntimeError(f"{args[0]} {p.returncode} {p.stderr} {p.stdout[:400]}")
            return json.loads(p.stdout) if p.stdout.startswith(("{", "[")) else p.stdout

        try:
            job = cli(host, "--connect-timeout", "45", "--persist", "--task-id", tid, "-t", "120",
                      "head -c 2097152 /dev/zero; printf 'drained' >&2; exit 17")
            assert job["execution_started"]
            out = cli("wait", tid, "--max-output", "128", "-t", "140", code=17)
            assert out["remote_truncated"] and out["output_truncated"] and out["total_bytes"] == 1048583, str(out)[:400]
            assert cli("logs", tid, "--stderr")["stderr"] == "drained"
            assert not cli("prune", "--task-id", tid)
            options = ["prune", "--older-than", "0", "--task-id", tid]
            assert cli(*options)[0]["status"] == "eligible"
            assert not cli("task", tid).get("remote_cleaned")
            assert cli(*options, "--apply")[0]["status"] == "cleaned"
            assert not cli(*options)
            assert cli("task", tid)["remote_cleaned"]
            assert cli("logs", tid, "--stderr")["stderr"] == "drained"
            print(host, "bounded output, exit 17, preview, cleanup and local logs OK", flush=True)
        finally:
            try:
                cli("forget", tid)
            finally:
                cli("stop")


if len(sys.argv) < 2:
    sys.exit("pass SSH aliases")
with concurrent.futures.ThreadPoolExecutor(4) as pool:
    list(pool.map(check, sys.argv[1:]))
