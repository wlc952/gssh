"""Opt-in cross-host tests. Only pass SSH aliases you intend to test."""
import argparse
import concurrent.futures
import json
import os
from pathlib import Path
import subprocess
import tempfile
import uuid

parser = argparse.ArgumentParser()
parser.add_argument("hosts", nargs="+")
parser.add_argument("--binary", default="bin/gssh")
args = parser.parse_args()


def cli(*argv, code=0, stdin=""):
    p = subprocess.run([args.binary, *argv], text=True, input=stdin, env=env,
                       capture_output=True, timeout=120)
    if p.returncode != code:
        raise RuntimeError(f"{argv[0]} returned {p.returncode}: {p.stderr} {p.stdout[:300]}")
    return p.stdout


def check(host):
    tid = "check-" + uuid.uuid4().hex
    submit = json.loads(cli(host, "--connect-timeout", "45", "--detach", "--task-id", tid, "-t", "60",
                            "uname -sm; sleep 1; echo done; echo warning >&2; exit 7"))
    assert submit["task_id"] == tid
    result = json.loads(cli("wait", tid, "-t", "75", code=7))
    assert result["exit_code"] == 7 and result["stderr"] == "warning\n"
    assert result["stdout"].endswith("done\n") and result["execution_started"]
    assert json.loads(cli("logs", tid, "--offset", "0", "--max-output", "3"))["next_offset"] == 3
    match = json.loads(cli("logs", tid, "--stderr", "--grep", "warn", "--since", "5m", "--compact"))
    assert match["stderr"] == "warning\n" and "stdout" not in match
    assert cli(host, "--raw", "--stdin", "cat", stdin="roundtrip\n") == "roundtrip\n"
    print(host, result["stdout"].splitlines()[0], "OK", flush=True)
    return tid


with tempfile.TemporaryDirectory(prefix="gssh-check-", dir="/tmp") as home:
    Path(home, ".ssh").symlink_to(Path.home()/".ssh")
    env = dict(os.environ, HOME=home, GSSH_PROFILE="", XDG_RUNTIME_DIR="", GSSH_INSECURE_ACCEPT_NEW_HOST_KEYS="0")
    cli("start")
    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
            ids = list(pool.map(check, args.hosts))
        inventory = Path(home, "hosts")
        inventory.write_text("\n".join(args.hosts))
        lines = cli("batch","--connect-timeout","45", "-f", str(inventory), "-t", "10", "--", "echo batch").splitlines()
        assert sorted(json.loads(line)["host"] for line in lines) == sorted(args.hosts)
        cli("stop")
        for tid in ids:
            assert json.loads(cli("task", tid))["exit_code"] == 7
        print("batch and restart OK")
    finally:
        cli("stop")
