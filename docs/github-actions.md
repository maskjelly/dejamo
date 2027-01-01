# Using dejamo with GitHub Actions

This guide is for a repository that wants to run its checks through dejamo on GitHub Actions. You call one reusable workflow from the dejamo repository, add a trust section to `dejamo.json`, and make one job a required check.

For the commands, see [cli.md](cli.md). For `dejamo.json`, see [configuration.md](configuration.md).

## What you get and what you need

What you get:

- Every check in `dejamo.json` runs in dejamo's sandbox on a GitHub-hosted Linux runner.
- Each passing result is signed with the job's GitHub Actions ID token and stored in your repository.
- A later run skips a check when a trusted result exists and the files the check read are unchanged. This works across pull requests, the merge queue and the default branch.
- One job, `gate`, passes only when every check has a trusted passing result. You make it a required check.

What you need:

- A repository on GitHub. GitHub Enterprise Server is not covered by this guide.
- GitHub-hosted runners. The jobs use `ubuntu-24.04` (x64) or `ubuntu-24.04-arm` (arm64). Self-hosted runners are refused.
- A `dejamo.json` at the root of the repository, with your tasks. Dependency installation belongs in its `setup` command, which dejamo runs inside its sandbox. Do not install dependencies in a workflow step.

## Setup

Do these steps in order.

### 1. Pick the dejamo reference

Choose a commit of `maskjelly/dejamo` whose `.github/workflows/dejamo.yml` names a real release. Look at the top of that file: `DEJAMO_VERSION` must not be `0.0.0`, and the two `DEJAMO_SHA256_LINUX_*` lines must not be all zeros. The commit a release tag points to always satisfies this.

Use the full 40-character commit SHA. A tag such as `v0.2.0` also works, but whoever controls the dejamo repository can move a tag to another commit. A commit SHA cannot be moved. The same reference goes into two places: the `uses:` line of your workflow and the trust section of `dejamo.json`.

### 2. Add the trust section to dejamo.json

The trust section says whose signatures dejamo accepts. A complete example, with your tasks and setup command in place of these:

```json
{
  "tasks": {
    "lint": "npm run lint",
    "test": "npm test"
  },
  "setup": "npm ci",
  "trust": {
    "github": {
      "repository": "OWNER/REPO",
      "workflows": [
        "maskjelly/dejamo/.github/workflows/dejamo.yml@0123456789abcdef0123456789abcdef01234567"
      ],
      "runners": ["github-hosted"],
      "maxAgeDays": 30
    }
  }
}
```

The fields of `trust.github`:

| Field | Required | Meaning |
|---|---|---|
| `repository` | yes | Your repository, as `owner/name`. It is compared with the token's `repository` claim, which names the repository whose workflow called dejamo, not the dejamo repository. |
| `workflows` | yes | The accepted values of the token's `job_workflow_ref` claim: the path of dejamo's workflow file, `@`, and the reference you picked in step 1. |
| `runners` | no | Accepted values of the `runner_environment` claim. Default: `["github-hosted"]`. Leave it at the default. |
| `maxAgeDays` | no | How old, in days, a signed result may be before it stops counting. Default: 30. |
| `issuer` | no | Token issuer. Leave it unset on github.com. |
| `tier` | no | Tier given to these results. Default: `"ci"`. |

The other parts of `trust` (`keys`, `accept`, `isolation`, `deps`) keep their defaults unless you have a reason to change them. With the defaults, the stages `pr`, `queue` and `main` accept only results of the `ci` tier, made under namespace isolation, with dependencies installed by `setup` or no dependencies. See [configuration.md](configuration.md#trust).

dejamo reads this section from the default branch (`--policy-rev origin/<default branch>`), never from the change under test. A pull request that edits it changes nothing until it is merged.

Where the workflow gets that commit:

- It takes the name of the default branch from the event payload (`github.event.repository.default_branch`), which GitHub sets and the change cannot. This is the same for `pull_request`, `merge_group` and `push`. If the payload has no default branch, the `inputs` job fails with `could not read the default branch from the event`.
- `plan`, `run` and `gate` fetch that branch as `origin/<default branch>` and pass it as `--policy-rev` to every `dejamo plan`, `dejamo run` and `dejamo env`.
- dejamo works out the stage from the event: `pull_request` is `pr`, `merge_group` is `queue`, a push to the default branch is `main`. At these three stages `--policy-rev` is required; without it dejamo exits with status 2.

A pull request or merge group that targets a branch other than the default branch is still judged by the trust section of the default branch.

The text of `job_workflow_ref` for a SHA or tag reference has not been confirmed on GitHub yet. It is probably `maskjelly/dejamo/.github/workflows/dejamo.yml@<SHA>` for a SHA and `...@refs/tags/<tag>` for a tag. Step 4 shows how to read the real value from the first run.

### 3. Add the calling workflow

Copy [examples/github-actions/ci.yml](../examples/github-actions/ci.yml) to `.github/workflows/ci.yml` in your repository. Edit the lines marked `EDIT`:

- Replace the forty zeros in `uses:` with the reference from step 1.
- If your default branch is not `main`, change the `push` branch.
- Set `max-shards`, and uncomment `go-version-file`, `node-version-file` or `run-runner` if you need them.

The calling workflow:

```yaml
name: ci

on:
  pull_request:
  merge_group:
    types: [checks_requested]
  push:
    branches: [main]

concurrency:
  group: ${{ github.workflow }}-${{ github.event_name == 'pull_request' && format('pr-{0}', github.event.pull_request.number) || github.run_id }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}

permissions: {}

jobs:
  dejamo:
    uses: maskjelly/dejamo/.github/workflows/dejamo.yml@0000000000000000000000000000000000000000
    permissions:
      contents: write
      id-token: write
      actions: read
    with:
      max-shards: 4
```

The job `permissions` are needed. A called workflow can only lower the permissions of its caller, never raise them. [What each job does](#what-each-job-does) says which job uses which permission.

The `merge_group` trigger is needed if you use a merge queue. Without it, the queue waits for the required check until its timeout and then removes the group.

### 4. Merge, then check the first run on the default branch

Open a pull request with `dejamo.json` and the calling workflow, and merge it. On this first pull request the `gate` job fails. That is expected: the default branch has no trust section yet, so no result is trusted. Do not make `gate` required before this step is done.

After the merge, the push to the default branch starts a run. Every task runs, and each passing result is signed and pushed to `refs/dejamo/records`. Then `gate` plans again and must find a trusted result for every task.

If `gate` fails on the default branch with a line like this in the log of its last step:

```
stored results are not trusted here: workflow "maskjelly/dejamo/.github/workflows/dejamo.yml@..." is not trusted
```

then the text in quotes is the real `job_workflow_ref` claim. Put exactly that text into `trust.github.workflows`, merge, and check again. The same applies to `repository "..." is not "..."` for the `repository` field.

### 5. Make gate a required check

In a branch ruleset or branch protection rule for the default branch:

- Require the status check of the `gate` job. Its name is `<calling job> / gate`, which is `dejamo / gate` with the example as written. Pick it from the list GitHub offers after a run, so the name is exact.
- Set the expected source of the check to GitHub Actions, so that a commit status posted by someone else with the same name does not count.
- Do not require `plan` or the `run` jobs. The `run` jobs are skipped when nothing needs to run, and GitHub counts a skipped job as passed.

Then read [What the gate does and does not protect](#what-the-gate-does-and-does-not-protect). A required check alone is not enough.

## Inputs and outputs

Inputs of `maskjelly/dejamo/.github/workflows/dejamo.yml`:

| Input | Type | Default | Allowed values | Meaning |
|---|---|---|---|---|
| `max-shards` | number | `4` | whole number, 1 to 64 | Most `run` jobs started in parallel. |
| `run-runner` | string | `ubuntu-24.04` | `ubuntu-24.04`, `ubuntu-24.04-arm` | Runner label of the `plan`, `run` and `gate` jobs. |
| `run-timeout-minutes` | number | `60` | whole number, 1 to 360 | Timeout of each `run` job. |
| `go-version-file` | string | empty | relative path, see below | File that `actions/setup-go` reads the Go version from, such as `go.mod`. Empty: Go is not set up. |
| `node-version-file` | string | empty | relative path, see below | File that `actions/setup-node` reads the Node.js version from, such as `.nvmrc`, `.node-version` or `package.json`. Empty: Node.js is not set up. |

A version file path must be relative to the repository root, at most 200 characters, made of `A-Z a-z 0-9 . _ / -`, must not start with `/` or `-`, and must not contain an empty, `..` or `.git` path segment. In the `plan`, `run` and `gate` jobs, the file must also be a regular file, not a symbolic link, whose real path is inside the checkout.

Outputs:

| Output | Meaning |
|---|---|
| `hits` | Number of tasks that had a trusted passing result when `plan` ran. |
| `misses` | Number of tasks that had none, and so had to run. |

The `plan` job has two more outputs, `matrix` and `tools`, which only the jobs inside the workflow use. They are not outputs of the workflow.

## What each job does

There are four jobs. The workflow sets `permissions: {}` at the top, and each job asks only for what it needs:

| Job | Runner | Permissions | Why |
|---|---|---|---|
| `inputs` | `ubuntu-24.04` | none | It only checks the inputs. |
| `plan` | the validated `run-runner` | `contents: read` | Fetch the commit's trees, the default branch and the records. |
| `run` | the validated `run-runner` | `contents: write`, `id-token: write`, `actions: read` | Push records, sign them with ID tokens, and download packed environments from earlier runs' artifacts. |
| `gate` | the validated `run-runner` | `contents: read` | Fetch again and re-plan. |

`plan`, `run` and `gate` set up the same tools in the same order: the same runner label, the same Go and Node.js versions, the same dejamo binary. A result's key contains the platform and the SHA-256 of every program a check starts, as found on `PATH`, and `dejamo plan` computes the same keys to look results up. A plan made on another image, another CPU type or without the toolchain would compute other keys, find nothing, and the gate would fail every time.

The jobs also check this. `plan` writes the programs its keys include, with a short form of each one's SHA-256, as the job output `tools`. `run` and `gate` pass it to dejamo as `--expect-tools`. A job whose programs differ, because it got another runner image or another tool version, stops at once with a message that names each program that differs (see [Troubleshooting](#troubleshooting)). Without this check it would store results under keys the gate never asks for.

### inputs

- Checks every input. A bad value fails the job with an `::error::` line that names the input.
- Hands the validated values to the other jobs as job outputs. No other job reads the raw inputs.

It runs on a fixed label, because the label of the other jobs is one of the inputs it checks.

### plan

- Clones the commit with trees only (`filter: blob:none`), plus `dejamo.json`, every `.gitattributes` file and the version files. Fetches the default branch and `refs/dejamo/records`.
- Checks the version files, sets up Go and Node.js, allows user namespaces and installs dejamo, exactly as `run` does.
- Runs `dejamo plan --tree "$GITHUB_SHA" --policy-rev origin/<default branch> --store git:origin --shards <max-shards> --github-output`. It works out each task's key and looks for a trusted passing result without checking out the other files. It writes `hits`, `misses`, a shard matrix and `tools` as job outputs.

The `.gitattributes` files are needed because a file's identity is the git blob id of the bytes a task reads in the work tree, and the attributes decide those bytes: line endings, `working-tree-encoding` and filters. dejamo reads them to know what a checkout of each file holds. Fetching them with the clone takes one request instead of one per file.

### run

One job per shard that has work. Skipped when nothing needs to run.

- Checks out the commit and fetches the default branch.
- Checks the version files (regular file, not a symbolic link, inside the checkout), then sets up Go and Node.js with pinned actions, package-manager caching off.
- Allows unprivileged user namespaces (`sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0`), which dejamo's `ns` isolation needs on Ubuntu 24.04. `plan` and `gate` run the same step, so the three jobs stay alike.
- Installs dejamo from a release of `maskjelly/dejamo`, checked against the SHA-256 written in the workflow file.
- Looks for a packed environment in the artifacts of earlier runs. See [Packed environments](#packed-environments).
- Runs `dejamo run --shard I/N --isolation ns --policy-rev origin/<default branch> --store git:origin --expect-tools <tools of plan>`. dejamo runs `setup` and the checks in its sandbox, signs each passing result with an ID token, and pushes it to `refs/dejamo/records`. It appends a summary to the job's summary page.
- Uploads a newly packed environment as an artifact.

`id-token: write` lets dejamo request the ID tokens that sign results. `contents: write` lets it push `refs/dejamo/records`. That permission also allows pushing branches, so the push credential stays outside the sandbox: actions/checkout keeps it under `$RUNNER_TEMP`, which the sandbox does not mount. `actions: read` lets the job list and download artifacts of other runs.

The rule this job follows: no code that a pull request author controls runs outside dejamo's sandbox in a job that can request ID tokens. Every step is a pinned action, a fixed shell snippet in the workflow file, or the checked dejamo binary. Inputs are data, validated before use, and reach shell only through environment variables.

### gate

Runs always, after the other jobs.

- Fails if `plan` did not succeed.
- Passes at once if `plan` found nothing to run.
- Otherwise prepares the same environment as `plan`, and runs `dejamo plan --tree "$GITHUB_SHA" --policy-rev origin/<default branch> --store git:origin --expect-tools <tools of plan> --exit-code`. It passes only if every task now has a trusted passing result. It does not trust the result of the `run` jobs, except for fork pull requests (see below).

## What the gate does and does not protect

The gate proves that every task named in `dejamo.json` has a passing result signed by dejamo's workflow. It does not stop a pull request from changing what the gate is.

- A required status check is matched by its name. GitHub does not check which workflow file produced it.
- On `pull_request` and `merge_group` events, GitHub takes the calling workflow from the change under test. A pull request that edits `.github/workflows/ci.yml` can replace the `dejamo` job with one of its own whose `gate` job always passes. The check `dejamo / gate` then appears and passes, and no dejamo result is involved.
- A pull request also decides which tasks exist, because `dejamo.json` comes from the change. Deleting a task removes it from the gate.

This is true of any CI on GitHub Actions, not only of dejamo. There are two defences, and you should use both:

1. A ruleset rule that requires a workflow to pass before merging, pointed at a calling workflow kept at a fixed reference that pull requests cannot change. GitHub then runs that workflow from the reference you chose, not from the pull request. Whether this rule is available depends on your GitHub plan and on whether the repository belongs to an organisation. Check the rulesets settings of your own account.
2. Code-owner review for `.github/**` and `dejamo.json`. Add both paths to `CODEOWNERS` and require a code-owner review on the default branch. A change to the workflow or the task list then needs approval from someone you trust.

The workflow closes one more way around the gate itself. dejamo prints file names and task output that come from the pull request, and a line of a job's log that begins with `::` is a workflow command. A file whose name contains a line break could otherwise have set a job output and made the gate pass with nothing run. So every step that runs dejamo first prints `::stop-commands::` with a random token made up in that step, and `::<token>::` after dejamo ends; in between, the runner takes no line as a command. dejamo also neutralises such lines itself, but the workflow does not rely on that alone.

## Fork pull requests

A pull request from a fork gets a read-only token and no ID token. Its `run` jobs still run the checks in the sandbox, but dejamo cannot sign results that anyone else would trust. It keeps them on the runner only and prints a note.

The gate then makes one exception: on a `pull_request` event from a fork, if `plan` succeeded, the `run` jobs succeeded and the only problem is missing records, the gate passes with a warning. The exception applies at the `pr` stage only. The merge queue and the default branch run the checks again and store the results.

Do not turn on "Send write tokens to workflows from pull requests" for forks. With it on, code from a fork would run next to a token that can sign results.

## Packed environments

Installing dependencies is often the slowest part of a run. dejamo can pack the environment that `setup` installed into one archive (`<id>.tar.zst`). A later job can use that archive instead of running `setup` again. This works on pull requests, in the merge queue and on the default branch alike.

How it stays safe:

- When dejamo packs an environment, it signs a record that says: these setup inputs produced an archive with this SHA-256.
- A later job uses an archive only if its SHA-256 equals one named by a record the current stage trusts. Otherwise it ignores the file and runs `setup`.
- Only dejamo reads the archive, after that check. Its extractor refuses any path outside its own directory.
- So the storage that carries the archive does not need to be trusted.

The archives travel as workflow artifacts. An artifact is a file that a workflow run uploads and keeps for a set time. Any later run can list and download it through the REST API. Anyone who can read the repository's Actions runs can download it too. A packed environment holds your installed dependencies, so do not put anything secret into it during `setup`.

How the workflow uses it, in the `run` job:

1. `dejamo env --isolation ns --policy-rev origin/<default branch> --store git:origin --github-output` prints the environment id and the digests of up to three archives that trusted records name, newest first. `--store git:origin` lets it read those records from `refs/dejamo/records`. The id is 24 hex characters, from the setup command, the setup files, the toolchain, the platform and the isolation. It is empty when `dejamo.json` has no `setup` command. The workflow checks the id against `^[0-9a-f]{24}$` and each digest against `^[0-9a-f]{64}$`.
2. For each digest, a shell step looks for artifacts named `dejamo-env-<id>-<first 16 hex of the digest>`. It tries the newest two that have not expired and are at most 8 GiB. It downloads the zip and reads one member, `<id>.tar.zst`, to standard output with `unzip -p`. Nothing in the zip decides which path is written. If the SHA-256 of the result is the expected digest, it stops; otherwise it deletes the file and tries the next one.
3. `dejamo run --env-cache <directory>` uses the archive if a trusted record names its digest. Otherwise it runs `setup`, packs the result and signs a record for it.
4. If dejamo wrote an archive that differs from the one fetched, `actions/upload-artifact` uploads that one file as `dejamo-env-<id>-<first 16 hex of its digest>`, uncompressed, kept for 14 days. Several shards may race to upload the same name. The losers' uploads fail, and that is fine.

Each of these steps may fail without failing the job. The checks then run after a fresh `setup`. Packed environments never change which checks count as passed.

Things to know:

- Artifact storage counts against the Actions storage of the account that owns the repository. A large dependency tree can exceed a small quota. The upload then fails, and `setup` simply runs every time.
- Artifacts are kept for 14 days. When the last copy of an environment's archive has expired, the next job that needs it runs `setup` and packs again.
- Anyone who can run a workflow in the repository, a pull request included, can upload junk under the same name. That costs one wasted download, because the digest does not match. It cannot cost anything else.
- A fork pull request cannot request ID tokens, so dejamo does not pack there: nobody would trust the archive. It can still use an archive that a trusted record names.

dejamo needs the `zstd` program to pack and unpack. Without it, dejamo skips packing without an error. The GitHub-hosted Ubuntu images are assumed to have `zstd`, `unzip`, `gh` and `sha256sum` installed; this has not been checked.

## Toolchains

`go-version-file` and `node-version-file` are read from the change under test. A pull request can therefore pick another Go or Node.js version.

That is fine. dejamo puts the identity of the programs a check starts into the result's key. A result made with one Node.js or Go version is never reused for another. A pull request that switches versions runs its checks again under the new version, and the result it stores applies only to that version.

Within one run, `plan`, `run` and `gate` must resolve the version file to the same release. A version file such as `.nvmrc` with only `22` in it can resolve to a newer release if one comes out between the jobs. `--expect-tools` then stops the later job (see [Troubleshooting](#troubleshooting)). Exact versions in the version files avoid this.

The version file is handed to `actions/setup-go` or `actions/setup-node`, which may print its content in an error message. That is why the path rules above exist: a path such as `/proc/self/environ`, or a symbolic link to it committed in the pull request, would print the job's token-request credentials to the log.

## Where the results are stored

Results live in the ref `refs/dejamo/records` of your own repository. The `run` jobs push to it with compare-and-swap; `plan` and `gate` fetch it.

Anyone who can push to the repository can delete that ref or add junk to it. Rulesets do not cover refs outside branches and tags. This can only make checks run again: a result counts only if its signature verifies against the trust policy on the default branch, and only passing results are ever stored. It can never make a failed check pass.

Each record carries the ID token that signed it, and the ref is readable by anyone who can read the repository. The token's audience is `dejamo:v1:<digest of the record>`, so a service that checks the audience of the tokens it accepts rejects it.

## Troubleshooting

Most first-run problems, by what the log shows:

| What you see | What it means and what to do |
|---|---|
| The `uses:` line fails before any job starts | The reference does not exist in `maskjelly/dejamo`, or it is shorter than a full SHA. Copy the full 40-character SHA. |
| `Install dejamo` fails with `curl: (22) The requested URL returned error: 404` or `sha256sum: WARNING: 1 computed checksum did NOT match` | The pinned commit does not name a real release (its `DEJAMO_VERSION` is `0.0.0`). Pin the commit of a release tag. |
| `inputs` fails with `<input> must be ...` or `<input> may ...` | An input in the calling workflow has a value outside the table above. |
| `inputs` fails with `could not read the default branch from the event` | The event payload has no default branch, so there is no trust policy to read. The workflow is meant for the `pull_request`, `merge_group` and `push` events. |
| `plan` fails at `Check version files` with `must be a regular file in the repository, not a symbolic link` or `resolves to a path outside the repository` | The path does not exist in the commit, names a directory, or is a symbolic link. Point the input at the real file. |
| The `gate` fails on the first pull request | Expected before the trust section is on the default branch. See step 4. |
| The `gate` fails on the default branch with `stored results are not trusted here: workflow "..." is not trusted` | The `workflows` entry does not equal the token's `job_workflow_ref`. Copy the quoted text into `trust.github.workflows`. |
| The `gate` fails with `stored results are not trusted here: token repository "..." is not "..."` | The `repository` field does not match. It must be your repository, not `maskjelly/dejamo`. |
| `run` prints `this job cannot request ID tokens, so its results stay on this machine and later stages run the tasks again` | The calling job lacks `id-token: write`, or the run is a fork pull request (expected). |
| `run` stops with `dejamo: namespace isolation is not available on this machine` | The user namespace step did not take effect on this runner image. Look at the output of `Allow unprivileged user namespaces`. This is the runner image's setting, not your repository's. |
| `run` or `plan` stops with `dejamo: dejamo.json: the environment variable NAME is not declared at origin/main; ...` | The change names an environment variable that the `dejamo.json` on the default branch does not declare. Merge the declaration first. |
| The push of `refs/dejamo/records` is rejected | The calling job lacks `contents: write`, or a push ruleset on the repository rejects it. The checks still ran; the gate fails because nothing was stored. |
| The required check never reports and the merge queue times out | The calling workflow lacks the `merge_group` trigger, or the required check name differs from the job's real name. Pick the name from the list GitHub offers. |
| `Fetch packed environment` shows the notice `could not list artifacts named ...` | The job cannot read artifacts. The calling job lacks `actions: read`. Packs are skipped and `setup` runs; nothing else is affected. |
| `Fetch packed environment` shows the notice `artifact N does not hold the expected archive; trying the next one` | An artifact with the expected name holds other bytes: junk uploaded by someone, or a damaged upload. The next candidate is tried. Harmless. |
| `run` prints `the packed environment in the cache is not used, so setup runs: ...` | dejamo did not find a trusted record for the fetched archive's digest. `setup` runs and a new archive is packed. Harmless, but it costs the time of `setup`. |
| `Publish packed environment` fails | Another shard uploaded the same archive first, or the account's Actions storage is full. The step may fail; the job does not. If storage is full, `setup` runs every time. |
| `run` or `gate` stops with `dejamo: this job does not have the programs the run was planned with:`, followed by lines such as `  node: planned with 1f0c2a9e7b3d4c58, here 6a2e9d0b4f71c3e8` | This job found other programs on `PATH` than `plan` did: another runner image, or a version file such as `.nvmrc: 22` that resolved to a newer release between the jobs. A program that only one side has is shown as `here ..., not part of the plan` or `planned with ..., not found here`. The message ends with `start the workflow again, and pin exact versions if it keeps happening`. dejamo exits with status 2 before any check runs. Start the workflow again. If it repeats, pin exact versions in the version files. |
| `gate` fails although every `run` job passed, and its log says `no result yet for this command, environment and dependencies` | No record under the keys `gate` computed reached `refs/dejamo/records`. Most often the push in a `run` job failed; see the row on pushes above. Otherwise `gate` computed other keys than `run` for a reason `--expect-tools` does not cover. Re-run the workflow. |

## Not yet confirmed on GitHub

The following has been reasoned about, or tested only with a stand-in token service and local git repositories. None of it has run on GitHub. Tick each item off after the first real run.

- [ ] The text of `job_workflow_ref` when the caller writes `uses: maskjelly/dejamo/.github/workflows/dejamo.yml@<SHA>`, and when it writes `@<tag>`. Expected `...@<SHA>` and `...@refs/tags/<tag>`.
- [ ] The `repository` claim in a job of a called workflow is the calling repository.
- [ ] The `runner_environment` claim is `github-hosted` on `ubuntu-24.04` and `ubuntu-24.04-arm`.
- [ ] Pull requests from forks get no ID token at all (`ACTIONS_ID_TOKEN_REQUEST_*` unset).
- [ ] The required check name is `dejamo / gate` for the example as written.
- [ ] `kernel.apparmor_restrict_unprivileged_userns` is 1 on the current `ubuntu-24.04` and `ubuntu-24.04-arm` images, and setting it to 0 is enough for `ns` isolation on both.
- [ ] `zstd`, `unzip`, `gh` and `sha256sum` are installed on both `ubuntu-24.04` and `ubuntu-24.04-arm`.
- [ ] A push with the job's token to `refs/dejamo/records` is accepted, and triggers no workflow.
- [ ] Push rulesets also apply to `refs/dejamo/records`, and their limits do not reject a record push.
- [ ] `git fetch --no-filter` and the on-demand fetch of blobs in the trees-only clone work against GitHub.
- [ ] Rulesets cannot protect `refs/dejamo/records`, because they cover only branches and tags.
- [ ] On `merge_group` events, the calling workflow is taken from the merge group commit, so a queued pull request's edits to it apply.
- [ ] `actions/setup-go` and `actions/setup-node` print the content of an invalid version file in their error message (the reason for the path rules).
- [ ] A ruleset rule that requires a workflow to pass can run a calling workflow that itself calls `maskjelly/dejamo/.github/workflows/dejamo.yml`, and the resulting tokens carry the claims the trust policy expects.
- [ ] `actions/setup-go` and `actions/setup-node` resolve to the same binaries in `plan`, `run` and `gate` of one run, so the three jobs compute the same keys.
- [ ] `actions/checkout` ignores the empty lines of `sparse-checkout` that an unused version file leaves.
- [ ] With the job's token and `actions: read`, `GET /repos/{owner}/{repo}/actions/artifacts?name=...` lists artifacts of other runs, including runs of other pull requests and of the default branch, with `expired`, `size_in_bytes` and `created_at`.
- [ ] `actions: read` is enough to list and download artifacts; nothing more is needed.
- [ ] `gh api .../actions/artifacts/<id>/zip` follows the redirect to the storage service and writes the zip to standard output, without sending the token to the storage host.
- [ ] The zip that `actions/upload-artifact` makes for one file holds one member named after the file (`<id>.tar.zst`), so `unzip -p <zip> <id>.tar.zst` finds it.
- [ ] A pull request run, including one from a fork, can upload an artifact with `actions/upload-artifact`, and runs of other pull requests and of the default branch can download it.
- [ ] Artifact retention of 14 days is allowed by the repository's settings (a lower repository maximum would shorten it).
- [ ] `timeout-minutes` accepts the value passed through `fromJSON` of a job output.
- [ ] An empty shard matrix never reaches the `run` job (the `if:` guard).
- [ ] After `::stop-commands::<token>`, the runner takes no line as a workflow command, including the ones that set outputs, until it sees `::<token>::`, and then takes commands again.
- [ ] The event payload of `pull_request`, `merge_group` and `push` carries `repository.default_branch`.
- [ ] The `tools` output of `plan` reaches `run` and `gate` unchanged through job outputs.
- [ ] The sparse-checkout pattern `.gitattributes` (no leading slash, cone mode off) checks out the `.gitattributes` files of every directory in the trees-only clone.
- [ ] `dejamo env --store git:origin` can read `refs/dejamo/records` with the job's token in the `run` job.
- [ ] The log lines quoted under Troubleshooting appear as written on a real runner.
