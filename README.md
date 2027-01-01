# dejamo

**CI that runs each check once.**

dejamo runs your checks (lint, type checks, tests) and records which files each one read. After that, a check runs again only when one of those files changes. Results are signed, so a check that passed in the pull request is not repeated in the merge queue or on the default branch, and a developer's machine can reuse what CI already ran. Each stage reuses the results it trusts and runs only what is new.

You list the commands you already have. You do not declare their inputs: dejamo observes them. It is one static binary and one reusable GitHub Actions workflow.

> **Status: pre-release (0.1.0-dev).** No release has been published yet, and the reusable GitHub Actions workflow has not run on GitHub yet. The engine is tested on macOS and on Linux, x64 and arm64. See [What is tested](#what-is-tested).

## What it looks like

A run in a checkout of [TanStack/query](https://github.com/TanStack/query) (5,665 files, 39 checks) where nothing has changed since the last run:

```
$ dejamo run
dejamo · stage local · 5,665 files · isolation view
  ✓ lint-eslint-plugin-query       reused, saved 3.8s
  ✓ lint-lit-query                 reused, saved 3.5s
  ...
39 tasks: 39 reused · ran 0s of work, reused 2m31s · 196ms wall
```

After an edit to one test file, `dejamo plan` says what would run and why, and `dejamo run` runs exactly that:

```
$ dejamo plan
dejamo · stage local · 5,665 files
  ○ lint-react-query               would run: packages/react-query/src/__tests__/useQuery.test.tsx changed
  ○ test-react-query[1/3]          would run: packages/react-query/src/__tests__/useQuery.test.tsx changed
  ○ types-react-query              would run: packages/react-query/src/__tests__/useQuery.test.tsx changed
  ○ typetest-react-query[1/1]      would run: packages/react-query/src/__tests__/useQuery.test.tsx changed
  ...

$ dejamo run
dejamo · stage local · 5,665 files frozen in 760ms · isolation view
  ✓ types-react-query              passed in 341ms · read 149 of 3,761 files
  ✓ test-react-query[1/3]          passed in 1.9s · read 111 of 3,761 files
  ✓ lint-react-query               passed in 2.4s · read 154 of 3,761 files
  ✓ typetest-react-query[1/1]      passed in 2.9s · read 150 of 3,761 files
  ...
39 tasks: 35 reused, 4 passed · ran 7.6s of work, reused 2m11s · 4.9s wall
```

`read 111 of 3,761 files` is the point: that group of tests could see 3,761 files and read 111 of them. Its result now depends on those 111 files and on nothing else in the repository.

`dejamo explain` shows what a stored result rests on:

```
$ dejamo explain 'test-react-query[2/3]'
test-react-query[2/3]
  key        e421061973a740833bbe0f94b38cb291f1896ef048cb3ccb6d6ca884dd425f6b
  reused     result cceb44f419edee47
  made       2026-12-31T22:02:47Z at stage local, commit 72256f83c8
  vouched by this machine (tier self), isolation view, dependencies setup
  depends on 115 of 3,761 files and the entry lists of 35 directories
  files in   packages/ 113, package.json 1, tsconfig.json 1 (use --files to list them)
```

## Measured

One machine (Apple M4 Pro, 14 cores, macOS), one repository (TanStack/query at commit `72256f83c8`), 39 checks: type check, lint, tests and type tests for eight packages. Every check already had a result, then one file was edited before each run.

| What changed | Checks that ran | Wall time |
|---|---|---|
| Nothing | 0 of 39 | 0.3 s |
| A documentation file, or a changelog inside a package | 0 of 39 | 0.3 s |
| One test file | 4 of 39 | 4.6 s |
| One lint-rule file | 3 of 39 | 7.1 s |
| A core file that almost everything imports | 32 of 39 | 14.3 s |
| A new file next to a package's sources | 39 of 39 | 16.3 s |
| *For comparison: the same 39 commands without dejamo, 14 at a time* | *39* | *10.8 to 13.0 s* |

Read the last two rows together. When everything has to run, dejamo is slower than running the commands directly, here by 4 to 5 seconds: it copies the repository, gives every check its own copy and reads back what each one touched. dejamo is faster because of the checks it does not run, not because it runs them faster. That a new file re-ran all 39 checks is particular to this repository: see [docs/benchmarks.md](docs/benchmarks.md#one-edit-at-a-time).

The repository's own Nx cache, given the same edits on the same machine, skips the same kinds of edits: it re-ran 4 of 34 tasks for the test file and 27 of 34 for the core file. The two do not run the same commands, so that comparison says how the decisions compare and not which is faster. It is in [docs/benchmarks.md](docs/benchmarks.md#compared-with-the-repositorys-own-nx-cache).

The first run on a machine also installs the dependencies into dejamo's own environment. Here that run took 143 seconds, 125 of them in `pnpm install`.

Two more repositories, same machine, same method:

| What changed | GitHub CLI (Go, 331 packages in 14 groups) | Go's own cache | Rich (Python, 10 checks) | The same commands, no cache |
|---|---|---|---|---|
| Nothing, or a documentation file | 0 ran, 0.1 s | 4.2 to 4.8 s | 0 ran, 0.09 s | 3.6 s |
| One test file | 5 of 14, 17.4 s | 5.3 s | 2 of 10, 1.0 s | 3.7 s |
| A file almost everything imports | 14 of 14, 33.2 s | 5.1 s | 10 of 10, 2.9 s | 3.7 s |

**For Go on one machine, use Go's cache:** it knows each package's test result, and dejamo re-runs whole groups of packages. dejamo's part there is answering "nothing relevant changed" at once and sharing results across machines and CI stages. For Rich, dejamo was faster in every case, because its split test groups run in parallel. Details: [docs/benchmarks.md](docs/benchmarks.md#go-the-github-cli).

A second measurement follows one change through its whole life: a developer's machine, the pull request, the merge queue twice (the second time after the default branch moved), and the default branch after the merge. In that scripted scenario with six checks, dejamo executed 8 checks where running every check at every stage executes 30.

How these numbers were taken, the raw results and how to repeat them: [docs/benchmarks.md](docs/benchmarks.md).

## How it works

1. **Freeze.** When something has to run, dejamo copies the work tree into a private directory, with copy-on-write clones where the file system has them, and computes every file's identity from the copy. Edits made while checks run cannot reach them.
2. **One private copy per check.** Each check runs in a directory that holds only the files it may see. A file that is not there cannot be read by accident.
3. **Watch what is read.** Every file in that copy starts with a marker access time. After the check, the files whose marker moved are the files it read. dejamo also notes which directories the check listed.
4. **Record and sign.** A passing result is stored with its key (the command, its environment, the programs it runs, the lockfiles, the platform) and its manifest (the files read, with their content identities). The record is signed: by the machine's own key on a laptop, by a GitHub Actions ID token in CI.
5. **Reuse.** A later run computes the same key, finds the record, checks the signature against the trust policy, and compares the manifest with the current files. If every file the check read is unchanged, the check is not run.

Only passing results are stored. A failing check runs again every time.

The full description is in [docs/how-it-works.md](docs/how-it-works.md).

## Quick start

There is no release yet, so build from source. You need Go 1.26 and git.

```sh
git clone https://github.com/maskjelly/dejamo
cd dejamo
make build                      # writes bin/dejamo
export PATH="$PWD/bin:$PATH"
```

Then, in your own repository:

```sh
dejamo init      # writes a starting dejamo.json from package.json or go.mod
dejamo run       # runs every check once
dejamo run       # reuses every result
dejamo plan      # after an edit: what would run, and why
dejamo doctor    # what this machine supports
```

A `dejamo.json` is a list of commands:

```json
{
  "setup": "npm ci",
  "tasks": {
    "lint": "eslint .",
    "types": "tsc --noEmit",
    "test": {
      "run": "vitest run {files}",
      "split": { "files": ["src/**/*.test.ts"], "buckets": 8 }
    }
  }
}
```

`split` divides the test files into groups. Each group is its own check with its own result, so an edit re-runs only the groups that read the edited file. `setup` installs dependencies inside dejamo's isolation, once per lockfile.

Every field is described in [docs/configuration.md](docs/configuration.md), every command and flag in [docs/cli.md](docs/cli.md).

## In CI

dejamo ships a reusable GitHub Actions workflow. Your repository calls it:

```yaml
jobs:
  dejamo:
    uses: maskjelly/dejamo/.github/workflows/dejamo.yml@<full commit SHA of a release>
    permissions:
      contents: write   # push the signed results
      id-token: write   # sign them
      actions: read     # fetch packed dependency environments
    with:
      max-shards: 4
```

After checking its inputs, the workflow does three things:

- **plan** works out, from the commit alone and without checking out the files, which checks already have a trusted result.
- **run** runs the rest in a sandbox, spread over up to `max-shards` jobs, and signs and stores each passing result. When nothing has to run, no run job starts.
- **gate** passes only when every check has a trusted passing result. This is the one job you make a required check.

Results are stored in a git ref of your own repository (`refs/dejamo/records`). There is no service to run and no account to create.

Setup, the inputs, what the gate does and does not protect, and troubleshooting: [docs/github-actions.md](docs/github-actions.md).

## Whose results count

A stored result is a claim that a check passed. dejamo accepts the claim only from a signer the repository's trust policy names. In CI the policy is read from the default branch, never from the change being checked.

| Where a run happens | Results it reuses by default |
|---|---|
| A developer's machine (`local`) | Its own, those of keys the policy lists, and those from CI |
| Pull request, merge queue, default branch | Only those from CI: signed with the ID token of the trusted workflow, made in the Linux sandbox, on a GitHub-hosted runner |

So by default a result made on a laptop never lets a change through CI, and a pull request cannot vouch for itself. In the Linux sandbox a check has its own file system root, no network unless it asks for it, a system call filter, and no way to reach the credentials that sign results.

What this protects against, what it assumes and what it does not cover: [docs/trust-model.md](docs/trust-model.md).

## Limits

dejamo skips a check when it can show that nothing the check read has changed. The main cases where that reasoning does not hold, or costs more than you would expect:

- **A check must depend only on what dejamo can see.** That is the files it reads, its command, the environment variables you list, the programs it names and the lockfiles. A check that depends on the network, the clock or a random seed keeps its stored result until one of those inputs changes.
- **Checks do not share files.** Each check runs in its own copy, so a test cannot use the output of a separate build check. Build and test in one command.
- **Results travel between machines only where the platform and the programs are the same.** A result from a Linux runner is not reused on a Mac unless the check is marked `portable`.
- **A new file re-runs every check that read anything in its directory or below it**, because a new file can change what a tool finds. A new file at the repository root re-runs every check.
- **Some disks hide reads.** On XFS, Btrfs and Docker's overlayfs a file can be copied without being seen as read. Without the Linux sandbox dejamo then keys every check on its whole scope. [docs/machines.md](docs/machines.md) says how to set up VMs and containers.
- **macOS has no sandbox.** Reads are tracked there, but a check is not prevented from reaching outside its copy. With the default policy, results made on macOS never count in the pull request, the merge queue or on the default branch.
- **Git submodules, and files produced by git filter drivers such as Git LFS, are not supported yet.**

The complete list, with what happens in each case and what to do about it: [docs/limits.md](docs/limits.md).

## What is tested

| | |
|---|---|
| Unit tests | 372 tests in 12 packages, all passing on Ubuntu 24.04, on arm64 and on x64. The 344 that are not Linux-only also pass on macOS (arm64, APFS) |
| End-to-end tests | 28 tests that drive the built binary, including a change's whole life against a stand-in for GitHub's token service, and attempts to forge, replay and mislabel results |
| Sandbox | Tested on Linux with user namespaces, on arm64 and on x64. This repository's CI runs the sandbox tests on both and fails if they are skipped |
| GitHub Actions workflow | The reusable workflow is checked with actionlint. **It has not run on GitHub yet.** This repository's own CI, which tests dejamo and does not use it, does run there. [docs/github-actions.md](docs/github-actions.md#not-yet-confirmed-on-github) lists every assumption that the first real run has to confirm |
| Windows | Not supported |

## Requirements

- Linux or macOS, amd64 or arm64.
- git. Tested with 2.43 and 2.54.
- For results that count in CI: Linux with unprivileged user namespaces. `dejamo doctor` says whether a machine has them.
- A file system that records access times. On one that does not, dejamo still works, but every result depends on all the files its check can see. See [docs/machines.md](docs/machines.md) for VMs, containers and CI machines.
- Optional: `zstd`, to pack and unpack dependency environments in CI.

## Documentation

| | |
|---|---|
| [How it works](docs/how-it-works.md) | The mechanism, step by step |
| [Configuration](docs/configuration.md) | Every field of `dejamo.json` |
| [Command line](docs/cli.md) | Every command, flag, exit code and output format |
| [GitHub Actions](docs/github-actions.md) | Using the reusable workflow |
| [Trust model](docs/trust-model.md) | Whose results count, and why |
| [Machines, VMs and containers](docs/machines.md) | Which disks and container settings let dejamo see reads and sandbox checks |
| [Limits](docs/limits.md) | What dejamo does not see or does not do |
| [Benchmarks](docs/benchmarks.md) | The measurements and how to repeat them |
| [Releasing](docs/releasing.md) | How releases are built and verified |

## Contributing

Bug reports, fixes, tests and documentation corrections are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md). Report security problems privately, as described in [SECURITY.md](SECURITY.md). A flaw that lets a result be reused where it should not be is a security problem.

## Licence

MIT. See [LICENSE](LICENSE).
