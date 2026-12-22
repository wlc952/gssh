"""Verify published API definitions against actual CLI output. Requires jsonschema."""
import json
import os
from pathlib import Path
import subprocess
import tempfile

from jsonschema import Draft202012Validator

binary = str(Path("bin/gssh").resolve())
schema = json.loads(subprocess.check_output([binary, "schema"]))
assert schema == json.loads(Path("schemas/v2.json").read_text())
Draft202012Validator.check_schema(schema)
root = Draft202012Validator(schema, format_checker=Draft202012Validator.FORMAT_CHECKER)


def validate(kind, value):
    root.evolve(schema=schema["$defs"][kind]).validate(value)
    root.validate(value)


def check(kind, *args, code=0, error=False):
    p = subprocess.run([binary, *args], capture_output=True, timeout=25, env=env, cwd=home)
    assert p.returncode == code, (args, p.returncode, p.stdout, p.stderr)
    obj = json.loads(p.stderr if error else p.stdout)
    validate(kind, obj)
    return obj


with tempfile.TemporaryDirectory(prefix="gssh-api-", dir="/tmp") as home:
    env = dict(os.environ, HOME=home, XDG_RUNTIME_DIR="", SSH_AUTH_SOCK="", GSSH_PROFILE="")
    help_doc = check("Help", "help", "--json")
    assert {c["name"] for c in help_doc["commands"]} >= set(
        "connect reconnect prune exec run batch task tasks wait logs cancel forget workspace doctor schema skill".split())
    try:
        assert help_doc["api_version"] == 2
        assert not {"use", "local"}.intersection(c["name"] for c in help_doc["commands"])
        for args in [("exec", "true"), ("local",), ("use", "test"), ("kill",), ("forward", "-L", "80:80")]:
            assert check("Error", *args, code=1, error=True)["code"] == -32602
        check("Sessions", "list", "--json")
        check("Prune", "prune")
        check("Forwards", "forwards", "--json")
        check("WorkspaceAction", "workspace", "create", "demo", "--host", "fixture")
        check("Workspaces", "workspace", "list")
        check("WorkspaceAction", "workspace", "remove", "demo")
        check("SkillInstall", "skill", "install", "claude")
        r = check("Result", "run", "--task-id", "exit7", "printf ok; exit 7", code=7)
        assert r["exit_code"] == 7 and r["stdout"] == "ok"
        validate("BatchItem", {"host": "fixture", "result": r})
        check("Task", "task", "exit7")
        check("CompactResult", "logs", "exit7", "--compact")
        check("Result", "logs", "exit7", "--offset", "0")
        check("CompactResult", "run", "--compact", "true")
        check("Result", "run", "--no-log", "printf private")
        check("Task", "run", "--detach", "--task-id", "background", "sleep 30")
        hist = check("History", "tasks", "--all", "--limit", "2")
        assert len(hist) == 2
        past = check("History", "tasks", "--all", "--before", hist[-1]["task_id"])
        assert past and not set(t["task_id"] for t in hist).intersection(t["task_id"] for t in past)
        check("Action", "cancel", "background")
        check("Result", "wait", "background", code=130)
        check("Action", "forget", "background")
        e = check("Error", "task", "background", code=1, error=True)
        assert e["code"] == -32001
        validate("BatchItem", {"host": "fixture", "error": e})
        assert check("Error", "run", "--task-id", "exit7", "true", code=1, error=True)["code"] == -32002
        check("Doctor", "doctor", "fixture", code=1)
        print("gssh v2 CLI responses validated")
    finally:
        subprocess.run([binary, "stop"], env=env, check=True, timeout=15)
