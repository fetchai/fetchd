#!/usr/bin/make -f

PACKAGES_NOSIMULATION=$(shell go list ./... | grep -v '/simulation')
PACKAGES_SIMTEST=$(shell go list ./... | grep '/simulation')
VERSION := $(shell git describe --tags --long --always --dirty 2> /dev/null || echo v0.0.0-dev)
COMMIT := $(shell git log -1 --format='%H')
LEDGER_ENABLED ?= true
BINDIR ?= $(GOPATH)/bin
BUILDDIR ?= $(CURDIR)/build
APP_DIR = ./app
MOCKS_DIR = $(CURDIR)/tests/mocks
HTTPS_GIT := https://github.com/fetchai/fetchd.git
DOCKER_BUF := docker run -v $(shell pwd):/workspace --workdir /workspace bufbuild/buf
PROJECT_NAME = $(shell git remote get-url origin | xargs basename -s .git)

export GO111MODULE = on
export GOPRIVATE=github.com/fetchai/priv_wasmd_sec,github.com/fetchai/priv_wasmvm_sec

# process build tags

build_tags = netgo
ifeq ($(LEDGER_ENABLED),true)
  ifeq ($(OS),Windows_NT)
    GCCEXE = $(shell where gcc.exe 2> NUL)
    ifeq ($(GCCEXE),)
      $(error gcc.exe not installed for ledger support, please install or set LEDGER_ENABLED=false)
    else
      build_tags += ledger
    endif
  else
    UNAME_S = $(shell uname -s)
    ifeq ($(UNAME_S),OpenBSD)
      $(warning OpenBSD detected, disabling ledger support (https://github.com/cosmos/cosmos-sdk/issues/1988))
    else
      GCC = $(shell command -v gcc 2> /dev/null)
      ifeq ($(GCC),)
        $(error gcc not installed for ledger support, please install or set LEDGER_ENABLED=false)
      else
        build_tags += ledger
      endif
    endif
  endif
endif

ifeq ($(WITH_CLEVELDB),yes)
  build_tags += gcc
endif
build_tags += $(BUILD_TAGS)
build_tags := $(strip $(build_tags))

empty :=
space := $(empty) $(empty)
comma := ,
build_tags_comma_sep := $(subst $(space),$(comma),$(build_tags))

# process linker flags

ldflags = -X github.com/cosmos/cosmos-sdk/version.Name=fetch \
		  -X github.com/cosmos/cosmos-sdk/version.ServerName=fetchd \
		  -X github.com/cosmos/cosmos-sdk/version.Version=$(VERSION) \
		  -X github.com/cosmos/cosmos-sdk/version.Commit=$(COMMIT) \
		  -X "github.com/cosmos/cosmos-sdk/version.BuildTags=$(build_tags_comma_sep)"

ifeq ($(WITH_CLEVELDB),yes)
  ldflags += -X github.com/cosmos/cosmos-sdk/types.DBBackend=cleveldb
endif

# PIE is enabled for all builds.
#
# PIE and static linking are *independent* properties:
#   -buildmode=pie     -> position-independent executable (platform *independent*)
#   -static-pie        -> *Linux* only *static* linking of the PIE executable
buildmode_flags += -buildmode=pie

ldflags += $(LDFLAGS)
ldflags := $(strip $(ldflags))

BUILD_FLAGS := -tags $(build_tags_comma_sep) -ldflags '$(ldflags)' -trimpath $(buildmode_flags)

# The below include contains the tools target.
#include contrib/devtools/Makefile

all: install test

build: go.sum
ifeq ($(OS),Windows_NT)
	go build -mod=readonly $(BUILD_FLAGS) -o build/fetchd.exe ./cmd/fetchd
else
	go build -mod=readonly $(BUILD_FLAGS) -o build/fetchd ./cmd/fetchd
endif

build-linux: go.sum
	LEDGER_ENABLED=false GOOS=linux GOARCH=amd64 $(MAKE) build

build-contract-tests-hooks:
ifeq ($(OS),Windows_NT)
	go build -mod=readonly $(BUILD_FLAGS) -o build/contract_tests.exe ./cmd/contract_tests
else
	go build -mod=readonly $(BUILD_FLAGS) -o build/contract_tests ./cmd/contract_tests
endif

install: go.sum
	go install -mod=readonly $(BUILD_FLAGS) ./cmd/fetchd

# Static (musl) builds: link fetchd against the static wasmvm archive
# (libwasmvm_muslc.<arch>.a) instead of the dynamic libwasmvm.<arch>.so, so the
# resulting binary is fully static and the .so libraries do not need to be
# distributed/shipped alongside it.
#
# Requirements:
#   - the build must run on a musl-based system (e.g. Alpine Linux) with
#     gcc, make, xz and curl available (xz decompresses a checked-in
#     libwasmvm_muslc.<arch>.a.xz when present; curl downloads the archive
#     from its GitHub release otherwise); the static-pie link mode used
#     below is supported by musl but NOT by glibc
#   - write access to /lib (the archive must live in a default
#     linker search path, because the wasmvm cgo bindings link it via
#     -lwasmvm_muslc.<arch>; in Docker/container builds this is a given)

UNAME_M               := $(shell uname -m)
# Normalize uname -m to the Go/wasmvm arch naming used in the archive file
# names: wasmvm artifacts use Go arch names (libwasmvm_muslc.aarch64.a), but
# uname -m reports arm64 on Apple Silicon (aarch64 on Linux, which is what
# the musl builds run on).
STATIC_WASMVM_ARCH    := $(if $(filter arm64,$(UNAME_M)),aarch64,$(UNAME_M))
STATIC_WASMVM_MODULE  := github.com/CosmWasm/wasmvm/v3
STATIC_WASMVM_VERSION := $(shell go list -mod=readonly -m -f '{{.Version}}' $(STATIC_WASMVM_MODULE))
STATIC_WASMVM_LIB     := /lib/libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a
STATIC_BUILD_TAGS     := muslc
STATIC_LDFLAGS        := -linkmode=external -extldflags=-static

# Install the static (musl) wasmvm archive (libwasmvm_muslc.<arch>.a) into
# /lib, so that the external linker (gcc) finds it when the `muslc` build tag
# makes the wasmvm cgo bindings link it (-lwasmvm_muslc.<arch>).
#
# Two sources are tried, in order:
#
#  1. The libwasmvm_muslc.<arch>.a.xz archive checked into the module that
#     satisfies github.com/CosmWasm/wasmvm/v3 (following any `replace`
#     directives in go.mod). This is how the private Fetch.ai wasmvm forks
#     ship the static archive; the public CosmWasm/wasmvm module does not
#     check it in.
#
#  2. Fallback: the libwasmvm_muslc.<arch>.a artifact published on the GitHub
#     release tagged with the *effective* wasmvm module version. The
#     effective module path and version honour any `replace` directive for
#     the wasmvm module in go.mod: if it is replaced (e.g. by a private fork
#     at a different version), the *replacement's* path and version identify
#     the GitHub repository and the release tag; otherwise the plain module
#     path and version are used. The release's existence is established by
#     fetching its checksums.txt, and the downloaded archive is verified
#     against it (SHA256) before being installed.
#
# The module dir/path/version are resolved *inside the recipe shell* (not via
# Make $(shell) expansions) so that the resolution provably happens after the
# `go mod download` that precedes it. GOPRIVATE is cleared for the go
# commands so the file:// GOPROXY cache is used for the private module
# instead of an authenticated VCS fetch.
.PHONY: static-wasmvm-lib
static-wasmvm-lib: go.sum
	@set -e; \
	tmpdir=$$(mktemp -d); \
	trap 'rm -rf "$$tmpdir"' EXIT; \
	dir=$$(GOPRIVATE= go list -mod=readonly -m -f '{{.Dir}}' $(STATIC_WASMVM_MODULE) || true); \
	if [ -z "$$dir" ]; then \
	  GOPRIVATE= go mod download $(STATIC_WASMVM_MODULE) || true; \
	  dir=$$(GOPRIVATE= go list -mod=readonly -m -f '{{.Dir}}' $(STATIC_WASMVM_MODULE) || true); \
	fi; \
	if [ -z "$$dir" ]; then \
	  echo "ERROR: could not resolve module dir for $(STATIC_WASMVM_MODULE)" >&2; \
	  exit 1; \
	fi; \
	if [ -f "$$dir/internal/api/libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a.xz" ]; then \
	  echo "--> Extracting static wasmvm library ($(STATIC_WASMVM_VERSION)) to $(STATIC_WASMVM_LIB)"; \
	  unxz -c "$$dir/internal/api/libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a.xz" > "$$tmpdir/libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a"; \
	else \
	  info=$$(GOPRIVATE= go list -mod=readonly -m -f '{{.Path}}|{{if .Replace}}{{.Replace.Path}}|{{.Replace.Version}}{{else}}{{.Path}}|{{.Version}}{{end}}' $(STATIC_WASMVM_MODULE)); \
	  eff_path=$$(printf '%s' "$$info" | cut -d'|' -f2); \
	  eff_ver=$$(printf '%s' "$$info" | cut -d'|' -f3); \
	  if [ -z "$$eff_ver" ]; then \
	    echo "ERROR: $(STATIC_WASMVM_MODULE) is replaced by the local directory" >&2; \
	    echo "       '$$eff_path', which contains no checked-in" >&2; \
	    echo "       libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a.xz, and a local directory has no" >&2; \
	    echo "       GitHub release the static archive could be downloaded from." >&2; \
	    exit 1; \
	  fi; \
	  case "$$eff_path" in \
	    github.com/*) \
	      ;; \
	    *) \
	      echo "ERROR: the effective wasmvm module '$$eff_path' is not hosted on" >&2; \
	      echo "       github.com; cannot download its release artifacts." >&2; \
	      exit 1; \
	      ;; \
	  esac; \
	  repo=$$(printf '%s' "$$eff_path" | sed -E 's|^github\.com/||; s|/v[0-9]+$$||'); \
	  base="https://github.com/$$repo/releases/download/$$eff_ver"; \
	  fetch() { \
	    curl -fsSL --retry 3 "$$1" -o "$$2"; \
	  }; \
	  echo "--> No checked-in libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a.xz in the module ($(STATIC_WASMVM_VERSION)); downloading the release artifact from $$base"; \
	  if ! fetch "$$base/checksums.txt" "$$tmpdir/checksums.txt"; then \
	    echo "ERROR: no GitHub release with the static wasmvm library found for the" >&2; \
	    echo "       effective module $$eff_path@$$eff_ver (checked $$base)." >&2; \
	    exit 1; \
	  fi; \
	  expected=$$(awk '$$2 == "libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a" { print $$1 }' "$$tmpdir/checksums.txt"); \
	  if [ -z "$$expected" ]; then \
	    echo "ERROR: no SHA256 entry for libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a in" >&2; \
	    echo "       $$base/checksums.txt" >&2; \
	    exit 1; \
	  fi; \
	  if ! fetch "$$base/libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a" "$$tmpdir/libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a"; then \
	    echo "ERROR: failed to download libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a from $$base" >&2; \
	    exit 1; \
	  fi; \
	  actual=$$(sha256sum "$$tmpdir/libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a" | awk '{ print $$1 }'); \
	  if [ "$$actual" != "$$expected" ]; then \
	    echo "ERROR: SHA256 mismatch for the downloaded libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a" >&2; \
	    echo "       expected (checksums.txt): $$expected" >&2; \
	    echo "       actual:                    $$actual" >&2; \
	    exit 1; \
	  fi; \
	fi; \
	mv "$$tmpdir/libwasmvm_muslc.$(STATIC_WASMVM_ARCH).a" "$(STATIC_WASMVM_LIB)"
	@chmod 644 "$(STATIC_WASMVM_LIB)"

# Generic static build: no wasmvm archive checksum pinning. Use this for
# non-release builds (e.g. local Alpine builds, CI builds from master). For
# release builds use the version-pinned target below instead.
install-static: static-wasmvm-lib
	$(MAKE) install \
	  LEDGER_ENABLED=$(LEDGER_ENABLED) \
	  BUILD_TAGS=$(STATIC_BUILD_TAGS) \
	  LDFLAGS="$(STATIC_LDFLAGS)"

build-static: static-wasmvm-lib
	$(MAKE) build \
	  LEDGER_ENABLED=$(LEDGER_ENABLED) \
	  BUILD_TAGS=$(STATIC_BUILD_TAGS) \
	  LDFLAGS="$(STATIC_LDFLAGS)"


# Release-pinned static build for v0.15.2-rc0: asserts the exact wasmvm version
# resolved from go.mod and the SHA256 of the decompressed static archive
# before building. The pins match the v0.15.2-rc0 tag, whose go.mod replaces
# github.com/CosmWasm/wasmvm/v3 with the private fork
# github.com/fetchai/cosmos-wasmvm-priv-dec-1-2026/v3 v3.0.10-rc.4 (its
# checked-in libwasmvm_muslc.<arch>.a.xz archives decompress to exactly
# these SHA256s); update them whenever the wasmvm pin changes.
#
# ==> Run this target from the v0.15.2-rc0 checkout (git checkout v0.15.2-rc0);
#     on any other checkout the version/SHA256 assertions fail by design.
verify-static-wasmvm-lib-v0.15.2-rc0: WASMVM_VERSION := v3.0.10-rc.4
verify-static-wasmvm-lib-v0.15.2-rc0: WASMVM_SHA256_x86_64 := 575c7b1f8f66e621975ccc7c5eb34ab53678b31fc10ca2385847ff56c242fd2f
verify-static-wasmvm-lib-v0.15.2-rc0: WASMVM_SHA256_aarch64 := 817ee8ed7e18fd06291a6e0537224ed3b1063e37b484c944299345a432073e6e
verify-static-wasmvm-lib-v0.15.2-rc0: static-wasmvm-lib
	@echo "--> Verifying wasmvm version pin for fetchd v0.15.2-rc0"
	@if [ "$(WASMVM_VERSION)" != "$(STATIC_WASMVM_VERSION)" ]; then \
	  echo "ERROR: wasmvm module version is '$(STATIC_WASMVM_VERSION)', but fetchd" >&2; \
	  echo "       v0.15.2-rc0 is pinned to '$(WASMVM_VERSION)'." >&2; \
	  exit 1; \
	fi
	@echo "--> Verifying static wasmvm library checksum"
	@if [ "$$(sha256sum $(STATIC_WASMVM_LIB) | cut -d' ' -f1)" != "$(WASMVM_SHA256_$(STATIC_WASMVM_ARCH))" ]; then \
	  echo "ERROR: SHA256 mismatch for $(STATIC_WASMVM_LIB)" >&2; \
	  echo "       expected: $(WASMVM_SHA256_$(STATIC_WASMVM_ARCH))" >&2; \
	  echo "       actual:   $$(sha256sum $(STATIC_WASMVM_LIB) | cut -d' ' -f1)" >&2; \
	  exit 1; \
	fi
	@echo "    OK"

# Release-pinned static install for v0.15.2-rc0: static-wasmvm-lib (with the
# pinned version/SHA256 assertions above) + install-static.
# ==> Run from the v0.15.2-rc0 checkout; on any other checkout the assertions
#     fail by design.
install-static-v0.15.2-rc0: verify-static-wasmvm-lib-v0.15.2-rc0 install-static


# Release-pinned static build for v0.15.2: asserts the exact wasmvm version
# resolved from go.mod and the SHA256 of the installed static archive before
# building. The pins match the dependency state of the v0.15.2 release line:
# go.mod resolves the public github.com/CosmWasm/wasmvm/v3 v3.0.10 (no
# replace), whose static archives are downloaded from the v3.0.10 GitHub
# release; the SHA256s are those published in its checksums.txt. Update the
# pins whenever the wasmvm pin changes.
#
# ==> Run this target from the v0.15.2 checkout (git checkout v0.15.2);
#     on any other checkout the version/SHA256 assertions fail by design.
verify-static-wasmvm-lib-v0.15.2: WASMVM_VERSION := v3.0.10
verify-static-wasmvm-lib-v0.15.2: WASMVM_SHA256_x86_64 := 6b61a55dc23ce9d045faf0e1e36c3b8d78c45e957be9c6be94eb51c9f18a4406
verify-static-wasmvm-lib-v0.15.2: WASMVM_SHA256_aarch64 := c580240c4c81862687bd3e28722d046511d74c3c73544d1df2886f6b13e89690
verify-static-wasmvm-lib-v0.15.2: static-wasmvm-lib
	@echo "--> Verifying wasmvm version pin for fetchd v0.15.2"
	@if [ "$(WASMVM_VERSION)" != "$(STATIC_WASMVM_VERSION)" ]; then \
	  echo "ERROR: wasmvm module version is '$(STATIC_WASMVM_VERSION)', but fetchd" >&2; \
	  echo "       v0.15.2 is pinned to '$(WASMVM_VERSION)'." >&2; \
	  exit 1; \
	fi
	@echo "--> Verifying static wasmvm library checksum"
	@if [ "$$(sha256sum $(STATIC_WASMVM_LIB) | cut -d' ' -f1)" != "$(WASMVM_SHA256_$(STATIC_WASMVM_ARCH))" ]; then \
	  echo "ERROR: SHA256 mismatch for $(STATIC_WASMVM_LIB)" >&2; \
	  echo "       expected: $(WASMVM_SHA256_$(STATIC_WASMVM_ARCH))" >&2; \
	  echo "       actual:   $$(sha256sum $(STATIC_WASMVM_LIB) | cut -d' ' -f1)" >&2; \
	  exit 1; \
	fi
	@echo "    OK"

# Release-pinned static install for v0.15.2: static-wasmvm-lib (with the
# pinned version/SHA256 assertions above) + install-static.
# ==> Run from the v0.15.2 checkout; on any other checkout the assertions
#     fail by design.
install-static-v0.15.2: verify-static-wasmvm-lib-v0.15.2 install-static

.PHONY: install-static build-static verify-static-wasmvm-lib-v0.15.2 install-static-v0.15.2 verify-static-wasmvm-lib-v0.15.2-rc0 install-static-v0.15.2-rc0

########################################
### Tools & dependencies

go-mod-cache: go.sum
	@echo "--> Download go modules to local cache"
	@go mod download

go.sum: go.mod
	@echo "--> Ensure dependencies have not been modified"
	@go mod verify

draw-deps:
	@# requires brew install graphviz or apt-get install graphviz
	go get github.com/RobotsAndPencils/goviz
	@goviz -i ./cmd/fetchd -d 2 | dot -Tpng -o dependency-graph.png

clean:
	rm -rf snapcraft-local.yaml build/

distclean: clean
	rm -rf vendor/

###############################################################################
###                           Tests & Simulation                            ###
###############################################################################

test: test-unit
test-all: test-unit test-ledger-mock test-race test-cover

TEST_PACKAGES=./...
TEST_TARGETS := test-unit test-unit-amino test-unit-proto test-ledger-mock test-race test-ledger test-race

# Test runs-specific rules. To add a new test target, just add
# a new rule, customise ARGS or TEST_PACKAGES ad libitum, and
# append the new rule to the TEST_TARGETS list.
UNIT_TEST_ARGS		= cgo ledger test_ledger_mock norace
AMINO_TEST_ARGS		= ledger test_ledger_mock test_amino norace
LEDGER_TEST_ARGS	= cgo ledger norace
LEDGER_MOCK_ARGS	= ledger test_ledger_mock norace
TEST_RACE_ARGS		= cgo ledger test_ledger_mock
ifeq ($(EXPERIMENTAL),true)
	UNIT_TEST_ARGS		+= experimental
	AMINO_TEST_ARGS		+= experimental
	LEDGER_TEST_ARGS	+= experimental
	LEDGER_MOCK_ARGS	+= experimental
	TEST_RACE_ARGS		+= experimental
endif

test-unit: ARGS=-count=1 -tags='$(UNIT_TEST_ARGS)'
test-unit-amino: ARGS=-tags='${AMINO_TEST_ARGS}'
test-ledger: ARGS=-tags='${LEDGER_TEST_ARGS}'
test-ledger-mock: ARGS=-tags='${LEDGER_MOCK_ARGS}'
test-race: ARGS=-race -tags='${TEST_RACE_ARGS}'
test-race: TEST_PACKAGES=$(PACKAGES_NOSIMULATION)

$(TEST_TARGETS): run-tests

SUB_MODULES = $(shell find . -type f -name 'go.mod' -print0 | xargs -0 -n1 dirname | sort)
CURRENT_DIR = $(shell pwd)

run-tests:
ifneq (,$(shell which tparse 2>/dev/null))
	@echo "Unit tests"; \
	for module in $(SUB_MODULES); do \
		cd ${CURRENT_DIR}/$$module; \
		go test -mod=readonly -json $(ARGS) $(TEST_PACKAGES) ./... | tparse; \
	done
else
	@echo "Unit tests"; \
	for module in $(SUB_MODULES); do \
		cd ${CURRENT_DIR}/$$module; \
		go test -mod=readonly $(ARGS) $(TEST_PACKAGES) ./... ; \
	done
endif

.PHONY: run-tests test test-all $(TEST_TARGETS)

test-cover:
	@export VERSION=$(VERSION);
	@bash scripts/test_cover.sh
.PHONY: test-cover

benchmark:
	@go test -mod=readonly -bench=. $(PACKAGES_NOSIMULATION)
.PHONY: benchmark


########################################
### Local validator nodes using docker and docker-compose

build-docker-fetchdnode:
	$(MAKE) -C networks/local

# Run a 4-node testnet locally
localnet-start: build-linux localnet-stop
	@if ! [ -f build/node0/fetchd/config/genesis.json ]; then docker run --rm -v $(CURDIR)/build:/fetchd:Z tendermint/fetchdnode testnet --v 4 -o . --starting-ip-address 192.168.10.2 ; fi
	docker-compose up -d

# Stop local testnet
localnet-stop:
	docker-compose down

.PHONY: all build-linux install install-debug \
	go-mod-cache draw-deps clean build \
	test test-all test-cover test-unit test-race


###############################################################################
###                                Protobuf                                 ###
###############################################################################

containerProtoVer=v0.2
containerProtoImage=tendermintdev/sdk-proto-gen:$(containerProtoVer)
containerProtoGen=${PROJECT_NAME}-proto-gen-$(containerProtoVer)
containerProtoFmt=${PROJECT_NAME}-proto-fmt-$(containerProtoVer)
containerProtoGenSwagger=${PROJECT_NAME}-proto-gen-swagger-$(containerProtoVer)

proto-all: proto-gen proto-lint proto-check-breaking proto-format
.PHONY: proto-all proto-gen proto-gen-docker proto-lint proto-check-breaking proto-format

proto-gen:
	@echo "Generating Protobuf files"
	@if docker ps -a --format '{{.Names}}' | grep -Eq "^${containerProtoGen}$$"; then docker start -a $(containerProtoGen); else docker run --name $(containerProtoGen) -v $(CURDIR):/workspace --workdir /workspace $(containerProtoImage) sh ./scripts/protocgen.sh; fi

proto-format:
	@echo "Formatting Protobuf files"
	@if docker ps -a --format '{{.Names}}' | grep -Eq "^${containerProtoFmt}$$"; then docker start -a $(containerProtoFmt); else docker run --name $(containerProtoFmt) -v $(CURDIR):/workspace --workdir /workspace tendermintdev/docker-build-proto \
		find ./ -not -path "./third_party/*" -name "*.proto" -exec clang-format -i {} \; ; fi

proto-format-direct:
	find ./ -not -path "./third_party/*" -name "*.proto" -exec clang-format -i {} \;

proto-lint:
	@$(DOCKER_BUF) lint --error-format=json

proto-lint-direct:
	@buf lint --error-format=json

proto-check-breaking:
	@$(DOCKER_BUF) breaking --against $(HTTPS_GIT)#branch=master

proto-check-breaking-direct:
	@buf breaking --against '.git#branch=master'

GOGO_PROTO_URL   = https://raw.githubusercontent.com/regen-network/protobuf/cosmos
REGEN_COSMOS_PROTO_URL = https://raw.githubusercontent.com/regen-network/cosmos-proto/master
COSMOS_PROTO_URL   = https://raw.githubusercontent.com/cosmos/cosmos-sdk/master/proto/cosmos

GOGO_PROTO_TYPES    = third_party/proto/gogoproto
REGEN_COSMOS_PROTO_TYPES  = third_party/proto/cosmos_proto
COSMOS_PROTO_TYPES    = third_party/proto/cosmos

proto-update-deps:
	@mkdir -p $(GOGO_PROTO_TYPES)
	@curl -sSL $(GOGO_PROTO_URL)/gogoproto/gogo.proto > $(GOGO_PROTO_TYPES)/gogo.proto

	@mkdir -p $(REGEN_COSMOS_PROTO_TYPES)
	@curl -sSL $(REGEN_COSMOS_PROTO_URL)/cosmos.proto > $(REGEN_COSMOS_PROTO_TYPES)/cosmos.proto

	@mkdir -p $(COSMOS_PROTO_TYPES)/base/query/v1beta1/
	@curl -sSL $(COSMOS_PROTO_URL)/base/query/v1beta1/pagination.proto > $(COSMOS_PROTO_TYPES)/base/query/v1beta1/pagination.proto

	@mkdir -p $(COSMOS_PROTO_TYPES)/base/v1beta1/
	@curl -sSL $(COSMOS_PROTO_URL)/base/v1beta1/coin.proto > $(COSMOS_PROTO_TYPES)/base/v1beta1/coin.proto
