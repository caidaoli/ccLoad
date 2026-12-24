# ccLoad Docker镜像构建文件
# 多平台构建：使用 tonistiigi/xx 交叉编译，避免 QEMU 模拟
# syntax=docker/dockerfile:1.4

# ============================================
# 阶段1: 基础工具链 (与 TARGETPLATFORM 无关，可复用)
# ============================================
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS base

# 安装交叉编译工具链（这层很少变，缓存命中率高）
COPY --from=tonistiigi/xx:1.9.0 / /
RUN apk add --no-cache git ca-certificates tzdata clang lld

WORKDIR /app

# ============================================
# 阶段2: 依赖下载 (go.mod 不变就复用)
# ============================================
FROM base AS deps

# 设置Go模块代理
ENV GOPROXY=https://proxy.golang.org,direct

COPY go.mod go.sum ./
COPY third_party/gjson/go.mod third_party/gjson/
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

# ============================================
# 阶段3: 构建 (仅此处依赖 TARGETPLATFORM)
# ============================================
FROM deps AS builder

# 版本号参数（带默认值，更健壮）
ARG VERSION=dev
ARG COMMIT=unknown

# 配置目标平台的交叉编译工具链
ARG TARGETPLATFORM
RUN xx-apk add musl-dev gcc

# 复制源代码
COPY . .

# 静态编译
ENV CGO_ENABLED=0
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    BUILD_VERSION=${VERSION} && \
    BUILD_COMMIT=$(echo "${COMMIT}" | cut -c1-7) && \
    BUILD_TIME=$(date '+%Y-%m-%d %H:%M:%S %z') && \
    xx-go build \
    -tags sonic \
    -buildvcs=false \
    -trimpath \
    -ldflags="-s -w \
      -X ccLoad/internal/version.Version=${BUILD_VERSION} \
      -X ccLoad/internal/version.Commit=${BUILD_COMMIT} \
      -X 'ccLoad/internal/version.BuildTime=${BUILD_TIME}' \
      -X ccLoad/internal/version.BuiltBy=docker" \
    -o ccload . && \
    xx-verify ccload

FROM base AS cursor-bridge

ARG TARGETOS
ARG TARGETARCH
RUN apk add --no-cache curl
COPY scripts/fetch-cursor-sdk-bridge.sh /app/scripts/fetch-cursor-sdk-bridge.sh
COPY third_party/cursor-sdk-bridge/bridge.lock /app/third_party/cursor-sdk-bridge/bridge.lock
RUN /app/scripts/fetch-cursor-sdk-bridge.sh "${TARGETOS}" "${TARGETARCH}" /app/cursor-sdk-bridge

# ============================================
# 阶段4: 运行时镜像 (最小化)
# ============================================
FROM debian:bookworm-slim

# 安装运行时依赖
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates tzdata wget libstdc++6 libgcc-s1 && \
    rm -rf /var/lib/apt/lists/*

# 创建非root用户
RUN groupadd --gid 1001 ccload && \
    useradd --uid 1001 --gid ccload --no-create-home --shell /usr/sbin/nologin ccload

WORKDIR /app

# 从构建阶段复制（web资源已嵌入二进制）
COPY --from=builder /app/ccload .
COPY --from=cursor-bridge /app/cursor-sdk-bridge .
COPY third_party/cursor-sdk-bridge/v1.2.0/LICENSE /usr/share/licenses/cursor-sdk-bridge/LICENSE

# 创建数据目录并设置权限
RUN mkdir -p /app/data && \
    chown -R ccload:ccload /app

USER ccload

EXPOSE 8080

ENV PORT=8080 \
    SQLITE_PATH=/app/data/ccload.db \
    GIN_MODE=release \
    CCLOAD_CONTAINER=1

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -q -O /dev/null --tries=1 http://localhost:8080/health || exit 1

CMD ["./ccload"]
