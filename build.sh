#!/usr/bin/env bash
# 交叉编译 cshare 的多平台单文件二进制到 dist/
# 需要 Go 1.22+（本机用 /Users/guoym/.workbuddy/toolchains/go/bin/go）
set -euo pipefail
cd "$(dirname "$0")"
GO=${GO:-go}
mkdir -p dist
export CGO_ENABLED=0

build() {
  local os=$1 arch=$2 out=$3
  echo "  build $os/$arch -> dist/$out"
  GOOS=$os GOARCH=$arch "$GO" build -trimpath -ldflags "-s -w" -o "dist/$out" .
}

build darwin  amd64 cshare-darwin-amd64
build darwin  arm64 cshare-darwin-arm64
build windows amd64 cshare-windows-amd64.exe
build linux   amd64 cshare-linux-amd64

echo
ls -lh dist
echo
file dist/* 2>/dev/null || true
