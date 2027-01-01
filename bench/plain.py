#!/usr/bin/env python3
"""Runs the same commands dejamo would run, without dejamo, in an ordinary work
tree that has its dependencies installed. It is the baseline dejamo is compared
with.

    plain.py <dejamo binary> <repository with dejamo.json> <work tree to run in> <jobs> [cold] [longest-first]

The command list comes from `dejamo plan --json` in <repository>. Each command
runs in <work tree> with CI=true and the same node_modules/.bin directories in
front of PATH that dejamo adds. With "cold", the caches that test tools keep
between runs are removed first, as on a fresh CI machine. With "longest-first",
the commands run once unmeasured to learn how long each takes, and the measured
run starts them in that order, longest first, as dejamo does.
"""
import json
import os
import resource
import shutil
import subprocess
import sys
import time
from concurrent.futures import ThreadPoolExecutor


def main():
    dejamo, repo, tree, jobs = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4])
    cold, longest_first = "cold" in sys.argv[5:], "longest-first" in sys.argv[5:]
    plan = subprocess.run([dejamo, "plan", "-C", repo, "--json"], capture_output=True, text=True)
    tasks = json.loads(plan.stdout)["tasks"]

    def clear_caches():
        for root, dirs, _ in os.walk(tree):
            if os.path.basename(root) == "node_modules":
                for name in (".vitest-cache", ".vite", ".vite-temp"):
                    shutil.rmtree(os.path.join(root, name), ignore_errors=True)
                dirs[:] = []

    def one(task):
        cwd = task.get("cwd", "")
        bins, p = [], cwd
        while True:
            bins.append(os.path.join(tree, p, "node_modules", ".bin"))
            if not p:
                break
            p = os.path.dirname(p)
        env = dict(os.environ, CI="true", PATH=os.pathsep.join(bins + [os.environ["PATH"]]))
        start = time.time()
        r = subprocess.run(task["run"], shell=True, cwd=os.path.join(tree, cwd), env=env,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        return task["name"], r.returncode, time.time() - start

    if longest_first:
        with ThreadPoolExecutor(max_workers=jobs) as pool:
            took = {name: seconds for name, _, seconds in pool.map(one, tasks)}
        tasks.sort(key=lambda task: -took[task["name"]])
    if cold:
        clear_caches()
    before = resource.getrusage(resource.RUSAGE_CHILDREN)
    start = time.time()
    with ThreadPoolExecutor(max_workers=jobs) as pool:
        results = list(pool.map(one, tasks))
    wall = time.time() - start
    ru = resource.getrusage(resource.RUSAGE_CHILDREN)
    failed = [name for name, rc, _ in results if rc != 0]
    print(json.dumps({
        "commands": len(results), "jobs": jobs, "cold": cold, "longestFirst": longest_first, "failed": failed,
        "wallSeconds": round(wall, 2), "sumOfCommandSeconds": round(sum(d for _, _, d in results), 1),
        "longestCommandSeconds": round(max(d for _, _, d in results), 1),
        "cpuUserSeconds": round(ru.ru_utime - before.ru_utime, 1),
        "cpuSystemSeconds": round(ru.ru_stime - before.ru_stime, 1),
    }))
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
