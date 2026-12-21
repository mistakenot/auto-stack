#!/usr/bin/env bash
# Build and run the in-repo secret scanner (auto-shared/secretscan). Used by
# `make secret-scan` in the pre-commit pipeline; arguments pass through:
#
#   scripts/secret-scan.sh staged     # the staged diff (the pre-commit gate)
#   scripts/secret-scan.sh tracked    # every tracked file
#   scripts/secret-scan.sh rules      # list the rules
#
# The scanner needs only Go, which the repo already requires, so there is no
# separate binary to install. When Go is missing this is an error with the
# install hint, never a skip: the hook fails closed.
#
# Linked worktrees: inside a hook git exports GIT_DIR (and, for
# `git commit -a` / `git commit <paths>`, GIT_INDEX_FILE naming a temporary
# index). The Go build must not see them (its VCS stamping would read the
# wrong repository), so they are stripped for the build only. The scanner
# itself keeps them: the index they name is exactly what is being committed.
set -euo pipefail

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if ! command -v go >/dev/null 2>&1; then
	echo "secret-scan: go not found — install Go $(sed -n 's/^go //p' "$repo/auto-shared/go.mod") (https://go.dev/dl/), then retry" >&2
	exit 2
fi

bin="$repo/bin/secretscan"
mkdir -p "$repo/bin"
if ! (cd "$repo/auto-shared" &&
	env -u GIT_DIR -u GIT_INDEX_FILE -u GIT_WORK_TREE -u GIT_PREFIX -u GIT_OBJECT_DIRECTORY \
		go build -buildvcs=false -o "$bin" ./secretscan/cmd/secretscan); then
	echo "secret-scan: failed to build the scanner (auto-shared/secretscan/cmd/secretscan); fix the build error above" >&2
	exit 2
fi

exec "$bin" "$@"
