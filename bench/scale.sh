#!/bin/sh
# Time a first and a second `dejamo run` on generated repositories of growing
# size. Usage: bench/scale.sh path/to/dejamo [files...]   (default 1000 5000 20000)
# ISOLATION=view|ns|auto picks the isolation (default auto).
set -eu
[ $# -ge 1 ] || { echo "usage: $0 path/to/dejamo [files...]" >&2; exit 2; }
DEJAMO=$(cd "$(dirname "$1")" && pwd)/$(basename "$1"); shift
[ -x "$DEJAMO" ] || { echo "$DEJAMO is not executable" >&2; exit 2; }
[ $# -gt 0 ] || set -- 1000 5000 20000
W=$(mktemp -d "${TMPDIR:-/tmp}/dejamo-scale.XXXXXX")
trap 'rm -rf "$W"' EXIT INT TERM
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
TASKS=8

# wall prints the wallMs field of a JSON report as seconds.
wall() { sed -n 's/^  "wallMs": \([0-9]*\),*$/\1/p' | awk '{ printf "%.3f", $1 / 1000 }'; }

printf '%8s %10s %11s\n' files first_s second_s
for n in "$@"; do
  repo=$W/repo-$n
  export DEJAMO_HOME=$W/home-$n DEJAMO_KEY_FILE=$W/home-$n/key.json
  mkdir -p "$repo" && cd "$repo" && git init -q .
  # n files spread over 50 packages of 20 directories each.
  awk -v n="$n" 'BEGIN { for (i = 0; i < n; i++) printf "pkg%02d/f%02d\n", i % 50, int(i / 50) % 20 }' | sort -u | xargs mkdir -p
  awk -v n="$n" 'BEGIN { for (i = 0; i < n; i++) { f = sprintf("pkg%02d/f%02d/m%d.ts", i % 50, int(i / 50) % 20, i); printf "export const v%d = %d;\n", i, i > f; close(f) } }'
  awk -v t="$TASKS" 'BEGIN { printf "{\"tasks\": {"; for (j = 0; j < t; j++) printf "%s\"t%d\": \"cat pkg%02d/f00/m%d.ts\"", (j ? ", " : ""), j, j, j; print "}}" }' > dejamo.json
  git add -A && git -c user.name=bench -c user.email=bench@example.invalid commit -q -m init
  first=$("$DEJAMO" run --isolation "${ISOLATION:-auto}" --json 2>/dev/null | wall)
  second=$("$DEJAMO" run --isolation "${ISOLATION:-auto}" --json 2>/dev/null | wall)
  printf '%8d %10s %11s\n' "$n" "$first" "$second"
done
