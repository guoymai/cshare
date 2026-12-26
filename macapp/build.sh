#!/usr/bin/env bash
# 构建 cshare-topbar.app（macOS 菜单栏常驻应用，内置 Go master 二进制）并打包 dmg
# 产物: macapp/build/cshare-topbar.app 与 dist/cshare-macos.dmg
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$(pwd)
OUT="$ROOT/macapp/build"
APP="$OUT/cshare-topbar.app"
rm -rf "$OUT"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources" "$OUT/tmp"

echo "[1/5] swiftc 编译菜单栏 app"
swiftc -O -swift-version 5 -target x86_64-apple-macosx13.0 macapp/main.swift -o "$OUT/tmp/CshareTopbar-x86_64"
if swiftc -O -swift-version 5 -target arm64-apple-macosx13.0 macapp/main.swift -o "$OUT/tmp/CshareTopbar-arm64" 2>/dev/null; then
    lipo -create "$OUT/tmp/CshareTopbar-x86_64" "$OUT/tmp/CshareTopbar-arm64" -output "$APP/Contents/MacOS/CshareTopbar"
else
    cp "$OUT/tmp/CshareTopbar-x86_64" "$APP/Contents/MacOS/CshareTopbar"
fi
chmod +x "$APP/Contents/MacOS/CshareTopbar"

echo "[2/5] 内置 master 二进制（Go，lipo 成 universal）"
lipo -create "$ROOT/dist/cshare-darwin-amd64" "$ROOT/dist/cshare-darwin-arm64" \
    -output "$APP/Contents/Resources/cshare"
chmod +x "$APP/Contents/Resources/cshare"

echo "[3/5] Info.plist + 图标 + ad-hoc 签名"
cp macapp/Info.plist "$APP/Contents/Info.plist"
cp macapp/cshare.icns "$APP/Contents/Resources/cshare.icns"
codesign --force --deep --sign - "$APP" >/dev/null

echo "[4/5] 打包 dmg"
STAGE="$OUT/dmg"
mkdir -p "$STAGE"
cp -R "$APP" "$STAGE/"
ln -s /Applications "$STAGE/Applications"
hdiutil create -volname "cshare" -srcfolder "$STAGE" -ov -format UDZO "$ROOT/dist/cshare-macos.dmg" >/dev/null

echo "[5/5] 完成"
file "$APP/Contents/MacOS/CshareTopbar" "$APP/Contents/Resources/cshare"
ls -lh "$ROOT/dist/cshare-macos.dmg"
