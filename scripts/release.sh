#!/usr/bin/env bash
# Build the dejamo release binaries.
#
# Usage: scripts/release.sh <version> [--update-workflow] [--check]
#
#   <version>          MAJOR.MINOR.PATCH with an optional -suffix, without
#                      a leading "v". Example: 0.1.0 or 0.2.0-rc.1.
#   --update-workflow  Write the version and the two Linux SHA-256 sums into
#                      the constants at the top of the reusable workflow, and
#                      set DEJAMO_RELEASE_REPO. No other line is changed.
#   --check            Exit non-zero unless the constants in the workflow
#                      equal the version and the sums just built.
#
# Output: dist/dejamo_<version>_<os>_<arch> for linux and darwin on amd64 and
# arm64, and dist/checksums.txt in sha256sum format.
#
# The build must give the same bytes on any machine with the same Go version,
# from any directory and any commit. The workflow file at tag vX holds the
# sums of release vX, and the tag's release job rebuilds and compares.
#
# Environment:
#   DEJAMO_WORKFLOW  Path of the workflow file to update or check.
#                    Default: .github/workflows/dejamo.yml in the repository.
#
# Runs with bash 3.2 (macOS) and later.

set -euo pipefail

RELEASE_REPO="maskjelly/dejamo"
TARGETS="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64"

die() {
	echo "release.sh: $*" >&2
	exit 1
}

usage() {
	echo "usage: scripts/release.sh <version> [--update-workflow] [--check]" >&2
	exit 2
}

version=""
update=0
check=0
for arg in "$@"; do
	case "$arg" in
	--update-workflow) update=1 ;;
	--check) check=1 ;;
	-h | --help) usage ;;
	-*) echo "release.sh: unknown flag: $arg" >&2; usage ;;
	*)
		[ -z "$version" ] || die "more than one version given"
		version="$arg"
		;;
	esac
done
[ -n "$version" ] || usage

# MAJOR.MINOR.PATCH, no leading zeros, optional -suffix of dot-separated
# alphanumeric identifiers (as in semver pre-release).
semver='^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$'
if ! printf '%s\n' "$version" | grep -Eq "$semver"; then
	die "version must be MAJOR.MINOR.PATCH with an optional -suffix, without a leading v: $version"
fi

root="$(cd "$(dirname "$0")/.." && pwd)"
workflow="${DEJAMO_WORKFLOW:-$root/.github/workflows/dejamo.yml}"
dist="$root/dist"

if command -v sha256sum >/dev/null 2>&1; then
	sha256() { sha256sum "$1" | awk '{print $1}'; }
elif command -v shasum >/dev/null 2>&1; then
	sha256() { shasum -a 256 "$1" | awk '{print $1}'; }
else
	die "need sha256sum or shasum"
fi

command -v go >/dev/null 2>&1 || die "go not found"

# Settings that change the output bytes are fixed here, so that a value in
# the caller's environment cannot leak into a release build.
export CGO_ENABLED=0
export GOFLAGS=""
export GOEXPERIMENT=""
export GOAMD64=v1
export GOARM64=v8.0

# The Go version is part of the output, so it is pinned: the "toolchain"
# line of go.mod if there is one, else the "go" line. actions/setup-go reads
# go.mod the same way. If the installed go is another version, the go
# command downloads this one and checks it against the Go checksum database.
gover="$(awk '$1 == "toolchain" { t = $2 } $1 == "go" { g = "go" $2 } END { print (t != "" ? t : g) }' "$root/go.mod")"
if ! printf '%s\n' "$gover" | grep -Eq '^go[0-9]+\.[0-9]+\.[0-9]+$'; then
	die "go.mod must name an exact Go version (go X.Y.Z or toolchain goX.Y.Z), found: $gover"
fi
export GOTOOLCHAIN="$gover"

echo "Go: $(cd "$root" && go version)"
echo "Version: $version"

rm -rf "$dist"
mkdir -p "$dist"

cd "$root"
for target in $TARGETS; do
	goos="${target%/*}"
	goarch="${target#*/}"
	out="$dist/dejamo_${version}_${goos}_${goarch}"
	echo "Building $out"
	GOOS="$goos" GOARCH="$goarch" go build \
		-trimpath -buildvcs=false \
		-ldflags "-s -w -X main.version=$version" \
		-o "$out" ./cmd/dejamo
done

(
	cd "$dist"
	for f in dejamo_"${version}"_*; do
		printf '%s  %s\n' "$(sha256 "$f")" "$f"
	done
) >"$dist/checksums.txt"
echo "Wrote $dist/checksums.txt:"
cat "$dist/checksums.txt"

sum_amd64="$(sha256 "$dist/dejamo_${version}_linux_amd64")"
sum_arm64="$(sha256 "$dist/dejamo_${version}_linux_arm64")"

if [ "$update" = 1 ]; then
	[ -f "$workflow" ] || die "workflow not found: $workflow"
	tmp="$workflow.tmp.$$"
	# Replace only the four constant lines. Each must appear exactly once,
	# at two-space indent (the top-level env block). Keep the original
	# indentation and line endings of everything else.
	awk -v repo="$RELEASE_REPO" -v ver="$version" -v a="$sum_amd64" -v b="$sum_arm64" '
		/^  DEJAMO_RELEASE_REPO: /       { print "  DEJAMO_RELEASE_REPO: " repo; n1++; next }
		/^  DEJAMO_VERSION: /            { print "  DEJAMO_VERSION: " ver; n2++; next }
		/^  DEJAMO_SHA256_LINUX_AMD64: / { print "  DEJAMO_SHA256_LINUX_AMD64: \"" a "\""; n3++; next }
		/^  DEJAMO_SHA256_LINUX_ARM64: / { print "  DEJAMO_SHA256_LINUX_ARM64: \"" b "\""; n4++; next }
		{ print }
		END { if (n1 != 1 || n2 != 1 || n3 != 1 || n4 != 1) exit 3 }
	' "$workflow" >"$tmp" || {
		rm -f "$tmp"
		die "expected each of DEJAMO_RELEASE_REPO, DEJAMO_VERSION, DEJAMO_SHA256_LINUX_AMD64, DEJAMO_SHA256_LINUX_ARM64 exactly once in $workflow"
	}
	# Keep the file mode: write into the existing file instead of renaming.
	cat "$tmp" >"$workflow"
	rm -f "$tmp"
	echo "Updated $workflow"
fi

if [ "$check" = 1 ]; then
	[ -f "$workflow" ] || die "workflow not found: $workflow"
	# Print the value of a constant: strip the key, then optional quotes.
	value() {
		awk -v key="$1" '
			index($0, "  " key ": ") == 1 {
				v = substr($0, length(key) + 5)
				sub(/[ \t]*$/, "", v)
				if (v ~ /^".*"$/) v = substr(v, 2, length(v) - 2)
				print v; n++
			}
			END { if (n != 1) exit 3 }
		' "$workflow" || die "expected $1 exactly once in $workflow"
	}
	fail=0
	compare() {
		local got
		got="$(value "$1")"
		if [ "$got" = "$2" ]; then
			echo "ok   $1 = $2"
		else
			echo "FAIL $1: workflow has \"$got\", build gives \"$2\"" >&2
			fail=1
		fi
	}
	compare DEJAMO_RELEASE_REPO "$RELEASE_REPO"
	compare DEJAMO_VERSION "$version"
	compare DEJAMO_SHA256_LINUX_AMD64 "$sum_amd64"
	compare DEJAMO_SHA256_LINUX_ARM64 "$sum_arm64"
	[ "$fail" = 0 ] || die "the workflow constants do not match this build: $workflow"
	echo "The workflow constants match this build."
fi
