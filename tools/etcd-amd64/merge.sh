#!/usr/bin/env bash
# Temporary: makes the merge under test in a checkout of its first parent. Identity and date are
# fixed, so every job and every machine gets the same commit. Nothing is pushed.
#
# usage: merge.sh <checkout> <first parent> <second parent>
set -euo pipefail
[[ $# -eq 3 && $2 =~ ^[0-9a-f]{40}$ && $3 =~ ^[0-9a-f]{40}$ ]] ||
  { echo "usage: $0 <checkout> <first parent> <second parent>" >&2; exit 2; }
cd "$1"
[[ $(git rev-parse HEAD) == "$2" ]] || { echo "the checkout is not at $2" >&2; exit 1; }
git cat-file -e "$3^{commit}" 2>/dev/null || git fetch --quiet --no-tags origin "$3"
export GIT_AUTHOR_NAME=etcd-job GIT_AUTHOR_EMAIL=etcd-job@invalid GIT_AUTHOR_DATE=2026-01-01T00:00:00Z
export GIT_COMMITTER_NAME=etcd-job GIT_COMMITTER_EMAIL=etcd-job@invalid GIT_COMMITTER_DATE=2026-01-01T00:00:00Z
# stdout is read as name=value lines, and git reports auto-merges there. --no-log: a machine's
# merge.log setting would change the message, and so the commit.
git -c commit.gpgsign=false -c core.hooksPath=/dev/null merge --quiet --no-ff --no-log -m "merge under test" "$3" >&2
# an already contained second parent makes no merge commit, and fails here
[[ $(git rev-parse HEAD^1) == "$2" && $(git rev-parse HEAD^2) == "$3" ]] ||
  { echo "the merge does not have both parents" >&2; exit 1; }
echo "commit=$(git rev-parse HEAD)"
echo "tree=$(git rev-parse 'HEAD^{tree}')"
