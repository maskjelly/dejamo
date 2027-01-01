# How dejamo works

This page explains the mechanism: what dejamo does in a run, what it stores, and how it decides that a check does not need to run again.

The terms used here (task, instance, view, scope, key, manifest, record, stage, tier) are defined at the top of [configuration.md](configuration.md#terms). This page says "check" for one instance: one command that a run executes.

## The argument

A check is a command. What it reports depends on its inputs: the command line, the environment it gets, the programs it runs, the installed dependencies, and the files it reads.

dejamo puts everything that is known before the check runs into a **key**. While the check runs, it watches which files the check reads, and stores them with their content identities as the **manifest**. Later, for the same key, it compares the manifest with the files as they are now. If every file the check read is unchanged, and no file has appeared or disappeared where the check would notice, then the check would be given the same inputs as before. A check that depends only on its inputs would report the same result. So dejamo reuses the stored result instead of running the check.

Three things have to hold for this argument to be sound, and most of dejamo exists to make them hold:

1. **The check ran on the content the record describes.** dejamo freezes the repository before anything runs and computes identities from the frozen copy.
2. **Nothing the check read is missing from the manifest.** The check runs in a private copy that holds only what it may see, and dejamo counts a file as unread only when it can prove that.
3. **The record is what it claims to be.** Records are signed, and each stage accepts records only from signers its trust policy names. This part is described in [trust-model.md](trust-model.md).

Where the argument does not hold, for example for a check that depends on the network, is listed in [limits.md](limits.md).

## An example

A repository with five files and one check:

```json
{
  "tasks": {
    "test": "node tests/math.test.js"
  }
}
```

```
$ dejamo run -v
dejamo · stage local · 5 files frozen in 10ms · isolation view
  … test
  ✓ test  passed in 86ms · read 2 of 5 files · ran because no result yet for this command, environment and dependencies
tools: node 7296c3dda887
1 task: 1 passed · ran 86ms of work, reused 0s · 127ms wall
```

The test could see five files. It read two: `tests/math.test.js` and `src/math.js`, which the test imports. What follows, in the same repository:

| Edit | `dejamo plan` says |
|---|---|
| Change `src/greet.js`, which the test did not read | `reused, saved 86ms` |
| Change `docs/guide.md` | `reused, saved 86ms` |
| Change `src/math.js` | `would run: src/math.js changed` |
| Add `src/extra.js`, next to a file the test read | `would run: src/ entries changed` |
| Change the command line in `dejamo.json` | `would run: no result yet for this command, environment and dependencies` |

## A run, step by step

`dejamo run` does the following. `dejamo plan` does steps 1 to 4 and stops.

### 1. Read the configuration and settle the trust policy

dejamo reads `dejamo.json` from the work tree. The trust policy, which says whose results count, is a separate question: at the stages `pr`, `queue` and `main` it comes from the commit named with `--policy-rev`, and at the stage `local` from the default branch of `origin` when that branch has one. A change being checked does not decide who may vouch for it. See [trust-model.md](trust-model.md#where-the-policy-comes-from).

### 2. Describe the content

dejamo needs the identity of every file: its path, its git mode and an id of its content. The id is the git blob id of the bytes a check would read in the work tree.

For a work tree, dejamo asks git. A tracked file that git considers unmodified already has its id in the index, so dejamo does not read it. It reads and hashes only modified files, untracked files that are not ignored, and files that git converts on checkout. This takes a few git commands, none of which reads the unmodified tracked files, which is why a run with nothing to do finishes in about a quarter of a second in a repository of 5,665 files.

Files that git ignores are not part of the content. Neither is anything inside a [mount](configuration.md#mounts) directory such as `node_modules`: installed dependencies are accounted for by the lockfiles and the setup command, as described in step 6.

Git can write other bytes to the work tree than it stores, for example with CRLF line endings or another encoding selected in `.gitattributes`. For such a file dejamo computes the id from the bytes in the work tree, not from the stored blob, because the work tree's bytes are what a check reads.

### 3. Compute each check's key

The key is the SHA-256 of a canonical description of everything that identifies the check before it runs:

- the task name, the command line, the working directory, and for a split task the group of files;
- the scope patterns, the mount names, and the settings `existence`, `home`, `network` and `inputs`;
- the value of each environment variable listed in `env`;
- the path, mode and id of every file matched by `always`, which by default is the lockfiles and version files;
- the SHA-256 of each program the command names, and of the programs behind the setup command. Shells and the standard utilities are left out: they count as part of the platform;
- the platform, such as `linux/amd64`;
- the setup command and the path, mode and id of every setup file.

A check marked `portable` has `any` as its platform and no programs in its key.

Programs are found without running anything: dejamo takes the first word of each simple command, looks it up on `PATH`, follows symbolic links and script interpreter lines, and hashes the file. See [Programs](configuration.md#programs).

### 4. Look for a result

For each key, dejamo lists the records in its stores. A record's name carries the *shape* of its manifest, which is the list of files and directories the result depends on without their content. A check tends to read the same files run after run, so a key has many records but few shapes.

For each shape, dejamo works out what a manifest of that shape would say about the files as they are now. That manifest has one id, and the id is part of the record name, so dejamo knows the name of the record it is looking for without reading the others. It reads the records with that name and takes the first one that:

- is stored under the key and name its own content gives,
- is a passing result,
- has a manifest that matches the current files exactly,
- has a signature that verifies, from a signer whose tier the current stage accepts, made under an isolation level and with a dependency origin that the policy accepts for that tier.

If one is found, the check is reused. If not, dejamo says why the check would run. It compares the stored manifests with the current files and reports the difference of the closest one, such as `src/math.js changed (and 2 more)`.

Up to this point dejamo has copied nothing and run nothing.

### 5. Freeze

If at least one check has to run, dejamo copies the work tree into a new directory under the dejamo home directory. On a file system with copy-on-write clones (APFS on macOS, Btrfs and XFS on Linux) a copy shares its storage with the original and costs no disk space. Elsewhere it is a real copy.

dejamo then computes every id again, this time from the copy. If the copy differs from what git's index said in step 2, because a file changed in between, the copy is what counts and dejamo plans again from it.

From here on, checks see the frozen copy. Editing the work tree while checks run changes nothing for them, and a record made in this run describes exactly the bytes its check was given.

### 6. Prepare the dependencies

With a `setup` command, dejamo installs the dependencies itself. It runs the command in the same isolation as a check, with network access, in a copy that holds only the setup files: package manifests, lockfiles and the like. The result is kept as a dependency environment, identified by the setup command, the setup files, the programs behind the command, the platform and the isolation level.

At the stage `local` an environment is kept and reused until its lockfile changes. At the stages `pr`, `queue` and `main` nothing that an earlier job left on the machine is used: the environment is built by the setup command or unpacked from an archive that a trusted record names (see [Packed environments](#packed-environments)).

Without a `setup` command, checks use the dependency directories found in the work tree. Results made that way are marked `host`, and the default policy does not accept them from CI.

### 7. Build a view for each check

Each check gets its own directory, its *view*, with clones of exactly the files in its scope. Nothing else of the repository exists there. A check that opens a file outside its scope gets "no such file", so a result cannot depend on a file its manifest does not account for. The dependency directories are linked or mounted into the view.

Every file and directory in the view is given a marker access time in the past. dejamo then records the identity of each one (device and inode number) and the time at which the view was finished.

On APFS, where a whole directory tree can be cloned in one call, dejamo lays each scope out once per run and gives every check a clone of that.

### 8. Run the check

The command runs with `/bin/sh -c` in its view, with an environment that dejamo builds from nothing: a fixed set of variables plus the ones `dejamo.json` lists. Nothing else from the caller's environment reaches it. It has an empty home directory, a private temporary directory, no terminal and an empty standard input.

There are two isolation levels:

- **`view`** (macOS, and Linux without user namespaces): the check runs in its view as an ordinary process. It sees only its scope because nothing else is in the view, but nothing stops it from reaching outside on purpose.
- **`ns`** (Linux): the check runs in its own user, mount, process and network namespaces. Its file system root holds the view at the repository's own path, the system directories read-only, and the directories of `PATH` read-only. It has no network unless the task sets `network`, a system call filter, and no way to reach the dejamo process or the credentials that sign results.

Checks run side by side, as many as `-j` allows. They start in the order of how long each took the last time a result was stored for it, longest first, because a run cannot end before its longest check does. A check that has no stored result yet starts before those. The order affects only how long the run takes, never what a record says.

### 9. Read back what the check touched

After a check passes, dejamo looks at its view. A file whose access time is no longer the marker was read. A directory whose access time moved was listed.

The check could write to its view, so what dejamo finds there may have been arranged by the check. dejamo therefore counts a file as *unread* only when all of this holds:

- the path still leads to the very file the view put there, with the same device and inode number;
- its access time is still the marker;
- its change time (ctime) is not later than the moment the view was finished;
- the path can be examined at all.

Everything else counts as read. A file that was removed, replaced, renamed over or made unreadable counts as read. So does a file whose access time was set back after a read: on Linux, setting any timestamp moves the change time, which no program can set to a chosen value. Under `ns` isolation the system call filter also blocks the calls that hand out a file's content without moving its access time.

Over-counting is safe: it can only make a check run again later. Under-counting is the failure this step is built to avoid.

### 10. Build the manifest

The manifest lists every file the check read, with its mode and id.

A result can also depend on which files *exist*. A new file next to one that was read can shadow a module, and a tool that walks up the directory tree can find a new configuration file. dejamo sees a file being read and a directory being listed. It does not see a check asking for a name that is not there. So the manifest also holds a hash of the list of entries of certain directories, chosen by [`existence`](configuration.md#existence). By default these are every directory that contains a file the check read, every directory above those up to the root, the working directory and the directories above it, and the directories the check listed together with the directories above them. When a file is added, removed or renamed in one of them, the result stops applying.

With `inputs: "scope"`, or on a file system that does not record access times, the manifest lists every file in the check's scope instead. The same happens without `ns` isolation on a file system where those calls can copy a file without moving its access time (XFS, Btrfs, overlayfs): dejamo tests for this when a run starts. See [machines.md](machines.md#why-some-disks-hide-reads).

### 11. Sign and store

dejamo builds a record: the key, the manifest, the result, the isolation level and platform it ran under, where its dependencies came from, and when and where it was made. It signs the SHA-256 of that whole body. On a developer's machine the signature is made with the machine's own ed25519 key. In a GitHub Actions job at the stages `pr`, `queue` and `main`, dejamo requests an ID token whose audience is the record's digest, and the token is the signature.

The record goes into the local store and, at the end of the run, to the shared stores.

Only passing results are recorded. A failed check leaves nothing behind and runs again next time.

## What a record holds

This is the record of the example above, as stored:

```json
{
  "v": 1,
  "task": "test",
  "l1": "995eb018622bbd98b0ca29df3e7dc6c9cdd509d06761d8f244f86cbf00ae1b6a",
  "manifest": {
    "tracker": "atime",
    "files": [
      ["src/math.js", "100644", "6e31ef4b12edfe497ba05bf5e33e95f7dcec6564"],
      ["tests/math.test.js", "100644", "d9da1beb566b797200d9fe8d624cc6b426a735d9"]
    ],
    "dirs": [
      [".", "73e6b839be1903101f041e36428fd53c"],
      ["src", "441feac96659fbc0cf12b6be7cafd526"],
      ["tests", "e676649ddfa192143aa459ad870d5950"]
    ]
  },
  "result": {"exit": 0, "durationMs": 86},
  "executor": {"isolation": "view", "platform": "darwin/arm64", "version": "0.1.0-dev", "deps": "none"},
  "origin": {"stage": "local", "time": "2026-12-31T22:24:04Z", "commit": "f8b422ba966924f32e20269303e79b7b3d0387c4"},
  "sig": {
    "alg": "ed25519",
    "keyId": "21ae04ee8102827a",
    "sig": "4bK9vN0pUx7Zqjpcr43ndIyrKSK/MkbI9LtPpmOYwoA2CLsB/Vu3d4IvG4WLVb6GCgUOezuQvn5jn/+y4OswAA=="
  }
}
```

`l1` is the key. The manifest names two files and three directory entry lists. The `executor` part is inside the signed body, so a trust policy can rely on it: this result was made under `view` isolation and would not be accepted for the `ci` tier.

A record holds no file content and no output of the check.

## Stores

A record is stored under its key, with a name of fixed layout:

```
r <shape: 16 hex> <claim: 32 hex> <time: 10 hex> <signer: 8 hex>
```

The shape groups the records that can be found with the same question. The claim is the start of the hash of key and manifest together. The time lets a store drop old records without reading them. The signer part keeps two parties that vouch for the same claim from overwriting each other: a record made on a laptop never replaces one made by CI.

There are three kinds of store:

- **The local store**, a directory inside the repository's git directory (`.git/dejamo/store`). It is always used.
- **A git store** (`git:origin`), which keeps every record in the tree of one commit on the ref `refs/dejamo/records` of a remote. The commit has no parent, so no history builds up. dejamo fetches the ref once per run and publishes new records with a compare-and-swap push, retrying when another job pushed first. Any forge that hosts the repository can hold its records this way, under the repository's own access control.
- **A directory store** (`dir:PATH`), for a shared file system.

A store is not trusted. A record counts because of its signature, not because of where it was found. Someone who can write to a store can delete records or add junk, and the only effect is that checks run again.

Records older than the policy's `maxAgeDays` plus one day (31 days by default) are no longer listed, and stores remove them.

## Planning from a commit

In CI, the question "is there anything to run?" should not cost a checkout. `dejamo plan --tree REV` answers it from the commit alone. The tree of a commit already names every file's blob id, so dejamo reads the tree, not the files. It needs only `dejamo.json`, the `.gitattributes` files, and the content of the few files that git would convert on checkout. This works in a clone made without file contents.

The reusable workflow uses this twice: in its `plan` job, to decide which checks have to run and how to spread them over jobs, and in its `gate` job, to confirm afterwards that every check now has a trusted passing result. The gate does not take the word of the jobs that ran the checks. It looks the results up again. See [github-actions.md](github-actions.md).

## Sharding

`dejamo plan --shards N` divides the checks that have to run into up to `N` groups, and `dejamo run --shard I/N` runs one group. A check belongs to a shard by its position in the list of all checks, never by what happens to be missing, so jobs that start at different moments agree on who runs what. See [Sharding](cli.md#sharding).

## Packed environments

Installing dependencies is often the slowest part of a CI run. With `--env-cache DIR`, dejamo packs the environment that the setup command installed into one archive and signs a record that says: these setup inputs produced an archive with this SHA-256.

A later job uses an archive only when its SHA-256 is the one a record trusted at the current stage names. The archive itself can therefore travel through any storage, including storage that nobody trusts. See [Packed environments](cli.md#packed-environments).

## Design choices

**Why access times, and not tracing.** System call tracing (`ptrace`), a user-space file system (FUSE) or kernel probes (eBPF) can also show what a process reads. Each needs privileges that a CI job or a laptop may not have, each works on only one operating system, and tracing slows every file operation of the check. Access times are kept by the file system itself, need no privileges and work the same on Linux and macOS. They only say "read at least once", which is all a manifest needs. The price is the care described in step 9, and the known gap on APFS described in [limits.md](limits.md#files-copied-by-cloning-on-macos).

**Why a private copy for each check.** It gives three things at once. The check sees frozen content. Its reads can be told apart from every other check's reads, because nobody else touches its files. And a file outside its scope does not exist for it, which turns an undeclared dependency into a visible failure instead of a silent one.

**Why git blob ids.** git has already hashed every tracked file. Using its ids means that a run with nothing to do reads almost nothing, and that a commit's tree is enough to plan from.

**Why the files read, and not declared inputs.** Declared inputs are either too wide, so that everything re-runs, or too narrow, so that a result is reused when it should not be. And they go stale without anyone noticing. Observed inputs are exactly as wide as the check's behaviour, and they follow the code as it changes.
