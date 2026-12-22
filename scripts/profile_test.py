"""Exercise simultaneous agent contexts without any SSH destinations."""
import concurrent.futures
import json
import os
from pathlib import Path
import subprocess
import tempfile


def run(name, *args, code=0):
    p = subprocess.run([binary, "--profile", name, *args], env=env, cwd=home,
                       timeout=20, capture_output=True, text=True)
    if p.returncode != code:
        raise RuntimeError((name, args, p.returncode, p.stderr))
    return p.stdout


def submit(name):
    result = json.loads(run(name, "run", "--task-id", "common", f"echo {name}"))
    assert result["stdout"] == name + "\n"
    run(name, "exec", "true", code=1)
    assert not json.loads(run(name, "list", "--json"))


binary = str(Path("bin/gssh").resolve())
with tempfile.TemporaryDirectory(dir="/tmp", prefix="gssh-profiles-") as home:
    env = dict(os.environ, HOME=home, XDG_RUNTIME_DIR="", GSSH_PROFILE="one", SSH_AUTH_SOCK="")
    try:
        with concurrent.futures.ThreadPoolExecutor(2) as pool:
            list(pool.map(submit, ("one", "two")))
        run("one", "stop")
        run("two", "ping")
        run("two", "stop")
        for name in ("one", "two"):
            page = json.loads(run(name, "wait", "common"))
            assert page["stdout"] == name + "\n"
        for filename in ("audit.log", "state.json", "server.log"):
            assert len(list(Path(home, ".gssh", "instances").glob("*/" + filename))) == 2
        print("Concurrent IDs, history, restart and profile separation OK")
    finally:
        for name in ("one", "two"):
            subprocess.run([binary, "--profile", name, "stop"], env=env, timeout=15)
