#!/usr/bin/env bash
# Offline coverage for check-containerd-pin.sh, against a throwaway origin. The
# versions are made up so none collides with a real pin.
set -euo pipefail
cd "$(dirname "$0")/.."

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
g() { git -C "$work/repo" -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false "$@"; }

git init -q "$work/repo"
mkdir -p "$work/repo/build" "$work/repo/tools"
cp tools/check-containerd-pin.sh "$work/repo/tools/"
printf '1.98\n1.99\n' >"$work/repo/build/branches.txt"

# branch, containerd_version
release() {
  g checkout -q -B "$1"
  echo "containerd_version = $2" >"$work/repo/build/versions.mk"
  g add -Af  # a global ignore file may exclude build/
  g commit -q -m "$1"
}
release release-1.98 9.9.9
release release-1.99 9.10.2
g remote add origin "$work/repo"

fail=0
expect() {  # pin in this tree, wanted exit status
  echo "containerd_version = $1" >"$work/repo/build/versions.mk"
  local got=0
  "$work/repo/tools/check-containerd-pin.sh" >"$work/out" 2>&1 || got=$?
  if [[ $got == "$2" ]]; then
    echo "  ok    containerd '$1' exits $2"
  else
    echo "  FAIL  containerd '$1': exit $got, want $2" >&2
    sed 's/^/        /' "$work/out" >&2
    fail=1
  fi
}
expect 9.10.2 0
expect 9.10.3 0
expect 9.11.0 0
expect 9.10.1 1   # a patch behind
expect 9.9.9  1   # a line behind, and 9.10 sorts above 9.9
expect ''     1
exit "$fail"
