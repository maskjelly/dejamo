#!/usr/bin/env python3
"""Measures dejamo on any repository: what runs and how long it takes after
single-file edits, next to another command given the same edits.

    repo.py <dejamo binary> <repository with dejamo.json> <edits.json>
            [--compare "<command>"] [--runs N] [-- <extra dejamo run flags>]

<edits.json> lists the edits:

    [
      {"label": "nothing changed"},
      {"label": "one test file", "path": "pkg/foo/foo_test.go"},
      {"label": "a new file", "path": "pkg/foo/notes-{token}.txt", "new": true}
    ]

An edit appends one comment line to the file, in the comment syntax its
extension calls for, or creates the file when "new" is true. The line carries
a token that is new every time the script runs: dejamo finds results by
content, so an edit it has seen before would run nothing. "{token}" in a path
is replaced by the same token.

--compare runs a command in the repository after dejamo, with the edit still
in place, for example the build tool's own incremental command. Both sides
are warmed with one run before the edits. --runs repeats the whole list and
reports the median.

Every file is put back after its edit. The output is one line per edit and,
at the end, a JSON list of all measurements.
"""
import json
import os
import statistics
import subprocess
import sys
import time

COMMENT = {
    ".go": "//", ".ts": "//", ".tsx": "//", ".js": "//", ".jsx": "//", ".mjs": "//", ".cjs": "//",
    ".rs": "//", ".java": "//", ".kt": "//", ".c": "//", ".h": "//", ".cc": "//", ".cpp": "//",
    ".swift": "//", ".scala": "//", ".dart": "//", ".cs": "//",
    ".py": "#", ".rb": "#", ".sh": "#", ".toml": "#", ".yaml": "#", ".yml": "#", ".r": "#", ".pl": "#",
    ".md": "", ".txt": "", ".rst": "",
    ".lua": "--", ".sql": "--", ".hs": "--",
}


def comment_line(path, token):
    ext = os.path.splitext(path)[1].lower()
    if ext not in COMMENT:
        sys.exit(f"repo.py: no comment syntax known for {path}")
    mark = COMMENT[ext]
    return (f"{mark} edit {token}" if mark else f"Edit {token}.") + "\n"


def timed(cmd, cwd, shell=False):
    start = time.time()
    p = subprocess.run(cmd, cwd=cwd, shell=shell, capture_output=True, text=True)
    return p, time.time() - start


def dejamo_run(dejamo, repo, extra):
    p, wall = timed([dejamo, "run", "-C", repo, "--json", *extra], repo)
    try:
        r = json.loads(p.stdout)
    except json.JSONDecodeError:
        sys.exit("dejamo did not print a report:\n" + p.stdout[-2000:] + p.stderr[-2000:])
    ran = [t for t in r["tasks"] if t["status"] not in ("hit", "other")]
    failed = [t["name"] for t in r["tasks"] if t["status"] not in ("hit", "passed", "other")]
    return {"ran": len(ran), "of": len(r["tasks"]), "wall": round(wall, 2), "failed": failed}


def compare_run(cmd, repo):
    p, wall = timed(cmd, repo, shell=True)
    return {"wall": round(wall, 2), "exit": p.returncode}


def main():
    args = sys.argv[1:]
    extra = []
    if "--" in args:
        i = args.index("--")
        args, extra = args[:i], args[i + 1:]
    compare, runs = None, 1
    if "--compare" in args:
        i = args.index("--compare")
        compare = args[i + 1]
        del args[i:i + 2]
    if "--runs" in args:
        i = args.index("--runs")
        runs = int(args[i + 1])
        del args[i:i + 2]
    if len(args) != 3:
        sys.exit(__doc__)
    dejamo, repo, edits_path = os.path.abspath(args[0]), os.path.abspath(args[1]), args[2]
    edits = json.load(open(edits_path))

    dejamo_run(dejamo, repo, extra)
    if compare:
        compare_run(compare, repo)

    results = {e["label"]: [] for e in edits}
    for n in range(runs):
        token = f"{int(time.time())}x{os.getpid()}x{n}"
        for e in edits:
            full = original = None
            if e.get("path"):
                rel = e["path"].replace("{token}", token)
                full = os.path.join(repo, rel)
                if e.get("new"):
                    if os.path.exists(full):
                        sys.exit(f"repo.py: {rel} already exists")
                else:
                    original = open(full, "rb").read()
                with open(full, "a") as f:
                    f.write(comment_line(rel, token))
            try:
                d = dejamo_run(dejamo, repo, extra)
                c = compare_run(compare, repo) if compare else None
            finally:
                if full:
                    if original is None:
                        os.remove(full)
                    else:
                        open(full, "wb").write(original)
            results[e["label"]].append({"dejamo": d, "compare": c})
            line = f"{e['label']:<44} dejamo ran {d['ran']:>4} of {d['of']:<4} {d['wall']:7.2f}s"
            if d["failed"]:
                line += f"  FAILED {d['failed'][:3]}"
            if c:
                line += f"   compare {c['wall']:7.2f}s" + ("" if c["exit"] == 0 else f" (exit {c['exit']})")
            print(line, flush=True)

    summary = []
    for e in edits:
        rs = results[e["label"]]
        row = {"edit": e["label"], "ran": rs[0]["dejamo"]["ran"], "of": rs[0]["dejamo"]["of"],
               "dejamoWall": round(statistics.median(r["dejamo"]["wall"] for r in rs), 2),
               "dejamoWalls": [r["dejamo"]["wall"] for r in rs]}
        if compare:
            row["compareWall"] = round(statistics.median(r["compare"]["wall"] for r in rs), 2)
            row["compareWalls"] = [r["compare"]["wall"] for r in rs]
        summary.append(row)
    print(json.dumps(summary))


if __name__ == "__main__":
    main()
