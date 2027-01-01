# Trust model

dejamo skips a check when a stored record says the check already passed on the same inputs. Whoever can produce a record that dejamo accepts can therefore make a check count as passed without it running. This page describes who can do that, what stops everyone else, and what dejamo assumes.

For the fields of the trust section, see [configuration.md](configuration.md#trust). For the mechanism the records come from, see [how-it-works.md](how-it-works.md). For the cases dejamo does not cover, see [limits.md](limits.md).

## What dejamo promises

At the stages `pr`, `queue` and `main`, with the default policy, a check counts as passed only when all of this is true:

1. The check ran, with exit status 0, on exactly the inputs its key and manifest describe, and those match the content now being checked.
2. It ran inside the Linux sandbox, where it could not hide what it read and could not reach the credentials that sign results.
3. Its dependencies were installed by dejamo's own sandboxed setup, or it had none.
4. The record of that run was signed with a GitHub Actions ID token issued to a job of the workflow that the trust policy names, in the repository the policy names, on a GitHub-hosted runner.
5. The trust policy that says all this was read from the commit named with `--policy-rev`. The reusable workflow names the default branch there, not the change being checked.

At the stage `local`, on a developer's machine, the promise is weaker on purpose. A machine also accepts its own results, and results from keys the policy lists. That is a convenience for the person at that machine, not a gate.

## Signers and tiers

A record is only as good as whoever signed it. dejamo verifies every record's signature and maps the signer to a tier. A tier is never read from the record itself.

| Tier | Who signs | How |
|---|---|---|
| `self` | This machine | An ed25519 key that dejamo creates on first use. The key file must be a regular file owned by the current user and readable by nobody else, or dejamo refuses it. |
| `dev` | A key listed in `trust.keys` | The same kind of key, from another machine, listed by its public half. |
| `ci` | A GitHub Actions job that matches `trust.github` | An ID token that GitHub issues to the job. |

Each stage accepts a set of tiers:

| Stage | Accepts by default |
|---|---|
| `local` | `self`, `dev`, `ci` |
| `pr` | `ci` |
| `queue` | `ci` |
| `main` | `ci` |

Two more conditions apply to the `ci` tier by default: the record must say it was made under `ns` isolation, and its dependencies must have come from `setup` or there were none. Both facts are inside the signed part of the record.

So by default a result made on a laptop never counts in CI. A repository widens this only by changing its policy: by listing a key with the tier `ci`, or by changing `trust.accept`, `trust.isolation` or `trust.deps`. Doing so means trusting that machine as much as CI.

## Where the policy comes from

If the change under test could edit the trust policy, it could name its own author's key as trusted and bring passing records along. So the policy that counts is not taken from the change:

- At the stages `pr`, `queue` and `main`, dejamo refuses to work without `--policy-rev`, which names the commit to read the trust section from. The reusable workflow passes the default branch as fetched from the server. It takes the name of that branch from the event payload, which GitHub writes and the change cannot.
- At the stage `local`, dejamo reads the policy from the default branch of `origin` (`refs/remotes/origin/HEAD`) when that branch has a `dejamo.json`, and from the work tree otherwise. Where the default branch has a policy, a branch that someone checks out cannot declare its own results trusted. A repository that was not cloned, or whose default branch has no `dejamo.json` yet, has no such protection: there the work tree decides. When the default branch's file is there and cannot be used, only the machine's own results count until it is repaired. dejamo does not fall back to the work tree at the moment something is wrong.
- A policy with a mistake is refused as a whole. Guessing what was meant could trust more than intended.

With `--policy-rev`, which the stages `pr`, `queue` and `main` require, the same commit decides which environment variables checks may receive. A variable that the change names but the policy commit does not is an error. A pull request can therefore not ask for a secret of the job it runs in.

A change to the trust section takes effect when it reaches the default branch, through whatever review the repository requires for that branch.

## What a signature covers

The signature is made over the SHA-256 of the whole record body:

- the key, which stands for the command, the environment, the programs, the lockfiles, the setup and the platform;
- the manifest: every file read, with its content identity, and the directory entry lists;
- the result;
- the executor: isolation level, platform, dejamo version, and where the dependencies came from;
- the origin: stage, time, commit, run;
- for a packed environment, the digest of the archive.

Consequences:

- A record cannot be reused for other content. Its key and manifest are part of what was signed, and dejamo compares both with the current files before it uses the record.
- A record cannot be relabelled. Changing `view` to `ns`, or `host` to `setup`, breaks the signature.
- A record stored under another key or name than its own content gives is ignored.
- Only passing results are ever stored. There is no record of a failure that a signature could turn into a pass, and no "passed" flag that could be flipped.

## The GitHub Actions signer

In a job that can request ID tokens, dejamo asks GitHub for a token whose audience is `dejamo:v1:<digest of the record>`. The token is the signature. A token therefore signs exactly one record.

When it verifies such a record, dejamo checks:

| Check | Against |
|---|---|
| The token's signature (RS256) | The issuer's public keys, fetched over HTTPS. Redirects are not followed. |
| `iss` | The policy's `issuer`, by default GitHub's. |
| `aud` | The digest of this record. |
| `repository` | The policy's `repository`. |
| `job_workflow_ref` | One of the policy's `workflows`, compared as a whole string, reference included. |
| `runner_environment` | One of the policy's `runners`, by default only `github-hosted`. |
| `iat` | Not more than five minutes in the future, and not older than `maxAgeDays` (30 by default). |

The token's short expiry is deliberately not checked. The token is used as a signature made at a point in time, and `maxAgeDays` bounds how long that signature counts.

At the stages `pr`, `queue` and `main`, dejamo asks the issuer for its keys in every run. Nothing an earlier job left on the machine can vouch for a record. At the stage `local` the keys are cached in the dejamo home directory.

**Why `job_workflow_ref` is the anchor.** The claim names the workflow file a job is defined in and the reference that file was loaded from. A pull request can change the workflow that *calls* dejamo's reusable workflow, but it cannot change the reusable workflow at the reference the policy names. A job that the pull request defines itself gets another `job_workflow_ref` and its tokens are not accepted. Pin the reference to a full commit SHA, in both the `uses:` line and the policy.

**Why self-hosted runners are refused by default.** A self-hosted machine may keep state between jobs, and people who cannot change the workflow may be able to reach it. It has to be named on purpose in `runners`.

## What the sandbox has to guarantee

Tokens of the trusted workflow are also issued in pull request runs. That is intended: results made in a pull request are reused by the merge queue and the default branch. It means the code of a pull request runs in a job that can sign records. Everything then depends on that code not being able to do three things:

1. **Hide a read.** If a check could read a file without the read being seen, its record would not mention the file, and a later change to that file would be skipped.
2. **Reach the signer.** If a check could request ID tokens, or make dejamo sign something, it could mint records for checks that never ran.
3. **Reach other checks or the stores.** If a check could change another check's files or write to the record store with the job's credentials, it could arrange a pass elsewhere.

Under `ns` isolation (Linux), a check runs with:

- its own user namespace, without capabilities and with `no_new_privs`, so that set-user-ID programs such as `sudo` give it nothing;
- its own file system root. It holds the check's view at the repository's path, a private `/tmp`, an empty home directory, and read-only: the system directories, the directories of `PATH`, and the tool installations that variables such as `GOROOT` or `CARGO_HOME` name. The dependency directories are there as a private overlay where the kernel allows one, and read-only otherwise. The real repository, its `.git` directory, the dejamo home, the rest of the user's home directory, the runner's work and temporary directories and every other checkout are not there;
- its own process namespace. It cannot see or signal the dejamo process, and every process it starts ends with it;
- its own network namespace with only a loopback interface, unless the task sets `network`;
- no controlling terminal and no `/dev/tty`;
- a new session keyring;
- no user namespace left to create, so that it cannot build namespaces of its own and mount things there;
- the machine-wide parts of `/proc` masked;
- a system call filter. Calls that hand out file content without moving the access time fail in a way that makes programs fall back to plain reads. Calls whose arguments the filter cannot inspect (`clone3`, `openat2`, `io_uring`) report "not implemented", so that runtimes fall back to the older calls the filter does inspect. Calls made through a foreign ABI end the process.

The environment of a check is built from nothing (see [env and passEnv](configuration.md#env-and-passenv)). Variables whose names start with `ACTIONS_` or `DEJAMO_`, and the GitHub token variables, can never be listed in `dejamo.json`, so they never reach a check. These carry the credentials that request ID tokens and write to stores. dejamo itself sets only `DEJAMO` and `DEJAMO_TASK`.

**The filter is part of the level.** On an architecture dejamo has no filter for, or with `DEJAMO_NO_SECCOMP=1`, a check could read a file without moving its access time and so hide the read. A result made that way is recorded as `ns-nofilter`, not `ns`, and the default policy does not accept it for the `ci` tier.

What a check read is decided fail-closed: a file counts as unread only when dejamo can prove it, as described in [how-it-works.md](how-it-works.md#9-read-back-what-the-check-touched).

**`view` isolation is not a security boundary.** On macOS, and on Linux without user namespaces, a check is an ordinary process of the user who started dejamo. It sees only its scope in its working directory, which catches accidental dependencies. But it can open any path the user can, including the machine's signing key and the local store. Results made under `view` are meant for the machine that made them and for the `dev` tier, and the default policy never accepts them for `ci`. Do not run code you do not trust under `view` isolation and then rely on that machine's results.

## Dependencies

Installed dependencies are not copied into a check's private directory and are not listed in manifests. They are accounted for by the lockfiles in the key, by the setup command and by the programs behind it. That is only sound when the directories really came from those inputs.

- With `setup`, dejamo runs the install command itself, inside the same isolation as a check, in a copy that holds only the setup files. At the stages `pr`, `queue` and `main` it never uses an environment that an earlier job left on the machine. Results are marked `setup`.
- Without `setup`, checks use the dependency directories found in the work tree, which commands that dejamo did not watch produced. Results are marked `host`, and the default policy does not accept them for `ci`.

The setup command has network access and runs install scripts of the packages it installs. It runs inside the sandbox, so those scripts cannot reach the signer either. What they can do is put anything into the dependency directories. dejamo does not judge what a lockfile installs. It only makes sure that the same lockfile, command and programs are behind every result that shares a key.

**Packed environments.** An archive of an installed environment is used only when its SHA-256 equals the digest that a record trusted at the current stage names. The storage that carries the archive does not have to be trusted. An archive that nobody vouched for is ignored and setup runs. dejamo unpacks archives itself and refuses any entry that would land outside the target directory.

**`home: "host"`** gives checks and the setup command the real home directory, and with it whatever earlier runs left there. It cannot be combined with `ns` isolation, so with the default policy such results never count for `ci`.

## Stores

Stores are not trusted. A record counts because of its signature and the policy, not because of where it was found.

Someone who can write to a store can delete records or add any number of invalid ones. Rulesets on GitHub do not cover `refs/dejamo/records`, so anyone with push access to the repository can do this. The effect is that checks run again. It can never make a failed check pass.

Records in a shared store are readable by anyone who can read the repository. A record names files, a commit and, for CI records, the run that made it. A CI record also contains the ID token that signed it. That token's audience is `dejamo:v1:<digest>`, so a service that checks the audience of the tokens it accepts rejects it. If you run a service that accepts GitHub ID tokens from the same repository, make sure it checks the audience.

## What the reusable workflow adds

The workflow in `.github/workflows/dejamo.yml` follows one rule: **in a job that can request ID tokens, no code that a pull request controls runs outside the sandbox.** Every step of that job is an action pinned by commit SHA, a fixed shell snippet from the workflow file, or the dejamo binary, which is downloaded from a release and checked against a SHA-256 written in the workflow file. Inputs are validated in a job of their own and reach the shell only through environment variables.

On top of that:

- The `gate` job does not take the word of the jobs that ran the checks. It plans again from the commit and passes only when every check has a trusted passing record.
- The checkout's push credential is kept outside what the sandbox can see.
- dejamo prints file names and check output that the pull request controls. In a job log, a line that starts with `::` is a command to the runner. The workflow brackets every dejamo step with `::stop-commands::` and a random token, and dejamo neutralises such lines itself.
- A pull request from a fork gets no ID token. Its checks still run in the sandbox, but the results stay on that runner. The merge queue and the default branch run them again.

## What you have to trust

dejamo's promise rests on these, and it cannot check them for you:

- **GitHub**, as the issuer of ID tokens and the operator of hosted runners. A token that verifies is believed.
- **The pinned workflow and binary.** Whoever controls the reference in `trust.github.workflows` controls what signs. Pin a full commit SHA of a release you have looked at.
- **The default branch.** Whoever can push there can change the policy. Protect the branch, and require review for `dejamo.json` and `.github/`.
- **The Linux kernel on the runner.** The sandbox is namespaces and a system call filter, not a virtual machine. A kernel flaw that the allowed system calls can reach would let a check out of it.
- **The programs on the job's `PATH`.** dejamo starts `git` and `zstd` itself, outside the sandbox, and finds them through `PATH`. It warns at the shared stages when `PATH` contains a directory inside the repository, because a pull request controls what is in such a directory. The provided workflow adds none.
- **The machine's git configuration.** dejamo asks git which files exist and how they are converted on checkout.
- **Every key listed in `trust.keys`**, and the machine each one lives on. A `dev` record is as honest as that machine.

## What is not protected

- **The task list and the calling workflow come from the change.** A pull request can delete a check from `dejamo.json`, or replace the job that calls dejamo with one that always passes. This is true of every CI system that reads its configuration from the change. Use a ruleset that requires a workflow from a fixed reference, and code-owner review for `dejamo.json` and `.github/`. See [What the gate does and does not protect](github-actions.md#what-the-gate-does-and-does-not-protect).
- **What a check does with the network.** A check with `network: true`, and every setup command, can talk to anything the runner can reach. dejamo does not record or restrict what they fetch.
- **A machine that runs untrusted code under `view` isolation.** See above.
- **A single record cannot be revoked.** See the next section for what can be done instead.
- The cases in [limits.md](limits.md), where a check depends on something dejamo does not see.

## If you suspect a bad record

There is no revocation list. A record stops counting when the policy on the default branch no longer accepts its signer:

- **CI records.** Change `trust.github.workflows` to another reference of the workflow, for example the commit of a newer release. Tokens issued for the old reference carry the old `job_workflow_ref` and are refused from then on. Lowering `maxAgeDays` refuses everything older than the new limit.
- **A `dev` key.** Remove it from `trust.keys`.
- **A machine's own records.** Delete the local store (`.git/dejamo/store`). Delete the key file as well if the machine's results may also be in a shared store, or if the key may have been read by someone else. A new key is created, and records signed with the old one are unknown to it.

Deleting `refs/dejamo/records` makes every check run again, but it is not enough by itself against someone who kept a copy of a record and can push it back.

Report anything that lets a record be accepted where it should not be as a security problem. See [SECURITY.md](../SECURITY.md).
