# syntax=docker/dockerfile:1

# Stage 1: 原生架构拉取 4 套免费商用开源中文字体（多架构构建仅下载一次并共享层缓存）
FROM --platform=$BUILDPLATFORM alpine:3.21 AS fonts

RUN apk add --no-cache curl python3

COPY deploy/scripts/download-fonts.sh /tmp/download-fonts.sh
RUN sh /tmp/download-fonts.sh --dir /bundled-fonts && \
    ls -lh /bundled-fonts/builtin

# Stage 2: 原生交叉编译纯 Go 标准库静态网关二进制（无需 QEMU 模拟编译）
FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS builder

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/

ARG TARGETOS=linux
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/ange-chrome ./cmd/ange-chrome

# Stage 3: 零 Shell 静态运行镜像（二进制约 10MB + 预置 /builtin-fonts 开源字体，启动流式自动同步）
FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=fonts /bundled-fonts/builtin /builtin-fonts
COPY --from=builder /out/ange-chrome /ange-chrome

USER 65534:65534
EXPOSE 8080 8443

ENTRYPOINT ["/ange-chrome"]
