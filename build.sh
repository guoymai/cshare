#!/usr/bin/env bash
# 交叉编译 cshare 的多平台单文件二进制到 dist/，并生成 dist/manifest.json（供 cshare upgrade 发布使用）
# 需要 Go 1.22+（本机用 /Users/ymguo/.workbuddy/toolchains/go/bin/go）
set -euo pipefail
cd "$(dirname "$0")"
GO=${GO:-go}
mkdir -p dist
export CGO_ENABLED=0

VERSION=${CSHARE_VERSION:-0.8.3}
COMMIT=$(git rev-parse --short HEAD 2>/dev/null || echo unknown)
if [ -n "$(git status --porcelain 2>/dev/null || true)" ]; then COMMIT="$COMMIT-dirty"; fi
BUILD_TIME=$(date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS="-s -w -X cshare/internal/proto.Version=$VERSION -X cshare/internal/proto.Commit=$COMMIT -X cshare/internal/proto.BuildTime=$BUILD_TIME"

FILES=()
build() {
  local os=$1 arch=$2 out=$3
  echo "  build $os/$arch -> dist/$out"
  GOOS=$os GOARCH=$arch "$GO" build -trimpath -ldflags "$LDFLAGS" -o "dist/$out" .
  FILES+=("$out:$os:$arch")
}

build darwin  amd64 cshare-darwin-amd64
build darwin  arm64 cshare-darwin-arm64
build windows amd64 cshare-windows-amd64.exe
build linux   amd64 cshare-linux-amd64
build linux   arm64 cshare-linux-arm64

sha() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}
size() { wc -c < "$1" | tr -d ' '; }

echo "  manifest -> dist/manifest.json (v$VERSION, $COMMIT)"
{
  printf '{\n'
  printf '  "version": "%s",\n' "$VERSION"
  printf '  "commit": "%s",\n' "$COMMIT"
  printf '  "build_time": "%s",\n' "$BUILD_TIME"
  printf '  "files": [\n'
  n=${#FILES[@]}
  i=0
  for spec in "${FILES[@]}"; do
    IFS=: read -r out os arch <<<"$spec"
    sum=$(sha "dist/$out")
    sz=$(size "dist/$out")
    i=$((i + 1))
    if [ "$i" -lt "$n" ]; then sep=","; else sep=""; fi
    printf '    {"os": "%s", "arch": "%s", "sha256": "%s", "size": %s, "name": "%s"}%s\n' "$os" "$arch" "$sum" "$sz" "$out" "$sep"
  done
  printf '  ]\n}\n'
} > dist/manifest.json

echo
ls -lh dist
echo
file dist/* 2>/dev/null || true
