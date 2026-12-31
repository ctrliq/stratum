#!/usr/bin/env bash
# Fails when this tree pins an older containerd than the newest release branch:
# a node upgraded from that release to a build of this tree would move
# containerd backwards. The shared Renovate ceiling cannot catch this, because a
# release branch can take a patch before main does.
#
# It reads another branch, so it runs on a schedule rather than in `make lint`.
set -euo pipefail
cd "$(dirname "$0")/.."

pin() { awk '$1 == "containerd_version" && $2 == "=" { print $3 }'; }

newest=$(grep -v '^#' build/branches.txt | grep . | sort -V | tail -1)
git fetch -q origin "release-$newest"
theirs=$(git show FETCH_HEAD:build/versions.mk | pin)
ours=$(pin <build/versions.mk)
if [[ -z $ours || -z $theirs ]]; then
  echo "check-containerd-pin: no containerd_version here or on release-$newest" >&2
  exit 1
fi

if [[ $(printf '%s\n%s\n' "$theirs" "$ours" | sort -V | head -1) != "$theirs" ]]; then
  echo "check-containerd-pin: FAILED — containerd $ours is older than release-$newest's $theirs" >&2
  exit 1
fi
echo "check-containerd-pin: ok — containerd $ours is not older than release-$newest's $theirs"
