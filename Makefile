#!/usr/bin/make -f

OUTPUT ?= build/tenderdash
BUILDDIR ?= $(CURDIR)/build
REPO_NAME ?= github.com/dashpay/tenderdash
BUILD_TAGS ?= tenderdash netgo osusergo
# If building a release, please checkout the version tag to get the correct version setting
ifneq ($(shell git symbolic-ref -q --short HEAD),)
VERSION := unreleased-$(shell git symbolic-ref -q --short HEAD)-$(shell git rev-parse HEAD)
else
VERSION := $(patsubst v%,%,$(shell git describe --tags 2>/dev/null))
endif
LD_FLAGS = -linkmode 'external'
# Apple's linker cannot make static executables: macOS links libSystem dynamically.
ifneq (darwin,$(shell go env GOOS))
LD_FLAGS += -extldflags '-static'
endif
# An empty -X value overrides version.TMVersionDefault with an empty string, so
# only stamp the version when git actually produced one.
ifneq ($(strip $(VERSION)),)
LD_FLAGS += -X ${REPO_NAME}/version.TMCoreSemVer=$(VERSION)
endif
BUILD_FLAGS = -mod=readonly -ldflags "$(LD_FLAGS)"
HTTPS_GIT := https://${REPO_NAME}.git
BUILD_IMAGE := ghcr.io/tendermint/docker-build-proto
DOCKER_PROTO := docker run -v $(shell pwd):/workspace --workdir /workspace $(BUILD_IMAGE)
CGO_ENABLED ?= 1
# Fix for a gogoproto bug
GOGOPROTO_PATH = $(shell go list -m -f '{{.Dir}}' github.com/cosmos/gogoproto)

MAKEFILE_PATH := $(abspath $(lastword $(MAKEFILE_LIST)))
CURR_DIR := $(dir $(MAKEFILE_PATH))

# The BLS bindings find dash-pkc through pkg-config, in the prefix `make build-bls` installs.
DASHPKC_PREFIX ?= $(CURR_DIR)third_party/dash-pkc
export PKG_CONFIG_PATH := $(abspath $(DASHPKC_PREFIX))/lib/pkgconfig$(if $(PKG_CONFIG_PATH),:$(PKG_CONFIG_PATH))

GO := CGO_ENABLED=$(CGO_ENABLED) go

# handle ARM builds: base-sdk builds 32-bit ARM as hard-float ARMv7 only, so BLS
# is built for that platform with the same compiler that links Tenderdash.
ifeq (arm,$(GOARCH))
	export CC = arm-linux-gnueabihf-gcc
	export CXX = arm-linux-gnueabihf-g++
	export GOARM ?= 7
  ifneq (7,$(GOARM))
    $(error GOARCH=arm needs GOARM=7: base-sdk builds BLS for ARMv7 only)
  endif
	export CC_armv7_unknown_linux_gnueabihf = $(CC)
	export RUST_TARGETS = armv7-unknown-linux-gnueabihf
	BLS_FLAGS = --platforms=//bazel:linux_armv7_glibc
	# Rust bundles compiler-rt's ARM division helpers into dash-pkc, which a
	# static link also takes from libgcc.
	export CGO_LDFLAGS += -Wl,--allow-multiple-definition
endif

# handle nostrip
ifeq (,$(findstring nostrip,$(TENDERMINT_BUILD_OPTIONS)))
  BUILD_FLAGS += -trimpath
  LD_FLAGS += -s -w
else
  BUILD_FLAGS += -gcflags=all="-N -l"
  export GOTRACEBACK = crash
endif

# handle race
ifeq (race,$(findstring race,$(TENDERMINT_BUILD_OPTIONS)))
  CGO_ENABLED=1
  BUILD_FLAGS += -race
endif

# allow users to pass additional flags via the conventional LDFLAGS variable
LD_FLAGS += $(LDFLAGS)

all: build
# build-binary runs after build-bls replaces the library, even under -j.
build: build-bls
	@$(MAKE) build-binary
.PHONY: build

install: build-bls

.PHONY: all

include test/Makefile

###############################################################################
###                           Build BLS library                             ###
###############################################################################

# base-sdk reads CC and CXX for the build machine's own tools; a cross target
# gets its compiler from CC_<triple> instead.
build-bls:
	@env -u CC -u CXX third_party/build_crsdk.py //pkgs/pkc/ffi/c:dashpkc "$(DASHPKC_PREFIX)" $(BLS_FLAGS)
.PHONY: build-bls

###############################################################################
###                                Build Tendermint                        ###
###############################################################################

build-binary:
	$(GO) build $(BUILD_FLAGS) -tags '$(BUILD_TAGS)' -o $(OUTPUT) ./cmd/tenderdash/
.PHONY: build-binary

install:
	$(GO) install $(BUILD_FLAGS) -tags '$(BUILD_TAGS)' ./cmd/tenderdash
.PHONY: install

$(BUILDDIR)/:
	mkdir -p $@

###############################################################################
###                                Protobuf                                 ###
###############################################################################

proto: proto-format proto-lint proto-doc proto-gen
.PHONY: proto

check-proto-deps:
ifeq (,$(shell which protoc-gen-gogofaster))
	$(error "gogofaster plugin for protoc is required. Run 'go install github.com/cosmos/gogoproto/protoc-gen-gogofaster' to install")
endif
.PHONY: check-proto-deps

check-proto-format-deps:
ifeq (,$(shell which clang-format))
	$(error "clang-format is required for Protobuf formatting. See instructions for your platform on how to install it.")
endif
.PHONY: check-proto-format-deps

proto-gen: check-proto-deps
	@echo "Generating Protobuf files"
	@go run github.com/bufbuild/buf/cmd/buf generate
	@mv ./proto/tendermint/abci/types.pb.go ./abci/types/
.PHONY: proto-gen

# These targets are provided for convenience and are intended for local
# execution only.
proto-lint: check-proto-deps
	@echo "Linting Protobuf files"
	@go run github.com/bufbuild/buf/cmd/buf lint
.PHONY: proto-lint

proto-format: check-proto-format-deps
	@echo "Formatting Protobuf files"
	@find . -name '*.proto' -path "./proto/*" -exec clang-format -i {} \;
.PHONY: proto-format

proto-check-breaking: check-proto-deps
	@echo "Checking for breaking changes in Protobuf files against local branch"
	@echo "Note: This is only useful if your changes have not yet been committed."
	@echo "      Otherwise read up on buf's \"breaking\" command usage:"
	@echo "      https://docs.buf.build/breaking/usage"
	@go run github.com/bufbuild/buf/cmd/buf breaking --against ".git"
.PHONY: proto-check-breaking

proto-doc:
	@echo Generating Protobuf API specification: spec/abci/api.md
	@protoc \
		-I $(realpath .)/proto \
		-I "$(GOGOPROTO_PATH)" \
		--doc_opt=markdown,api.md \
		--doc_out=spec/abci \
		tendermint/abci/types.proto
# Types from other packages are not in api.md; link their protos instead.
	@perl -pi -e 's{\]\(#tendermint-(types|crypto|version)-\w+\)}{](../../proto/tendermint/$$1/)}g; s{\]\(#google-protobuf-(\w+)\)}{"](https://protobuf.dev/reference/protobuf/google.protobuf/#" . lc($$1) . ")"}ge' spec/abci/api.md

###############################################################################
###                              Build ABCI                                 ###
###############################################################################

build_abci:
	$(GO) build -mod=readonly ./abci/cmd/...
.PHONY: build_abci

install_abci:
	$(GO) install -mod=readonly ./abci/cmd/...
.PHONY: install_abci


##################################################################################
###                              Build ABCI Dump                               ###
##################################################################################

build_abcidump:
	$(GO) build -o build/abcidump ./cmd/abcidump
.PHONY: build_abcidump

install_abcidump:
	go install ./cmd/abcidump
.PHONY: install_abcidump

###############################################################################
###                              Distribution                               ###
###############################################################################

# dist builds binaries for all platforms and packages them for distribution
# TODO add abci to these scripts
dist:
	@BUILD_TAGS='$(BUILD_TAGS)' sh -c "'$(CURDIR)/scripts/dist.sh'"
.PHONY: dist

go-mod-cache: go.sum
	@echo "--> Download go modules to local cache"
	@go mod download
.PHONY: go-mod-cache

go.sum: go.mod
	@echo "--> Ensure dependencies have not been modified"
	@go mod verify
	@go mod tidy

draw_deps:
	@# requires brew install graphviz or apt-get install graphviz
	go install github.com/RobotsAndPencils/goviz@latest
	@goviz -i ${REPO_NAME}/cmd/tendermint -d 3 | dot -Tpng -o dependency-graph.png
.PHONY: draw_deps

get_deps_bin_size:
	@# Copy of build recipe with additional flags to perform binary size analysis
	$(eval $(shell go build -work -a $(BUILD_FLAGS) -tags '$(BUILD_TAGS)' -o $(BUILDDIR)/ ./cmd/tendermint/ 2>&1))
	@find $(WORK) -type f -name "*.a" | xargs -I{} du -hxs "{}" | sort -rh | sed -e s:${WORK}/::g > deps_bin_size.log
	@echo "Results can be found here: $(CURDIR)/deps_bin_size.log"
.PHONY: get_deps_bin_size

###############################################################################
###                                  Libs                                   ###
###############################################################################

# generates certificates for TLS testing in remotedb and RPC server
gen_certs: clean_certs
	certstrap init --common-name "tendermint.com" --passphrase ""
	certstrap request-cert --common-name "server" -ip "127.0.0.1" --passphrase ""
	certstrap sign "server" --CA "tendermint.com" --passphrase ""
	mv out/server.crt rpc/jsonrpc/server/test.crt
	mv out/server.key rpc/jsonrpc/server/test.key
	rm -rf out
.PHONY: gen_certs

# deletes generated certificates
clean_certs:
	rm -f rpc/jsonrpc/server/test.crt
	rm -f rpc/jsonrpc/server/test.key
.PHONY: clean_certs

###############################################################################
###                  Formatting, linting, and vetting                       ###
###############################################################################

format:
	find . -name '*.go' -type f -not -path "*.git*" -not -name '*.pb.go' -not -name '*pb_test.go' | xargs gofmt -w -s
	find . -name '*.go' -type f -not -path "*.git*" -not -name '*.pb.go' -not -name '*pb_test.go' | xargs golines -w
	find . -name '*.go' -type f -not -path "*.git*"  -not -name '*.pb.go' -not -name '*pb_test.go' | xargs goimports -w -local ${REPO_NAME}
.PHONY: format

# Exact version, kept identical to the `version:` in .github/workflows/lint.yml
# and to the golangci-lint requirement in go.mod, so local and CI lint agree
# (a floating minor lets the two drift onto different formatter builds).
GOLANGCI_LINT_VERSION ?= v2.15.0
GOLANGCI_LINT := $(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

# Override for stable/stacked PR targets.
LINT_BASE ?= $(shell git rev-parse --verify --quiet refs/remotes/origin/dev >/dev/null && echo origin/dev)

# What CI enforces: findings on lines this branch changed. The repository carries
# several hundred pre-existing findings, so an unfiltered run can never exit 0 --
# use `make lint-all` to see those.
lint:
	@test -n "$(LINT_BASE)" || { \
		echo "make lint: no development branch found; run 'git fetch origin' or set LINT_BASE=origin/<branch>."; \
		exit 1; }
	@echo "--> Running linter (new findings vs $(LINT_BASE))"
	@git rev-parse --verify --quiet "$(LINT_BASE)^{commit}" >/dev/null || { \
		echo "make lint: base ref '$(LINT_BASE)' not found."; \
		echo "  fetch it with 'git fetch origin', or pick another: make lint LINT_BASE=origin/<branch>"; \
		exit 1; }
	@git merge-base "$(LINT_BASE)" HEAD >/dev/null 2>&1 || { \
		echo "make lint: no common history with '$(LINT_BASE)' -- shallow clone?"; \
		echo "  deepen it with 'git fetch --unshallow'"; \
		exit 1; }
	$(GOLANGCI_LINT) run --timeout 10m --new-from-rev="$(LINT_BASE)"
.PHONY: lint

lint-all:
	@echo "--> Running linter (whole repository, including pre-existing findings)"
	$(GOLANGCI_LINT) run --timeout 10m
.PHONY: lint-all

# Covers every package, including those the Test workflow skips for having no
# tests: `go test` vets only what it builds, so those are otherwise unchecked.
# `go build` is deliberately absent -- vet typechecks in order to analyse, so it
# reports compile errors too and adding build would only advertise coverage this
# gate does not separately have.
vet:
	@echo "--> Running go vet"
	$(GO) vet ./...
.PHONY: vet

vulncheck:
	@echo "--> Running vulnerability scanner"
	python3 scripts/govulncheck-gate.py .github/govulncheck-allowlist.txt -- \
		go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 -format json ./...
.PHONY: vulncheck

DESTINATION = ./index.html.md

###############################################################################
###                           Documentation                                 ###
###############################################################################
MDBOOK ?= mdbook
DOCS_SOURCE_REF ?= $(shell git rev-parse HEAD)

prepare-docs:
	python3 scripts/prepare-docs.py --source-ref "$(DOCS_SOURCE_REF)"
.PHONY: prepare-docs

build-docs: prepare-docs
	$(MDBOOK) build book
	python3 scripts/check-docs.py book/book
.PHONY: build-docs

serve-docs: prepare-docs
	$(MDBOOK) serve book
.PHONY: serve-docs

###############################################################################
###                            Docker image                                 ###
###############################################################################

docker: build-docker
.PHONY: docker

build-docker:
	docker buildx build \
		--load \
		--cache-from=type=registry,ref=dashpay/tenderdash:buildcache-deps \
		--label=tendermint \
		--tag="dashpay/tenderdash" \
		-f DOCKER/Dockerfile .
.PHONY: build-docker


###############################################################################
###                                Mocks                                    ###
###############################################################################

mockery:
	./scripts/mockery_generate.sh
.PHONY: mockery

###############################################################################
###                               Metrics                                   ###
###############################################################################

metrics: testdata-metrics
	go generate -run="scripts/metricsgen" ./...
.PHONY: metrics

	# By convention, the go tool ignores subdirectories of directories named
	# 'testdata'. This command invokes the generate command on the folder directly
	# to avoid this.
testdata-metrics:
	ls ./scripts/metricsgen/testdata | xargs -I{} go generate -run="scripts/metricsgen" ./scripts/metricsgen/testdata/{}
.PHONY: testdata-metrics

###############################################################################
###                       Local testnet using docker                        ###
###############################################################################

# Build linux binary on other platforms
build-linux:
	GOOS=linux $(MAKE) build
.PHONY: build-linux

build-docker-localnode:
	@cd networks/local && make
.PHONY: build-docker-localnode

# Runs `make build TENDERMINT_BUILD_OPTIONS=cleveldb` from within an Amazon
# Linux (v2)-based Docker build container in order to build an Amazon
# Linux-compatible binary. Produces a compatible binary at ./build/tendermint
build_c-amazonlinux:
	$(MAKE) -C ./DOCKER build_amazonlinux_buildimage
	docker run --rm -it -v `pwd`:/tendermint dashpay/tenderdash:build_c-amazonlinux
.PHONY: build_c-amazonlinux

# Run a 4-node testnet locally
localnet-start: localnet-stop build-docker-localnode
	@if ! [ -f build/node0/config/genesis.json ]; then docker run --rm -v $(CURDIR)/build:/tendermint:Z dashpay/tenderdash testnet --config /etc/tendermint/config-template.toml --o . --starting-ip-address 192.167.10.2; fi
	docker compose up
.PHONY: localnet-start

# Stop testnet
localnet-stop:
	docker compose down
.PHONY: localnet-stop

# Build hooks for dredd, to skip or add information on some steps
build-contract-tests-hooks:
	go build -mod=readonly $(BUILD_FLAGS) -o build/contract_tests ./cmd/contract_tests
.PHONY: build-contract-tests-hooks

# Run a nodejs tool to test endpoints against a localnet
# The command takes care of starting and stopping the network
# prerequisites: build-contract-tests-hooks build-linux
# the two build commands were not added to let this command run from generic containers or machines.
# The binaries should be built beforehand
contract-tests:
	dredd
.PHONY: contract-tests

clean:
	rm -rf $(CURDIR)/artifacts/ $(BUILDDIR)/

build-reproducible:
	docker rm latest-build || true
	docker run --volume=$(CURDIR):/sources:ro \
		--env TARGET_PLATFORMS='linux/amd64 linux/arm64 darwin/amd64' \
		--env APP=tendermint \
		--env COMMIT=$(shell git rev-parse --short=8 HEAD) \
		--env VERSION=$(shell git describe --tags) \
		--name latest-build cosmossdk/rbuilder:latest
	docker cp -a latest-build:/home/builder/artifacts/ $(CURDIR)/
.PHONY: build-reproducible

# Implements test splitting and running. This is pulled directly from
# the github action workflows for better local reproducibility.

GO_TEST_FILES != find $(CURDIR) -name "*_test.go"

# default to four splits by default
NUM_SPLIT ?= 4

$(BUILDDIR):
	mkdir -p $@

# The format statement filters out all packages that don't have tests.
# Note we need to check for both in-package tests (.TestGoFiles) and
# out-of-package tests (.XTestGoFiles).
$(BUILDDIR)/packages.txt:$(GO_TEST_FILES) $(BUILDDIR)
	go list -f "{{ if (or .TestGoFiles .XTestGoFiles) }}{{ .ImportPath }}{{ end }}" ./... | sort > $@

split-test-packages:$(BUILDDIR)/packages.txt
	split -d -n l/$(NUM_SPLIT) $< $<.
test-group-%:split-test-packages
	cat $(BUILDDIR)/packages.txt.$* | xargs go test -mod=readonly -timeout=5m -race -coverprofile=$(BUILDDIR)/$*.profile.out
