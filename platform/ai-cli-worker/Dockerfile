# Stage 1: 编译纯 Go 守护进程（负责按需安装 CLI、WebSocket 真 PTY 交互终端与串行任务调度）
FROM golang:1.26.10-alpine AS build
ARG CN_MIRROR=1
WORKDIR /src
ENV GOTOOLCHAIN=auto
COPY go.mod go.sum* ./
RUN if [ "$CN_MIRROR" = "1" ]; then export GOPROXY="https://goproxy.cn,https://proxy.golang.org,direct"; fi \
    && go mod download
COPY . .
RUN if [ "$CN_MIRROR" = "1" ]; then export GOPROXY="https://goproxy.cn,https://proxy.golang.org,direct"; fi \
    && go mod tidy \
    && CGO_ENABLED=0 go build -o /out/ai-cli-worker .

# Stage 2: 极简 Node 22 运行底座（不预装臃肿全家桶；CLI 按需安装在独立持久化卷 /data/cli，升级容器零丢失）
FROM node:22-bookworm-slim
ARG CN_MIRROR=1

RUN if [ "$CN_MIRROR" = "1" ] && [ -f /etc/apt/sources.list.d/debian.sources ]; then \
      sed -i 's/deb.debian.org/mirrors.ustc.edu.cn/g' /etc/apt/sources.list.d/debian.sources; \
    fi \
    && apt-get update && apt-get install -y --no-install-recommends \
      bash \
      ca-certificates \
      curl \
      git \
      jq \
      procps \
      ripgrep \
    && rm -rf /var/lib/apt/lists/*

RUN mkdir -p \
      /data/cli/npm-global/bin \
      /data/cli/local/bin \
      /data/cli/profiles/.local/bin \
      /data/cli/profiles/.claude \
      /data/cli/profiles/.codex \
      /data/cli/profiles/.gemini/antigravity-cli \
      /data/cli/profiles/.grok \
      /data/cli/workspace \
      /tmp/ai-cli-runs \
    && chown -R node:node /data/cli /tmp/ai-cli-runs

COPY --from=build /out/ai-cli-worker /usr/local/bin/ai-cli-worker

USER node
WORKDIR /data/cli/workspace

ENV NODE_ENV=production \
    CLI_STORE_DIR=/data/cli \
    NPM_CONFIG_PREFIX=/data/cli/npm-global \
    HOME=/data/cli/profiles \
    CLAUDE_CONFIG_DIR=/data/cli/profiles/.claude \
    CODEX_HOME=/data/cli/profiles/.codex \
    WORK_ROOT=/tmp/ai-cli-runs \
    PATH="/data/cli/npm-global/bin:/data/cli/local/bin:/data/cli/profiles/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
    PORT=8080

EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/ai-cli-worker"]
