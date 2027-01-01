# Benchmark scripts

These scripts produce the numbers in [docs/benchmarks.md](../docs/benchmarks.md). Everything here runs on your own machine. Nothing is uploaded.

| File | What it does |
|---|---|
| `setup.sh` | Clones TanStack/query at a fixed commit and installs its dependencies. |
| `query-config.mjs` | Writes the `dejamo.json` used for that repository. |
| `edits.py` | Edits one file at a time and reports what `dejamo run` runs and how long it takes. |
| `plain.py` | Runs the same commands without dejamo, as the baseline. |
| `nx.py` | Makes the same edits as `edits.py` and reports what the repository's own Nx cache runs. |
| `repo.py` | Makes a list of edits in any repository that has a `dejamo.json`, and reports what `dejamo run` runs next to another command given the same edits. |
| `repos/` | The `dejamo.json` and the edit lists used for the GitHub CLI and Rich. |
| `scale.sh` | Times a first and a second run on generated repositories of growing size. |
| `gen.mjs` | Generates a synthetic TypeScript monorepo, for experiments of your own. |
| `lifecycle.md` | Results and instructions for the walk through a change's whole life. |

## The repository

[TanStack/query](https://github.com/TanStack/query), MIT licence, at commit `72256f83c862f55edf2bcd355e0f7417b1121bd8`: a pnpm workspace with 5,664 tracked files and 28 packages.

The measurements cover the eight packages whose checks pass straight after an install, with no build step: `query-core`, `query-test-utils`, `query-devtools`, `react-query`, `preact-query`, `solid-query`, `lit-query` and `eslint-plugin-query`. They hold 201 test files. The other packages need build output of their neighbours before their checks can run, and a dejamo check cannot use another check's output (see [docs/limits.md](../docs/limits.md#checks-do-not-share-files)).

`query-config.mjs` defines, for each of the eight packages:

| Task | Command, run in the package directory |
|---|---|
| `types-<package>` | `node ../../node_modules/typescript71/lib/tsc.js -p tsconfig.json --noEmit --composite false --incremental false` |
| `lint-<package>` | `oxlint ./src` |
| `test-<package>` | `vitest run --coverage.enabled=false --typecheck.enabled=false --maxWorkers=1 {files}`, split into groups of about eight test files |
| `typetest-<package>` | `vitest run --coverage.enabled=false {files}` over the `*.test-d.*` files, as one group |

That gives 29 tasks and 39 checks. Three choices in this configuration are worth knowing about:

- **Coverage is off.** With coverage on, every group of tests reads every source file of its package, and an edit anywhere in the package re-runs all of them.
- **Type tests are their own task.** The type checker reads the whole package whatever file it is asked about.
- **The scope leaves out `**/*.md` and `docs/**`.** No check reads prose, so a new README or changelog entry cannot touch any result.

## Reproduce

You need git, Node.js 26, pnpm, Python 3 and a built `dejamo` (`make build` in the repository root). The commands below use `$DEJAMO` for the path of the binary and two scratch directories.

```sh
DEJAMO=$PWD/bin/dejamo

# 1. Two copies of the repository: one for dejamo, one for the baseline.
bench/setup.sh /tmp/dejamo-bench/q        # dejamo runs here
bench/setup.sh /tmp/dejamo-bench/plain    # the plain commands run here
node bench/query-config.mjs /tmp/dejamo-bench/q > /tmp/dejamo-bench/q/dejamo.json

# 2. Keep dejamo's state for this experiment apart from your own.
export DEJAMO_HOME=/tmp/dejamo-bench/home DEJAMO_KEY_FILE=/tmp/dejamo-bench/home/key.json

# 3. First run: installs the dependencies into dejamo's environment and runs every check.
time "$DEJAMO" run -C /tmp/dejamo-bench/q

# 4. One edit at a time.
python3 bench/edits.py "$DEJAMO" /tmp/dejamo-bench/q

# 5. The same 39 commands without dejamo, 14 at a time and one at a time.
python3 bench/plain.py "$DEJAMO" /tmp/dejamo-bench/q /tmp/dejamo-bench/plain 14
python3 bench/plain.py "$DEJAMO" /tmp/dejamo-bench/q /tmp/dejamo-bench/plain 1
```

`setup.sh` installs `node_modules` in both copies. dejamo does not use the ones in its copy: with a `setup` command it installs its own, inside its isolation. The baseline does use them.

`edits.py` puts every file back after its run and ends with one more run, so the repository is left with a result for every check. With `EDITS_VERBOSE=1` it also prints why each check ran.

Every edit carries text that is new each time the script runs, and every file it creates has a new name. dejamo finds results by content, so the same edit made a second time would find the first one's results and run nothing.

`plain.py` takes the list of commands from `dejamo plan --json`, so both sides run exactly the same commands. Two words can follow the number of jobs. With `cold` it first removes the caches that the test tools keep between runs. With `longest-first` it runs the commands once unmeasured to learn how long each takes, and starts them in that order in the measured run, as dejamo does.

A dejamo run leaves a background process that removes its copies. It stops while another dejamo run is active, but not for anything else, so wait until no `dejamo __remove` process is left before measuring the plain commands.

## The Nx comparison

```sh
cp -R /tmp/dejamo-bench/plain /tmp/dejamo-bench/nx      # Nx writes build output into the tree
cd /tmp/dejamo-bench/nx
NX_NO_CLOUD=true NX_DAEMON=false pnpm exec nx run-many -t test:oxlint,test:lib,test:types \
  -p @tanstack/query-core,@tanstack/query-test-utils,@tanstack/query-devtools,@tanstack/react-query,@tanstack/preact-query,@tanstack/solid-query,@tanstack/lit-query,@tanstack/eslint-plugin-query \
  --parallel=14                                         # fills the cache
python3 "$OLDPWD/bench/nx.py" /tmp/dejamo-bench/nx test:oxlint,test:lib,test:types 14
```

`nx.py` turns the Nx cloud and the Nx daemon off itself. The Nx targets are the repository's own and are not the same commands as the dejamo checks: see [docs/benchmarks.md](../docs/benchmarks.md#compared-with-the-repositorys-own-nx-cache).

## Other repositories

The Go and Python numbers come from `repo.py`, with the configurations in `repos/`. For the GitHub CLI (needs Go; the repository downloads its own toolchain version):

```sh
git clone https://github.com/cli/cli /tmp/dejamo-bench/gh
cd /tmp/dejamo-bench/gh && git checkout fea3a83c6647560cbab9245ac8c3056a7c78e646 && cd "$OLDPWD"
cp bench/repos/github-cli/dejamo.json /tmp/dejamo-bench/gh/
"$DEJAMO" run -C /tmp/dejamo-bench/gh          # the first run: setup and every group
python3 bench/repo.py "$DEJAMO" /tmp/dejamo-bench/gh bench/repos/github-cli/edits.json \
  --compare "GOFLAGS=-trimpath go vet ./... && GOFLAGS=-trimpath go test ./..."
```

For Rich (needs `uv`):

```sh
git clone https://github.com/Textualize/rich /tmp/dejamo-bench/rich
cd /tmp/dejamo-bench/rich && git checkout 7d1483398facc2a90e7dd247cf5a355980fb2d97 \
  && uv sync --frozen --group dev --python 3.13 && cd "$OLDPWD"
cp bench/repos/rich/dejamo.json /tmp/dejamo-bench/rich/
P=.venv/bin/python
python3 bench/repo.py "$DEJAMO" /tmp/dejamo-bench/rich bench/repos/rich/edits.json --runs 3 --compare \
  "$P -m mypy -p rich --no-incremental >/dev/null & a=\$!; $P -m black --check . 2>/dev/null & b=\$!; $P -m pytest -q -p no:cacheprovider -k 'not (test_traceback and test_handler)' tests >/dev/null; t=\$?; wait \$a && wait \$b && exit \$t"
```

`repo.py` warms both sides with one run first, so the comparison starts from a warm cache on both sides. To measure your own repository, write a `dejamo.json` and an edit list like those in `repos/`.

## Scale

```sh
bench/scale.sh "$DEJAMO" 1000 5000 20000 50000
```

generates repositories with that many files and eight checks that each read one file, and prints the wall time of a first run, in which everything runs, and of a second run, in which nothing does. `ISOLATION=view` or `ISOLATION=ns` picks the isolation level.

## A change's whole life

See [lifecycle.md](lifecycle.md).
