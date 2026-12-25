# This is a multi-stage Dockerfile.
# * base - base dependencies that rarely change
# * deps - branch-dependent dependencies
# * compile - builds final binaries
# * image - creates final image of minimal size

ARG ALPINE_VERSION=3.24
ARG GOLANG_VERSION=1.27.5

#######################################
# STAGE 0: build the BLS library      #
#######################################
# dash-pkc builds with Bazel, which does not run on Alpine, so it is built here, natively on the
# build platform (no emulation), for the musl target of the image's platform and copied into the
# Alpine stages.
FROM --platform=${BUILDPLATFORM} debian:trixie-slim AS dashpkc

ARG TARGETARCH

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN dpkg --add-architecture "${TARGETARCH}" && \
    apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates curl git gcc libc6-dev clang llvm python3 "musl-dev:${TARGETARCH}" && \
    rm -rf /var/lib/apt/lists/*

ARG BAZELISK_VERSION=v1.27.0
RUN curl -fsSL -o /usr/local/bin/bazel \
      "https://github.com/bazelbuild/bazelisk/releases/download/${BAZELISK_VERSION}/bazelisk-linux-$(dpkg --print-architecture)" && \
    chmod +x /usr/local/bin/bazel && \
    curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs | \
      sh -s -- -y --profile minimal --default-toolchain none
ENV PATH="/root/.cargo/bin:${PATH}"

WORKDIR /src/tenderdash
COPY third_party/base-sdk ./third_party/base-sdk
COPY third_party/build_crsdk.py ./third_party/
# Clang compiles the C parts against Debian's musl for the target; base-sdk's Bazel takes the
# compiler and its flags from CC_<triple> and CFLAGS_<triple>.
RUN case "${TARGETARCH}" in \
      amd64) arch=x86_64 platform=linux_x86_64_musl ;; \
      arm64) arch=aarch64 platform=linux_arm64_musl ;; \
      *) echo "unsupported architecture ${TARGETARCH}" >&2; exit 1 ;; \
    esac && \
    triple="${arch}-unknown-linux-musl" && \
    key="$(echo "${triple}" | tr - _)" && \
    export "CC_${key}=clang --target=${arch}-linux-musl" && \
    export "CFLAGS_${key}=-nostdinc -isystem $(clang -print-resource-dir)/include -isystem /usr/include/${arch}-linux-musl" && \
    RUST_TARGETS="${triple}" ./third_party/build_crsdk.py \
      //pkgs/pkc/ffi/c:dashpkc /opt/dash-pkc --platforms="//bazel:${platform}"

#################################
# STAGE 1: install dependencies #
#################################
FROM golang:${GOLANG_VERSION}-alpine${ALPINE_VERSION} AS base

RUN apk update && \
    apk upgrade && \
    apk --no-cache add bash git sudo build-base pkgconf libpcap-dev leveldb-dev && \
    rm -rf /var/cache/apk/*

# The BLS library, where the Makefile's pkg-config path finds it. The root
# .dockerignore keeps any local build out of the later `COPY . .`.
COPY --from=dashpkc /opt/dash-pkc /src/tenderdash/third_party/dash-pkc

#####################################
# STAGE 2: install golang libraries #
#####################################
FROM base AS deps

WORKDIR /src/tenderdash

# Fetch dependencies separately (for layer caching)
COPY go.mod go.sum ./
RUN go mod download

#########################
# STAGE 3: BUILD SOURCE #
#########################
FROM deps AS compile

WORKDIR /src/tenderdash

# Copy Tenderdash source
COPY . .

# The BLS library was built from the copied submodule, which must be at the commit this tree records
# beside go.mod; a stale checkout would link a library the Go bindings do not match.
RUN if git rev-parse --git-dir >/dev/null 2>&1; then \
      status="$(git submodule status third_party/base-sdk)" && \
      case "${status}" in \
        " "*) ;; \
        *) echo "third_party/base-sdk is not at the recorded commit: ${status}" >&2; exit 1 ;; \
      esac; \
    fi

ARG TENDERMINT_BUILD_OPTIONS=tenderdash
ARG GOOS=linux
ARG VERSION

RUN if [ -n "$VERSION" ]; then make build-binary VERSION="$VERSION"; else make build-binary; fi && \
    make build_abcidump && \
    go clean && go clean -cache -fuzzcache -testcache -modcache

########################
# STAGE 4: FINAL IMAGE #
########################
FROM alpine:${ALPINE_VERSION} AS image

LABEL maintainer="developers@dash.org"

# Tenderdash will be looking for the genesis file in /tenderdash/config/genesis.json
# (unless you change `genesis_file` in config.toml). You can put your config.toml and
# private validator file into /tenderdash/config.
#
# The /tenderdash/data dir is used by tenderdash to store state.
ENV TMHOME=/tenderdash

# OS environment setup
# Set user right away for determinism, create directory for persistence and give our user ownership
# jq and curl used for extracting `pub_key` from private validator while
# deploying tenderdash with Kubernetes. It is nice to have bash so the users
# could execute bash commands.

RUN apk update && \
    apk upgrade && \
    apk --no-cache add curl jq bash libsodium-dev libstdc++ libpcap && \
    rm -rf /var/cache/apk/*

# Create tmuser with UID=100 and GID=1000
#
# For backward compatibility, we need to run tenderdash as UID 100 (the
# default UID used in previous tenderdash docker images). However, UID 100
# is often already taken by other system users (e.g., klogd in Alpine 3.21).
# Therefore, we delete any existing user with UID 100 and reassign that UID to
# our tmuser. We create a dedicated group tmuser with GID 1000
RUN addgroup --gid 1000 tmuser && \
    run_user="$(awk -F: '$3==100{print $1; exit}' /etc/passwd)" && \
    if [ -n "$run_user" ]; then deluser "$run_user"; fi && \
    adduser -u 100 -S -G tmuser tmuser -h "$TMHOME"


# Run the container with tmuser by default. (UID=100, GID=1000)
USER tmuser

WORKDIR $TMHOME

# p2p, rpc and prometheus port
EXPOSE 26656 26657 26660

STOPSIGNAL SIGTERM

COPY --from=compile /src/tenderdash/build/tenderdash /src/tenderdash/build/abcidump /usr/bin/

# You can overwrite these before the first run to influence
# config.json and genesis.json. Additionally, you can override
# CMD to add parameters to `tenderdash node`.
ENV PROXY_APP=kvstore MONIKER=dockernode CHAIN_ID=dockerchain ABCI=""

COPY ./DOCKER/docker-entrypoint.sh /usr/local/bin/

ENTRYPOINT ["docker-entrypoint.sh"]
CMD ["start"]

# Expose the data directory as a volume since there's mutable state in there
VOLUME [ "$TMHOME" ]
