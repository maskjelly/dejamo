#!/usr/bin/env python3
"""Measures what dejamo re-runs after single-file edits in the TanStack/query
demo repository.

    edits.py <dejamo binary> <repository with dejamo.json> [extra dejamo flags...]

Every check must already have a result (run `dejamo run` once first). For each
edit the script changes one file, runs `dejamo run --json`, prints what ran and
how long it took, and puts the file back.
"""
import json
import os
import resource
import subprocess
import sys
import time

dejamo, repo, extra = sys.argv[1], sys.argv[2], sys.argv[3:]

# Results are found by content. An edit that an earlier run of this script
# already made would find that run's result and run nothing, so every edit
# carries a token that is new each time, and so does the name of every file
# the script creates: a directory's list of entries is content too.
TOKEN = f"{int(time.time())}x{os.getpid()}"

EDITS = [
    ("nothing changed", None, None),
    ("one lint-rule file", "packages/eslint-plugin-query/src/rules/no-void-query-fn/no-void-query-fn.rule.ts",
     "// demo edit: touches one eslint rule\n"),
    ("one test file", "packages/react-query/src/__tests__/useQuery.test.tsx",
     "// demo edit: touches one test file\n"),
    ("a core file that almost everything imports", "packages/query-core/src/utils.ts",
     "// demo edit: touches the shared query-core utilities\n"),
    ("a documentation file", "docs/framework/react/overview.md",
     "Demo edit: this line is not read by any check.\n"),
    ("a changelog inside a package", "packages/query-core/CHANGELOG.md", "Demo edit.\n"),
    ("a new README inside a package", "packages/query-core/README.md", "Demo edit.\n"),
    ("a new file beside a package's sources", "packages/query-core/notes-{token}.txt", "Demo edit.\n"),
    ("a new source file nobody imports", "packages/query-core/src/demoUnused{token}.ts",
     "export const demoUnused = 1 // demo edit\n"),
]


def stamp(text):
    """Returns text with the token put before its final newline."""
    return text.rstrip("\n") + " " + TOKEN + "\n"


def run():
    before = resource.getrusage(resource.RUSAGE_CHILDREN)
    start = time.time()
    p = subprocess.run([dejamo, "run", "-C", repo, "--json", *extra], capture_output=True, text=True)
    wall = time.time() - start
    after = resource.getrusage(resource.RUSAGE_CHILDREN)
    cpu = (after.ru_utime - before.ru_utime) + (after.ru_stime - before.ru_stime)
    try:
        return json.loads(p.stdout), wall, cpu, p.returncode
    except json.JSONDecodeError:
        sys.exit("dejamo did not print a report:\n" + p.stdout[-2000:] + p.stderr[-2000:])


def groups(tasks):
    by = {}
    for t in tasks:
        by.setdefault(t["task"].split("-")[0], []).append(t["name"])
    return ", ".join(f"{len(v)} {k}" for k, v in sorted(by.items()))


rows = []
for label, path, text in EDITS:
    path = path.replace("{token}", TOKEN) if path else path
    full = os.path.join(repo, path) if path else None
    created, original = False, None
    if full:
        if os.path.exists(full):
            original = open(full, "rb").read()
            open(full, "ab").write(stamp(text).encode())
        else:
            created = True
            open(full, "w").write(stamp(text))
    try:
        report, wall, cpu, rc = run()
    finally:
        if created:
            os.remove(full)
        elif full:
            open(full, "wb").write(original)
    ran = [t for t in report["tasks"] if t["status"] not in ("hit",)]
    total = len(report["tasks"])
    row = {
        "edit": label, "file": path or "", "ran": len(ran), "of": total, "what": groups(ran),
        "wallSeconds": round(wall, 2), "cpuSeconds": round(cpu, 1),
        "workSeconds": round(report["ranMs"] / 1000, 1), "reusedSeconds": round(report["savedMs"] / 1000, 1),
        "exit": rc, "freezeMs": report.get("freezeMs", 0),
    }
    rows.append(row)
    print(f"{label:45s} ran {len(ran):2d} of {total}  wall {wall:6.2f}s  cpu {cpu:6.1f}s  [{row['what']}]", flush=True)
    if os.environ.get("EDITS_VERBOSE"):
        for t in ran:
            print("    ", t["name"], "-", t.get("why", ""))

# one more run so that the repository ends with every check recorded
report, wall, cpu, rc = run()
print(f"{'after putting everything back':45s} ran {len([t for t in report['tasks'] if t['status'] != 'hit']):2d} of {len(report['tasks'])}  wall {wall:6.2f}s  cpu {cpu:6.1f}s")
print(json.dumps(rows))
