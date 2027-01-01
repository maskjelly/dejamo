#!/usr/bin/env python3
"""Measures what the Nx cache of the TanStack/query repository re-runs after the
same single-file edits that edits.py makes, for comparison.

    nx.py <work tree with node_modules> <targets, comma separated> [jobs]

It runs `nx run-many` for the eight packages of the benchmark with the Nx cloud
and the Nx daemon turned off, so only the local cache is used. Run the targets
once first: the script expects a filled cache. For each edit it changes one
file, runs the targets, prints how many tasks ran and how long that took, and
puts the file back.
"""
import json
import os
import re
import subprocess
import sys
import time

tree, targets = sys.argv[1], sys.argv[2]
jobs = sys.argv[3] if len(sys.argv) > 3 else "14"
PACKAGES = ["query-core", "query-test-utils", "query-devtools", "react-query", "preact-query",
            "solid-query", "lit-query", "eslint-plugin-query"]
names = [json.load(open(os.path.join(tree, "packages", p, "package.json")))["name"] for p in PACKAGES]
TOKEN = f"{int(time.time())}x{os.getpid()}"
EDITS = [
    ("nothing changed", None, None),
    ("one lint-rule file", "packages/eslint-plugin-query/src/rules/no-void-query-fn/no-void-query-fn.rule.ts", "// demo edit\n"),
    ("one test file", "packages/react-query/src/__tests__/useQuery.test.tsx", "// demo edit\n"),
    ("a core file that almost everything imports", "packages/query-core/src/utils.ts", "// demo edit\n"),
    ("a documentation file", "docs/framework/react/overview.md", "Demo edit.\n"),
    ("a changelog inside a package", "packages/query-core/CHANGELOG.md", "Demo edit.\n"),
    ("a new README inside a package", "packages/query-core/README.md", "Demo edit.\n"),
    ("a new file beside a package's sources", "packages/query-core/notes-{token}.txt", "Demo edit.\n"),
    ("a new source file nobody imports", "packages/query-core/src/demoUnused{token}.ts", "export const demoUnused = 1 // demo edit\n"),
]
env = dict(os.environ, NX_NO_CLOUD="true", NX_DAEMON="false", CI="true", NX_TUI="false")


def run():
    start = time.time()
    p = subprocess.run(["pnpm", "exec", "nx", "run-many", "-t", targets, "-p", ",".join(names),
                        "--parallel=" + jobs, "--outputStyle=static"],
                       cwd=tree, env=env, capture_output=True, text=True)
    wall = time.time() - start
    out = re.sub(r"\x1b\[[0-9;]*m", "", p.stdout + p.stderr)
    cache = re.search(r"Cache:\s+(\d+)/(\d+) hit", out)
    tasks = hit = None
    if cache:
        hit, tasks = int(cache.group(1)), int(cache.group(2))
    return {"wall": round(wall, 2), "exit": p.returncode, "tasks": tasks, "fromCache": hit,
            "ran": None if tasks is None else tasks - hit}, out


results = []
for label, path, text in EDITS:
    full = original = None
    if path:
        path = path.replace("{token}", TOKEN)
        full = os.path.join(tree, path)
        original = open(full).read() if os.path.exists(full) else None
        with open(full, "a") as f:
            f.write(text.rstrip("\n") + " " + TOKEN + "\n")
    r, out = run()
    if full:
        if original is None:
            os.remove(full)
        else:
            open(full, "w").write(original)
    r["edit"] = label
    results.append(r)
    print(json.dumps(r), flush=True)
    if os.environ.get("NX_VERBOSE") or r["exit"] != 0:
        print(out[-3000:], flush=True)
r, _ = run()
r["edit"] = "after restoring"
print(json.dumps(r))
