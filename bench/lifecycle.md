# A change's life, measured end to end

`test/e2e/lifecycle_test.go` (`TestLifecycleWalkthrough`) runs the real `dejamo`
binary through every stage a change passes. A bare git repository stands in
for GitHub, and records are shared through it (`--store git:origin`). A
stand-in for GitHub Actions' OIDC token service and issuer runs inside the
test process and is reached over real HTTP (`test/e2e/lifecycle_oidc_test.go`).
Every CI job starts from a fresh clone with an empty dejamo home, signs its
records with an ID token from the stand-in, and reads its policy from
`origin/main`. The stage comes from `GITHUB_EVENT_NAME` and the event payload,
as in a workflow. The developer's machine signs with its own key.

Measured on 2026-12-31, with dejamo `0.1.0-dev`.

## Scenario

The repository has six packages, each with one `test-*` task that reads only
its own file with `cat`/`grep`. `test-a`, `test-b` and `test-c` also read
`shared/common.txt`.

1. **main before the change.** main's push job runs every task once.
2. **Developer's machine (local).** On a branch, the developer edits
   `shared/common.txt` and runs `dejamo run --store git:origin`.
3. **Pull request.** The job runs on the merge of the branch into main. The
   developer's records are in the store but signed by a local key, so they
   are refused.
4. **Merge queue, main unchanged.** The merge result is the tree the pull
   request tested.
5. **Merge queue after main moved.** Before the queue ran, another change
   edited `pkg/a/src.txt` and `pkg/f/src.txt` and landed on main without its
   own push job having published records. The merge result is a tree nobody
   tested.
6. **main after the merge.** The queue's commit becomes main, and main's push
   job runs.

The test asserts the exact set of tasks that run at every stage, that every
reused record at `pr`, `queue` and `main` is of tier `ci`, and that the
developer's records were in the store and were refused at the pull request.

## Executions per stage

These counts are identical in all three runs on both platforms.

| # | Stage | Ran with dejamo | Reused | Ran if every task runs at every stage |
|---|---|---|---|---|
| 1 | main before the change (`push`) | 6 (all) | 0 | 6 |
| 2 | developer's machine (`local`) | 3 (test-a, test-b, test-c) | 3 | 6 |
| 3 | pull request (`pull_request`) | 3 (test-a, test-b, test-c) | 3 | 6 |
| 4 | merge queue, main unchanged (`merge_group`) | 0 | 6 | 6 |
| 5 | merge queue after main moved (`merge_group`) | 2 (test-a, test-f) | 4 | 6 |
| 6 | main after the merge (`push`) | 0 | 6 | 6 |
| | **The change's life (rows 2–6)** | **8** | | **30** |

Rows 2 and 3 both run the three edited tasks: the pull request runs again
what the laptop already ran, because a laptop's key is not trusted on shared
stages. Row 5 runs `test-a` because it now reads a combination of
`shared/common.txt` and `pkg/a/src.txt` that no record covers, and `test-f`
because its only file changed. `test-b` and `test-c` reuse the pull request's
records, and `test-d` and `test-e` reuse main's.

## Wall-clock time per stage

"With dejamo" is the whole `dejamo run` invocation, including fetching
`refs/dejamo/records` from the bare repository and pushing new records.
"--force" is the same invocation in the same clone with `--force` and no
store: every task runs and nothing is shared. The tasks are single `cat` and
`grep` calls that take a few milliseconds, so these numbers measure dejamo's
overhead, not the time it saves on real checks. On macOS the store round trip
costs more than running six trivial tasks.

Each cell lists runs 1, 2 and 3 in milliseconds.

### Linux: ubuntu 24.04, arm64, 4 CPUs (colima VM), git 2.43.0

CI jobs run with `--isolation ns` under the default policy (the ci tier
needs `ns`). The developer's machine uses `--isolation auto`, which picked
`ns`.

| # | Stage | Isolation | With dejamo (ms) | --force (ms) |
|---|---|---|---|---|
| 1 | main before the change | ns | 33 / 55 / 43 | 28 / 23 / 35 |
| 2 | developer's machine | ns | 33 / 33 / 36 | 37 / 39 / 38 |
| 3 | pull request | ns | 32 / 35 / 45 | 29 / 24 / 28 |
| 4 | merge queue, main unchanged | ns | 14 / 14 / 15 | 26 / 30 / 39 |
| 5 | merge queue after main moved | ns | 32 / 33 / 33 | 25 / 31 / 30 |
| 6 | main after the merge | ns | 15 / 15 / 14 | 31 / 38 / 39 |
| | rows 2–6 | | 127 / 131 / 146 | 150 / 164 / 175 |

### macOS: darwin/arm64 (Apple silicon), git 2.54.0

macOS has no namespace isolation. CI jobs run with `--isolation view`, and
main's policy adds `"isolation": {"ci": ["view"]}` so that the ci tier admits
them. Signing and verification take the same HTTP path as on Linux. The
isolation requirement is the one thing that differs from the default policy.

| # | Stage | Isolation | With dejamo (ms) | --force (ms) |
|---|---|---|---|---|
| 1 | main before the change | view | 177 / 192 / 213 | 65 / 65 / 74 |
| 2 | developer's machine | view | 282 / 284 / 319 | 96 / 99 / 109 |
| 3 | pull request | view | 258 / 243 / 243 | 63 / 75 / 78 |
| 4 | merge queue, main unchanged | view | 102 / 121 / 129 | 61 / 64 / 75 |
| 5 | merge queue after main moved | view | 227 / 235 / 257 | 60 / 61 / 64 |
| 6 | main after the merge | view | 101 / 117 / 100 | 60 / 75 / 59 |
| | rows 2–6 | | 973 / 1002 / 1050 | 342 / 376 / 387 |

## Reproduce

From the repository root, on macOS:

```sh
go build -o /tmp/dejamo ./cmd/dejamo
go test -tags e2e -count=1 -run Lifecycle -v ./test/e2e \
  -args -dejamo /tmp/dejamo -lifecycle-report /tmp/lifecycle-darwin.md
```

For Linux, cross-compile on the host and run in the VM:

```sh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o dejamo-linux ./cmd/dejamo
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go test -c -tags e2e -o e2e-linux.test ./test/e2e
# in the VM, after copying both files there:
sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
./e2e-linux.test -test.run Lifecycle -test.count=1 -test.v \
  -dejamo ./dejamo-linux -lifecycle-report lifecycle-linux.md
```

`-lifecycle-report` writes the table that the tables above were copied from.
The same `-run Lifecycle` pattern also runs the refusal tests in
`lifecycle_refusal_test.go`.
