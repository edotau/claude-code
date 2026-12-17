"""Exercise the shared worker budget through independent code-mode, ctx exec and ctx batch processes."""

import argparse
import concurrent.futures
import json
import os
import shlex
import subprocess
import tempfile
from pathlib import Path


PAYLOAD = '''import fcntl, json, os, time

def record(event):
    with open({log!r}, "a") as stream:
        fcntl.flock(stream, fcntl.LOCK_EX)
        stream.write(json.dumps([event, os.getpid()])+"\\n")
        stream.flush()

record("start")
time.sleep(0.3)
record("end")
print("ok")
'''


def invoke(binary, directory, source, index):
    env = dict(os.environ, CLAUDE_CONFIG_DIR=str(directory / "config"))
    flavor = index % 3
    if flavor == 0:
        args = [binary, "agents", "codemode", "--exec"]
        request = json.dumps({"schema": 1, "language": "python", "script": source,
                              "cwd": str(directory), "read_only": True, "timeout_ms": 10000})
    else:
        kind = "exec" if flavor == 1 else "batch"
        args = [binary, "ctx", kind, "--format", "json", "--workdir", str(directory),
                "--db", str(directory / (str(index)+".db")), "--timeout", "10000"]
        if flavor == 1:
            args += ["--lang", "python", "--file", str(directory / "payload.py")]
        else:
            args += ["--", "python3 " + shlex.quote(str(directory / "payload.py"))]
        request = None
    result = subprocess.run(args, input=request, text=True, capture_output=True, env=env, timeout=20)
    if result.returncode:
        raise RuntimeError(result.stderr)
    body = json.loads(result.stdout)
    if body.get("exit_code", 0) != 0 or body.get("failed", 0) != 0 or body.get("ok") is False:
        raise RuntimeError(result.stdout)
    return kind if flavor else "codemode"


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("binary")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as temporary:
        directory = Path(temporary)
        log = directory / "events.jsonl"
        source = PAYLOAD.format(log=str(log))
        (directory / "payload.py").write_text(source)
        with concurrent.futures.ThreadPoolExecutor(24) as pool:
            calls = list(pool.map(lambda i: invoke(args.binary, directory, source, i), range(24)))
        active, peak, started, ended = set(), 0, 0, 0
        for line in log.read_text().splitlines():
            event, pid = json.loads(line)
            if event == "start":
                active.add(pid)
                started += 1
                peak = max(peak, len(active))
            else:
                active.remove(pid)
                ended += 1
        limit = min(16, max(4, os.cpu_count() or 1))
        if active or started != 24 or ended != 24 or peak > limit:
            raise RuntimeError(f"bad accounting: peak={peak}, starts={started}, ends={ended}, active={active}")
        print(json.dumps({"calls": {kind: calls.count(kind) for kind in set(calls)}, "peak": peak,
                          "budget": limit, "starts": started, "ends": ended, "remaining": len(active)}))


if __name__ == "__main__":
    main()
