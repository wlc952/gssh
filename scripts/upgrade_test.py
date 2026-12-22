"""Exercise migration in an isolated HOME with an explicitly supplied v1 binary."""
import os
import argparse
import json
import subprocess
import tempfile
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("previous", type=Path)
parser.add_argument("--host", help="Optional SSH alias for a live persistent upgrade")
args = parser.parse_args()
old, new = args.previous.resolve(), Path("bin/gssh").resolve()


def run(binary, *argv, code=0):
    p = subprocess.run([binary, *argv], env=env, cwd=home, text=True,
                       timeout=160, capture_output=True)
    if p.returncode != code:
        raise RuntimeError((argv, p.returncode, p.stdout[:500], p.stderr[:500]))
    return p


with tempfile.TemporaryDirectory(prefix="gssh-upgrade-", dir="/tmp") as home:
    env = dict(os.environ, HOME=home, XDG_RUNTIME_DIR="", GSSH_PROFILE="", CODEX_HOME=str(Path(home, ".codex")),
               GSSH_INSECURE_ACCEPT_NEW_HOST_KEYS="0")
    if args.host:
        Path(home, ".ssh").symlink_to(Path.home()/".ssh")
    else:
        env["SSH_AUTH_SOCK"] = ""
    assert run(old, "--version").stdout.startswith("gssh version v1.")
    assert run(new, "--version").stdout.startswith("gssh version v2.")
    try:
        run(old, "skill", "install", "codex")
        run(new, "skill", "install", "codex", "--upgrade")
        installed = Path(home, ".codex/skills/gssh/SKILL.md").read_text()
        assert installed == run(new, "skill", "show").stdout
        run(old, "local", "-n", "legacy")
        run(old, "exec", "-n", "legacy", "--task-id", "before", "echo preserved; exit 9", code=9)
        refused = run(new, "run", "touch unexpected", code=1)
        assert json.loads(refused.stderr)["code"] == -32008
        assert not Path(home, "unexpected").exists()
        if args.host:
            run(old, args.host, "--persist", "--task-id", "remote", "-t", "120",
                "echo hello; sleep 5; echo recovered")
        run(new, "stop")
        page = json.loads(run(new, "wait", "before", code=9).stdout)
        assert page["stdout"] == "preserved\n" and page["exit_code"] == 9
        assert not any(s["type"] == "local" for s in json.loads(run(new, "list", "--json").stdout))
        assert json.loads(run(new, "run", "--task-id", "before", "true", code=1).stderr)["code"] == -32002
        if args.host:
            task = json.loads(run(new, "wait", "remote", "-t", "140").stdout)
            assert task["stdout"] == "hello\nrecovered\n"
            run(new, "forget", "remote")
        print("Upgrade OK: incompatible daemon refused execution, IDs and results preserved")
    finally:
        subprocess.run([new, "stop"], env=env, cwd=home, timeout=30)
