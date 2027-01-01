#!/usr/bin/env bash
# Reproduce the dejamo demo repository: TanStack/query at a fixed commit, with dependencies installed.
# Usage: setup.sh <target-dir>
# Needs: git, Node 26, pnpm 11 or 12 on PATH, network access (GitHub and the npm registry).
# pnpm 11 reads "packageManager": "pnpm@12.18.0" from package.json and switches to pnpm 12.18.0 by itself.
set -euo pipefail

REPO_URL=https://github.com/TanStack/query.git
COMMIT=72256f83c862f55edf2bcd355e0f7417b1121bd8

if [ $# -ne 1 ]; then
  echo "usage: $0 <target-dir>" >&2
  exit 2
fi
TARGET=$1
if [ -e "$TARGET" ] && [ -n "$(ls -A "$TARGET" 2>/dev/null)" ]; then
  echo "error: $TARGET exists and is not empty" >&2
  exit 1
fi
mkdir -p "$TARGET"
cd "$TARGET"

git init -q
git remote add origin "$REPO_URL"
git fetch -q --depth 1 origin "$COMMIT"
git checkout -q FETCH_HEAD
test "$(git rev-parse HEAD)" = "$COMMIT"

pnpm install --frozen-lockfile

# The pnpm 11 -> 12.18.0 switch records "@pnpm/exe" under packageManagerDependencies in
# pnpm-lock.yaml. Undo it so the working tree matches the commit exactly.
git checkout -q -- pnpm-lock.yaml

if [ -n "$(git status --porcelain)" ]; then
  echo "warning: working tree is not clean after install:" >&2
  git status --porcelain >&2
fi
echo "ready: $PWD at $(git rev-parse HEAD)"
