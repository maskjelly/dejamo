# Command-line reference

This page describes every command and flag of `dejamo`, its exit codes, the environment variables it reads, where it keeps state, and its JSON output.

For the fields of `dejamo.json`, see [configuration.md](configuration.md). The terms used here (task, instance, view, scope, key, record, stage, tier) are explained at the top of that page.

The examples come from real runs on macOS. Long absolute paths in them are shortened to `/path/to/…`; nothing else is changed.

## Synopsis

```
dejamo run [task...]       run the checks that have no trusted result yet
dejamo plan [task...]      show what would run, and why, without running it
dejamo explain [task...]   show what a result depends on, or why none applies
dejamo init                write a starting dejamo.json for this repository
dejamo key                 show this machine's signing key
dejamo doctor              check what this machine supports
dejamo env                 name the dependency environment this content needs
dejamo version
```

`dejamo`, `dejamo help`, `dejamo --help` and `dejamo -h` print the usage text and exit with 0. So does `--help` or `-h` after any command. An unknown command prints an error and the usage text, and exits with 2. So does an unknown flag, without the usage text:

```
dejamo: flag provided but not defined: -nope
```

Flags and task names can come in any order: `dejamo run -v lint` and `dejamo run lint -v` are the same. Flags take one or two dashes: `-stage` and `--stage` are the same. A flag value can follow `=` or a space.

dejamo works on the git repository that contains the current directory, or the directory given with `-C`. It finds the root itself, so it can be started from any subdirectory.

## Selecting tasks

`run`, `plan` and `explain` take task names. Without names, every task is selected. With names, those tasks and every task they [need](configuration.md#needs) are selected. A split task is selected by its task name, which selects all its instances. One instance of a split task can be selected by its instance name, quoted for the shell: `dejamo run 'test[2/8]'`.

An unknown name is an error:

```
dejamo: unknown task "nosuch" (have: docs, lint, test)
```

So is an instance name the task does not have:

```
dejamo: task "a" has no group "a[nope]"; `dejamo plan a` lists its groups
```

## Common flags

These flags are accepted by `run`, `plan` and `explain`. `init` accepts only `-C`. `doctor` accepts `-C` and `--stage`. `env` accepts the flags listed in [its section](#dejamo-env). Any other flag is an error for those commands.

| Flag | Default | Effect |
|---|---|---|
| `-C DIR` | current directory | Run as if started in `DIR`. |
| `--stage STAGE` | see [Stage](#how-the-stage-is-chosen) | Whose results count: `local`, `pr`, `queue` or `main`. Any other value is an error. |
| `--store SPEC` | the `store` list of `dejamo.json` | A store to read from and write to, such as `git:origin` or `dir:PATH`. Repeat the flag for more than one. Given at least once, it replaces the configured list. The local store is always used as well. |
| `--policy-rev REV` | none | Read the trust policy from `dejamo.json` at the commit `REV`, such as `origin/main`. Required at the stages `pr`, `queue` and `main`. See below. |
| `--expect-tools LIST` | none | Stop unless the programs in the keys are these. `LIST` is the `tools` value that [`plan --github-output`](#sharding) writes. See below. |
| `--json` | off | Write a JSON report to standard output. The human-readable output goes to standard error instead. |
| `-v`, `--verbose` | off | More detail. See the command sections. |
| `--no-color` | off | Never color the output. |

### Where the trust policy comes from

The trust policy says whose results count (see [trust](configuration.md#trust)). A change being checked must not decide that for itself, so dejamo does not simply take it from the work tree.

With `--policy-rev REV`, the policy comes from `dejamo.json` at the commit `REV`. Name a commit the change cannot alter, such as the default branch as fetched (`origin/main`). `REV` must name a commit the repository has:

```
dejamo: --policy-rev nosuch does not name a commit in this repository (a shallow clone may not have it)
```

If that commit has no `dejamo.json`, the default policy applies.

The stages `pr`, `queue` and `main` have no other source. Without `--policy-rev` they stop with exit status 2:

```
dejamo: stage pr needs --policy-rev: the commit whose dejamo.json says whose results count. Without it the change being checked would decide that for itself. Name a commit the change cannot alter, such as the default branch as fetched (origin/main)
```

With `--policy-rev`, the environment variables tasks may receive also come from that commit. Every variable named in the work tree's `dejamo.json` must be named in the configuration at that commit too; a commit without `dejamo.json` names none. Otherwise dejamo stops with:

```
dejamo: dejamo.json: the environment variable FOO is not declared at origin/main; tasks can receive it once that declaration is there
```

At the stage `local`, without `--policy-rev`, the policy comes from the default branch of `origin`, as of the last fetch (`refs/remotes/origin/HEAD`), when that branch has a `dejamo.json`. Otherwise it comes from the work tree. A repository that was not cloned has no `refs/remotes/origin/HEAD`, so there it comes from the work tree. When the work tree's trust section differs from the default branch's, dejamo prints:

```
note: whose results count is decided by the default branch of origin here, and the trust section of this work tree differs from it; pass --policy-rev HEAD to try a policy you have committed
```

When the default branch has a `dejamo.json` that cannot be used, only this machine's own results count, and dejamo prints, for example:

```
note: whose results count is decided by the default branch of origin here, and its dejamo.json cannot be used (dejamo.json: no tasks). Until that is repaired only results made on this machine count; --policy-rev names another commit to take the policy from
```

With `-v`, a run says where the policy came from, as a commit id or `origin/HEAD`:

```
trust policy from origin/HEAD
```

### Programs and `--expect-tools`

The programs a task's command names are part of its key (see [Programs](configuration.md#programs)). Jobs of one CI run that get different runner images or tool versions would therefore look up and store results under different keys. `plan --github-output` writes the programs it planned with as `tools`. A job that passes this value to `--expect-tools` stops with exit status 2 when its own programs differ:

```
dejamo: this job does not have the programs the run was planned with:
  node: planned with 0000000000000000, here 7296c3dda88793e0
Results are stored under keys that include the programs, so this job would not produce the results the plan is waiting for. This happens when the jobs of one run get different runner images or tool versions: start the workflow again, and pin exact versions if it keeps happening
```

Program identities are compared by their first 16 hexadecimal characters.

With `-v`, `run`, `plan` and `explain` list the programs in the keys of the selected tasks, with the first 12 characters of each identity. `-` means a `toolchain` program that `PATH` does not have:

```
tools: node 7296c3dda887
```

### How the stage is chosen

The stage decides which [tiers](configuration.md#tiers) of results count. dejamo picks the first of these that gives a value:

1. The `--stage` flag.
2. The `DEJAMO_STAGE` environment variable.
3. The `GITHUB_EVENT_NAME` environment variable, which GitHub Actions sets:

   | Event | Stage |
   |---|---|
   | `pull_request`, `pull_request_target` | `pr` |
   | `merge_group` | `queue` |
   | any other event, such as `push`, `schedule` or `workflow_dispatch` | `main` when `GITHUB_REF` is the default branch; otherwise `pr` |

4. `local`.

The default branch is read from the event file that `GITHUB_EVENT_PATH` names. When that file cannot be read, every event in the last row gives `pr`. A CI job never gets the stage `local` from the event.

## `dejamo run`

Runs every selected task that has no trusted, passing result for its current inputs, and records the results.

```
dejamo run [flags] [task...]
```

What it does:

1. Reads `dejamo.json`, settles the trust policy and lists the files of the work tree from git.
2. Looks up each instance in the stores. An instance with a trusted result whose files are unchanged is reused.
3. If anything has to run, copies the work tree into the dejamo home directory (with copy-on-write clones where the file system supports them), prepares the dependencies (see [Dependencies](#dependencies)), and runs each instance in its own view.
4. Signs and stores each passing result. Failed results are not stored.
5. Pushes new records to the shared stores.

The files a task sees are the files at the moment of step 3. Edits made to the work tree while tasks run do not reach them.

At a shared stage, a job that cannot request a GitHub Actions ID token (a pull request from a fork, for example) signs with the machine's key and keeps its results in the local store only:

```
note: this job cannot request ID tokens, so its results stay on this machine and later stages run the tasks again
```

| Flag | Default | Effect |
|---|---|---|
| `-j N`, `--jobs N` | number of CPUs | Job slots: at most `N` slots in use at once. A task takes [`cpus`](configuration.md#cpus) slots, 1 by default. |
| `--force` | off | Run every selected task, even when a trusted result exists. The new results are stored. |
| `--isolation MODE` | `auto` | `ns` (Linux namespaces), `view`, or `auto` for `ns` where it works and `view` elsewhere. See below. |
| `--deps MODE` | `auto` | Where tasks' installed dependencies come from: `setup`, `host` or `auto`. See below. |
| `--env-cache DIR` | none | Keep the environment the setup command installed as an archive in `DIR`, and use an archive found there when a trusted record names it. See [Packed environments](#packed-environments). |
| `--shard I/N` | none | Run only shard `I` of `N`. See [Sharding](#sharding). |
| `--summary FILE` | none | Append a Markdown summary of the run to `FILE`, such as `$GITHUB_STEP_SUMMARY`. |
| `--keep` | off | Keep the run directory with the frozen copy and the views, for inspection. Its path is printed as `kept: …`. |
| `-v`, `--verbose` | off | Print a line when each task starts, the reason each task ran, the tier and signer of reused results, the programs in the keys and where the trust policy came from. |

Example, first run and second run:

```
$ dejamo run
dejamo · stage local · 6 files frozen in 10ms · isolation view
  ✓ docs                       passed in 7ms · read 1 of 1 file
  ✓ lint                       passed in 8ms · read 2 of 6 files
  ✓ test[tests/math.test.js]   passed in 89ms · read 2 of 6 files
  ✓ test[tests/greet.test.js]  passed in 89ms · read 2 of 6 files
4 tasks: 4 passed · ran 195ms of work, reused 0s · 132ms wall
$ dejamo run
dejamo · stage local · 6 files · isolation view
  ✓ docs                       reused, saved 7ms
  ✓ lint                       reused, saved 8ms
  ✓ test[tests/greet.test.js]  reused, saved 89ms
  ✓ test[tests/math.test.js]   reused, saved 89ms
4 tasks: 4 reused · ran 0s of work, reused 193ms · 19ms wall
```

`read 2 of 6 files` means the task could see 6 files and read 2 of them. Its result now depends on those 2 files only.

When a task fails, dejamo prints the last 60 lines of its log after the task list. A task whose needed task did not pass is skipped:

```
  ✗ b     failed (exit 1) after 5ms
  - c     skipped: needs b, which did not pass
```

### What dejamo prints from the repository

File names, task names and the output of tasks come from the repository being checked. dejamo prints them as text only. Control characters and invisible characters in names are shown escaped. In the log lines of a failed task, colors are kept and every other terminal escape sequence and control character is removed. Under GitHub Actions (`GITHUB_ACTIONS=true`), a line that would start with `::` or `##[` gets a space after its first character, so that it cannot act as a workflow command, and the log lines of a failed task are put between `::stop-commands::` and the matching end marker, with a token made up after the task ended. The Markdown summary of `--summary` escapes the same text for Markdown and HTML.

### Isolation

| Mode | Platforms | What the task gets |
|---|---|---|
| `view` | Linux, macOS | Its view as the working directory and a cleaned environment. It sees only its scope because nothing else is in the view, but nothing stops it from reaching outside on purpose. The network is not restricted. |
| `ns` | Linux | Its own file system root with the view at the repository's own path and the system directories read-only, its own process namespace, no network unless the task sets `network`, a system call filter, and no way to reach the dejamo process that signs results. |
| `auto` | Linux, macOS | `ns` if a self-test in namespaces succeeds, otherwise `view`. |

`--isolation ns` on a machine without namespaces stops with `dejamo: namespace isolation is not available on this machine`. macOS always uses `view`. The isolation level is recorded in each result. With the default trust policy, only `ns` results count for the `ci` tier.

In both modes a task has no controlling terminal and its standard input is empty. When its [`timeout`](configuration.md#timeout) passes, or the run is interrupted (Ctrl-C or `SIGTERM`), its process group gets `SIGTERM` and, five seconds later, whatever is left of it gets `SIGKILL`. Under view isolation a process that leaves the process group, for example with `setsid`, is not reached. Under namespace isolation every process of the task ends with its process namespace.

On Linux, some distributions restrict unprivileged user namespaces with AppArmor. `dejamo doctor` says so and prints the setting to change. On a Linux architecture other than amd64 and arm64, `ns` refuses to run tasks, because dejamo has no system call filter for it, unless `DEJAMO_NO_SECCOMP=1` is set. Without the filter a check can read a file without that read being seen, so the level is recorded as `ns-nofilter` instead of `ns`.

### Dependencies

`--deps` decides where the directories listed in [`mounts`](configuration.md#mounts) (by default `node_modules`) come from:

| Mode | Effect |
|---|---|
| `auto` | `setup` when `dejamo.json` has a `setup` command, otherwise `host`. |
| `setup` | dejamo runs the `setup` command in its own isolation and tasks use what it installed. Without a `setup` command, every task that has to run ends with `could not run: dejamo.json has no setup command, so dependencies cannot be installed by dejamo`. |
| `host` | Tasks use the mount directories found in the work tree. |

The origin is recorded in each result as `setup`, `host`, or `none` when there were no mount directories. With the default trust policy, `host` results do not count for the `ci` tier.

With `setup`, the installed environment is shown as a `setup` line before the tasks, `passed` when the command ran and `reused` when an earlier environment, or an archive, was used. At the stage `local` an environment installed by an earlier run is reused. At the stages `pr`, `queue` and `main` nothing an earlier job left on the machine is used: the environment is built by the setup command, or unpacked from an archive that a trusted record names. See [setup](configuration.md#setup).

If setup fails, every task that had to run ends with `could not run`. The last lines the setup command printed are shown after the tasks, as for a failed task, and in the summary written with `--summary`:

```
  ✗ setup  failed (exit 1) after 4ms
  ✗ a  could not run: the setup command failed (exit 1)

── setup  /path/to/repo/.git/dejamo/logs/20261231-221147-r-477307126/setup.log
  cannot reach the registry
1 task: 1 could not run · ran 0s of work, reused 0s · 44ms wall
```

### Packed environments

With `--env-cache DIR`, dejamo keeps the environment the setup command installed as one archive, `DIR/<environment id>.tar.zst`, made with the `zstd` program. It also signs a record that names the archive's SHA-256 digest, and stores it with the results. A job whose results cannot be shared, such as one that cannot request an ID token at a shared stage, makes no archive.

When an environment has to be installed and `DIR` holds its archive, dejamo uses the archive instead of the setup command, but only if a record that the current stage trusts names that exact digest. The archive can therefore travel through any cache. An archive no trusted record names is not used, and setup runs:

```
note: the packed environment in the cache is not used, so setup runs: its digest is not the one a record names
```

A run that made or used an archive says so:

```
note: dependencies packed for the cache in 19ms (0 MB)
```

Without the `zstd` program no archive is made or read. For a workflow that restores and saves the archive with a cache, see [github-actions.md](github-actions.md).

## `dejamo plan`

Shows, for each selected instance, whether a trusted result exists and, if not, why it would run. It runs nothing and copies nothing.

```
dejamo plan [flags] [task...]
```

| Flag | Default | Effect |
|---|---|---|
| `--tree REV` | none | Plan the tree of commit `REV` instead of the work tree. `dejamo.json` is read from that commit too. It needs no checkout and works in a clone without file contents. |
| `--exit-code` | off | Exit with 3 when anything would run. Without it, `plan` exits with 0 whatever the plan says. |
| `--github-output` | off | Append `hits`, `misses`, `matrix` and `tools` to the file named by `GITHUB_OUTPUT`. See [Sharding](#sharding). |
| `--shards N` | `1` | With `--github-output`: split the instances that would run into at most `N` jobs. `N` below 1 is an error. |
| `-v`, `--verbose` | off | Show the tier and signer of each reused result, the programs in the keys and where the trust policy came from. |

```
$ dejamo plan
dejamo · stage local · 6 files
  ✓ docs                       reused, saved 7ms
  ○ lint                       would run: src/math.js changed
  ✓ test[tests/greet.test.js]  reused, saved 89ms
  ○ test[tests/math.test.js]   would run: src/math.js changed
4 tasks: 2 reused, 2 would run · 96ms of work already done · 21ms wall
```

Reasons a task would run:

| Reason | Meaning |
|---|---|
| `no result yet for this command, environment and dependencies` | No record exists under the current key. Something in the key changed: the command, keyed variables, `always` files, a program, setup files or another keyed field. |
| `src/math.js changed` | A record exists, but a file it read now has other content. Also `removed`, `mode changed`, `src/ entries changed` and `src/ directory removed`. `(and 2 more)` counts further differences. |
| `stored results are not trusted here: …` | Records exist, but none is accepted: `unknown key 8c8c78aaa23482d0`, `stage pr does not accept results from tier self`, `tier ci needs isolation ns, record has "view"`, `tier ci needs dependencies from setup or none, record has "host"`, or a problem with a GitHub token. |
| `forced` | `--force` was given (shown by `run -v`). |
| `no usable result` | Records exist under this key, but none can be used: none is a passing result, or the records are damaged. |

`plan --tree` and `explain` take the trust policy the same way as `run`: at the stages `pr`, `queue` and `main` they need `--policy-rev`.

## `dejamo explain`

Shows, for each selected instance, what its reused result depends on, or why no result applies. It takes the flags of `plan` except `--tree`, `--exit-code` and `--github-output`, and one more:

| Flag | Default | Effect |
|---|---|---|
| `--files` | off | List every file the result depends on, instead of a count per top-level directory. |

`explain` always prints the verbose lines, `tools:` and `trust policy from`.

```
$ dejamo explain --files lint
dejamo · stage local · 6 files

lint
  key        06f3646aee234ea3dc8e43cf68ad04b6c791cea25e67b66236914a9daff9f91a
  reused     result d755862c9b213a33
  made       2026-12-31T21:59:34Z at stage local, commit 91a5b46728
  vouched by this machine (tier self), isolation view, dependencies none
  depends on 2 of 6 files and the entry lists of 2 directories
    src/greet.js
    src/math.js

1 task: 1 reused · 6ms of work already done · 17ms wall
```

Without `--files`:

```
$ dejamo explain test
dejamo · stage local · 6 files

test[tests/greet.test.js]
  key        42d5916b2009a26f23f30429e091791ebf146a2fc78317c597fc3b2e7a292160
  reused     result 891f971b7875017c
  made       2026-12-31T21:59:25Z at stage local, commit 91a5b46728
  vouched by this machine (tier self), isolation view, dependencies none
  depends on 2 of 6 files and the entry lists of 3 directories
  files in   src/ 1, tests/ 1 (use --files to list them)

test[tests/math.test.js]
  key        6959daf279e8997c451fb73b4a4b372bc174f377116bbbbd3e64bd33393f9c7d
  would run  src/math.js changed

tools: node 7296c3dda887
2 tasks: 1 reused, 1 would run · 89ms of work already done · 17ms wall
```

| Line | Meaning |
|---|---|
| `key` | The instance's current key. |
| `reused` | The first 16 characters of the reused record's id. |
| `made` | When the result was made (UTC), at which stage, and the commit `HEAD` pointed at (`GITHUB_SHA` in GitHub Actions). The work tree may have had uncommitted changes at the time. |
| `run` | The GitHub Actions run that made it, when there was one. |
| `vouched by` | The signer and its tier, the isolation level and the origin of the dependencies. |
| `depends on` | How many files of the scope the result depends on, and how many directory entry lists. |
| `files in` | Without `--files`: the files the result depends on, counted per top-level directory, at most eight directories. |
| `note` | Shown when reads were not observed and the result depends on the whole scope. |
| `would run` | Instead of the lines above: the reason no result applies. |

## `dejamo init`

Writes a starting `dejamo.json` at the repository root. It refuses to overwrite an existing file:

```
dejamo: /path/to/repo/dejamo.json already exists
```

| The repository has | The file gets |
|---|---|
| `package.json` | `setup` with the install command of the package manager its lockfile names (`npm ci`, `pnpm install --frozen-lockfile`, `yarn install --immutable` or `bun install --frozen-lockfile`), and one task for each of the scripts `lint`, `typecheck`, `type-check`, `check-types`, `check`, `test` and `build` that exists. |
| `go.mod` | `vet` and `test` tasks, a `setup` that downloads modules into `.gomodcache`, and `.gomodcache` as the only mount. The `go` program is part of the keys because the commands name it; see [Programs](configuration.md#programs). |
| neither, or no matching scripts | One placeholder task, `check`. |

```
$ dejamo init
wrote /path/to/repo/dejamo.json with 2 tasks
next: `dejamo run`, then `dejamo run` again to see the results reused
```

For a repository with `package.json` that has `lint`, `test` and `dev` scripts and no other lockfile:

```json
{
  "setup": "npm ci",
  "tasks": {
    "lint": "npm run lint",
    "test": "npm run test"
  }
}
```

For a repository with `go.mod`:

```json
{
  "mounts": [
    ".gomodcache"
  ],
  "setup": "GOMODCACHE=$PWD/.gomodcache GOFLAGS=-modcacherw go mod download",
  "tasks": {
    "test": "GOMODCACHE=$PWD/.gomodcache GOFLAGS=-mod=mod GOPROXY=off go test ./...",
    "vet": "GOMODCACHE=$PWD/.gomodcache GOFLAGS=-mod=mod GOPROXY=off go vet ./..."
  }
}
```

`init` takes only `-C`.

## `dejamo key`

Prints this machine's signing key, creating it first if it does not exist. Results signed with it count on this machine. To let others reuse them, add the printed line to the [`trust`](configuration.md#keys) section.

```
$ dejamo key
key id   8c8c78aaa23482d0
public   pVRG/2O6VvuXXukadrGNEIR2WLCmVTexdkEMAAlbdJA=
file     /path/to/key.json

Results signed with this key count on this machine only. To let others
reuse them at the local stage, add the key to the trust section of dejamo.json:

  "trust": {"keys": [{"name": "NAME", "public": "pVRG/2O6VvuXXukadrGNEIR2WLCmVTexdkEMAAlbdJA=", "tier": "dev"}]}
```

`key` takes no flags and no arguments: `dejamo: key takes no arguments`.

## `dejamo doctor`

Checks what this machine supports and whether the repository's configuration is valid. It always exits with 0 unless a flag is wrong.

```
$ dejamo doctor
dejamo       0.1.0-dev darwin/arm64
git          2.54.0
repository   /path/to/repo
config       3 tasks, no setup command
trust        no trust section: only this machine's own results are reused
copies       copy-on-write clones (private copies cost no disk space)
reads        tracked by access time: results depend only on the files a check read
isolation    view only: namespace isolation is not available on this machine
             results made here cannot reach the ci tier
stage        local
signing      this machine's key 52cc507a062d7308
state        /path/to/dejamo/home
```

| Line | Meaning |
|---|---|
| `git` | The git version, or `NOT FOUND`. dejamo needs git. |
| `config` | Task count and setup command, or `INVALID:` and the error. |
| `trust` | The GitHub rule and the number of listed keys in the work tree's trust section. A run may take the policy from elsewhere; see [Where the trust policy comes from](#where-the-trust-policy-comes-from). |
| `copies` | Whether the file system of the dejamo home directory can make copy-on-write clones (APFS on macOS; Btrfs or XFS on Linux). Without them, every view is a full copy. |
| `reads` | Whether the file system records access times. Without them, every result depends on the task's whole scope. |
| `isolation` | Whether namespace isolation works, and why not. |
| `stage` | The stage a run would use now. |
| `signing` | What a run here would sign with: the GitHub Actions ID token or this machine's key. |
| `state` | The dejamo home directory. |

`doctor` takes `-C` and `--stage`.

## `dejamo env`

Prints the id of the dependency environment that the work tree's content needs, so that a CI job can fetch the matching archive before it runs anything. It reads files and hashes programs; it runs nothing from the repository.

```
$ dejamo env
4935085c365ab23ef3767771
```

It prints nothing when `dejamo.json` has no `setup` command, or with `--deps host`. The id depends on the setup command, the setup files, the programs behind the setup command and in `toolchain`, the platform, the isolation level, the repository path, and whether the stage is `local`. Give `env` the same `--stage`, `--isolation` and `--deps` as the run that follows.

`env` takes `-C`, `--stage`, `--store`, `--policy-rev`, `--isolation`, `--deps` and one more flag:

| Flag | Default | Effect |
|---|---|---|
| `--github-output` | off | Append `env` and `packs` to the file named by `GITHUB_OUTPUT`. |

```
env=4935085c365ab23ef3767771
packs=b31e8b382673c9466ae38d07026965cb1671405a3c4705d3e667b56488861775
```

`packs` lists, separated by commas and newest first, the digests of up to three archives that records trusted at this stage name for the environment. It is empty when there is none. Like `run`, `env` needs `--policy-rev` at the stages `pr`, `queue` and `main`.

## `dejamo version`

```
$ dejamo version
dejamo 0.1.0-dev darwin/arm64
```

`dejamo --version` and `dejamo -V` do the same.

## Sharding

A CI system can spread the instances that have to run over several jobs.

`dejamo plan --github-output --shards N` appends four lines to the file named by `GITHUB_OUTPUT`:

```
hits=5
misses=5
matrix=["2/4","4/4"]
tools=[]
```

`hits` and `misses` count instances with and without a trusted result. `matrix` lists the shards, as `I/N`, that own at least one instance that would run. Use it as a job matrix, and pass each value to `dejamo run --shard`. `N` is the smaller of `--shards` and `misses`. `tools` lists the programs in the keys, as pairs of name and the first 16 characters of the identity, for example `[["node","7296c3dda88793e0"]]`. Pass it to `dejamo run --expect-tools` in each job; see [Programs and `--expect-tools`](#programs-and---expect-tools). Without `GITHUB_OUTPUT`, `plan --github-output` stops with `dejamo: --github-output needs the GITHUB_OUTPUT variable`.

`dejamo run --shard I/N` runs only the instances whose position in the list of all selected instances, in the order `dejamo plan` prints them and counted from 0, leaves the remainder `I - 1` when divided by `N`. An instance belongs to the same shard whatever else has a result. The others are reported as `left to shard 2 of 2` and do not make the run fail:

```
$ dejamo run --shard 1/2 -j 2
dejamo · stage local · 9 files frozen in 16ms · isolation view
  ✓ unit[2/3]              passed in 7ms · read 2 of 9 files
  ✓ each[tests/t4.test]    passed in 8ms · read 0 of 9 files
  ✓ each[tests/t2.test]    passed in 7ms · read 0 of 9 files
  ✓ each[tests/-odd.test]  passed in 6ms · read 0 of 9 files
  ✓ each[tests/t6.test]    passed in 6ms · read 0 of 9 files
10 tasks: 5 passed, 5 left to other shards · ran 36ms of work, reused 0s · 79ms wall
```

`--shard` must have the form `I/N` with `1 <= I <= N`, otherwise:

```
dejamo: --shard wants I/N with 1 <= I <= N, got "3/2"
```

A task that needs a task in another shard does not wait for it.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | Every selected instance has a passing result, reused or new. Also: `plan` without `--exit-code`, `explain`, and `init`, `key`, `doctor`, `env`, `version` and `help` when they succeed. |
| 1 | `run`: an instance failed, was skipped because a needed task did not pass, or could not run (for example, setup failed or its working directory is missing). |
| 2 | dejamo could not run: an unknown command or flag, an invalid `dejamo.json`, an unknown task or stage, no git repository, a forbidden environment variable, a missing or wrong `--policy-rev`, programs that differ from `--expect-tools`, an invalid `--shard`, and similar. |
| 3 | `plan --exit-code`: something would run. |

## Environment variables

### Read by dejamo

| Variable | Effect |
|---|---|
| `DEJAMO_HOME` | The dejamo home directory. See [State](#where-dejamo-keeps-state). |
| `DEJAMO_KEY_FILE` | The path of this machine's signing key. |
| `DEJAMO_STAGE` | The stage, when `--stage` is not given. |
| `DEJAMO_FS_WORKERS` | How many files dejamo creates or clones at once. Default: 2 on macOS, the number of CPUs up to 8 on Linux. |
| `DEJAMO_NO_SECCOMP` | Linux: `1` turns off the system call filter of namespace isolation. Meant for architectures dejamo has no filter for. Results are then recorded with the isolation level `ns-nofilter`, which the default trust policy does not accept for the `ci` tier. |
| `GITHUB_EVENT_NAME`, `GITHUB_EVENT_PATH`, `GITHUB_REF` | Choose the stage; see [How the stage is chosen](#how-the-stage-is-chosen). |
| `GITHUB_OUTPUT` | The file `plan --github-output` and `env --github-output` append to. |
| `GITHUB_ACTIONS` | `true` turns on colored output and the protection of the job log described in [What dejamo prints from the repository](#what-dejamo-prints-from-the-repository). |
| `GITHUB_SHA` | Recorded in results as the commit, instead of `HEAD`. |
| `GITHUB_RUN_ID`, `GITHUB_SERVER_URL`, `GITHUB_REPOSITORY`, `GITHUB_ACTOR` | Recorded in results as the run's URL and actor. |
| `ACTIONS_ID_TOKEN_REQUEST_URL`, `ACTIONS_ID_TOKEN_REQUEST_TOKEN` | When both are set and the stage is not `local`, results are signed with a GitHub Actions ID token instead of the machine's key. |
| `NO_COLOR` | Any value turns off color. |
| `TERM` | `dumb` turns off color. |
| `FORCE_COLOR` | Any value turns on color, unless `NO_COLOR`, `TERM=dumb` or `--no-color` turns it off. |
| `PATH` | Where the programs that commands name, and `toolchain` programs, are looked up. It is also passed to tasks, and under namespace isolation its directories are shown to tasks read-only. |

Without `NO_COLOR`, `FORCE_COLOR` or `GITHUB_ACTIONS`, dejamo colors its output only when it writes to a terminal.

dejamo passes a small, fixed environment to tasks, plus the variables `dejamo.json` lists. See [env and passEnv](configuration.md#env-and-passenv). A task can tell that it runs under dejamo from `DEJAMO=1` and `DEJAMO_TASK`, the instance name.

## Where dejamo keeps state

### In the repository

dejamo keeps per-repository state in a `dejamo` directory inside the git directory. In a repository with several work trees this is the shared git directory, so all work trees share it.

| Path | Holds | Safe to delete |
|---|---|---|
| `.git/dejamo/store/` | The local store: every result this machine made or used, and records of packed environments. Records older than the policy's [`maxAgeDays`](configuration.md#github) plus one day are removed, at most once a day. | Yes. Results that are not in a shared store are lost and the tasks run again. |
| `.git/dejamo/logs/` | One directory per run that ran something, with one log file per instance and one for setup. About the 20 most recent are kept. | Yes. |

A `git:` store also keeps a local copy of the records ref under `refs/dejamo/cache/` in the repository. It is refreshed on every run.

### In the dejamo home directory

The home directory is `DEJAMO_HOME` if set. Otherwise it is `dejamo` in the user cache directory: `~/Library/Caches/dejamo` on macOS, `$XDG_CACHE_HOME/dejamo` or `~/.cache/dejamo` on Linux.

| Path | Holds | Safe to delete |
|---|---|---|
| `runs/` | The frozen copy and the views of runs in progress, and of runs with `--keep`. A run hands its own directory to a background process at the end, which removes it. On a large repository that takes minutes, so the process stops whenever a run with checks to run is active and goes on when it has ended: such a run holds a lock on the file `runs/busy`. Leftovers older than 12 hours are removed the same way by the next run in the same repository that has something to run. | Yes, when no run is in progress. |
| `env/` | Dependency environments installed by `setup` or unpacked from an archive, one directory per environment id (see [`dejamo env`](#dejamo-env)), each with a `.lock` file beside it. At the stage `local` an environment is reused by later runs. An environment that no run has used for 14 days is removed when a new one is built. At the stages `pr`, `queue` and `main` an environment is always built again. | Yes, when no run is in progress. The next run installs again. |
| `setup-home/` | The home directory of the `setup` command at the stage `local`, where package managers keep their download caches. It is kept between environments. At the other stages the setup command gets a home directory of its own that is removed after setup. | Yes. Downloads are repeated. |
| `tools.json` | At the stage `local` only: the SHA-256 of program files, so that a large program is not hashed again while its size, times and inode stay the same. | Yes. Programs are hashed again. |
| `jwks-*.json` | Cached public keys of GitHub's token issuer, used at the `local` stage. | Yes. |

With `--keep`, the run directory is `runs/<repository id>/r-<number>/` and holds `base/` (the frozen copy) and `t/<n>/` (the view, home and temporary directory of each instance). dejamo prints its path at the end of the run as `kept: …`.

### The signing key

The key file is `DEJAMO_KEY_FILE` if set. Otherwise it is `dejamo/key.json` in the user configuration directory: `~/Library/Application Support/dejamo/key.json` on macOS, `$XDG_CONFIG_HOME/dejamo/key.json` or `~/.config/dejamo/key.json` on Linux. It is created on first use, readable by its owner only.

Do not delete it unless you mean to. A new key is created in its place, results signed with the old key no longer count on this machine, and anyone who listed the old key in a trust section must replace it.

## JSON output

With `--json`, `run`, `plan` and `explain` write one JSON object to standard output when they finish. The human-readable output goes to standard error.

Example from `dejamo run --json`, in which two tasks ran and two were reused. The two `test` instances and the `log` line of the task that ran are left out:

```json
{
  "ok": true,
  "stage": "local",
  "source": "work tree",
  "files": 6,
  "isolation": "view",
  "deps": "none",
  "tracker": "atime",
  "planOnly": false,
  "snapshotMs": 17,
  "freezeMs": 11,
  "lookupMs": 0,
  "setupMs": 0,
  "wallMs": 131,
  "ranMs": 94,
  "savedMs": 96,
  "counts": {
    "hit": 2,
    "passed": 2
  },
  "tasks": [
    {
      "name": "docs",
      "task": "docs",
      "run": "wc -l docs/guide.md",
      "status": "hit",
      "key": "68d3e4f5795b8dfee5ed95333d079ec81176617714197a6755e81859d416a53d",
      "signer": "this machine",
      "tier": "self",
      "durationMs": 0,
      "savedMs": 7,
      "exit": 0,
      "read": 1,
      "scope": 1,
      "record": "8dda7a072b1a1a8581fd3def8486dac4efe3ab0b29a16951017a4848dcc8e680"
    },
    {
      "name": "lint",
      "task": "lint",
      "run": "! grep -n console src/*.js",
      "status": "passed",
      "key": "06f3646aee234ea3dc8e43cf68ad04b6c791cea25e67b66236914a9daff9f91a",
      "why": "src/math.js changed",
      "durationMs": 6,
      "savedMs": 0,
      "exit": 0,
      "read": 2,
      "scope": 6,
      "record": "d755862c9b213a337a178bb8dbe222248105fcfbcac819ca7737aff450297695"
    }
  ],
  "tools": [
    [
      "node",
      "7296c3dda88793e08d1089d839a782178c4bba6bb22f5c40ab2a75263fb071bd"
    ]
  ]
}
```

Run fields:

| Field | Meaning |
|---|---|
| `ok` | `true` when every instance has a passing result. For `plan`, `false` when anything would run. |
| `stage` | The stage used. |
| `source` | What was checked: `work tree`, or the revision given to `plan --tree`, as given. |
| `files` | Files in the snapshot of the repository. |
| `isolation` | `view` or `ns`. Absent for `plan` and `explain`. |
| `deps` | Where dependencies came from: `setup`, `host` or `none`. Absent when nothing ran. |
| `tracker` | `atime` when reads were observed, `none` when they could not be. Absent when nothing ran. |
| `planOnly` | `true` for `plan` and `explain`. |
| `snapshotMs`, `freezeMs`, `lookupMs`, `setupMs`, `wallMs` | Time spent listing files, copying the work tree, looking up results, installing dependencies, and in total. |
| `ranMs`, `savedMs` | Total run time of the instances that ran, and of the earlier runs whose results were reused. |
| `counts` | Number of instances per status. Statuses with no instance are absent. |
| `setup` | The dependency environment, when the run needed one: `status` (`passed` when setup ran, `hit` when an earlier environment or an archive was used, `failed` or `error`), `id`, `durationMs`, `exit`, `log` and `error`. |
| `pack` | When an archive was made or used: `action` (`created` or `restored`), `path`, `bytes` and `ms`. |
| `tasks` | One object per instance. |
| `tools` | The programs in the keys, as pairs of name and full SHA-256, sorted by name. `-` for a `toolchain` program that `PATH` does not have. An empty list when there are none. |
| `policy` | Where the trust policy came from: a commit id with `--policy-rev`, or `origin/HEAD`. Absent when it came from the work tree. |
| `warnings` | Notes, such as an unreachable store. Absent when there are none. |
| `kept` | With `--keep`: the run directory. |

Instance fields:

| Field | Meaning |
|---|---|
| `name` | The instance name, such as `test` or `test[2/8]`. |
| `task` | The task it belongs to. |
| `run` | The command line, after `{files}` expansion. |
| `cwd` | The working directory. Absent for the repository root. |
| `status` | `hit` (reused), `passed`, `failed`, `miss` (would run; `plan` only), `skipped` (a needed task did not pass), `other` (left to another shard) or `error` (could not run). |
| `key` | The instance's key. |
| `why` | Why no stored result applied. Absent for `hit`. |
| `signer`, `tier` | Who vouched for a reused result. |
| `durationMs` | How long it ran in this invocation. |
| `savedMs` | For `hit`: how long the reused run took. |
| `exit` | Exit status. 124 after a timeout. |
| `read` | Files the result depends on. |
| `scope` | Files in the instance's scope. |
| `log` | The log file, when the instance ran. |
| `error` | For `error`: what went wrong. |
| `record` | The id of the record reused or made. |
| `inputs` | `explain` only, for `hit`: what the result depends on, as `tracker`, `files` and `dirs` (`.` is the root). |
