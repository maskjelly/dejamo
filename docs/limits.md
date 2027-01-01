# Limits

dejamo skips a check when it can show that nothing the check depends on has changed. This page lists where that reasoning does not reach, what dejamo does not support, and what has not been verified yet.

Each entry says what happens and what to do. The entries marked **wrong reuse** are the ones that matter most: there a result can be reused although the check would now report something else. The entries marked **extra runs** only cost time.

For how the mechanism works, see [how-it-works.md](how-it-works.md). For who can vouch for a result, see [trust-model.md](trust-model.md).

## What a check may depend on

dejamo knows about: the files a check reads inside the repository, the directories it lists, its command line, the environment variables `dejamo.json` lists, the programs its command names, the lockfiles, the setup command and the platform. A check that depends on anything else keeps its stored result when that other thing changes.

### Looking for a file that is not there

**Wrong reuse, in one case.** dejamo sees a file being read and a directory being listed. It does not see a check asking for a name that does not exist. By default it assumes that checks ask for missing names where tools usually do: next to and above the files they read, in and above the working directory, and above the directories they list. A new file in any of those places makes the check run again.

Not covered: a check that only asks whether a file exists in a directory it reads nothing from and does not list. For example `test -e plugins/extra.js`, when the check reads no file in `plugins/`. Creating `plugins/extra.js` later does not make that check run again.

What to do: set [`existence: "scope"`](configuration.md#existence). A result then depends on the entry list of every directory in the check's scope. This costs extra runs: any added, removed or renamed file in the scope re-runs the check.

### Depending on a file without reading it

**Wrong reuse.** A check that uses only a file's size, permissions or timestamps does not read it, so the file is not in the manifest. `wc -c` on macOS is an example: it takes the size from the file system.

What to do: set [`inputs: "scope"`](configuration.md#inputs) on that task. Its result then depends on every file it can see.

### Things outside the repository

**Wrong reuse.** dejamo does not track:

- the network: anything a check with `network: true` downloads or asks a service;
- the clock, the time zone database, random numbers;
- files outside the repository that a check opens by absolute path, or through a symbolic link that points out of the repository;
- system libraries, the kernel and the operating system release. A key names the platform only as operating system and CPU type, such as `linux/amd64`.

Under `ns` isolation the last two points are narrower: outside its copy of the repository a check can see only the system directories, the directories of `PATH` and its tool installations, all read-only.

What to do: keep checks deterministic. Pin what they download. If a check depends on a file outside the repository, move the file in. If a result depends on a system tool that dejamo leaves out, list it in [`toolchain`](configuration.md#toolchain).

### A check that does not always give the same answer

**Wrong reuse.** A flaky test that happened to pass is recorded as passed, and stays passed until one of its inputs changes or the record expires. dejamo cannot tell a flaky pass from a real one. `dejamo run --force` runs checks again whatever is stored.

### Programs that dejamo does not see

**Wrong reuse.** The programs a command names are part of the key. These are not:

- shells, shell builtins, the standard utilities (`cat`, `grep`, `sed`, `awk`, `find`, `tar` and others), and `git`, `curl` and `wget`. They count as part of the platform;
- a program started by another program, such as a compiler that a build tool starts;
- the interpreter of a script that the command names by a relative path;
- which version a version manager's shim starts. The shim file is the same for every version. The version files those shims read (`.nvmrc`, `.tool-versions` and others) are part of every key by default, which covers the usual case.

What to do: list the program in [`toolchain`](configuration.md#toolchain). `dejamo run -v` shows the programs in the keys.

### Installed dependencies

**Wrong reuse, with `--deps host` only.** Dependency directories such as `node_modules` are not read file by file. They are represented by the lockfiles, the setup command and the programs behind it. When dejamo installs them itself (`setup`), that representation holds. When checks use the directories found in the work tree (`--deps host`, or no `setup` command), dejamo cannot know that they match the lockfile. A hand-edited or stale `node_modules` is not noticed.

The default policy does not accept `host` results from CI. On your own machine, prefer a `setup` command.

**Under `view` isolation, checks share the dependency directories.** A tool that writes a cache inside `node_modules` writes it into the environment that later checks and later runs also use. Under `ns` isolation each check gets a private overlay where the kernel allows one, whose writes are thrown away, and a read-only directory otherwise.

### Access times put back on APFS

**Wrong reuse, macOS only, and only on purpose.** On Linux, a check that reads a file and then sets its access time back is still seen, because setting a timestamp moves the file's change time. On APFS, setting only the access time does not move the change time. A check that reads a file and then restores the access time, as `touch -a` with an explicit time does, hides that read.

No ordinary check does this by accident. It matters only for code that tries to deceive, and `view` isolation on macOS is not a boundary against such code anyway. See the [trust model](trust-model.md#what-the-sandbox-has-to-guarantee).

### Files copied by cloning on macOS

**Wrong reuse, macOS only.** On APFS a program can copy a file by cloning it (`clonefile`), which moves neither the source's access time nor anything else about it. `cp -c` always clones; `ditto` clones on some versions of macOS. A check that clones a file and then reads only the copy hides the read of the original. Ordinary tools (`cp` without `-c`, compilers, test runners) read files instead. This is why results made on macOS stay with that developer; see the [trust model](trust-model.md).

On Linux the same is possible with `copy_file_range` and `FICLONE` on XFS, Btrfs and overlayfs. There the sandbox's filter refuses those calls, and without the sandbox dejamo detects such a disk and keys every check on its whole scope. See [machines.md](machines.md#why-some-disks-hide-reads).

## What dejamo does not do

### Checks do not share files

Each check runs in its own copy of the repository, and the copy is removed afterwards. A check cannot see what another check wrote. [`needs`](configuration.md#needs) orders checks; it does not pass files along.

So a test that needs build output has to build in the same command, such as `npm run build && npm test`. dejamo stores results of checks, not build artifacts. It is not a build system and does not replace one.

For the same reason a check cannot change your work tree. A formatter run with `--write` formats the copy.

### Only files that git tracks, or would track

A check's copy holds the tracked files and the untracked files that git does not ignore. Ignored files are not there: a local `.env`, generated code, build output. A check that needs one fails with "no such file", in the open. Generate such files inside the check.

### Git submodules

The files of a submodule are not part of a check's copy. A check that needs them fails with "no such file".

### Files produced by git filter drivers

This concerns Git LFS, git-crypt and other filter drivers defined in the git configuration. In a work tree, dejamo identifies such a file by the bytes on disk, and reuse works. When it plans from a commit (`dejamo plan --tree`), it would have to run the filter program to know those bytes, and it never runs programs on content it is only asked about. The file gets an identity that matches nothing.

The reusable workflow plans from the commit in its `plan` and `gate` jobs. On a runner whose git configuration defines the filter, a check that reads such a file is planned as "would run" every time, and the gate cannot pass for it.

### Services, containers, terminals

- Under `ns` isolation a check cannot reach Unix sockets on the host's file system, such as `/var/run/docker.sock`, and without `network` it has only a loopback interface. With `network: true`, and in the setup command, it can reach whatever the runner's network can. The reusable workflow starts no service containers. Checks that need a database or a container runtime are not supported in CI yet.
- A check has no terminal and an empty standard input.

### CI systems other than GitHub Actions

The `ci` tier is built on GitHub Actions ID tokens, and the reusable workflow is a GitHub Actions workflow. On other CI systems dejamo runs, but nothing there can sign a result that the default policy accepts at the stages `pr`, `queue` and `main`. GitHub Enterprise Server has an `issuer` setting in the policy and has not been tested.

### Windows

Not supported.

## Platform limits

| Platform | Limit |
|---|---|
| macOS | `view` isolation only. A check is not prevented from reaching outside its copy, and the network is not restricted. Results made on macOS are not accepted for the `ci` tier by default. |
| Linux without unprivileged user namespaces | Same as macOS: `view` only. On Ubuntu 24.04, AppArmor blocks them by default; `dejamo doctor` prints the setting to change. |
| Linux on other architectures | There is no system call filter, and `ns` isolation refuses to run checks unless `DEJAMO_NO_SECCOMP=1` is set. Without the filter a check can hide what it reads. Results made that way are recorded as `ns-nofilter`, which the default policy does not accept for the `ci` tier. |
| A file system that does not record access times | Reads cannot be observed. Every result depends on all the files its check can see. This is correct, and coarse. dejamo prints a note. |
| XFS, Btrfs or overlayfs (Docker's default) under `view` isolation | A file can be copied there without its read being seen, so dejamo treats the disk like one that records no access times. Under `ns` they work precisely. See [machines.md](machines.md). |
| Containers with default options | `view` isolation and overlayfs: whole-scope keys. [machines.md](machines.md#containers) gives the two fixes. |
| A file system without copy-on-write clones | Every copy is a real copy. Runs that have something to do cost more time and disk space. Linux file systems other than Btrfs and XFS are in this group, ext4 included. |

## Where dejamo runs more than you might expect

None of these can cause a wrong reuse.

### A tool that reads everything makes its check depend on everything

dejamo is exactly as precise as the check. A type checker reads every file of its project, so any edit in the project re-runs it. A linter run over a package reads every file of the package. In the [measured example](benchmarks.md), an edit to a file that the core package exports re-runs 32 of 39 checks, because 32 checks really read that file.

What to do: split work so that each check reads less. [`split`](configuration.md#split) divides test files into groups. Turning off test coverage helps too: with coverage on, every group of tests reads every source file.

### A new file re-runs the checks around it

By default, adding, removing or renaming a file re-runs every check that read a file in the same directory or below it, or ran there. A new file at the repository root re-runs every check. A new file could be a configuration file or shadow a module, and dejamo does not know that it is not.

What to do: keep files that no check uses out of the [`scope`](configuration.md#scope). A file outside a check's scope does not count for it. The example configuration leaves out `**/*.md` and `docs/**`, so that a new README or changelog re-runs nothing. `existence: "listed"` turns the rule off, at the price of the wrong reuse described at the top of this page.

### Symbolic links always count as read

Following a symbolic link does not reliably move its access time, so dejamo counts every tracked symbolic link in a check's scope as read by that check. A change to the link itself, which is its target path, re-runs every check that can see it. Together with the rule above, a new file in a directory that holds a tracked symbolic link, or in a directory above it, also re-runs those checks.

What to do: give tasks a [`scope`](configuration.md#scope) that leaves out the links they do not need.

### Results do not travel between different machines

A key includes the platform and the SHA-256 of each program the command names, except shells and the standard utilities. A result made on a Linux runner is not reused on a Mac, and a result made with one build of Node.js is not reused with another, even of the same version.

In practice results are shared between runs on one machine, between CI jobs that use the same runner image and tool versions, and from CI to a developer's machine only where the platform and the program files are the same. In practice that usually means checks marked [`portable`](configuration.md#portable).

### Results from a laptop do not count in CI

By design. See the [trust model](trust-model.md#signers-and-tiers).

### Results expire

A CI record stops counting when its token is older than `maxAgeDays`, 30 by default. Other records stop counting one day later, when stores no longer list them. Every check therefore runs at least once in that period, even if nothing changed.

### Failed checks always run again

Only passing results are stored.

### A check whose reads vary a lot

For one key, dejamo tries the 64 most recently used manifest shapes and reads at most 4 matching records for each. A check that reads a different set of files on almost every run can exceed this, and then runs again although an older record would have applied.

### Pull requests from forks

A fork's pull request gets no ID token, so its results cannot be signed for others. The checks run, and the merge queue and the default branch run them again.

### Different tools in the jobs of one CI run

The `plan`, `run` and `gate` jobs must find the same programs. During a runner image rollout, or when a version file such as `.nvmrc` says only `22`, they can differ. dejamo then stops the job with a message that names the programs. Start the workflow again, and pin exact versions if it keeps happening.

### Everything has to run

When every check has to run, dejamo is slower than running the commands directly. It copies the repository, builds a copy for every check and reads back what each one touched. In the measured example this cost 4 to 5 seconds on 39 checks and 5,665 files. See [benchmarks.md](benchmarks.md).

## Not verified yet

- **The reusable workflow has not run on GitHub Actions.** Only this repository's own tests run there, on x64 and arm64 Linux and on macOS. The workflow passes actionlint, and the signing and verification path is tested end to end against a stand-in for GitHub's token service. [github-actions.md](github-actions.md#not-yet-confirmed-on-github) lists every assumption about GitHub that the first real runs have to confirm.
- **amd64 Linux** has run only in those tests. The benchmarks and the other manual testing were on arm64.
- **Scale.** The largest repository measured has 50,000 files. The largest real projects measured are TanStack Query (39 checks, 5,665 files) and the GitHub CLI (331 Go packages, 1,730 files). Stores with many thousands of records have not been measured.
- **Languages.** Measured with Node.js (TanStack Query), Go (the GitHub CLI) and Python (Rich); see [benchmarks.md](benchmarks.md). `dejamo init` writes a configuration for Node.js and Go only. Rust, Ruby, PHP and Java should work wherever their tools read files in the ordinary way, and have not been tried.
- **Network file systems** (NFS, SMB, and folders shared into a VM from its host) have not been tried.
- **No release has been published.** The installer and the release workflow have not been used for a real release yet.
