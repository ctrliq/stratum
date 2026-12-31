#!/usr/bin/env bash
# upload-diag.sh: copy check-selinux.sh's diagnostics, when a run left any, to
# the private bucket that holds the Pulumi state, under selinux-diag/. That is
# outside .pulumi/, so no stack command lists or removes them. They are kept
# until someone deletes them. They are not a workflow artifact: the repository
# is public and redaction has known gaps. Teardown follows, so this always
# exits 0: a failed or hung copy is a warning.
#
#   $CLUSTER_NAME        the run and leg that wrote the reports
#   $GITHUB_RUN_ATTEMPT  keeps a re-run off the first attempt's reports
#   $PULUMI_BACKEND_URL  gs:// state URL; only its bucket is used
#   $UPLOAD_TIMEOUT      seconds before the copy is stopped (default 120)
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 0
# shellcheck source=tools/ostests/selinux-lib.sh
source tools/ostests/selinux-lib.sh || exit 0

# empty, it would name every cluster's reports at once
if [[ -z ${CLUSTER_NAME:-} ]]; then
  echo "::warning::SELinux diagnostics not uploaded: CLUSTER_NAME is empty"
  exit 0
fi
src=_output/selinux-diag/$CLUSTER_NAME
[[ -n $(find "$src" -type f 2>/dev/null) ]] || exit 0

url=${PULUMI_BACKEND_URL:-}
bucket=${url#gs://}
bucket=${bucket%%[/?]*}
if [[ $url != gs://* || -z $bucket ]]; then
  echo "::warning::SELinux diagnostics not uploaded: PULUMI_BACKEND_URL is not a gs:// URL"
  exit 0
fi
dest=gs://$bucket/selinux-diag/$CLUSTER_NAME/attempt-${GITHUB_RUN_ATTEMPT:-1}

rc=0
bounded "${UPLOAD_TIMEOUT:-120}" gcloud storage rsync --recursive "$src" "$dest" </dev/null || rc=$?
if ((rc == 0)); then
  echo "SELinux diagnostics uploaded to $dest/"
else
  echo "::warning::SELinux diagnostics upload to $dest/ failed or timed out (exit $rc): reports there may be missing or partial"
fi
exit 0
