"""Compare a candidate fork server with fresh Python without importing request state into the parent."""

import argparse
import array
import concurrent.futures
import hashlib
import json
import os
import platform
import socket
import statistics
import subprocess
import sys
import tempfile
import time
from pathlib import Path


class Candidate:
    def __init__(self, source):
        self.control, child = socket.socketpair()
        self.control.settimeout(10)
        source = source.replace("fileno=3", "fileno=" + str(child.fileno()))
        self.proc = subprocess.Popen(
            [sys.executable, "-I", "-S", "-c", source], env={}, cwd="/",
            pass_fds=(child.fileno(),), start_new_session=True,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        child.close()

    def close(self):
        self.control.close()
        try:
            self.proc.wait(timeout=2)
        except subprocess.TimeoutExpired:
            os.killpg(self.proc.pid, 9)
            self.proc.wait()

    def run(self, code, directory, env, args=()):
        req_r, req_w = os.pipe()
        out_r, out_w = os.pipe()
        err_r, err_w = os.pipe()
        fds = array.array("i", [req_r, out_w, err_w])
        self.control.sendmsg([b"1"], [(socket.SOL_SOCKET, socket.SCM_RIGHTS, fds)])
        for fd in fds:
            os.close(fd)
        with os.fdopen(req_w, "w") as request:
            json.dump([directory, ["-c", code, *args], [k+"="+v for k, v in env.items()]], request)
        with concurrent.futures.ThreadPoolExecutor(2) as pool:
            out = pool.submit(read_stream, out_r)
            err = pool.submit(read_stream, err_r)
            status = b""
            while len(status) < 2:
                part = self.control.recv(2-len(status))
                if not part:
                    raise RuntimeError("candidate closed control socket")
                status += part
            return (-1 if status[0] else status[1]), out.result(), err.result()


def read_stream(fd):
    with os.fdopen(fd, "rb") as stream:
        return stream.read(1024 * 1024)


def fresh(code, directory, env, args=()):
    result = subprocess.run([sys.executable, "-c", code, *args], cwd=directory, env=env,
                            capture_output=True, timeout=10)
    return result.returncode, result.stdout, result.stderr


def compare(candidate, directory, env):
    cases = {
        "flags": "import sys; print(sys.flags.isolated, sys.flags.no_site, sys.flags.ignore_environment)",
        "loaded_modules": "import sys; print('socket' in sys.modules, 'array' in sys.modules)",
        "hash_seed": "print(hash('worker-probe'))",
        "warnings": "import warnings; warnings.warn('probe')",
        "cwd_argv": "import os,sys; print(os.getcwd()); print(sys.argv)",
        "environment": "import os; print(os.getenv('PROBE_TOKEN'), os.getenv('PYTHONHASHSEED'))",
    }
    for key, code in cases.items():
        baseline, warm = fresh(code, directory, env), candidate.run(code, directory, env)
        print(json.dumps({"case": key, "same": baseline == warm,
                          "fresh": [baseline[0], baseline[1].decode(), baseline[2].decode()],
                          "fork": [warm[0], warm[1].decode(), warm[2].decode()]}))
    candidate.run("import os,builtins; os.environ['CHILD_ONLY']='yes'; builtins.CHILD_ONLY=1", directory, env)
    code = "import os,builtins; print(os.getenv('CHILD_ONLY'), hasattr(builtins, 'CHILD_ONLY'))"
    print(json.dumps({"case": "child_state_reset", "same": fresh(code,directory,env)==candidate.run(code,directory,env)}))


def timing(candidate, directory, env, rounds):
    samples = {"fresh": [], "fork": []}
    for i in range(rounds):
        order = ("fresh", "fork") if i % 2 == 0 else ("fork", "fresh")
        for mode in order:
            start = time.perf_counter_ns()
            result = (fresh if mode == "fresh" else candidate.run)("print(2+2)", directory, env)
            if result != (0, b"4\n", b""):
                raise RuntimeError("timing parity failed")
            samples[mode].append((time.perf_counter_ns()-start)/1e6)
    print(json.dumps({"rounds": rounds, "median_ms": {key: statistics.median(values) for key,values in samples.items()}}))


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("candidate", type=Path)
    parser.add_argument("--rounds", type=int, default=30)
    args = parser.parse_args()
    source = args.candidate.read_text()
    print(json.dumps({"platform": platform.platform(), "python": sys.version.split()[0],
                      "executable": sys.executable, "candidate_sha256": hashlib.sha256(source.encode()).hexdigest()}))
    candidate = Candidate(source)
    env = {"PATH": os.defpath, "PYTHONHASHSEED": "0", "PYTHONWARNINGS": "error", "PROBE_TOKEN": "fixture"}
    try:
        with tempfile.TemporaryDirectory() as directory:
            compare(candidate, directory, env)
            timing(candidate, directory, env, args.rounds)
    finally:
        candidate.close()


if __name__ == "__main__":
    main()
