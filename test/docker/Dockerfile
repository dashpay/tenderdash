FROM golang:1.27.5

# Grab deps (jq, hexdump, xxd, killall)
RUN apt-get update && \
  apt-get install -y --no-install-recommends \
  jq bsdmainutils vim-common psmisc netcat curl sudo llvm pkg-config python3 && \
  curl -fsSL -o /usr/local/bin/bazel \
    "https://github.com/bazelbuild/bazelisk/releases/download/v1.27.0/bazelisk-linux-$(dpkg --print-architecture)" && \
  chmod +x /usr/local/bin/bazel && \
  curl --proto '=https' --tlsv1.2 -sSf -o /tmp/rustup-init.sh https://sh.rustup.rs && \
  sh /tmp/rustup-init.sh -y --profile minimal --default-toolchain none && \
  rm /tmp/rustup-init.sh
ENV PATH="/root/.cargo/bin:${PATH}"

# Setup tendermint repo
ENV REPO $GOPATH/src/github.com/dashevo/tenderdash
ENV GOBIN $GOPATH/bin
WORKDIR $REPO

# Copy in the code
# TODO: rewrite to only copy Makefile & other files?
COPY . $REPO

# Install the vendored dependencies
# docker caching prevents reinstall on code change!
RUN make tools

# install ABCI CLI
RUN make build-bls install_abci

# install Tendermint
RUN make install

RUN tenderdash testnet \
  --config $REPO/test/docker/config-template.toml \
  --node-dir-prefix="mach" \
  --v=4 \
  --populate-persistent-peers=false \
  --o=$REPO/test/p2p/data

# Now copy in the code
# NOTE: this will overwrite whatever is in vendor/
COPY . $REPO

# expose the volume for debugging
VOLUME $REPO

EXPOSE 26656
EXPOSE 26657
