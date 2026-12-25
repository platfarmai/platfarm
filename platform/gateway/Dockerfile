FROM rust:1.94-slim-bookworm AS builder
ARG CN_MIRROR=0
WORKDIR /src

RUN if [ "$CN_MIRROR" = "1" ]; then \
      sed -i 's|deb.debian.org|mirrors.tuna.tsinghua.edu.cn|g' /etc/apt/sources.list.d/debian.sources 2>/dev/null || true; \
    fi && \
    apt-get update && apt-get install -y --no-install-recommends cmake make g++ pkg-config \
    && rm -rf /var/lib/apt/lists/*

# Cache dependencies cleanly before copying full source
COPY Cargo.toml Cargo.lock ./
RUN mkdir -p src && echo "fn main() {}" > src/main.rs && cargo build --release --locked && rm -rf src

COPY src ./src
RUN touch src/main.rs && cargo build --release --locked

FROM debian:bookworm-slim
ARG CN_MIRROR=0
RUN if [ "$CN_MIRROR" = "1" ]; then \
      sed -i 's|deb.debian.org|mirrors.tuna.tsinghua.edu.cn|g' /etc/apt/sources.list.d/debian.sources 2>/dev/null || true; \
    fi && \
    apt-get update && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --no-create-home --shell /usr/sbin/nologin pf

COPY --from=builder /src/target/release/pf-gateway /usr/local/bin/pf-gateway

USER pf

ENV PF_GATEWAY_CONFIG=/kong/kong.yml \
    PF_GATEWAY_LISTEN=0.0.0.0:8000 \
    PF_GATEWAY_ADMIN_LISTEN=127.0.0.1:8001 \
    RUST_LOG=info

EXPOSE 8000
HEALTHCHECK --interval=5s --timeout=3s --retries=10 CMD ["/usr/local/bin/pf-gateway", "health"]
ENTRYPOINT ["/usr/local/bin/pf-gateway"]
