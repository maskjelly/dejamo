#!/bin/sh
# Install dejamo.
#
#     curl -fsSL https://raw.githubusercontent.com/maskjelly/dejamo/main/install.sh | sh
#
# Environment:
#   DEJAMO_VERSION           Version to install, such as 0.1.0. Default: the
#                            latest release.
#   DEJAMO_INSTALL_DIR       Where to put the binary. Default: $HOME/.local/bin.
#   DEJAMO_INSTALL_BASE_URL  Download base, for testing. The binary and
#                            checksums.txt are read from
#                            $DEJAMO_INSTALL_BASE_URL/v<version>/. Default:
#                            https://github.com/maskjelly/dejamo/releases/download
#
# The script checks the SHA-256 of the binary against checksums.txt of the
# same release and stops if the sum is missing or wrong.
#
# The whole script is one function, called on the last line, so a download
# that stops part way cannot run part of it.

dejamo_install() {
	set -eu

	repo="maskjelly/dejamo"
	default_base="https://github.com/$repo/releases/download"

	say() { printf 'dejamo install: %s\n' "$*"; }
	die() {
		printf 'dejamo install: error: %s\n' "$*" >&2
		exit 1
	}

	command -v curl >/dev/null 2>&1 || die "curl is required"

	case "$(uname -s)" in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*) die "unsupported operating system: $(uname -s) (dejamo supports Linux and macOS)" ;;
	esac
	case "$(uname -m)" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "unsupported architecture: $(uname -m) (dejamo supports amd64 and arm64)" ;;
	esac

	if command -v sha256sum >/dev/null 2>&1; then
		sha256() { sha256sum "$1" | awk '{print $1}'; }
	elif command -v shasum >/dev/null 2>&1; then
		sha256() { shasum -a 256 "$1" | awk '{print $1}'; }
	else
		die "need sha256sum or shasum to verify the download"
	fi

	# Only https, unless the base URL is overridden for a test.
	if [ -n "${DEJAMO_INSTALL_BASE_URL:-}" ]; then
		base="${DEJAMO_INSTALL_BASE_URL%/}"
		proto="=http,https"
	else
		base="$default_base"
		proto="=https"
	fi
	fetch() {
		curl -fsSL --proto "$proto" --proto-redir "$proto" --retry 3 "$@"
	}

	version="${DEJAMO_VERSION:-}"
	version="${version#v}"
	if [ -z "$version" ]; then
		# The /releases/latest page redirects to /releases/tag/v<version>.
		# Read the version from that redirect, not from the rate-limited API.
		url="$(curl -fsSIL --proto '=https' --proto-redir '=https' -o /dev/null \
			-w '%{url_effective}' "https://github.com/$repo/releases/latest")" ||
			die "could not find the latest release"
		case "$url" in
		*/releases/tag/v*) version="${url##*/releases/tag/v}" ;;
		*) die "could not find the latest release (got $url)" ;;
		esac
	fi
	case "$version" in
	'' | *[!0-9A-Za-z.-]*) die "invalid version: $version" ;;
	esac
	# MAJOR.MINOR.PATCH with an optional -suffix.
	if ! printf '%s\n' "$version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'; then
		die "invalid version: $version"
	fi

	name="dejamo_${version}_${os}_${arch}"
	dir="${DEJAMO_INSTALL_DIR:-${HOME:?HOME is not set}/.local/bin}"

	tmp="$(mktemp -d 2>/dev/null || mktemp -d -t dejamo)"
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 1' HUP INT TERM

	say "downloading dejamo $version for $os/$arch"
	fetch -o "$tmp/$name" "$base/v$version/$name" || die "download failed: $base/v$version/$name"
	fetch -o "$tmp/checksums.txt" "$base/v$version/checksums.txt" ||
		die "download failed: $base/v$version/checksums.txt"

	want="$(awk -v n="$name" '$2 == n || $2 == "*" n { print $1 }' "$tmp/checksums.txt")"
	case "$want" in
	'') die "checksums.txt has no entry for $name" ;;
	*[!0-9a-f]*) die "checksums.txt has a bad entry for $name" ;;
	esac
	[ "${#want}" -eq 64 ] || die "checksums.txt has a bad entry for $name"
	got="$(sha256 "$tmp/$name")"
	[ "$got" = "$want" ] || die "SHA-256 mismatch for $name: expected $want, got $got"
	say "SHA-256 verified: $got"

	mkdir -p "$dir"
	chmod 0755 "$tmp/$name"
	# Copy next to the target, then rename, so a running dejamo is not
	# overwritten in place.
	cp "$tmp/$name" "$dir/.dejamo.tmp.$$"
	mv -f "$dir/.dejamo.tmp.$$" "$dir/dejamo"
	say "installed $dir/dejamo"

	case ":${PATH:-}:" in
	*":$dir:"*) say "$dir is on your PATH. Run: dejamo version" ;;
	*) say "$dir is not on your PATH. Add it, for example: export PATH=\"$dir:\$PATH\"" ;;
	esac
}

dejamo_install "$@"
