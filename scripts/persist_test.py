"""Exercise persistent SSH jobs, including an abrupt daemon exit."""
import argparse
import concurrent.futures
import json
import os
from pathlib import Path
import subprocess
import tempfile
import time
import uuid

parser = argparse.ArgumentParser()
parser.add_argument("hosts", nargs="+")
args = parser.parse_args()


def cli(*args, code=0):
    p = subprocess.run(["bin/gssh", *args], capture_output=True, timeout=160, env=env, text=True)
    if p.returncode != code:
        raise RuntimeError(f"{args[0]} {p.returncode} {p.stderr} {p.stdout[:400]}")
    return json.loads(p.stdout) if p.stdout.startswith("{") else p.stdout


def check(host):
    tid = "persist-" + uuid.uuid4().hex
    p = cli(host, "--connect-timeout", "45", "--persist", "--task-id", tid, "-t", "120",
            "echo before; sleep 6; echo after; echo warning >&2; exit 9")
    assert p.get("persist") and p["execution_started"], p
    print(host, "remote started", flush=True)
    return tid


def verify(item):
    host, tid = item
    result = cli("wait", tid, "-t", "140", code=9)
    assert result["stdout"] == "before\nafter\n" and result["stderr"] == "warning\n", result
    cli("forget", tid)
    print(host, "resumed with exit 9, cleaned", flush=True)
    for reason, rc in [("cancelled", 130), ("timed_out", 124)]:
        p = cli(host, "--connect-timeout", "45", "--persist", "-t", "1" if rc == 124 else "90", "sleep 100")
        if rc == 130:
            cli("cancel", p["task_id"])
        result = cli("wait", p["task_id"], "-t", "120", code=rc)
        assert result["status"] == reason, result
        cli("forget", p["task_id"])
        print(host, reason, "OK", flush=True)


with tempfile.TemporaryDirectory(prefix="gssh-persist-", dir="/tmp") as home:
    Path(home, ".ssh").symlink_to(Path.home()/".ssh")
    env = dict(os.environ, HOME=home, XDG_RUNTIME_DIR="", GSSH_PROFILE="", GSSH_INSECURE_ACCEPT_NEW_HOST_KEYS="0")
    server = subprocess.Popen(["bin/gssh", "server"], env=env, stderr=subprocess.DEVNULL)
    try:
        for _ in range(100):
            if Path(home, ".gssh/run/gssh.sock").exists():
                break
            time.sleep(.02)
        with concurrent.futures.ThreadPoolExecutor(4) as pool:
            early = cli(args.hosts[0], "--connect-timeout", "45", "--persist", "-t", "10", "echo early")["task_id"]
            assert cli("wait", early, "-t", "25")["stdout"] == "early\n"
            ids = list(pool.map(check, args.hosts))
            time.sleep(.8)
            server.kill()
            server.wait()
            cli("start")
            cli("forget", early)
            list(pool.map(verify, zip(args.hosts, ids)))
    finally:
        if server.poll() is None:
            server.terminate()
            server.wait()
        if Path(home, ".gssh/run/gssh.sock").exists():
            cli("stop")
