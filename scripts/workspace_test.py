"""Test named workspaces in disposable directories on explicit SSH hosts."""
from pathlib import Path
import concurrent.futures
import json
import os
import subprocess
import sys
import tempfile
import uuid

binary = str(Path("bin/gssh").resolve())


def check(host):
    with tempfile.TemporaryDirectory(prefix="gssh-ws-", dir="/tmp") as temp:
        root = Path(temp)
        (root/".ssh").symlink_to(Path.home()/".ssh")
        env = dict(os.environ, HOME=temp, XDG_RUNTIME_DIR="", GSSH_INSECURE_ACCEPT_NEW_HOST_KEYS="0")

        def cli(*args):
            p = subprocess.run([binary, *args], env=env, cwd=temp, text=True,
                               capture_output=True, timeout=60)
            if p.returncode:
                raise RuntimeError(f"{host} {args[0]} {p.stderr} {p.stdout[:300]}")
            return p.stdout

        folder = ".gssh-test-" + uuid.uuid4().hex
        cli(host, "mkdir " + folder)
        try:
            cli("workspace", "create", "sample", "--host", host, "--cwd", folder, "-e", "TEST=default")
            assert cli("sample", "--raw", 'printf "%s" "$TEST"') == "default"
            assert cli("sample", "--raw", "-e", "TEST=override", 'printf "%s" "$TEST"') == "override"
            (root/"sample.txt").write_text("hello")
            cli("sync", "./sample.txt", "sample:probe")
            assert cli("sample", "--raw", "cat probe") == "hello"
            cli("sync", "sample:probe", "./download")
            assert (root/"download").read_text() == "hello"
            cli("workspace", "remove", "sample")
            (root/".gssh.yaml").write_text(json.dumps({"workspaces": {"project": {"host": host, "cwd": folder}}}))
            assert cli("project", "--raw", "cat probe") == "hello"
            print(host, "workspace execution and SFTP roundtrip OK", flush=True)
        finally:
            try:
                cli(host, f"rm -f {folder}/probe && rmdir {folder}")
            finally:
                cli("stop")


if len(sys.argv) < 2:
    sys.exit("pass SSH aliases")
with concurrent.futures.ThreadPoolExecutor(4) as pool:
    list(pool.map(check, sys.argv[1:]))
