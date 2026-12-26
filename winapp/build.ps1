# 构建 cshare Windows 管理面板与安装包（在 Windows 上运行，需要 Go 1.22+）
#
#   .\winapp\build.ps1                 # 构建 dist/cshare-panel.exe + cshare-cli.exe，并编译安装包
#   .\winapp\build.ps1 -SkipInstaller  # 只构建两个 exe
#
# 安装包由 Inno Setup 6 的 ISCC.exe 编译（https://jrsoftware.org/isinfo.php）。
# 修改 winapp/app.manifest 或 app.ico 后，需要重新生成资源：
#   cd winapp; rsrc -arch amd64 -manifest app.manifest -ico app.ico -o rsrc_windows_amd64.syso
param(
    [switch]$SkipInstaller,
    [string]$Go = "go"
)
$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

$dist = Join-Path $root "dist"
New-Item -ItemType Directory -Force -Path $dist | Out-Null

$env:CGO_ENABLED = "0"
Write-Host "==> 构建 cshare-cli.exe（服务端/节点共用 CLI）"
& $Go build -trimpath -ldflags "-s -w" -o (Join-Path $dist "cshare-cli.exe") .
if ($LASTEXITCODE -ne 0) { throw "cshare-cli 构建失败" }

Write-Host "==> 构建 cshare-panel.exe（Windows 管理面板）"
& $Go build -trimpath -ldflags "-s -w -H=windowsgui" -o (Join-Path $dist "cshare-panel.exe") ./winapp
if ($LASTEXITCODE -ne 0) { throw "cshare-panel 构建失败" }

if ($SkipInstaller) { return }

$iscc = @(
    (Get-Command iscc -ErrorAction SilentlyContinue | Select-Object -ExpandProperty Source -ErrorAction SilentlyContinue),
    (Join-Path $env:LOCALAPPDATA "Programs\Inno Setup 6\ISCC.exe"),
    "${env:ProgramFiles(x86)}\Inno Setup 6\ISCC.exe",
    (Join-Path $env:ProgramFiles "Inno Setup 6\ISCC.exe")
) | Where-Object { $_ -and (Test-Path $_) } | Select-Object -First 1
if (-not $iscc) {
    throw "未找到 Inno Setup 6（ISCC.exe）。请先安装：winget install JRSoftware.InnoSetup"
}

Write-Host "==> 编译安装包 dist\cshare-windows-setup.exe（ISCC: $iscc）"
& $iscc (Join-Path $root "winapp\installer\cshare.iss")
if ($LASTEXITCODE -ne 0) { throw "安装包编译失败" }

Get-ChildItem $dist -Filter "cshare-*.exe" | Select-Object Name, Length | Format-Table -AutoSize