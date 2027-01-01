# Releasing dejamo

This is the procedure for a maintainer. It covers how a release is built, how to cut one, and how anyone can verify a downloaded binary.

## How a release is built

A release has five files:

- `dejamo_<version>_linux_amd64`
- `dejamo_<version>_linux_arm64`
- `dejamo_<version>_darwin_amd64`
- `dejamo_<version>_darwin_arm64`
- `checksums.txt`, in `sha256sum` format

`scripts/release.sh <version>` builds them into `dist/`. The build is reproducible: the same source and the same Go version give the same bytes on any machine, from any directory and at any commit. The script makes this so:

- It builds with `CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=<version>"`. `-trimpath` removes local paths. `-buildvcs=false` keeps the commit out of the binary.
- It sets `GOFLAGS`, `GOEXPERIMENT`, `GOAMD64` and `GOARM64` to fixed values, so the caller's environment cannot change the output.
- It sets `GOTOOLCHAIN` to the Go version in `go.mod`: the `toolchain` line if there is one, else the `go` line. `actions/setup-go` reads `go.mod` in the same order. If the installed `go` is another version, the `go` command downloads the named one and checks it against the Go checksum database.

The reusable workflow `.github/workflows/dejamo.yml` downloads the Linux binaries of one release. It checks them against SHA-256 sums written as constants at the top of the file: `DEJAMO_RELEASE_REPO`, `DEJAMO_VERSION`, `DEJAMO_SHA256_LINUX_AMD64` and `DEJAMO_SHA256_LINUX_ARM64`. They are constants and not inputs, because a pull request controls the inputs.

So the workflow file at tag `vX` must hold the sums of the binaries of release `vX`. You write the sums into the file before you tag. When the tag is pushed, `.github/workflows/release.yml` rebuilds from the tagged commit and stops unless it gets the same sums.

## Cut a release

The example uses version `0.2.0`. Versions are `MAJOR.MINOR.PATCH` with an optional `-suffix`, such as `0.2.0-rc.1`. Tags have a leading `v`; the script takes the version without it.

1. Make sure `main` is green in CI and `CHANGELOG.md` has an entry for the version.

   For the first release, also update `README.md`: its status note and its Quick start section still say that no release exists and tell readers to build from source. Replace that with the installer command from the top of `install.sh`.

2. Check that the Go version in `go.mod` has no known vulnerabilities, because the release is built with exactly that version:

   ```sh
   go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
   ```

   If it reports standard library findings, raise the `toolchain` line (or the `go` line) in `go.mod` to the fixed Go release first.

3. On a branch from `main`, build and write the sums into the workflow:

   ```sh
   scripts/release.sh 0.2.0 --update-workflow
   git diff .github/workflows/dejamo.yml
   ```

   The diff must touch only the four constant lines.

4. Check that the file and the build agree:

   ```sh
   scripts/release.sh 0.2.0 --check
   ```

5. Commit, open a pull request and merge it to `main`.

   From this moment until you publish the release, the workflow on `main` names a release that does not exist yet. A repository that calls `maskjelly/dejamo/.github/workflows/dejamo.yml@main` directly fails to download dejamo in that window. Do steps 6 to 8 right after the merge.

6. Tag the merge commit and push the tag:

   ```sh
   git switch main
   git pull --ff-only
   scripts/release.sh 0.2.0 --check
   git tag -a v0.2.0 -m "dejamo 0.2.0"
   git push origin v0.2.0
   ```

   Run `--check` again on the merge commit. If it fails, the merged source differs from what you built in step 3. Do not tag; go back to step 3.

7. The `release` workflow runs on the tag. It:

   1. checks out the tag and installs the Go version from `go.mod` with no build cache,
   2. runs `scripts/release.sh 0.2.0 --check`,
   3. creates a build provenance attestation for the files in `dist/`,
   4. creates a draft release with those files. A version with a `-suffix` is marked as a pre-release.

   If the check fails, the job stops before anything is attested or uploaded. Delete the tag (`git push origin :refs/tags/v0.2.0` and `git tag -d v0.2.0`), find the cause, and start again from step 3.

8. Open the draft on GitHub and review it:

   - It has exactly the five files.
   - Its `checksums.txt` equals your `dist/checksums.txt` from step 6.
   - Download one binary and verify it as described below.
   - Edit the generated notes if needed.

   Then publish the draft. `install.sh` and the `releases/latest` link only see published releases.

Never move or reuse a tag after its release is published. If a published release is wrong, release a new version.

## Verify a downloaded binary

Anyone can do these checks. The example verifies the Linux amd64 binary of `0.2.0`.

Download the binary and the sums:

```sh
v=0.2.0
f=dejamo_${v}_linux_amd64
curl -fsSLO "https://github.com/maskjelly/dejamo/releases/download/v$v/$f"
curl -fsSLO "https://github.com/maskjelly/dejamo/releases/download/v$v/checksums.txt"
```

Check the SHA-256:

```sh
sha256sum -c --ignore-missing checksums.txt            # Linux
shasum -a 256 -c --ignore-missing checksums.txt        # macOS
```

Check the build provenance attestation with the GitHub CLI. This proves that the file was built by the `release` workflow of `maskjelly/dejamo`, from the tag `v0.2.0`, on a GitHub-hosted runner:

```sh
gh attestation verify "$f" \
  --repo maskjelly/dejamo \
  --signer-workflow maskjelly/dejamo/.github/workflows/release.yml \
  --source-ref "refs/tags/v$v" \
  --deny-self-hosted-runners
```

To check without trusting the release workflow, rebuild from the tag and compare. You need the Go version named in `go.mod`, or a `go` command that can download it:

```sh
git clone https://github.com/maskjelly/dejamo
cd dejamo
git checkout "v$v"
scripts/release.sh "$v" --check
cat dist/checksums.txt
```

`--check` passes when the Linux sums equal the constants in `.github/workflows/dejamo.yml` at the tag. Compare `dist/checksums.txt` with the published `checksums.txt` for all four binaries.

## The installer

`install.sh` downloads one binary and `checksums.txt` of a release and stops unless the SHA-256 matches. It does not check the attestation. Settings:

- `DEJAMO_VERSION`: version to install. Default: the latest published release, read from the redirect of `https://github.com/maskjelly/dejamo/releases/latest`.
- `DEJAMO_INSTALL_DIR`: where to put `dejamo`. Default: `$HOME/.local/bin`.
- `DEJAMO_INSTALL_BASE_URL`: download base, for tests. Files are read from `$DEJAMO_INSTALL_BASE_URL/v<version>/`. Only with this override does the installer accept `http`.
