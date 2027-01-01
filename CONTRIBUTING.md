# Contributing to dejamo

Thank you for your interest in dejamo. This file explains how to propose a change and what we look for in one.

dejamo is pre-release software (version 0.1.0-dev). Interfaces, the format of `dejamo.json` and the format of stored results may still change.

## What is welcome

- Bug reports with a way to reproduce them. Use the bug report form on the issue tracker.
- Fixes for bugs, with a test that fails before the fix.
- Tests for behaviour that is not yet covered.
- Corrections and clarifications to the documentation.
- Feature proposals. Please open an issue to discuss a new feature before you write a large change, so that we can agree on the behaviour first.

Security problems are not welcome as public issues or pull requests. Report them privately as described in [SECURITY.md](SECURITY.md).

## Build and test

You need Go 1.26 and git. dejamo builds on Linux and macOS.

```sh
make build   # writes bin/dejamo
make test    # go test ./...
make lint    # gofmt check, go vet for Linux and macOS, staticcheck
make e2e     # end-to-end test of the built binary
make dist    # release binaries in dist/
```

Run `make test` and `make lint` before you open a pull request. Run `make e2e` when your change affects how the binary behaves from the command line.

### Linux-only tests

Some tests run only on Linux. The sandbox tests need unprivileged user namespaces; when these are not available the tests are skipped, so a passing run on such a machine does not cover the sandbox. On Ubuntu 24.04, AppArmor blocks unprivileged user namespaces by default. To allow them until the next reboot:

```sh
sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
```

Run `dejamo doctor` to see whether the `ns` isolation level is available on your machine.

## Code layout

- `cmd/dejamo`: the command-line interface.
- `internal/config`: reads `dejamo.json` and expands its tasks into the instances a run executes.
- `internal/engine`: plans and runs tasks: freezes the repository, looks up trusted results for exactly the files a task reads, runs the rest in private views and records what they read.
- `internal/fsx`: filesystem primitives the views are built from: copy-on-write file clones and access-time bookkeeping.
- `internal/gitx`: wraps the few git plumbing commands dejamo needs and computes git blob ids without calling git.
- `internal/glob`: matches repository-relative paths against ordered pattern lists.
- `internal/record`: defines what dejamo remembers about a task: its key, its manifest of files read, and how it ended.
- `internal/report`: turns a run into text for a terminal, a Markdown summary for a CI job page, and JSON.
- `internal/sandbox`: runs a task's command inside its view, either as a plain view or, on Linux, in namespaces with a syscall filter.
- `internal/snapshot`: captures every file of the repository with its git mode and blob id, frozen at one instant.
- `internal/store`: keeps records, addressed by the task's first-level key.
- `internal/trust`: decides whose records count: verifies signatures and maps each signer to a tier that each stage accepts or rejects.
- `internal/view`: builds the private directory a task runs in and reads back which of its files the task touched.
- `test/e2e`: end-to-end tests of the built binary.

Each package's doc comment describes it in more detail.

## Pull requests

- Keep a pull request small and give it one purpose. Split unrelated changes into separate pull requests.
- Add or update tests for any change in behaviour.
- Format Go code with `gofmt`. `make lint` checks this.
- For a change users can see, add an entry under "Unreleased" in [CHANGELOG.md](CHANGELOG.md).
- Update the documentation when you change behaviour it describes.
- Explain in the description what changed, why, and how you tested it. The pull request template asks for this.

A maintainer reviews each pull request. We may ask for changes, or decline a change that does not fit the project.

## Licence of contributions

dejamo is licensed under the MIT licence. See [LICENSE](LICENSE). By submitting a contribution you agree that it is licensed under the same licence. There is no separate contributor agreement to sign.

## Conduct

Everyone taking part in the project is expected to follow the [code of conduct](CODE_OF_CONDUCT.md).
