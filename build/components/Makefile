# Per-component hermetic builds. Discovers component dirs, builds each in a
# container from build/versions.mk pins only, extracts the binaries into
# staging/$(TARGET_OS)-$(TARGET_ARCH)/bin/.
#
# Invoked from the repo root via `make component-<name>`; usable directly too.

include ../versions.mk

REPO_ROOT   := $(abspath ../..)

# Native builds only (amd64 and arm64, both native, no
# emulation). Default to whatever the docker engine actually is.
#
# Kept character-for-character in step with the root Makefile's copy: the two
# derive the SAME staging path, so any disagreement stages binaries where the
# other half of the build will not look for them. tools/test-host-arch.sh
# asserts they agree under every daemon state.
#
# Probe the daemon, then decide. `docker version --format ... || uname -m` is
# wrong: an unreachable daemon writes a blank line to STDOUT *and* exits
# non-zero, so `||` fires and both outputs land here — $(shell) folds the
# newline to a space and STAMPS becomes the two words `.stamps/linux-` and
# `arm64`. This runs under /bin/sh, not bash: no SHELL := here.
HOST_ARCH   := $(shell \
	arch=; \
	if docker version >/dev/null 2>&1; then \
	  arch=$$(docker version --format '{{.Server.Arch}}' 2>/dev/null); \
	fi; \
	[ -n "$$(printf '%s' "$$arch" | tr -d '[:space:]')" ] || arch=$$(uname -m); \
	printf '%s' "$$arch" | sed 's/x86_64/amd64/;s/aarch64/arm64/')
TARGET_ARCH ?= $(HOST_ARCH)

# STAGING and STAMPS below both embed it; empty or split is a silently wrong
# path, not an error, so refuse it here the way the root Makefile does.
ifneq ($(words $(TARGET_ARCH)),1)
$(error TARGET_ARCH must be exactly one word, got '$(TARGET_ARCH)')
endif
# $(words) counts fields, so it sees ' arm64 ' as one word and lets it through
# — and the surrounding space still reaches the paths below, giving a staging
# directory whose name ends in a space. Compare against the stripped value too.
ifneq ($(TARGET_ARCH),$(strip $(TARGET_ARCH)))
$(error TARGET_ARCH must not be padded with whitespace, got '$(TARGET_ARCH)')
endif
# Architecture values reach unquoted shell arguments and build paths. Accept
# only the two supported targets, not arbitrary single-word shell syntax.
ifeq ($(filter amd64 arm64,$(TARGET_ARCH)),)
$(error TARGET_ARCH must be amd64 or arm64, got '$(TARGET_ARCH)')
endif

TARGET_OS   ?= linux
# One comparison refuses an unknown, padded or multi-word value: it reaches the
# same paths and shell arguments TARGET_ARCH does.
ifneq ($(words $(TARGET_OS)),1)
$(error TARGET_OS must be linux or windows, got '$(TARGET_OS)')
endif
ifneq ($(TARGET_OS),$(filter linux windows,$(firstword $(TARGET_OS))))
$(error TARGET_OS must be linux or windows, got '$(TARGET_OS)')
endif
WINDOWS     := $(filter windows,$(TARGET_OS))
ifneq ($(WINDOWS),)
ifneq ($(TARGET_ARCH),amd64)
$(error TARGET_OS=windows is built for TARGET_ARCH=amd64 only, got '$(TARGET_ARCH)')
endif
endif

# The binaries a component stages for the target OS, as build/versions.mk
# lists them. A component with none is not built for that OS.
os_binaries  = $(addsuffix $(if $(WINDOWS),.exe),$($(1)$(if $(WINDOWS),_windows)_binaries))
DIRS        := $(notdir $(patsubst %/,%,$(dir $(wildcard */Dockerfile))))
COMPONENTS  := $(foreach c,$(DIRS),$(if $(call os_binaries,$(c)),$(c)))
NOT_BUILT   := $(filter-out $(COMPONENTS),$(DIRS))

STAGING     := $(REPO_ROOT)/staging/$(TARGET_OS)-$(TARGET_ARCH)/bin
STAMPS      := $(REPO_ROOT)/.stamps/$(TARGET_OS)-$(TARGET_ARCH)
DOCKER      ?= docker

# Windows binaries are cross-compiled in the Linux build image, so that build
# runs on the engine's own architecture rather than under emulation.
BUILD_PLATFORM := linux/$(if $(WINDOWS),$(HOST_ARCH),$(TARGET_ARCH))
# Keeps a Windows build's image from replacing the Linux one of the same pin.
IMAGE_SUFFIX   := $(if $(WINDOWS),-windows)

# STRATUM_VERSION is the suffix stamped into component binaries: the bare product
# name, not the full release version, so a hotfix re-release does not force a
# rebuild of every component.
STRATUM_VERSION := $(stratum_name)

.PHONY: all clean $(COMPONENTS) $(NOT_BUILT) list
all: $(COMPONENTS)
list: ; @echo $(COMPONENTS)
# Without a rule make would find the component's directory, call the goal up to
# date and exit 0 having built nothing.
$(NOT_BUILT):
	@echo "$@ has no binaries for TARGET_OS=$(TARGET_OS) in build/versions.mk" >&2; exit 1

# A component rebuilds when its Dockerfile, its patch queue, or the pin
# manifest changes — that is the whole input set of a hermetic build.
#
# The stamp NAME carries the pinned version+revision, so a pin change is a
# different stamp that does not exist yet and the rebuild fires regardless of
# file mtimes. An mtime prerequisite on versions.mk is not enough on its own:
# `git checkout` does not give make reliable mtimes, so a checkout that bumps
# a pin can leave the old stamp looking up to date, skip the rebuild, and
# `make package` can ship the previously built binary while every version
# string advertises the new pin.
# The Dockerfile/patches/versions.mk prerequisites stay, to catch every OTHER
# input change for the same pin.
define COMPONENT_RULE
$(1): $(STAMPS)/$(1)-$$($(1)_version)-$$($(1)_revision)
$(STAMPS)/$(1)-$$($(1)_version)-$$($(1)_revision): $(1)/Dockerfile ../versions.mk $$(wildcard $(1)/patches/*.patch)
	@mkdir -p $$(dir $$@) $(STAGING)
	@# One stamp per component: drop any stamp from a different pin so switching
	@# versions (either direction) re-extracts and the staged binary never lags
	@# the pin. The new stamp does not exist yet, so this removes only old ones.
	@rm -f $(STAMPS)/$(1)-*
	@echo "==> building $(1) v$$($(1)_version) for $(TARGET_OS)/$(TARGET_ARCH)"
	$(DOCKER) build $(DOCKER_BUILD_FLAGS) \
	  --platform $(BUILD_PLATFORM) \
	  --build-arg BUILDIMAGE=$$($(1)_buildimage) \
	  --build-arg VERSION=$$($(1)_version) \
	  --build-arg REVISION=$$($(1)_revision) \
	  --build-arg TARGET_OS=$(TARGET_OS) \
	  --build-arg TARGET_ARCH=$(TARGET_ARCH) \
	  --build-arg GO_TAGS='$$($(1)_build_go_tags)' \
	  --build-arg GO_CGO_ENABLED=$$($(1)_build_go_cgo_enabled) \
	  --build-arg GO_LDFLAGS_EXTRA='$$($(1)_build_go_ldflags_extra)' \
	  --build-arg GO_FLAGS='$$($(1)_build_go_flags)' \
	  --build-arg BINARIES='$$(call os_binaries,$(1))' \
	  --build-arg STRATUM_VERSION=$(STRATUM_VERSION) \
	  -t stratum-build/$(1):$$($(1)_version)$(IMAGE_SUFFIX) \
	  $(1)
	@$$(MAKE) --no-print-directory extract COMPONENT=$(1)
	@touch $$@
endef
$(foreach c,$(COMPONENTS),$(eval $(call COMPONENT_RULE,$(c))))

# Extraction without `docker run`, so nothing from the build image's
# runtime can leak into the artifact — just the container filesystem, exported
# and untarred.
.PHONY: extract
extract:
	@set -eu; \
	cid=$$($(DOCKER) create --platform $(BUILD_PLATFORM) stratum-build/$(COMPONENT):$$(sed -n 's/^$(COMPONENT)_version *= *//p' ../versions.mk)$(IMAGE_SUFFIX)); \
	trap "$(DOCKER) rm -f $$cid >/dev/null" EXIT; \
	mkdir -p $(STAGING); \
	$(DOCKER) export $$cid | tar -x -C $(STAGING) --strip-components=1 out/; \
	for b in $(call os_binaries,$(COMPONENT)); do \
	  test -x $(STAGING)/$$b || { echo "extract: $$b missing from $(STAGING)" >&2; exit 1; }; \
	  printf '  %-28s %s\n' "$$b" "$$(sha256sum $(STAGING)/$$b 2>/dev/null | cut -c1-16 || shasum -a256 $(STAGING)/$$b | cut -c1-16)"; \
	done

clean:
	rm -rf $(STAMPS) $(STAGING)
