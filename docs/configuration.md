# Configuration reference

A repository tells dejamo what to check in one file, `dejamo.json`, at the root of the repository. This page describes every field of that file.

For the commands and flags, see [cli.md](cli.md).

## Terms

- **Task**: one named check, such as `lint` or `test`. A task is a shell command.
- **Instance**: one command that a run executes. A task is one instance, unless it uses `split`, in which case it becomes several instances named like `test[2/8]` or `test[src/a.test.ts]`.
- **View**: the private copy of the repository that one instance runs in. It holds only the files in the instance's scope.
- **Scope**: the set of repository files a task can see in its view.
- **Key**: a hash of everything that identifies a task before it runs: its command, its scope patterns, the values of its keyed environment variables, the content of its `always` files, the [programs](#programs) it runs, the platform and the setup. Results are stored under their key.
- **Manifest**: the list of files the task read, and the directories whose entry list it depended on, with their content ids. A file's content id is the git blob id of the bytes a task reads in the work tree.
- **Record**: one stored, signed result: key, manifest, exit status, duration, how and where it ran.
- **Stage**: where in a change's life a run happens: `local`, `pr`, `queue` or `main`.
- **Tier**: how much a signer is trusted: `self` (this machine's key), `dev` (a key listed in the trust section) or `ci` (an isolated CI runner). Each stage accepts records from a set of tiers.

A stored result is reused when a record exists under the task's current key, its signer's tier is accepted at the current stage, and every file in its manifest is unchanged. Only passing results are stored. A failed task runs again every time.

## Minimal example

```json
{
  "tasks": {
    "lint": "eslint .",
    "test": "vitest run"
  }
}
```

Unknown fields are an error, at every level of the file.

## Top-level fields

| Field | Type | Default | Summary |
|---|---|---|---|
| [`tasks`](#tasks) | object | required | Task name to task definition. At least one task. |
| [`scope`](#scope) | list of patterns | `["**"]` | What tasks may see. |
| [`always`](#always) | list of patterns | lockfiles and version files | Files that are part of every key, read or not. |
| [`env`](#env-and-passenv) | list of names | none | Variables tasks receive; their values are part of the key. |
| [`passEnv`](#env-and-passenv) | list of names | a built-in list | Variables tasks receive; not part of the key. |
| [`mounts`](#mounts) | list of directory names | `["node_modules"]` | Dependency directories linked into views instead of copied. |
| [`toolchain`](#toolchain) | list of program names | none | Programs whose executable is added to every key. |
| [`setup`](#setup) | string or object | none | Command that installs dependencies. |
| [`existence`](#existence) | string | `"ancestors"` | Which directory entry lists a result depends on. |
| [`home`](#home) | string | `"empty"` | Whether tasks get an empty home directory or the real one. |
| [`store`](#store) | list of store specs | none | Where results are shared, in addition to the local store. |
| [`trust`](#trust) | object | none | Whose results count at which stage. |

## Patterns

`scope`, `always`, `setup.files` and `split.files` take lists of patterns. Patterns are relative to the repository root and always use `/`.

| Syntax | Meaning |
|---|---|
| `**` | Any number of path segments, including none. |
| `*` | Any run of characters inside one segment. It does not cross `/`. |
| `?` | One character inside one segment. |
| `[abc]`, `[a-z]` | One character from the class. `[!abc]` negates the class. |
| `!pattern` | Removes what an earlier pattern in the same list added. |

Rules:

- A pattern that matches a directory also matches everything below it. `src` and `src/**` select the same files.
- In a list, the last pattern that matches a path decides. `["src", "!src/gen"]` selects `src` without `src/gen`. `["!src/gen", "src"]` selects all of `src`.
- A leading `./` or `/` and a trailing `/` are ignored.
- An empty pattern, such as `"!"` alone, is an error. So is an unclosed `[`.

## `tasks`

An object that maps a task name to its definition. A task name may not contain spaces, tabs, newlines, `/`, `[` or `]`.

A task can be written as just its command line:

```json
{ "tasks": { "lint": "eslint ." } }
```

This is the same as `{"run": "eslint ."}`. The longer form takes these fields:

| Field | Type | Default | Summary |
|---|---|---|---|
| `run` | string | required | Command line, run by `/bin/sh -c`. |
| `cwd` | string | repository root | Working directory, relative to the repository root. |
| `scope` | list of patterns | the top-level `scope` | Replaces the top-level scope for this task. |
| `always` | list of patterns | none | Adds files to the top-level `always` list. |
| `env` | list of names | none | Adds keyed environment variables. |
| `split` | object | none | Runs the command once per group of files. |
| `needs` | list of task names | none | Tasks that must pass before this one starts. |
| `portable` | boolean | `false` | A result counts on every operating system and CPU architecture. |
| `network` | boolean | `false` | Allows network access under namespace isolation. |
| `cpus` | integer | `1` | Job slots the task takes while it runs. `-1` for all. |
| `timeout` | duration | none | Stops the command after this long. |
| `inputs` | string | `"observed"` | `"observed"` or `"scope"`: what the result is keyed on. |

### `run`

The command line. dejamo runs it with `/bin/sh -c` in the task's view, in the directory given by `cwd`. Exit status 0 means the task passed. Any other status means it failed.

The command sees the view, not the work tree. Under view isolation (macOS, and Linux without namespaces) the view is a directory somewhere under the dejamo home directory, and the command can find its path in `PWD`. Under namespace isolation (Linux) the view appears at the repository's own path.

The command has no controlling terminal and its standard input is empty: a command that reads its input gets end of file at once.

When `node_modules` is one of the [mounts](#mounts), dejamo puts `node_modules/.bin` of the working directory and of each directory above it in front of `PATH`, for each of those directories that has an installed `node_modules`. A task can then say `vitest run` without going through a package manager.

### `cwd`

The working directory, relative to the repository root. A leading `./` is ignored. It must stay inside the repository: `..`, a path starting with `../` and an absolute path are errors. The directory must exist in the task's view, that is, it must hold at least one file of the task's scope. Otherwise the task ends with `could not run: working directory "…" is not in the task's scope`.

### `scope`

The files a task can see. Each task gets a view with only these files. The top-level `scope` applies to every task. A task's own `scope` replaces it; it does not add to it.

The default, `["**"]`, means every file that git tracks, plus every untracked file that git does not ignore. Files inside [mount](#mounts) directories are never part of a scope. `dejamo.json` itself is part of the default scope, like any other file.

```json
{
  "scope": ["**", "!docs", "!**/*.md"],
  "tasks": {
    "api-test": {
      "run": "go test ./...",
      "cwd": "api",
      "scope": ["api", "go.mod", "go.sum"]
    }
  }
}
```

A narrow scope has two effects. The task cannot read a file outside it, and a change to a file outside it does not make the task run again, even under [`existence: "scope"`](#existence) or [`inputs: "scope"`](#inputs). The exceptions are files matched by [`always`](#always) and the [setup files](#setup): they count for every task wherever they are.

The scope patterns themselves are part of the key. Changing them makes every result of the task stop applying.

### `always`

Files whose content is part of the key of every task, whether the task reads them or not. A change to one of them makes every task's result stop applying.

The top-level list and a task's list add to the built-in list:

```
**/package-lock.json  **/npm-shrinkwrap.json  **/pnpm-lock.yaml  **/yarn.lock
**/bun.lock  **/bun.lockb  **/.node-version  **/.nvmrc  **/.tool-versions
**/.python-version  **/rust-toolchain.toml  **/rust-toolchain  **/go.sum
**/Cargo.lock  **/uv.lock  **/poetry.lock  **/Gemfile.lock  **/composer.lock
```

Because the lists are joined in that order and the last matching pattern decides, a `!` pattern can remove a built-in entry. With `"always": ["!package-lock.json"]` a change to the root `package-lock.json` no longer makes every task run again.

Use `always` for files a task depends on without reading them through the file system, such as a configuration file that a long-running daemon reads, or a version file that selects a tool.

### `env` and `passEnv`

A task does not inherit the environment dejamo was started with. It receives exactly these variables:

| Variable | Value |
|---|---|
| `PATH` | dejamo's own `PATH` without the directories that lie inside the repository (see [Programs](#programs)), with `node_modules/.bin` directories in front (see [`run`](#run)). |
| `HOME` | A new empty directory, or the real home directory with [`home: "host"`](#home). |
| `TMPDIR` | A private temporary directory. |
| `LANG` | `en_US.UTF-8` |
| `TZ` | `UTC` |
| `CI` | `true` |
| `DEJAMO` | `1` |
| `DEJAMO_TASK` | The instance name, such as `test` or `test[2/8]`. |
| `PWD` | The working directory. |
| built-in pass list | Each of these that is set: `COREPACK_HOME`, `PNPM_HOME`, `BUN_INSTALL`, `VOLTA_HOME`, `NVM_DIR`, `NVM_BIN`, `FNM_DIR`, `FNM_MULTISHELL_PATH`, `ASDF_DIR`, `ASDF_DATA_DIR`, `MISE_DATA_DIR`, `RUSTUP_HOME`, `CARGO_HOME`, `GOROOT`, `GOPATH`, `GOMODCACHE`, `JAVA_HOME`, `PLAYWRIGHT_BROWSERS_PATH`, `UV_CACHE_DIR`, `UV_PYTHON_INSTALL_DIR`, `PIP_CACHE_DIR`, `USER`, `LOGNAME`. |
| `passEnv` | Each listed variable that is set. |
| `env` | Each variable in the top-level `env` list and the task's `env` list that is set. |

When `HOME` is the empty directory and `COREPACK_HOME` is not set, dejamo also sets `COREPACK_HOME` to Corepack's cache under the real home directory, if that cache exists, so that Corepack does not download package managers again.

The two lists differ in whether the value is part of the key:

- **`env`**: the value is part of the key. A different value, or the variable being unset instead of set, means the stored result does not apply. Use it for variables that change what a check does, such as `NODE_ENV`.
- **`passEnv`**: the value is not part of the key. Use it for variables that only say where tools or caches live on this machine, such as `GOCACHE`.

A task's own `env` adds to the top-level `env`. There is no per-task `passEnv`.

```json
{
  "env": ["NODE_ENV"],
  "passEnv": ["GOCACHE"],
  "tasks": {
    "e2e": {"run": "playwright test", "env": ["BASE_URL"]}
  }
}
```

Some variables can never be listed, in `env`, `passEnv`, `setup.env` or a task's `env`: any name that starts with `ACTIONS_` or `DEJAMO_`, and `GITHUB_TOKEN`, `GH_TOKEN`, `GH_ENTERPRISE_TOKEN` and `GITHUB_ENTERPRISE_TOKEN`. These carry the credentials dejamo uses to sign results and write to stores. Listing one is an error:

```
dejamo: dejamo.json: the environment variable GITHUB_TOKEN can never be passed to tasks
```

When dejamo runs with `--policy-rev`, which the stages `pr`, `queue` and `main` require, every variable name in the configuration must also be listed somewhere in the configuration at that commit. A commit without `dejamo.json` lists none. This stops a pull request from asking for a secret of the CI job it runs in. See [`trust`](#trust).

### `mounts`

Directory names whose content is identified by a lockfile, such as `node_modules`. dejamo does not copy these directories into views. It links them in (view isolation) or binds them (namespace isolation), and it leaves them out of every scope and every manifest. What they hold is accounted for by the lockfiles in `always`, by the [`setup`](#setup) key and by the programs behind the setup command.

Each entry is a plain directory name, not a path or pattern. dejamo looks for a directory of that name at the repository root and directly inside every directory that holds files of the repository. A path that has a mount name as any of its parts is never part of a scope. A mount that is a symbolic link, or a file, is not shown to tasks.

A task sees only the mount directories whose parent directory is in its scope.

Default: `["node_modules"]`. Setting `mounts` replaces the default; list `node_modules` again if you still need it.

```json
{ "mounts": ["node_modules", ".gomodcache"] }
```

### Programs

A result depends on the programs that produced it: a test that passes on one version of a runtime says little about the next. So the programs a task's command names are part of its key by default, and a new version of one of them makes the results of the tasks that use it stop applying.

dejamo finds these programs without running anything. It takes the first word of each simple command in the command line, after variable assignments and words such as `env`, `exec`, `nice`, `timeout` or `xargs` that only start another program. It looks the name up on `PATH`, follows symbolic links and identifies the file by its SHA-256. A script names its interpreter in its first line (`#!/usr/bin/node`, or `#!/usr/bin/env node`). That interpreter is identified too, and so is its own interpreter, up to four levels deep. A program named by an absolute path is identified the same way.

Left out of the key:

- shell builtins and keywords, shells such as `sh` and `bash`, the standard utilities every system has (`cat`, `grep`, `sed`, `find`, `tar` and others), and `curl`, `wget` and `git`, unless [`toolchain`](#toolchain) lists them. Like the kernel and the C library they belong to the platform, which a key names only by operating system and CPU type;
- a name the shell would compute, such as `$CC`;
- a program named by a relative path, such as `./scripts/check.sh`. It is a file of the repository, and a task that runs it is seen reading it, like any other file;
- a program `PATH` does not have. It comes from the installed dependencies, which the lockfiles and the [setup](#setup) key stand for.

When `node_modules` is one of the [mounts](#mounts), a command that names a Node.js package manager (`npm`, `npx`, `pnpm`, `pnpx`, `yarn`, `yarnpkg`, `corepack`), or a program `PATH` does not have, is keyed on `node` as well. What those commands run, Node.js runs, and the launchers that would say so are not installed yet when a run is planned.

The programs behind the [setup](#setup) command are part of every task's key, because they decide what gets installed.

A directory of `PATH` that lies inside the repository is not given to tasks, and dejamo does not search it either. A task sees the repository only through its private copy. A program run straight from the work tree would be a file that nothing follows: it is not in the copy, where reads are seen, and not outside the repository, where programs are part of the key. Name a program of the repository by its path instead, such as `./bin/check`. When a command names a program that `PATH` has only in such a directory, the task fails with the shell's `command not found`, and `dejamo run` prints a note:

```
note: a command runs "check", which PATH has only in /path/to/repo/bin, inside the repository. Tasks see the repository through their private copy and do not search that directory: write the path in the command instead, such as ./bin/check from the repository root
```

At the stages `pr`, `queue` and `main`, dejamo also prints a note whenever `PATH` contains such a directory, because programs that dejamo itself starts, such as `git`, are found through `PATH`.

A task with [`portable`](#portable) set has no programs in its key, not even those of `toolchain`: the same tools are different files on another platform.

dejamo does not see everything:

- A program started by another program, for example a compiler that a build tool starts, is not seen.
- The interpreter of a script named by a relative path is not seen.
- A version manager's shim, such as one from asdf or Volta, hashes the same for every version it can start. The version files those shims read (`.nvmrc`, `.node-version`, `.tool-versions` and others) are in the built-in `always` list, so a version change still makes results stop applying.

`toolchain` is the way to name what detection misses. `dejamo run -v` and `dejamo plan -v` list the programs in the keys:

```
tools: node 7296c3dda887
```

At the stage `local`, dejamo remembers the hash of each program file in the dejamo home directory, so that a large runtime is not read again while its size, times and inode stay the same. The other stages hash every program file in every run.

### `toolchain`

Program names, such as `node` or `go`, whose executable is added to the key of every task, whether its command names the program or not. A listed program is identified like the programs dejamo finds itself (see [Programs](#programs)), and it is part of the key even when it is one of the standard utilities that detection leaves out. dejamo never runs it.

A listed program that `PATH` does not have gets the identity `-`, which is also part of the key, and `dejamo run` prints a note:

```
note: toolchain program "nosuchprog" was not found on PATH
```

An entry with a space, tab, newline, `/` or `\` is an error:

```
dejamo: dejamo.json: toolchain entry "go version" must be a program name such as "node"; dejamo hashes the program, it does not run a command
```

### `setup`

The command that installs dependencies into the mount directories. dejamo runs it itself, in the same isolation as tasks, with network access, in a view that holds only the setup files. Tasks then see the mount directories it produced.

It can be written as just the command:

```json
{ "setup": "npm ci" }
```

or as an object:

| Field | Type | Default | Summary |
|---|---|---|---|
| `run` | string | required | Command line, run by `/bin/sh -c` at the root of the setup view. |
| `files` | list of patterns | none | Files the command sees, in addition to the built-in list. |
| `env` | list of names | none | Variables the command receives. Never part of any key. |
| `timeout` | duration | `30m` | Stops the command after this long. |

The built-in setup files are:

```
**/package.json  **/package-lock.json  **/npm-shrinkwrap.json  **/pnpm-lock.yaml
**/pnpm-workspace.yaml  **/yarn.lock  **/bun.lock  **/bun.lockb  **/.npmrc
**/.yarnrc  **/.yarnrc.yml  **/bunfig.toml  **/.pnpmfile.cjs  **/.node-version
**/.nvmrc  **/.tool-versions  patches/**  .yarn/patches/**  .yarn/plugins/**
.yarn/releases/**  **/go.mod  **/go.sum  go.work  go.work.sum
**/pyproject.toml  **/uv.lock  **/poetry.lock  **/pdm.lock  **/requirements*.txt
**/constraints*.txt  **/Pipfile  **/Pipfile.lock  **/.python-version
**/Cargo.toml  **/Cargo.lock  **/rust-toolchain.toml  **/rust-toolchain
**/Gemfile  **/Gemfile.lock  **/.ruby-version  **/composer.json  **/composer.lock
```

**The setup key.** Every task's key includes the setup command line, the path, mode and content id of every setup file, and the [programs](#programs) the setup command names. A change to the command, to any setup file or to one of those programs therefore makes every result stop applying. `setup.env` and `setup.timeout` are not part of the key.

**The environment.** What setup installs is kept as a dependency environment in the dejamo home directory. Its id stands for the setup command, the setup files, the programs behind the setup command and in `toolchain`, the platform, the isolation level, the repository path, and whether a shared stage (`pr`, `queue` or `main`) built it. `dejamo env` prints the id; see [cli.md](cli.md#dejamo-env).

**When setup runs.** Setup runs only when at least one task has to run. What happens then depends on the stage:

- At the stage `local`, an environment with the same id that an earlier run installed is reused, and the command does not run again. An environment that no run has used for 14 days is removed when a new one is built.
- At the stages `pr`, `queue` and `main`, nothing an earlier job left on the machine is used. The environment is built by the setup command, or unpacked from an archive that a record trusted at that stage names (see [packed environments](cli.md#packed-environments)). Whatever is in its directory is removed first.

**Environment variables and home.** The setup command receives the same fixed variables as a task (with `DEJAMO_TASK=setup`), the built-in pass list, `passEnv`, the top-level `env`, and `setup.env`. A task's own `env` is not passed to setup. At the stage `local` its `HOME` is a directory in the dejamo home that is kept between environments, so that a package manager finds its download cache again. At the other stages its `HOME` is a new directory of that environment, removed when setup ends. Tasks never see either. With `home: "host"` the command gets the real home directory instead, at every stage.

**Choosing between setup and the work tree.** By default (`--deps auto`), dejamo uses its own installation whenever `setup` is set. Without `setup`, tasks use the mount directories they find in the work tree. `dejamo run --deps host` forces the work tree's directories; `--deps setup` requires `setup`. Only results whose dependencies came from `setup`, or that had no dependency directories at all, are accepted for the `ci` tier by default. See [`trust.deps`](#deps).

If setup fails, every task that had to run ends with `could not run`, and the last lines the setup command printed are shown after the tasks:

```
  ✗ setup  failed (exit 1) after 4ms
  ✗ a  could not run: the setup command failed (exit 1)

── setup  /path/to/repo/.git/dejamo/logs/20261231-221147-r-477307126/setup.log
  cannot reach the registry
```

### `existence`

A task's result depends on the files it read. It can also depend on which files exist: a new file next to one that was read can shadow a module, and a new configuration file can be found by a tool that walks up the directory tree. `existence` says which directories' lists of entries a result depends on. A directory's entry list changes when a file in it is added, removed or renamed, or a subdirectory appears or disappears.

| Value | The result stops applying when the entry list changes of |
|---|---|
| `"ancestors"` (default) | every directory that contains a file the task read, and every directory above it up to the root, plus directories the task listed. |
| `"listed"` | only the directories the task listed, for example with `ls` or a glob. |
| `"scope"` | every directory in the task's scope. |

For example, a task that runs `cat src/a.js`, after a new file `src/new.js` is added:

- `ancestors`: runs again (`src/ entries changed`).
- `listed`: reused.
- `scope`: runs again. It also runs again when a file is added anywhere else in its scope.

`existence` is part of every key.

### `home`

| Value | Meaning |
|---|---|
| `"empty"` (default) | Each task gets a new, empty home directory. |
| `"host"` | Tasks use the real home directory. |

`"host"` cannot be combined with namespace isolation. On a Linux machine where namespaces work, `dejamo run` (which picks namespace isolation by default) then stops with:

```
dejamo: home: "host" cannot be combined with namespace isolation: an isolated task never sees the real home directory
```

`home` is part of every key.

### `split`

Runs the task's command once per group of files instead of once. Each group is its own instance, with its own key and its own result, so changing one file re-runs only the group that holds it.

| Field | Type | Default | Summary |
|---|---|---|---|
| `files` | list of patterns | required | The files to divide. Only files that are also in the task's scope count. |
| `by` | string | `"bucket"` | `"bucket"` to hash files into a fixed number of groups, `"file"` for one instance per file, `"dir"` for one instance per directory that holds a matching file. |
| `buckets` | integer | none | Number of groups. Required, and above 0, when `by` is `"bucket"`. Not allowed with `"file"`. Optional with `"dir"`: it then hashes directories, not files, into that many groups. |

A file's bucket depends only on its path, so adding a file never moves another file to another bucket. Buckets that receive no files produce no instance. A split task whose patterns match no file produces no instance at all.

**`{files}`.** The group's files are put into the command, shell-quoted and separated by spaces. If the command contains `{files}`, that text is replaced. Otherwise the files are appended to the end of the command. Paths are relative to the task's `cwd`. A path that would start with `-` is written as `./-…`, so that it is never read as an option. Using `{files}` in a task without `split` is an error when dejamo expands the task.

Instance names are `task[i/n]` for buckets, `task[path]` for files and `task[dir]` for directories. With this configuration:

```json
{
  "tasks": {
    "unit": {"run": "cat", "split": {"files": ["tests/*.test"], "buckets": 3}},
    "each": {"run": "wc -c {files} >/dev/null", "cwd": "tests", "split": {"files": ["tests/**"], "by": "file"}}
  }
}
```

the instances and their commands are (from `dejamo plan --json`):

```
each[tests/-odd.test] | wc -c ./-odd.test >/dev/null
each[tests/t1.test] | wc -c t1.test >/dev/null
...
unit[1/3] | cat tests/t1.test tests/t2.test tests/t5.test tests/t6.test
unit[2/3] | cat tests/-odd.test tests/t3.test
unit[3/3] | cat tests/t4.test
```

**By directory.** With `by: "dir"`, `{files}` becomes the group's directories instead of its files, written `./pkg` (or `.` for the task's `cwd`), so that tools which take packages get them: `go test {files}` runs `go test ./internal/a ./internal/b`. Without `buckets` each directory is an instance; with `buckets` directories are hashed by path into that many groups, and a directory is never split between two groups. For a Go module with hundreds of packages, a few groups run much faster than one instance per package, because each `go` process loads the packages it is given once:

```json
{
  "tasks": {
    "go": {
      "run": "go vet {files} && go test {files}",
      "split": {"files": ["**/*.go"], "by": "dir", "buckets": 14}
    }
  }
}
```

On the command line you select a split task by its task name (`dejamo run unit`), which selects all its instances, or one instance by its instance name, quoted for the shell (`dejamo run 'unit[2/3]'`).

`buckets` with `by: "file"` is an error, and so is a negative `buckets` with `by: "dir"`. A split task whose patterns match no file gives a note when it is selected:

```
note: task "a" has nothing to run: its split matches no file
```

### `needs`

Names of tasks that must pass before this task starts. If a needed task fails, this task is skipped with `skipped: needs lint, which did not pass`. A needed task that was reused counts as passed. When a needed task is split, this task waits for all its instances.

Selecting a task on the command line also selects the tasks it needs. A task may not need itself, an unknown task, or form a cycle.

`needs` is not part of the key.

### `portable`

`true` says the result does not depend on the operating system or the CPU architecture. The key then holds `any` instead of the platform, such as `darwin/arm64`, and no [programs](#programs), so a result made on one platform counts on every other. Use it for checks such as formatting or linting of text files. Default: `false`.

### `network`

`true` allows network access when the task runs under namespace isolation (Linux). Without it, an isolated task has only a loopback interface. Under view isolation (macOS, or Linux without namespaces) dejamo does not restrict the network, whatever this field says. `network` is part of the key. Default: `false`.

### `cpus`

How many of the run's job slots the task takes while it runs. A run has as many slots as `-j` says, by default the number of CPUs. Default: `1`. Use `-1` to take all slots, so that the task runs alone. Any value larger than the number of slots also takes all slots. A value below `-1` is an error. `cpus` is not part of the key.

Tasks wait for their slots in the order they start in (see [Run the check](how-it-works.md#8-run-the-check)). The task at the head of that queue is served first, also when it needs more slots than are free and a task behind it would fit. A task that takes many slots is therefore never passed over for ever.

### `timeout`

Stops the command after this duration. The format is a Go duration: a number with a unit, such as `90s`, `10m` or `1h30m`. A number without a unit is an error. dejamo sends `SIGTERM` to the command's process group and `SIGKILL` to whatever is left of it five seconds later. The same happens to every running task when the run is interrupted. The task fails with exit status 124, and the log ends with `dejamo: stopped after 1s` (for a one-second timeout). Default: no limit. `timeout` is not part of the key.

### `inputs`

| Value | Meaning |
|---|---|
| `"observed"` (default) | The result depends on the files the task was seen to read. |
| `"scope"` | The result depends on every file in the task's scope. |

dejamo sees which files a task read through their access times. A check that depends on files without reading their content, such as one that looks only at file sizes, permissions or existence, would be reused after a change it should have noticed. Use `"scope"` for such checks. For example, `wc -c` on macOS takes a file's size without reading it, so with `"observed"` it records 0 files read.

On a file system that does not record access times, every task behaves as if it had `"scope"`, and dejamo prints a note. `dejamo doctor` says which case applies.

`inputs` is part of the key.

## `store`

Where results are shared, in addition to the local store. dejamo always reads from and writes to the local store, `dejamo/store` inside the repository's git directory. Each entry here adds a store that dejamo reads from, and writes new results to.

| Spec | Meaning |
|---|---|
| `git:REMOTE` | The ref `refs/dejamo/records` in the git remote `REMOTE`, such as `git:origin`. |
| `git:REMOTE#REF` | Another ref in that remote. |
| `dir:PATH` | A directory. A relative path is relative to the repository root. |

```json
{ "store": ["git:origin"] }
```

A git store holds every record in the tree of one commit on its ref. dejamo fetches the ref once per run and pushes new records at the end of a run, retrying when another job pushed at the same time. It works with any forge that hosts the repository, and uses the repository's own access control.

A store that cannot be read gives a note, not an error. A push that fails gives the note `results were not published: …`. The `--store` flag replaces this list for one invocation.

A record's name in a store holds the shape of its manifest (which files and directories it depends on, without their content), the start of its id, the time it was made and a hash of its signer. Results for the same key from different signers are therefore stored side by side: a result a developer made never replaces one that CI made, and the other way round. A lookup reads only the records whose names say they can apply to the current files.

Records older than the trust policy's [`maxAgeDays`](#github) plus one day (31 days by default) are never listed, whoever signed them, and stores remove them. A directory store removes them from a key's records when it stores a new record under that key, and from the whole store at most once a day. A git store leaves them out when it publishes new records.

Records from a store are used only if their signature verifies and the trust policy accepts the signer; see the next section.

## `trust`

Says whose results count at which stage. Without a `trust` section, a machine reuses only its own results, at the `local` stage, and the shared stages (`pr`, `queue`, `main`) reuse nothing, because they accept only the `ci` tier and no signer has that tier.

The trust section is never part of a key. A change cannot decide who may vouch for it, so the trust section that counts is usually not the work tree's:

- With `--policy-rev REV`, dejamo reads the trust section from `dejamo.json` at the commit `REV`. A commit without `dejamo.json` means the defaults. The stages `pr`, `queue` and `main` require `--policy-rev`.
- At the stage `local` without `--policy-rev`, dejamo reads it from the default branch of `origin` (`refs/remotes/origin/HEAD`) when that branch has a `dejamo.json`, and from the work tree otherwise. A note says so when the work tree's trust section differs from the default branch's, and `--policy-rev HEAD` tries a committed policy instead.

See [cli.md](cli.md#where-the-trust-policy-comes-from) for the messages.

A trust section with a mistake is refused as a whole: guessing what was meant could trust more than intended. In the work tree, or at `--policy-rev`, it stops dejamo with exit status 2. On the default branch it gives a note, and only this machine's own results count until it is repaired.

| Field | Type | Default | Summary |
|---|---|---|---|
| [`keys`](#keys) | list of objects | none | Public keys whose signatures are accepted, with their tier. |
| [`github`](#github) | object | none | Accept results signed with GitHub Actions ID tokens. |
| [`accept`](#accept) | object | see below | Stage to the list of tiers whose results it reuses. |
| [`isolation`](#isolation) | object | `{"ci": ["ns"]}` | Tier to the isolation levels its results must have been made under. |
| [`deps`](#deps) | object | `{"ci": ["setup", "none"]}` | Tier to the allowed origins of its results' dependencies. |

### Tiers

| Tier | Who signs |
|---|---|
| `self` | This machine's own key. Never needs to be listed. |
| `dev` | A key listed in `trust.keys` (the default tier of a listed key). |
| `ci` | A GitHub Actions job that matches `trust.github` (the default tier of that rule). |

A tier is never read from a record. It comes from the verified signer, through this policy. Tier names are plain strings: `keys[].tier` and `github.tier` may name another tier, which then needs its own entry in `accept`.

### `keys`

Each entry is an ed25519 public key that dejamo accepts signatures from.

| Field | Type | Default | Summary |
|---|---|---|---|
| `public` | string | required | The public key, base64, as `dejamo key` prints it. |
| `tier` | string | required | The tier given to results signed with this key, such as `"dev"`. It cannot be `"self"`. |
| `name` | string | `key <id>` | A name shown in `explain` and in `run -v`. |
| `id` | string | none | Optional. dejamo derives the key id from `public`; when `id` is given, it must be that id. |

`dejamo key` prints the line to add:

```json
"trust": {"keys": [{"name": "NAME", "public": "pVRG/2O6VvuXXukadrGNEIR2WLCmVTexdkEMAAlbdJA=", "tier": "dev"}]}
```

An entry whose `public` value is not a valid ed25519 public key, or that has no `tier`, is an error:

```
dejamo: dejamo.json: trust: key number 1: needs a "tier", for example "dev"
```

### `github`

Accepts results signed in a GitHub Actions job with its OIDC ID token. The job needs the `id-token: write` permission. The token's audience carries the record's digest, so a token signs exactly one record.

| Field | Type | Default | Summary |
|---|---|---|---|
| `repository` | string | required | The repository whose runs may sign, as `owner/name`. |
| `workflows` | list of strings | required | The accepted `job_workflow_ref` values. |
| `runners` | list of strings | `["github-hosted"]` | Accepted values of the `runner_environment` claim. |
| `maxAgeDays` | integer | `30` | How old, in days, a token may be. |
| `issuer` | string | `https://token.actions.githubusercontent.com` | The token issuer. Set it for GitHub Enterprise Server. It must be an `https` URL (`http` only for `localhost`). |
| `tier` | string | `"ci"` | The tier given to these results. It cannot be `"self"`. |

A workflow entry names the workflow file and the ref it was loaded from, for example `maskjelly/dejamo/.github/workflows/dejamo.yml@refs/heads/main`. The ref part pins the trusted copy of the workflow: a pull request that edits the file gets a different `job_workflow_ref` and is not trusted.

Self-hosted runners are not accepted unless `runners` includes `"self-hosted"`. A self-hosted machine may keep state between jobs.

The token's short expiry is not checked. A result stays valid until its token is older than `maxAgeDays`, then it stops counting and the task runs again. `maxAgeDays` also decides how long stores keep records of any signer; see [`store`](#store).

```json
{
  "trust": {
    "github": {
      "repository": "maskjelly/dejamo",
      "workflows": ["maskjelly/dejamo/.github/workflows/dejamo.yml@refs/heads/main"]
    }
  }
}
```

To check a token, dejamo fetches the issuer's public keys over HTTPS. At the `local` stage it caches them in the dejamo home directory. At the other stages it always asks the issuer.

dejamo signs with the ID token only when the job can request one (the `ACTIONS_ID_TOKEN_REQUEST_URL` and `ACTIONS_ID_TOKEN_REQUEST_TOKEN` variables are set) and the stage is not `local`. When a job at a shared stage cannot request a token, as in a pull request from a fork, dejamo signs with the machine's own key, keeps the results in the local store only and prints a note.

### `accept`

Maps a stage to the tiers whose results that stage reuses. A stage that is not listed keeps its default. A key that is not a stage is an error:

| Stage | Default tiers |
|---|---|
| `local` | `self`, `dev`, `ci` |
| `pr` | `ci` |
| `queue` | `ci` |
| `main` | `ci` |

```json
{ "trust": { "accept": { "pr": ["dev", "ci"] } } }
```

A result from a tier the stage does not accept is not reused. `dejamo plan` then shows `stored results are not trusted here: stage pr does not accept results from tier dev`.

### `isolation`

Maps a tier to the isolation levels its results must have been produced under: `"ns"` (Linux namespaces with the system call filter), `"ns-nofilter"` (Linux namespaces without it, see [cli.md](cli.md#isolation)) or `"view"`. A tier without an entry accepts any level. Default: `{"ci": ["ns"]}`.

macOS has only view isolation. With the default policy, a result made on macOS, including on a GitHub-hosted macOS runner, is never accepted for the `ci` tier. To accept such results, add `"view"`:

```json
{ "trust": { "isolation": { "ci": ["ns", "view"] } } }
```

### `deps`

Maps a tier to the allowed origins of its results' dependencies. A tier without an entry accepts any. Default: `{"ci": ["setup", "none"]}`.

| Origin | Meaning |
|---|---|
| `setup` | dejamo installed the dependencies with the `setup` command, inside its own isolation. |
| `host` | The task used the mount directories found in the work tree. |
| `none` | There were no mount directories. |

The `ci` tier excludes `host` by default because directories found in the work tree were produced by commands dejamo did not watch.

## Validation errors

dejamo checks the file before it does anything else. All errors end the command with exit status 2. These are the messages you are most likely to see, as printed:

| Cause | Message |
|---|---|
| No `dejamo.json` | `dejamo: no dejamo.json at the repository root` followed by `run `dejamo init` to create one` |
| Not valid JSON | `dejamo: dejamo.json: unexpected EOF` (or another JSON parser message) |
| Unknown field | `dejamo: dejamo.json: json: unknown field "scop"` |
| Wrong type | `dejamo: dejamo.json: json: cannot unmarshal string into Go struct field File.tasks.cpus of type int` |
| No tasks | `dejamo: dejamo.json: no tasks` |
| Empty command | `dejamo: dejamo.json: task "a" has no command` |
| Bad task name | `dejamo: dejamo.json: task name "a b" may not contain spaces, slashes or brackets` |
| `cwd` outside | `dejamo: dejamo.json: task "a": cwd must stay inside the repository` |
| Bad duration | `dejamo: dejamo.json: task "a": bad timeout "10"` |
| Unknown need | `dejamo: dejamo.json: task "a" needs unknown task "b"` |
| Self need | `dejamo: dejamo.json: task "a" needs itself` |
| Cycle | `dejamo: dejamo.json: tasks need each other in a cycle through "a"` |
| `split` without size | `dejamo: dejamo.json: task "a": split needs buckets > 0 or by: "file"` |
| `split` without files | `dejamo: dejamo.json: task "a": split needs files` |
| Bad `split.by` | `dejamo: dejamo.json: task "a": split.by must be "bucket", "file" or "dir"` |
| `{files}` without split | `dejamo: dejamo.json: task "a" uses {files} without split` |
| `buckets` with `by: "file"` | `dejamo: dejamo.json: task "a": split.buckets has no meaning with by: "file"` |
| Negative `buckets` with `by: "dir"` | `dejamo: dejamo.json: task "a": split.buckets must not be negative` |
| Bad `cpus` | `dejamo: dejamo.json: task "a": cpus must be a number of job slots, or -1 for all of them` |
| Bad `inputs` | `dejamo: dejamo.json: task "a": inputs must be "observed" or "scope"` |
| Bad `existence` | `dejamo: dejamo.json: existence must be "ancestors", "listed" or "scope"` |
| Bad `home` | `dejamo: dejamo.json: home must be "empty" or "host"` |
| Bad mount | `dejamo: dejamo.json: mount "a/node_modules" must be a plain directory name` |
| Bad toolchain entry | `dejamo: dejamo.json: toolchain entry "go version" must be a program name such as "node"; dejamo hashes the program, it does not run a command` |
| Empty setup | `dejamo: dejamo.json: setup has no command` |
| Bad setup timeout | `dejamo: dejamo.json: setup: bad timeout "x"` |
| Bad pattern | `dejamo: dejamo.json: scope: glob: "src/[a": unclosed character class` |
| Bad setup pattern | `dejamo: dejamo.json: setup.files: glob: "[a": unclosed character class` |
| Empty pattern | `dejamo: dejamo.json: scope: glob: empty pattern "!"` |
| Bad store | `dejamo: store "s3:bucket": unknown kind "s3"` |
| Forbidden variable | `dejamo: dejamo.json: the environment variable GITHUB_TOKEN can never be passed to tasks` |
| Variable not declared at `--policy-rev` | `dejamo: dejamo.json: the environment variable FOO is not declared at origin/main; tasks can receive it once that declaration is there` |
| Bad trust key | ``dejamo: dejamo.json: trust: key number 1: "public" is not a dejamo public key (see `dejamo key`)`` |
| Key without tier | `dejamo: dejamo.json: trust: key number 1: needs a "tier", for example "dev"` |
| Unknown stage in `accept` | `dejamo: dejamo.json: trust: accept: unknown stage "dev" (stages are local, pr, queue, main)` |

`dejamo doctor` also reports whether the file is valid. It does not check the store specs or the environment variable names, which are checked only when a command runs.

## What makes a result stop applying

A stored result is reused only if all of these hold. If one changes, the task runs again.

Part of the key (a change gives `no result yet for this command, environment and dependencies`):

- the task name, the command line after `{files}` expansion, `cwd`, and the group of files of a split instance;
- the scope patterns, `mounts`, `existence`, `home`, `network` and `inputs`;
- the value of each variable in `env` (top level and task), or whether it is set;
- the content of every file matched by `always`, including the built-in list;
- the SHA-256 of each [program](#programs) the command names, of the programs behind the setup command and of each `toolchain` program, unless `portable` is `true`;
- the platform, unless `portable` is `true`;
- the setup command line and the content of the setup files.

Part of the manifest (a change gives a reason such as `src/a.txt changed`):

- the content and mode of every file the task read, or of every file in its scope with `inputs: "scope"`;
- the entry lists of the directories chosen by `existence`.

A file's content is identified by the git blob id of the bytes a task reads in the work tree. Where `.gitattributes` or the git configuration makes git write other bytes to the work tree than it stores (line-ending conversion, `working-tree-encoding`, `ident`, a filter such as Git LFS), the id is computed from the bytes in the work tree, so those conversions are part of it. A machine that checks a file out with other line endings therefore does not reuse a result that read it.

Not part of either: `passEnv`, `setup.env`, `setup.timeout`, `timeout`, `cpus`, `needs`, `store` and `trust`. Changing these never makes a result stop applying. Changing `trust` can change whether a result is accepted, and its `maxAgeDays` how long stores keep it.

## Complete example

This file is accepted by `dejamo plan`:

```json
{
  "scope": ["**", "!docs", "!**/*.md"],
  "always": ["tsconfig.json"],
  "env": ["NODE_ENV"],
  "passEnv": ["npm_config_cache"],
  "toolchain": ["node"],
  "setup": {
    "run": "npm ci --no-audit --no-fund",
    "env": ["NPM_TOKEN"],
    "timeout": "15m"
  },
  "store": ["git:origin"],
  "tasks": {
    "typecheck": "tsc -p tsconfig.json --noEmit",
    "lint": {
      "run": "eslint .",
      "portable": true
    },
    "unit": {
      "run": "vitest run",
      "cwd": "packages/api",
      "scope": ["packages/api", "package.json", "package-lock.json", "tsconfig.json"],
      "split": {"files": ["packages/api/test/**/*.test.ts"], "buckets": 2},
      "timeout": "10m"
    },
    "e2e": {
      "run": "playwright test {files}",
      "split": {"files": ["e2e/**/*.spec.ts"], "by": "file"},
      "needs": ["typecheck"],
      "network": true,
      "cpus": 2,
      "env": ["BASE_URL"]
    },
    "sizes": {
      "run": "sh scripts/check-sizes.sh",
      "inputs": "scope"
    }
  },
  "trust": {
    "keys": [
      {"name": "build-box", "public": "pVRG/2O6VvuXXukadrGNEIR2WLCmVTexdkEMAAlbdJA=", "tier": "dev"}
    ],
    "github": {
      "repository": "maskjelly/dejamo",
      "workflows": ["maskjelly/dejamo/.github/workflows/dejamo.yml@refs/heads/main"],
      "maxAgeDays": 14
    },
    "accept": {"local": ["self", "dev", "ci"], "pr": ["ci"]}
  }
}
```

In a repository with one end-to-end spec and three unit test files, `dejamo plan` shows:

```
dejamo · stage local · 14 files
  ○ e2e[e2e/login.spec.ts]  would run: no result yet for this command, environment and dependencies
  ○ lint                    would run: no result yet for this command, environment and dependencies
  ○ sizes                   would run: no result yet for this command, environment and dependencies
  ○ typecheck               would run: no result yet for this command, environment and dependencies
  ○ unit[1/2]               would run: no result yet for this command, environment and dependencies
  ○ unit[2/2]               would run: no result yet for this command, environment and dependencies
6 tasks: 6 would run · 35ms wall
```

What each part does:

- `scope` hides documentation from every task, so editing a Markdown file never re-runs anything.
- `always` makes a change to `tsconfig.json` re-run every task, even one that does not read it.
- `NODE_ENV` is keyed; `npm_config_cache` only tells npm where its cache is.
- `toolchain` names `node`, so a new `node` binary re-runs every task except `lint`, which is portable and has no programs in its key. Here the list only makes that explicit: the setup command names `npm`, so `node` and `npm` are in every other task's key anyway.
- `setup` installs `node_modules` with npm inside dejamo's isolation. `NPM_TOKEN` reaches only the install.
- `store` shares results through the `refs/dejamo/records` ref of `origin`.
- `lint` results made on Linux are reused on macOS, and the other way around.
- `unit` runs in two groups that see only the API package and the root manifests.
- `e2e` runs once per spec file, after `typecheck` passed, with network access and two job slots.
- `sizes` is keyed on every file in scope, because the script looks at sizes, not content.
- `trust` accepts a build machine's key for local reuse and results from the main-branch workflow of `maskjelly/dejamo` that are at most 14 days old. Stores keep records for 15 days.
