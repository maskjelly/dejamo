# Changelog

All changes that users can see are listed here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

dejamo has not reached version 1.0. Until then the format of `dejamo.json`, the format of stored records and the command-line interface may change between minor versions.

## Unreleased

First public version of the source. No release has been published yet.

### Added

- `dejamo run`: runs every check that has no trusted, passing result for its current inputs, each in a private copy of a frozen snapshot of the repository, and records which files it read.
- `dejamo plan`: shows what would run and why, from the work tree or, with `--tree`, from a commit without checking it out.
- `dejamo explain`: shows what a stored result depends on, or why none applies.
- `dejamo init`, `dejamo key`, `dejamo doctor`, `dejamo env` and `dejamo version`.
- `dejamo.json`: tasks with `scope`, `split`, `needs`, `env`, `always`, `portable`, `network`, `cpus`, `timeout` and `inputs`; a `setup` command for dependencies; `mounts`, `toolchain`, `existence`, `home`, `store` and `trust`.
- Read tracking through access times, with a fallback to whole-scope results on file systems that do not record them.
- Keys that include the programs a command names, identified by SHA-256.
- Two isolation levels: `view` on Linux and macOS, and `ns` on Linux, with namespaces and a system call filter for amd64 and arm64. Namespaces without the filter are recorded as `ns-nofilter`.
- Signed records: with the machine's ed25519 key, or with a GitHub Actions ID token.
- A trust policy with tiers (`self`, `dev`, `ci`) and stages (`local`, `pr`, `queue`, `main`). The stages `pr`, `queue` and `main` read it from the commit named with `--policy-rev`. The stage `local` reads it from the default branch of `origin` where that has one.
- Stores: the local store, `git:REMOTE` (a ref in the repository) and `dir:PATH`.
- Checks start in the order of how long each took last time, longest first.
- A run's directories are removed in the background, by a process that stops while another run is active.
- `split.by: "dir"`: one instance per directory, or directories hashed into `buckets` groups, with `{files}` naming the directories. Suited to tools that take packages, such as `go test`.
- Built-in setup files for Python, Rust, Ruby and PHP lockfiles and manifests, and `UV_CACHE_DIR`, `UV_PYTHON_INSTALL_DIR` and `PIP_CACHE_DIR` in the built-in pass list.
- On XFS, Btrfs and overlayfs a file can be copied without its access time moving. Without the `ns` sandbox, whose filter refuses such copies, dejamo detects these disks and keys every check on its whole scope, and `dejamo doctor` says what to change. In containers, `dejamo doctor` names the options the sandbox needs.
- Sharding with `plan --shards` and `run --shard`, and `--expect-tools` to stop jobs whose programs differ from the plan.
- Packed dependency environments with `--env-cache`.
- A reusable GitHub Actions workflow, `.github/workflows/dejamo.yml`, with `plan`, `run` and `gate` jobs, and an example calling workflow.
- An installer, `install.sh`, and reproducible release builds with `scripts/release.sh`.

### Known limits

See [docs/limits.md](docs/limits.md). In particular: the reusable GitHub Actions workflow has not run on GitHub yet. The repository's own tests do run there, on x64 and arm64 Linux and on macOS.
