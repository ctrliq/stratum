#!/usr/bin/env bash
# GCP backend for tools/ostests/provision.sh — see backends/README.md.
#
# Wraps the Pulumi program in tools/ostests/gcp/Pulumi.yaml. Everything
# provider-specific lives here so provision.sh stays a plain install driver;
# the SSH half of the contract is ssh-lib.sh, shared with the other clouds.
#
# GCP rather than a cheaper VPS provider for one reason: release-publish.yml
# refuses to publish a final without a conformance-results tarball for each of amd64 and
# arm64, and that evidence must be native — emulated runs do not count (policy;
# the gate itself only checks asset names). GCP covers both (E2/N2 and
# T2A/C4A); an x86-only provider would need a second backend for the arm64 leg.
#
# Reads: $CLUSTER_NAME              stack name; names every resource, labels the instances
#        $ARCH                      amd64 | arm64 -> machine type + image
#        $WORKER1_ARCH              optional amd64 | arm64 for the second worker alone
#        $WORKER1_OS_IMAGE          optional image for that worker
#        $GCP_PROJECT $GCP_ZONE     project required; zone defaults us-central1-a
#        $SSH_KEY                   default ~/.ssh/id_ed25519
#        $SSH_USER                  default stratum
#        $PULUMI_BACKEND_URL        self-managed state — must be gs://, see README

BACKEND_NAME=gcp
PROG_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../gcp" && pwd)"
# shellcheck source=tools/ostests/backends/ssh-lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/ssh-lib.sh"

# amd64 and arm64 need different machine types AND different images, and Pulumi
# YAML has no conditionals, so the pair is resolved here and passed as config.
#
# T2A rather than the newer C4A deliberately: T2A is what an earlier
# live validation used (3-CP + worker, Rocky 9 aarch64, every node reporting
# architecture=arm64). C4A is faster and more widely available and is a one-line
# swap — after this is green, not before.
#
# Both take the architecture of the node they are for. $GCP_MACHINE_TYPE and
# $OS_IMAGE belong to $ARCH: on a mixed run they must not reach a worker of the
# other architecture, where an amd64 image fails to boot, late.
_machine_type() {  # arch
  if [[ $1 == "${ARCH:-amd64}" && -n ${GCP_MACHINE_TYPE:-} ]]; then echo "$GCP_MACHINE_TYPE"; return; fi
  [[ $1 == arm64 ]] && echo t2a-standard-4 || echo e2-standard-4
}

# $OS_IMAGE wins when set. It is part of provision.sh's contract and what the
# weekly OS matrix varies, so ignoring it leaves the matrix inert: adding an
# OS row changes nothing, silently.
#
# The caller must supply an image matching $ARCH, and $WORKER1_OS_IMAGE one
# matching $WORKER1_ARCH. The matrix indexes its per-OS entry by architecture
# for exactly that reason.
_image() {  # arch
  if [[ $1 == "${ARCH:-amd64}" && -n ${OS_IMAGE:-} ]]; then echo "$OS_IMAGE"; return; fi
  if [[ $1 == "${WORKER1_ARCH:-}" && -n ${WORKER1_OS_IMAGE:-} ]]; then echo "$WORKER1_OS_IMAGE"; return; fi
  [[ $1 == arm64 ]] \
    && echo "rocky-linux-cloud/rocky-linux-9-optimized-gcp-arm64" \
    || echo "rocky-linux-cloud/rocky-linux-9"
}

backend_up() {
  _require_up_inputs || return 1
  : "${GCP_PROJECT:?gcp backend: GCP_PROJECT is required}"
  local arch=${ARCH:-amd64} w1=${WORKER1_ARCH:-${ARCH:-amd64}} mt
  case $w1 in
    amd64|arm64) ;;
    *) echo "gcp backend: WORKER1_ARCH must be amd64 or arm64, not '$w1'" >&2; return 1 ;;
  esac
  # gs:// is the only scheme that works in CI — WIF mints GCP credentials and
  # nothing else.
  _require_state_backend gs:// "the job's only credentials are GCP WIF" || return 1

  # Preflight the zone/machine-type pair when gcloud is available. T2A exists in
  # only a handful of zones, and a zone without it fails at `pulumi up` on an
  # invalid machine type — AFTER the amd64 leg has already passed in the same
  # zone, which reads as a flaky arm64 leg rather than a config error. Failing
  # here names the actual problem. Advisory only when gcloud is absent: pulumi
  # will surface the same failure, just less legibly.
  if command -v gcloud >/dev/null; then
    for mt in $(printf '%s\n' "$(_machine_type "$arch")" "$(_machine_type "$w1")" | sort -u); do
      gcloud compute machine-types describe "$mt" \
          --project "$GCP_PROJECT" --zone "${GCP_ZONE:-us-central1-a}" >/dev/null 2>&1 \
        || { echo "gcp backend: machine type $mt is not available in ${GCP_ZONE:-us-central1-a}" >&2
             echo "             (T2A zones are limited — set GCP_ZONE to one that offers it)" >&2
             return 1; }
    done
  fi

  echo "gcp: pulumi up ($CLUSTER_NAME, $arch, $(_machine_type "$arch"); worker 1 $w1, $(_machine_type "$w1"))" >&2
  _pulumi_up \
    "gcp:project=$GCP_PROJECT" \
    "gcp:zone=${GCP_ZONE:-us-central1-a}" \
    "clusterName=$CLUSTER_NAME" \
    "machineType=$(_machine_type "$arch")" \
    "image=$(_image "$arch")" \
    "worker1MachineType=$(_machine_type "$w1")" \
    "worker1Image=$(_image "$w1")" \
    "sshUser=$SSH_USER" \
    "sshPublicKey=$SSH_PUBLIC_KEY"
}
