# The gateway image of the zebra-rs spike: zebra-rs built from source (the
# gateway-pe feature is newer than the last nightly package), without FRR, plus
# the tools the e2e tests need. make zebra-image builds it (~10 min the first
# time, cached afterwards). Upstream has no Cargo.lock: the dependencies are not pinned.
FROM rust:1-trixie AS build
ARG ZEBRA_RS_COMMIT
RUN apt-get update -qq && apt-get install -y -qq protobuf-compiler libpam0g-dev git
RUN git init -q /src && cd /src \
 && git fetch -q --depth 1 https://github.com/zebra-rs/zebra-rs ${ZEBRA_RS_COMMIT} \
 && git checkout -q FETCH_HEAD
WORKDIR /src
RUN cargo build --release -j 16 -p zebra-rs -p vtyctl

FROM debian:trixie-slim
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends \
      iproute2 iputils-ping nftables tcpdump iperf3 procps libpam0g tini wget netcat-openbsd \
 && rm -rf /var/lib/apt/lists/* \
 && ln -s /usr/bin/tini /sbin/tini 2>/dev/null || true
COPY --from=build /src/target/release/zebra-rs /src/target/release/vtyctl /usr/bin/
COPY --from=build /src/zebra-rs/yang /usr/share/zebra-rs/yang
