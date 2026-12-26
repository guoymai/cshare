#!/usr/bin/env bash
# 构建 cshare.app（macOS 菜单栏应用，内置 Go CLI）并打包 dmg
# 产物: macapp/build/cshare.app 与 dist/cshare-macos.dmg
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$(pwd)
OUT="$ROOT/macapp/build"
APP="$OUT/cshare.app"
rm -rf "$OUT"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources" "$OUT/tmp"

echo "[1/5] swiftc 编译菜单栏 app"
swiftc -O -swift-version 5 -target x86_64-apple-macosx13.0 macapp/main.swift -o "$OUT/tmp/cshare-x86_64"
if swiftc -O -swift-version 5 -target arm64-apple-macosx13.0 macapp/main.swift -o "$OUT/tmp/cshare-arm64" 2>/dev/null; then
    lipo -create "$OUT/tmp/cshare-x86_64" "$OUT/tmp/cshare-arm64" -output "$APP/Contents/MacOS/cshare"
else
    cp "$OUT/tmp/cshare-x86_64" "$APP/Contents/MacOS/cshare"
fi
chmod +x "$APP/Contents/MacOS/cshare"

echo "[2/5] 内置 CLI（Go 二进制，lipo 成 universal）"
lipo -create "$ROOT/dist/cshare-darwin-amd64" "$ROOT/dist/cshare-darwin-arm64" \
    -output "$APP/Contents/Resources/cshare-cli"
chmod +x "$APP/Contents/Resources/cshare-cli"

echo "[3/5] Info.plist + ad-hoc 签名"
cp macapp/Info.plist "$APP/Contents/Info.plist"
codesign --force --deep --sign - "$APP" >/dev/null

echo "[4/5] 打包 dmg"
STAGE="$OUT/dmg"
mkdir -p "$STAGE"
cp -R "$APP" "$STAGE/"
ln -s /Applications "$STAGE/Applications"
hdiutil create -volname "cshare" -srcfolder "$STAGE" -ov -format UDZO "$ROOT/dist/cshare-macos.dmg" >/dev/null

echo "[5/5] 完成"
file "$APP/Contents/MacOS/cshare" "$APP/Contents/Resources/cshare-cli"
ls -lh "$ROOT/dist/cshare-macos.dmg"
