#!/usr/bin/make -f

########################################
### Testing

PACKAGES=$(shell go list ./...)

BINDIR ?= $(GOPATH)/bin

## required to be run first by most tests
build_docker_test_image:
	docker build -t tester -f ./test/docker/Dockerfile .
.PHONY: build_docker_test_image

### coverage, app, persistence, and libs tests
test_cover:
	# run the go unit tests with coverage
	bash test/test_cover.sh
.PHONY: test_cover

test_apps:
	# run the app tests using bash
	# requires `abci-cli` and `tenderdash` binaries installed
	bash test/app/test.sh
.PHONY: test_apps

test_abci_apps:
	bash abci/tests/test_app/test.sh
.PHONY: test_abci_apps

test_abci_cli:
	# test the cli against the examples in the tutorial at:
	# ./docs/abci-cli.md
	# if test fails, update the docs ^
	@ bash abci/tests/test_cli/test.sh
.PHONY: test_abci_cli

test_integrations:
	make build_docker_test_image
	make tools
	make install
	make install_abci
	make test_cover
	make test_apps
	make test_abci_apps
	make test_abci_cli
	make test_libs
.PHONY: test_integrations

test_release:
	@go test -tags release $(PACKAGES)
.PHONY: test_release

test100:
	@for i in {1..100}; do make test; go clean -testcache; done
.PHONY: test100

vagrant_test:
	vagrant up
	vagrant ssh -c 'make test_integrations'
.PHONY: vagrant_test

### go tests
test:
	@echo "--> Running go test"
	$(GO) test -p 1 $(PACKAGES) -tags deadlock
.PHONY: test

test_verbose:
	@echo "--> Running go test"
	$(GO) test -p 1 -v $(PACKAGES)
.PHONY: test

test_race:
	@echo "--> Running go test --race"
	$(GO) test -p 1 -race $(PACKAGES)
.PHONY: test_race

test_race_verbose:
	@echo "--> Running go test --race"
	$(GO) test -p 1 -v -race $(PACKAGES)
.PHONY: test_race


test_deadlock:
	@echo "--> Running go test --deadlock"
	$(GO) test -p 1 -v  $(PACKAGES) -tags deadlock
.PHONY: test_race

# Runs the suite the way CI does. internal/consensus runs alone, after the rest:
# it takes the longest and has the most timing-sensitive tests.
# Force cached tests to run again with TEST_FLAGS=-count=1.
CONSENSUS_PACKAGE := github.com/dashpay/tenderdash/internal/consensus
test_ci:
	@status=0; \
	$(GO) test -race -timeout=5m $(TEST_FLAGS) $(filter-out $(CONSENSUS_PACKAGE),$(PACKAGES)) || status=1; \
	$(GO) test -race -timeout=5m $(TEST_FLAGS) $(CONSENSUS_PACKAGE) || status=1; \
	exit $$status
.PHONY: test_ci
