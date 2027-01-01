# Benchmarks

This page holds the measurements behind the numbers in the README, with the conditions they were taken under and what they do not show. Most of it is about one TypeScript repository; later sections cover a [Go](#go-the-github-cli) and a [Python](#python-rich) repository and [Linux](#linux). The scripts are in [`bench/`](../bench/README.md), and that page says how to repeat every number here.

All of these are measurements on one developer machine. **There are no measurements from GitHub Actions yet**, because the reusable workflow has not run there. Do not read any of this as a statement about CI minutes saved in your project. That depends on how often your changes touch what your checks read.

## Conditions

| | |
|---|---|
| Date | 1 January 2027 |
| Machine | Apple M4 Pro, 14 cores, macOS 27.0.1, APFS |
| dejamo | 0.1.0-dev, `view` isolation (macOS has no other) |
| Tools | git 2.54.0, Node.js 26.12.1, pnpm 11.5.1, which switches itself to the 12.18.0 that the repository pins |
| Repository (first sections) | [TanStack/query](https://github.com/TanStack/query) at commit `72256f83c862f55edf2bcd355e0f7417b1121bd8`, 5,665 files with `dejamo.json` |
| Checks | 39, from 29 tasks: type check, lint, tests and type tests for eight packages. See [bench/README.md](../bench/README.md#the-repository). |
| Parallelism | 14 job slots, the default on this machine |

Wall times are for the whole command, measured from outside, except in the table under [Size of the repository](#size-of-the-repository), which uses the wall time dejamo reports itself. Every edit was measured three times and the table gives the middle value.

## One edit at a time

Every check had a stored result. Before each run one file was changed, and afterwards it was put back. Each edit carries text that is new in every measurement, because dejamo finds results by content: the same edit made a second time finds the first one's results and runs nothing.

| Edit | Checks that ran | Wall time | CPU time |
|---|---|---|---|
| Nothing | 0 of 39 | 0.32 s | 0.4 s |
| A documentation file (`docs/framework/react/overview.md`) | 0 of 39 | 0.28 s | 0.4 s |
| A changelog inside a package (`packages/query-core/CHANGELOG.md`) | 0 of 39 | 0.32 s | 0.4 s |
| A new README inside a package | 0 of 39 | 0.31 s | 0.4 s |
| One test file (`packages/react-query/src/__tests__/useQuery.test.tsx`) | 4 of 39: 1 lint, 1 test group, 1 type check, 1 type test | 4.55 s | 16.3 s |
| One lint-rule file in `eslint-plugin-query` | 3 of 39: 1 lint, 1 test group, 1 type check | 7.12 s | 15.2 s |
| A core file that almost everything imports (`packages/query-core/src/utils.ts`) | 32 of 39 | 14.33 s | 127.7 s |
| A new source file that nothing imports, in `packages/query-core/src/` | 32 of 39 | 15.17 s | 130.8 s |
| A new file beside a package's sources, in `packages/query-core/` | 39 of 39 | 16.28 s | 154.5 s |

The three measurements of a row differ by up to 0.4 seconds for the first six rows and by up to 1.6 seconds for the last three.

What the rows show:

- **Prose costs nothing here.** The configuration leaves `**/*.md` and `docs/**` out of the scope, so those files do not exist for any check.
- **A test file re-runs its own group**, plus the lint, type check and type tests of its package, which all read it.
- **A file that everything reads re-runs everything that reads it.** 32 of the 39 checks read `utils.ts`, directly or through imports. dejamo cannot make a check depend on less than it reads.
- **A new file re-runs the checks around it**, even when nothing uses it. The last two rows are that rule at work: a new file can change what a tool finds, and dejamo does not know that this one does not. A new file directly in `packages/query-core/` re-runs all 39 for a reason particular to this repository: every package directory holds a tracked symbolic link to a shared configuration file, and a symbolic link always counts as read. So every check depends on the entry list of every package directory. See [limits.md](limits.md#a-new-file-re-runs-the-checks-around-it).

## The same commands without dejamo

`bench/plain.py` runs the same 39 command lines in an ordinary checkout with its dependencies installed, with no copying and no tracking, 14 at a time.

| | Wall time, each measurement | CPU time |
|---|---|---|
| In the order `dejamo plan` lists them | 11.79, 11.55, 11.53 s | 123 to 124 s |
| Longest command first, as dejamo starts them | 11.16, 10.88, 10.83 s | 125 to 126 s |
| Listed order, after removing the caches the test tools keep | 12.42, 13.00 s | 132 to 133 s |
| Longest first, after removing those caches | 12.11, 11.55 s | 132 s |

One command at a time took 61.3 seconds. That row was measured once, earlier on the same day.

dejamo, made to run all 39 checks with `--force`, took 17.25, 16.84 and 17.14 seconds, and 16.28 seconds in the last row of the table above. **When everything has to run, dejamo is slower than running the commands directly, here by 4 to 5 seconds of wall time and 20 to 30 seconds of CPU time.** The run that re-ran 32 of 39 checks took 14.3 seconds, still more than running everything directly. The runs that re-ran 3 or 4 checks took 4.6 and 7.1 seconds, and the runs that re-ran nothing took a third of a second. Where the break-even lies between those points was not measured.

Where the extra time goes, from a timed run on this repository:

- **About 1.6 seconds pass before the first check starts.** Reading the configuration, asking git what the work tree holds and looking up results takes 0.2 seconds, freezing 5,665 files 0.7 seconds, laying out the copy that every check's copy is cloned from 0.5 seconds, and the first check's own copy 0.1 seconds.
- **Every check starts cold.** Its copy is at a path no tool has seen before, so caches that tools keep beside the sources are empty. The longest check took 6.4 seconds under dejamo with nothing else running, the same as the plain command in a fresh directory and 0.4 to 0.7 seconds more than in a directory it had run in before.
- **Copying and reading back compete with the checks.** The copies for 39 checks hold about 370,000 entries. Making them takes about 3 seconds of kernel time while checks are running, and reading back what each check touched adds to that.

Two changes made on the day of these measurements are included in them. Checks start longest first, so the check that decides how soon a run can end no longer waits behind others. And the background process that removes a run's copies stops while another run is active. Before that change it went on for more than three minutes after a full run and slowed every run started meanwhile: the longest check took 7.7 seconds instead of 6.4. Before both changes, and on a machine that was also doing other work, forced full runs took between 19 and 25 seconds.

## Compared with the repository's own Nx cache

TanStack/query is an Nx workspace, so its own setup is a point of comparison. `bench/nx.py` makes the same edits and runs `nx run-many -t test:oxlint,test:lib,test:types` for the same eight packages, 14 tasks at a time, with the Nx cloud and the Nx daemon turned off so that only the local cache is used. Nx 23.2.1, one measurement per row.

| Edit | Nx: tasks that ran | Nx: wall time | dejamo: checks that ran | dejamo: wall time |
|---|---|---|---|---|
| Nothing | 0 of 34 | 1.48 s | 0 of 39 | 0.32 s |
| A documentation file | 0 of 34 | 1.37 s | 0 of 39 | 0.28 s |
| A changelog inside a package | 0 of 34 | 1.30 s | 0 of 39 | 0.32 s |
| One test file | 4 of 34 | 6.00 s | 4 of 39 | 4.55 s |
| One lint-rule file | 4 of 34 | 5.13 s | 3 of 39 | 7.12 s |
| A core file that almost everything imports | 27 of 34 | 18.74 s | 32 of 39 | 14.33 s |
| A new source file that nothing imports | 27 of 34 | 20.03 s | 32 of 39 | 15.17 s |
| A new file beside a package's sources | 27 of 34 | 18.83 s | 39 of 39 | 16.28 s |
| Everything, from an empty cache | 34 of 34 | 29.1 s | 39 of 39 | 16.8 to 17.3 s |

**The two sides do not run the same commands, so the wall times are not a ranking.** The Nx targets are the repository's own: its tests run with coverage and as one task per package, its type check writes output files, and 10 of the 34 tasks are compile and build steps that the targets depend on. The dejamo configuration turns coverage off, splits tests into groups of about eight files, and has no build steps. What the table does show:

- **Both skip the same kinds of edits.** On this repository Nx's declared inputs and dejamo's observed reads lead to similar decisions. A well-kept Nx configuration leaves little for observation to find.
- **Deciding that nothing has to run** took dejamo a third of a second and Nx about 1.4 seconds.
- **dejamo re-ran more on a new file beside the sources** (39 against 27), because of the new-file rule described above.
- **The inputs are where the two differ.** The Nx result rests on the `namedInputs` and `inputs` in `nx.json`, which people maintain. dejamo has no such list.

This is a comparison of local caches on one machine. Nx's remote cache and dejamo's signed results across CI stages were not compared.

## Go: the GitHub CLI

[cli/cli](https://github.com/cli/cli) at commit `fea3a83c6647560cbab9245ac8c3056a7c78e646`: 1,730 files, 331 Go packages, Go 1.27.5. One task runs `go vet` and `go test` on groups of packages, with [`split`](configuration.md#split) `by: "dir"` into 14 groups. Go's build cache lives in a [mount](configuration.md#mounts) (`.gocache`), so every group shares compiled packages, and `-trimpath` keeps the copies' paths out of Go's cache keys. The point of comparison is Go's own cache: `go vet ./... && go test ./...` in a checkout, with a warm build and test cache and the same flags. `bench/repo.py` made the edits; one measurement per row.

| Edit | dejamo: groups that ran | dejamo: wall time | Go's cache: wall time |
|---|---|---|---|
| Nothing | 0 of 14 | 0.11 s | 4.16 s |
| A documentation file | 0 of 14 | 0.09 s | 4.84 s |
| One test file (`pkg/cmd/pr/create/create_test.go`) | 5 of 14 | 17.37 s | 5.30 s |
| One command's source file (`pkg/cmd/issue/list/list.go`) | 5 of 14 | 16.69 s | 4.99 s |
| A package that 213 packages import (`pkg/iostreams`) | 14 of 14 | 33.24 s | 5.10 s |
| A new file beside a package's sources | 5 of 14 | 16.03 s | 4.84 s |

**For Go on one machine, Go's own cache is faster than dejamo whenever something has to run.** Go caches each package's test result and knows exactly which packages an edit affects; dejamo re-runs whole groups, each of which starts `go` again and checks every package in the group. What dejamo adds is the answer for "nothing that matters changed" in a tenth of a second instead of four, and results that other machines and CI stages can reuse, which Go's cache cannot.

Two more things this repository showed:

- **An edit re-runs more groups than it touches.** Go's loader reads every file of each package it loads, test files included, so a group that imports `pkg/cmd/issue/list` depends on its test files too.
- **Many processes are expensive on macOS.** One instance per package (331 instances, each running `go vet` and `go test`) took more than three and a half minutes for a warm full run, most of it in the kernel. Fourteen groups took 33.5 seconds for the first full run. Plain `go vet ./...` and `go test -count=1 ./...` take 2.2 and 18.2 seconds with a warm build cache.

## Python: Rich

[Textualize/rich](https://github.com/Textualize/rich) at commit `7d1483398facc2a90e7dd247cf5a355980fb2d97`: 553 files, Python 3.13.3 installed by `uv sync` as the setup command. Ten checks: mypy over the package, `black --check`, and pytest split into 8 groups of test files. The point of comparison runs the same three commands in one checkout, in parallel, with no cache (mypy with `--no-incremental` and pytest without its cache, on both sides). One test that fails on long paths is left out on both sides. Three measurements per row, the middle one shown.

| Edit | dejamo: checks that ran | dejamo: wall time | The three commands: wall time |
|---|---|---|---|
| Nothing | 0 of 10 | 0.09 s | 3.64 s |
| A documentation file | 0 of 10 | 0.09 s | 3.59 s |
| One test file (`tests/test_table.py`) | 2 of 10 | 1.04 s | 3.68 s |
| A module few others import (`rich/tree.py`) | 4 of 10 | 1.23 s | 3.64 s |
| A module almost everything imports (`rich/segment.py`) | 10 of 10 | 2.90 s | 3.65 s |
| A new file beside the tests | 9 of 10 | 2.85 s | 3.69 s |

The three measurements of each row differ by at most 0.16 seconds. Here dejamo is faster in every row, including the one where every check runs: splitting the tests into eight groups that run at once beats one pytest process, and that gain covers dejamo's own overhead. A single pytest process over all tests took 3.4 to 4.4 seconds.

## Linux

The same scale test on a Linux virtual machine (Ubuntu 24.04, arm64, 8 CPUs, ext4), under `ns` isolation:

| Files | First run | Second run |
|---|---|---|
| 1,000 | 0.40 s | 0.018 s |
| 5,000 | 0.65 s | 0.050 s |
| 20,000 | 2.51 s | 0.196 s |

Under `view` isolation on the same disk: 0.39, 0.60 and 2.32 seconds, and 0.013, 0.048 and 0.172 seconds. The sandbox costs little here. [machines.md](machines.md) has which Linux disks and container setups let dejamo see reads. TanStack/query, the GitHub CLI and Rich have not been measured on Linux.

## The first run

On a machine with no dejamo state, the first run also installs the dependencies into dejamo's own environment:

| | |
|---|---|
| Whole run | 143.0 s |
| of which the setup command (`pnpm install --frozen-lockfile`, cold) | 125 s |
| 39 checks, 14 at a time | the remaining 18 s |

This run was measured once, before the changes described under [The same commands without dejamo](#the-same-commands-without-dejamo). The 39 checks now take 16 to 17 seconds.

The environment is kept. Later runs on the same machine reuse it until a lockfile or another setup file changes. In CI, an environment can be [packed](github-actions.md#packed-environments) once and unpacked by later jobs instead of installing again. How long packing and unpacking take for a real dependency tree on a hosted runner has not been measured.

## Size of the repository

`bench/scale.sh` generates repositories with eight checks that each read one file. The first run runs all eight. The second run finds eight results and runs nothing.

| Files | First run | Second run |
|---|---|---|
| 1,000 | 0.54 s | 0.06 s |
| 5,000 | 2.15 s | 0.11 s |
| 20,000 | 6.10 s | 0.25 s |
| 50,000 | 17.06 s | 0.84 s |

Same machine, `view` isolation, one measurement per row, taken before the two changes described under [The same commands without dejamo](#the-same-commands-without-dejamo) and not repeated since. Each row is the wall time that dejamo reports itself.

The second column is almost entirely the cost of copies: one frozen copy of the repository and one private copy for each check, each holding every file, because these checks use the default scope. A narrower [`scope`](configuration.md#scope) makes those copies smaller. The third column is the cost of asking git what the work tree holds and looking the results up.

## A change's whole life

The end-to-end test `TestLifecycleWalkthrough` takes one change through every stage: a developer's machine, the pull request, the merge queue twice (once with the default branch unchanged and once after it moved), and the default branch after the merge. A bare git repository stands in for GitHub, and a stand-in for GitHub's token service signs the CI results. The repository has six checks.

| Stage | Ran with dejamo | Ran if every check runs at every stage |
|---|---|---|
| Developer's machine | 3 | 6 |
| Pull request | 3 | 6 |
| Merge queue, default branch unchanged | 0 | 6 |
| Merge queue, after the default branch moved | 2 | 6 |
| Default branch after the merge | 0 | 6 |
| **Total** | **8** | **30** |

The pull request runs the three checks that the developer's machine already ran. That is the trust policy at work: a result from a laptop does not count in CI. The merge queue and the default branch then reuse the pull request's results, and run only what the moved default branch made new.

This is a scripted scenario with toy checks, not a measurement of a real project. It shows which checks run at which stage, and the test asserts those exact sets. The full table, with timings on Linux and macOS, is in [bench/lifecycle.md](../bench/lifecycle.md).

## What these numbers do not show

- **Nothing from a hosted CI runner.** Runner start-up, checkout, tool installation and unpacking a dependency environment are all outside these measurements, and on a hosted runner they can outweigh a small set of checks.
- **Three repositories.** TanStack/query is a TypeScript workspace whose tests import source files directly, the GitHub CLI a Go module and Rich a Python package. A project whose checks each read most of the repository gains much less, and for Go, Go's own cache is faster on one machine.
- **A fast machine with copy-on-write clones.** On a file system without them every copy is a real copy.
- **`view` isolation only.** The Linux sandbox adds a start-up cost for every check. In the lifecycle test on a Linux virtual machine a whole run with up to six toy checks under `ns` isolation took between 14 and 55 milliseconds, see [bench/lifecycle.md](../bench/lifecycle.md), but the TanStack/query measurement has not been repeated on Linux.
- **Comparisons with local caches only** (Nx, Go's build and test cache). dejamo has not been measured against remote caches, against test selection tools or against hosted CI services.
