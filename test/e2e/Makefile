ROOT_PATH := $(abspath $(lastword $(MAKEFILE_LIST)/../../../))

all: docker generator runner tests

CGO_ENABLED ?= 1

# The BLS bindings find dash-pkc through pkg-config; run `make build-bls` in
# the repository root first.
DASHPKC_PREFIX ?= $(ROOT_PATH)/third_party/dash-pkc
export PKG_CONFIG_PATH := $(abspath $(DASHPKC_PREFIX))/lib/pkgconfig$(if $(PKG_CONFIG_PATH),:$(PKG_CONFIG_PATH))

GO := CGO_ENABLED=$(CGO_ENABLED) go

docker:
	docker buildx build \
		$(BUILDX_OPTIONS) \
		--cache-from=type=registry,ref=dashpay/tenderdash:buildcache-deps \
		--load \
		--tag tenderdash/e2e-node \
		-f docker/Dockerfile ../..

node:
	GOTRACEBACK=crash $(GO) build -gcflags="all=-N -l" -o build/node -tags deadlock ./node

e2e/app/compile:
	docker run --rm -it --entrypoint "/src/tenderdash/test/e2e/entrypoint.sh" -w "/src/tenderdash/test/e2e" -v $(ROOT_PATH)/test/e2e:/src/tenderdash/test/e2e tenderdash/e2e-node

runner/simple: runner tests e2e/app/compile
	./build/runner -f networks/simple.toml

runner/dashcore: runner tests e2e/app/compile
	./build/runner -f networks/dashcore.toml

runner/rotate: runner tests e2e/app/compile
	./build/runner -f networks/rotate.toml

runner/blocksync-slow-apply: runner tests e2e/app/compile
	./build/runner -f networks/blocksync-slow-apply.toml

generator:
	$(GO) build -o build/generator ./generator

runner:
	$(GO) build -o build/runner ./runner

tests:
	$(GO) test -o build/tests ./tests

.PHONY: all docker generator runner tests node
