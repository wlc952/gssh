"""Compare warmed CLI calls against one explicitly selected SSH alias."""
import argparse
import json
import math
import os
from pathlib import Path
import statistics
import subprocess
import tempfile
import time

parser = argparse.ArgumentParser()
parser.add_argument("host")
parser.add_argument("-n", type=int, default=100)
args = parser.parse_args()
if args.n < 1 or args.host.startswith("-"):
    parser.error("expected a host alias and positive repetition count")
ssh = ["ssh", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
       "-o", "UpdateHostKeys=no", "-o", "ConnectTimeout=10"]
with tempfile.TemporaryDirectory(dir="/tmp", prefix="gssh-bench-") as d:
    Path(d, ".ssh").symlink_to(Path.home()/".ssh")
    env = dict(os.environ, HOME=d, XDG_RUNTIME_DIR="", GSSH_INSECURE_ACCEPT_NEW_HOST_KEYS="0")
    master = [*ssh, "-S", d+"/control"]
    commands = {
        "ssh": [*ssh, "-o", "ControlMaster=no", "-S", "none", args.host, "true"],
        "controlmaster": [*master, args.host, "true"],
        "gssh": ["bin/gssh", args.host, "--compact", "true"],
    }

    def run(command):
        p = subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                             env=env if command[0] == "bin/gssh" else None)
        # Avoid timed wait polling bias for short-lived commands.
        if p.wait() != 0:
            raise RuntimeError(f"{command[0]} failed")

    def stats(samples):
        return {"median_ms": round(statistics.median(samples), 2),
                "p95_ms": round(sorted(samples)[math.ceil(len(samples) * .95)-1], 2)}

    run([*master, "-M", "-N", "-f", args.host])
    try:
        run(["bin/gssh", "start"])
        for command in commands.values():
            run(command)
        times = {key: [] for key in commands}
        for _ in range(args.n):
            for name, command in commands.items():
                start = time.perf_counter()
                run(command)
                times[name].append((time.perf_counter()-start)*1000)
        print(json.dumps({name: stats(series) for name, series in times.items()}))
    finally:
        run([*master, "-O", "exit", args.host])
        run(["bin/gssh", "stop"])
