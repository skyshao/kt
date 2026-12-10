#!/usr/bin/env bash
# ============================================================================
# 构建 kt 静态二进制（CGO_ENABLED=0，零运行依赖，兼容任意国产化/主流 Linux）
# ============================================================================
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

REV="$(git rev-parse --short HEAD 2>/dev/null || echo dev)"
LDFLAGS="-s -w -X main.gitRev=${REV}"

mkdir -p dist

echo "==> 编译 dist/kt-linux-amd64"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -buildvcs=false -trimpath -ldflags="${LDFLAGS}" -o dist/kt-linux-amd64 ./cmd/kt

echo "==> 编译 dist/kt-linux-arm64"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -buildvcs=false -trimpath -ldflags="${LDFLAGS}" -o dist/kt-linux-arm64 ./cmd/kt

HOST_OS="$(uname -s 2>/dev/null | tr '[:upper:]' '[:lower:]')"
HOST_ARCH="$(uname -m 2>/dev/null)"
case "${HOST_ARCH}" in
  x86_64|amd64)  HOST_ARCH="amd64" ;;
  aarch64|arm64) HOST_ARCH="arm64" ;;
esac

if [[ "${1:-}" == "--install-bin" ]]; then
  mkdir -p bin
  if [[ -f "dist/kt-${HOST_OS}-${HOST_ARCH}" ]]; then
    cp "dist/kt-${HOST_OS}-${HOST_ARCH}" bin/kt
    chmod +x bin/kt
    echo "==> 已安装本机入口二进制 bin/kt (${HOST_OS}/${HOST_ARCH})"
  fi
fi

(
  cd dist
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum kt-linux-amd64 kt-linux-arm64 > SHA256SUMS.txt
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 kt-linux-amd64 kt-linux-arm64 > SHA256SUMS.txt
  fi
)

echo "==> 构建完成："
ls -lh dist/kt-linux-* dist/SHA256SUMS.txt 2>/dev/null || ls -lh dist/
