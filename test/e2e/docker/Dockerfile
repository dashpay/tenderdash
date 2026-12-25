## Stage 1 and 2 is copied from /DOCKER/Dockerfile

ARG ALIPNE_VERSION=3.24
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
FROM golang:${GOLANG_VERSION}-alpine${ALIPNE_VERSION} AS base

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

###########################
# STAGE 2a: INSTALL DELVE #
###########################
# This is a separate stage to "go clean" unneeded deps and optimize space
FROM deps AS delve

RUN go install github.com/go-delve/delve/cmd/dlv@latest && \
    go clean -cache -fuzzcache -testcache -modcache && \
    rm -fr /usr/local/go

#########################
# STAGE 3: BUILD SOURCE #
#########################
FROM deps AS e2e

WORKDIR /src/tenderdash

# Install DLV debugger
ENV DEBUG=""
COPY --from=delve /go/bin/dlv /go/bin/dlv

LABEL maintainer="developers@dash.org"

# Tenderdash will be looking for the genesis file in /tenderdash/config/genesis.json
# (unless you change `genesis_file` in config.toml). You can put your config.toml and
# private validator file into /tenderdash/config.
#
# The /tenderdash/data dir is used by tenderdash to store state.
ENV TMHOME=/tenderdash

# Copy Tenderdash source
COPY . .
COPY test/e2e/docker/entrypoint* /usr/bin/

RUN cd test/e2e && make node && cp build/node /usr/bin/app && \
    go clean && go clean -cache -fuzzcache -testcache -modcache

# Set up runtime directory. We don't use a separate runtime image since we need
# e.g. leveldb and rocksdb which are already installed in the build image.
WORKDIR /tenderdash
VOLUME /tenderdash
ENV TMHOME=/tenderdash
ENV GOTRACEBACK=crash

EXPOSE 26656 26657 26660 6060
ENTRYPOINT ["/usr/bin/entrypoint"]
CMD ["start"]
STOPSIGNAL SIGTERM
