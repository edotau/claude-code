#!/usr/bin/env python3
"""Time fresh CLI processes for two builds in alternating order and write benchstat files."""

import argparse
import shlex
import subprocess
import sys
import time
from pathlib import Path


def parse_args() -> argparse.Namespace:
    """Read the two programs, the command cases and the round count from the command line."""
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument(
        "--base",
        required=True,
        help="baseline program, e.g. a claude-code built from the parent commit",
    )
    p.add_argument("--head", required=True, help="candidate program")
    p.add_argument(
        "--case",
        action="append",
        default=[],
        help="arguments for one case, shell-quoted; repeatable",
    )
    p.add_argument(
        "--rounds",
        type=int,
        default=20,
        help="measured rounds per case, after one warm-up round",
    )
    p.add_argument(
        "--timeout",
        type=float,
        default=30,
        help="seconds before one call counts as hung",
    )
    p.add_argument(
        "--out", default=".", help="directory receiving base.txt and head.txt"
    )
    return p.parse_args()


def run_once(argv: list[str], timeout: float) -> int:
    """Return the wall time of one call in ns; stdout is a pipe so interactive commands render once and exit."""
    start = time.perf_counter_ns()
    subprocess.run(
        argv,
        stdin=subprocess.DEVNULL,
        capture_output=True,
        check=True,
        timeout=timeout,
    )
    return time.perf_counter_ns() - start


def bench_name(args: list[str]) -> str:
    """Turn a case's arguments into a benchstat benchmark name."""
    return "Benchmark" + "_".join(args).replace("/", "_").replace(" ", "_")


def main() -> int:
    """Alternate base and head each round so drift and cache warmth fall on both sides."""
    a = parse_args()
    cases = [shlex.split(c) for c in a.case] or [["--version"]]
    out = Path(a.out)
    out.mkdir(parents=True, exist_ok=True)
    progs = {"base": a.base, "head": a.head}
    files = {k: (out / f"{k}.txt").open("w") for k in progs}
    for i in range(a.rounds + 1):
        for args in cases:
            order = ["base", "head"] if i % 2 else ["head", "base"]
            for k in order:
                ns = run_once([progs[k], *args], a.timeout)
                if i:
                    print(bench_name(args), 1, ns, "ns/op", file=files[k])
    for f in files.values():
        f.close()
    print(
        f"wrote {out / 'base.txt'} and {out / 'head.txt'}; compare with benchstat",
        file=sys.stderr,
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
