FROM golang:1.26.10-alpine AS build
ARG CN_MIRROR=1
WORKDIR /src
ENV GOTOOLCHAIN=auto
COPY . .
RUN if [ "$CN_MIRROR" = "1" ]; then export GOPROXY="https://goproxy.cn|https://proxy.golang.org|direct"; fi \
    && go mod tidy \
    && CGO_ENABLED=0 go build -o /out/server . \
    && CGO_ENABLED=0 go build -o /out/contract-test ./tests/contract

FROM alpine:3.20
RUN apk add --no-cache wget
COPY --from=build /out/server /server
COPY --from=build /out/contract-test /contract-test
COPY service.yaml /.platfarm/plugin.yaml
EXPOSE 8080
ENTRYPOINT ["/server"]
