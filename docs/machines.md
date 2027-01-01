# Machines, VMs and containers

dejamo runs on any macOS or Linux machine, but two things about the machine decide how well it works:

- **Whether it can see reads.** dejamo learns which files a check read from their access times. If the disk under the dejamo home directory does not record them, or lets a file be copied without recording them, every result depends on its check's whole scope. That is always correct, and much coarser: any change in the scope re-runs the check.
- **Whether it can sandbox.** Only `ns` isolation (Linux namespaces with a system call filter) makes results that count for the `ci` tier. Everywhere else checks run under `view` isolation.

`dejamo doctor` checks both on the machine it runs on and says what to change. Run it first on any new kind of machine.

## What was measured

Each row was run with a small repository whose checks read files in six different ways (`cat` into the log, `cat` into a pipe, `cp`, a Python copy, a copy inside the check's directory, and `head`), plus the `e2e` suite where marked. "Precise" means dejamo saw every read; "whole scope" means it fell back, with a warning.

| Machine | Isolation | Reads |
|---|---|---|
| Linux VM, ext4 (relatime, the default) | `ns` | precise |
| Linux VM, ext4, `view` | `view` | precise |
| Linux VM, tmpfs | `ns` and `view` | precise |
| Linux VM, XFS or Btrfs | `ns` | precise, and copies are clones |
| Linux VM, XFS or Btrfs, `view` | `view` | whole scope |
| Linux VM, a disk mounted `noatime` | any | whole scope |
| Docker, default options | `view` | whole scope (overlayfs) |
| Docker, default options, `DEJAMO_HOME` on a volume or tmpfs | `view` | precise |
| Docker with the three options below, as root or not | `ns` | precise |
| Docker `--privileged` | `ns` | precise |
| macOS, APFS | `view` | precise, and copies are clones |

The Linux VM was Ubuntu 24.04 on arm64 under colima, with 8 CPUs. The scale test there (see [bench/scale.sh](../bench/scale.sh)) took 0.40, 0.65 and 2.5 seconds for a full run of 1,000, 5,000 and 20,000 files on ext4, and 0.018, 0.050 and 0.196 seconds when every result was reused.

## Why some disks hide reads

A program can copy a file without reading it into its own memory: `copy_file_range` asks the kernel to copy, and `FICLONE` asks the file system to share the blocks. `cp`, `cat` writing into a file, and the copy functions of Go, Python and Rust all use these when they can.

- On ext4 and tmpfs the kernel copies by reading, so the access time moves and dejamo sees the read.
- On XFS and Btrfs the file system clones the blocks, and on overlayfs (the default storage of Docker and Podman) the kernel opens the file without updating its access time. The copy is not seen.

Under `ns` isolation this does not matter: the sandbox's system call filter refuses `copy_file_range` and the clone calls, so every program falls back to reading. Under `view` nothing refuses them. dejamo therefore tests the disk under its home directory when a run starts. If a copy there can hide a read and checks do not run under `ns`, every check is keyed on its whole scope, and the run says so:

```
warning: on this filesystem a file can be copied without being seen as read, and only the Linux sandbox's system call filter prevents that, so every task is keyed on its whole scope. `dejamo doctor` says what to change
```

macOS has a narrower form of this: cloning on APFS hides reads only for `cp -c`, some versions of `ditto`, and programs that call `clonefile` directly. dejamo does not detect it; see [limits.md](limits.md#files-copied-by-cloning-on-macos).

## Linux machines and VMs

- **Use a disk that records access times.** `relatime`, the Linux default, is enough: dejamo sets every file's access time into the past before a check starts, so the first read always moves it. `noatime` disks (common in tuned images and some cloud templates) turn tracking off. Point `DEJAMO_HOME` at another disk, or at tmpfs if the repository fits in memory.
- **Allow unprivileged user namespaces.** Ubuntu 23.10 and later block them with AppArmor; `dejamo doctor` prints the setting. Without them dejamo runs under `view`.
- **XFS or Btrfs under the dejamo home is the fastest choice with `ns`**: copies are clones, and the filter keeps reads visible. With `view` on those disks, use ext4 or tmpfs for `DEJAMO_HOME` instead.
- **Give it local disk.** Network file systems (NFS, SMB, 9p and virtiofs shares from a host) have not been tested, and their access-time behaviour varies. Keep `DEJAMO_HOME` and the repository on a disk inside the VM.

## Containers

In a container with Docker's default options the sandbox cannot start (its seccomp profile refuses the calls that create namespaces), and the container's own disk is overlayfs. So by default dejamo falls back twice: to `view`, and to whole-scope keys.

Either of these fixes the tracking:

- **Put `DEJAMO_HOME` on a volume or tmpfs.** Both are ordinary disks, not overlayfs.

  ```
  docker run --tmpfs /dejamo:exec -e DEJAMO_HOME=/dejamo ...
  docker run -v dejamo-home:/dejamo -e DEJAMO_HOME=/dejamo ...
  ```

- **Let the sandbox run.** With these options dejamo uses `ns`, as root or as another user:

  ```
  docker run --security-opt seccomp=unconfined \
             --security-opt apparmor=unconfined \
             --security-opt systempaths=unconfined ...
  ```

  `--privileged` also works, and gives the container much more than dejamo needs. The options loosen the container's confinement, and dejamo's own sandbox then confines each check; decide whether that trade suits the code you run.

`dejamo doctor` notices when it runs in a Docker or Podman container and prints the options.

A container that starts fresh each time also starts with an empty dejamo home. Keep the home on a volume, or use a [store](configuration.md#store), so that results outlive the container.

## CI machines

On GitHub-hosted Ubuntu runners the disk is ext4 with `relatime`, and user namespaces are allowed once the AppArmor setting is changed; the [reusable workflow](github-actions.md) does that. This repository's own CI runs its tests with `DEJAMO_REQUIRE_NS=1`, which fails if the sandbox is not available.

On self-hosted runners and other CI systems, run `dejamo doctor` once on the runner image. If the job runs in a container, the section above applies. Results from CI systems other than GitHub Actions cannot reach the `ci` tier; see [limits.md](limits.md#ci-systems-other-than-github-actions).

## macOS

APFS records access times and clones files, so `view` works precisely and copies are cheap. There is no sandbox: results made on a Mac are for that developer only. A Mac with many checks to start spends most of a cold run creating processes; see the Go results in [benchmarks.md](benchmarks.md).
