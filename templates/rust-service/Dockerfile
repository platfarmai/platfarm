FROM rust:1-alpine AS build
ARG CN_MIRROR=1
RUN if [ "$CN_MIRROR" = "1" ]; then \
      sed -i 's/dl-cdn.alpinelinux.org/mirrors.tuna.tsinghua.edu.cn/g' /etc/apk/repositories; \
      printf '[source.crates-io]\nreplace-with = "tuna"\n[source.tuna]\nregistry = "sparse+https://mirrors.tuna.tsinghua.edu.cn/crates.io-index/"\n' \
         > "$CARGO_HOME/config.toml"; \
    fi \
    && apk add --no-cache musl-dev
WORKDIR /src
COPY . .
RUN cargo build --release --bins

FROM alpine:3.20
RUN apk add --no-cache wget
COPY --from=build /src/target/release/server /server
COPY --from=build /src/target/release/contract-test /contract-test
EXPOSE 8080
ENTRYPOINT ["/server"]
