FROM golang:1.26.10-alpine AS build
ARG CN_MIRROR=1
WORKDIR /src
COPY . .
RUN if [ "$CN_MIRROR" = "1" ]; then export GOPROXY="https://goproxy.cn|https://proxy.golang.org|direct"; fi \
    && go mod tidy \
    && CGO_ENABLED=0 go build -o /out/auth .

FROM alpine:3.20
RUN apk add --no-cache wget
COPY --from=build /out/auth /auth
EXPOSE 8080
ENTRYPOINT ["/auth"]
