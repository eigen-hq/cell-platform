# The cell's mail server, Stalwart (E-120), built from its source without
# the "enterprise" feature (E-204): the binary holds only Stalwart's AGPL
# code, none under its proprietary Enterprise License. Upstream's own image
# includes that code. `make mail-image` builds this for amd64 and arm64 and
# publishes it; images.lock pins the result by digest.
#
# Follows upstream's Dockerfile at the same commit: the compiler runs on the
# build machine's platform and cross-compiles, so nothing is emulated.
FROM --platform=$BUILDPLATFORM rust:1.100.1-slim-trixie@sha256:391b75c3f92c9be38199a8c5b93a4e05394f1b33e288aac99f327706f918a578 AS build
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -yq --no-install-recommends \
    build-essential libclang-19-dev g++-aarch64-linux-gnu g++-x86-64-linux-gnu
# Upstream links with full LTO, whose last step needs more than the 8 GB of a
# laptop's Docker. Thin LTO keeps optimizing across crates; with one job per
# core it still came close to 8 GB, so four jobs at a time.
ENV CARGO_TARGET_AARCH64_UNKNOWN_LINUX_GNU_LINKER=aarch64-linux-gnu-gcc \
    CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_LINKER=x86_64-linux-gnu-gcc \
    CARGO_PROFILE_RELEASE_LTO=thin \
    CARGO_BUILD_JOBS=4
ARG STALWART_COMMIT
ADD https://github.com/stalwartlabs/stalwart.git#${STALWART_COMMIT} /build
WORKDIR /build
ARG TARGETARCH
# Upstream's default features without "enterprise". The build stops when
# any crate in the graph still has the feature turned on.
RUN case "$TARGETARCH" in \
      arm64) target=aarch64-unknown-linux-gnu ;; \
      amd64) target=x86_64-unknown-linux-gnu ;; \
      *) echo "unsupported platform $TARGETARCH" >&2; exit 1 ;; \
    esac && \
    rustup target add "$target" && \
    set -- -p stalwart --locked --target "$target" --no-default-features --features "rocks keep exchange" && \
    cargo tree "$@" -e features >/tree.txt && \
    if grep -w enterprise /tree.txt; then echo "the enterprise feature is on" >&2; exit 1; fi && \
    cargo build --release "$@" && \
    mv "target/$target/release/stalwart" /stalwart

FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
LABEL org.opencontainers.image.source=https://github.com/eigen-hq/eigen-platform \
      org.opencontainers.image.licenses=AGPL-3.0-only
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -yq --no-install-recommends \
    ca-certificates curl libcap2-bin && \
    rm -rf /var/lib/apt/lists/* && \
    groupadd -r -g 2000 stalwart && \
    useradd -r -u 2000 -g 2000 -s /usr/sbin/nologin -M stalwart && \
    mkdir -p /etc/stalwart /var/lib/stalwart && \
    chown stalwart:stalwart /etc/stalwart /var/lib/stalwart
COPY --from=build --chmod=0755 /stalwart /usr/local/bin/stalwart
# The mail ports are below 1024 and the server runs as its own user.
RUN setcap 'cap_net_bind_service=+ep' /usr/local/bin/stalwart
USER stalwart
WORKDIR /var/lib/stalwart
ENTRYPOINT ["/usr/local/bin/stalwart"]
CMD ["--config", "/etc/stalwart/config.json"]
