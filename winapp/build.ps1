# 构建 cshare Windows 管理面板与安装包（在 Windows 上运行，需要 Go 1.22+）
#
#   .\winapp\build.ps1                 # 构建 dist/cshare-panel.exe + cshare-cli.exe，并编译安装包
#   .\winapp\build.ps1 -SkipInstaller  # 只构建两个 exe
#
# 版本号取自 internal/proto/proto.go 的 Version（可用环境变量 CSHARE_VERSION 覆盖），
# 通过 -ldflags 注入 Version / Commit / BuildTime，与 build.sh 产出的其他平台二进制一致；
# 同时刷新 dist/manifest.json 的 windows/amd64 条目，便于 cshare upgrade --from-dir dist 发布。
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

$version = $env:CSHARE_VERSION
if (-not $version) {
    # Prefer the version published in dist/manifest.json (build.sh stamps it
    # there); fall back to internal/proto/proto.go's default Version.
    $manifestRaw = Join-Path $root "dist\manifest.json"
    if (Test-Path $manifestRaw) {
        try {
            $mv = (Get-Content $manifestRaw -Raw | ConvertFrom-Json).version
            if ($mv) { $version = "$mv".Trim() }
        } catch { }
    }
}
if (-not $version) {
    $proto = Get-Content (Join-Path $root "internal\proto\proto.go") -Raw
    if ($proto -match 'Version\s*=\s*"([^"]+)"') { $version = $Matches[1] } else { $version = "0.0.0" }
}
$commit = (& git rev-parse --short HEAD 2>$null)
if (-not $commit) { $commit = "unknown" }
$commit = "$commit".Trim()
$buildTime = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
$ldflags = "-s -w -X cshare/internal/proto.Version=$version -X cshare/internal/proto.Commit=$commit -X cshare/internal/proto.BuildTime=$buildTime"
Write-Host "==> 版本 v$version ($commit, $buildTime)"

$env:CGO_ENABLED = "0"
Write-Host "==> 构建 cshare-cli.exe（服务端/节点共用 CLI）"
& $Go build -trimpath -ldflags $ldflags -o (Join-Path $dist "cshare-cli.exe") .
if ($LASTEXITCODE -ne 0) { throw "cshare-cli 构建失败" }
Copy-Item (Join-Path $dist "cshare-cli.exe") (Join-Path $dist "cshare-windows-amd64.exe") -Force

Write-Host "==> 构建 cshare-panel.exe（Windows 管理面板）"
& $Go build -trimpath -ldflags "$ldflags -H=windowsgui" -o (Join-Path $dist "cshare-panel.exe") ./winapp
if ($LASTEXITCODE -ne 0) { throw "cshare-panel 构建失败" }

# 刷新 dist/manifest.json 中 windows/amd64 的 sha256 与大小（其余平台条目保留上游构建结果）
$manifestPath = Join-Path $dist "manifest.json"
if (Test-Path $manifestPath) {
    $manifest = Get-Content $manifestPath -Raw | ConvertFrom-Json
    $winExe = Join-Path $dist "cshare-windows-amd64.exe"
    $sha = (Get-FileHash $winExe -Algorithm SHA256).Hash.ToLowerInvariant()
    $sz = (Get-Item $winExe).Length
    $found = $false
    foreach ($f in $manifest.files) {
        if ($f.os -eq "windows" -and $f.arch -eq "amd64") {
            $f.sha256 = $sha
            $f.size = $sz
            $f.name = "cshare-windows-amd64.exe"
            $found = $true
        }
    }
    if (-not $found) {
        $manifest.files = @($manifest.files) + [pscustomobject]@{ os = "windows"; arch = "amd64"; sha256 = $sha; size = $sz; name = "cshare-windows-amd64.exe" }
    }
    $manifest | ConvertTo-Json -Depth 6 | Set-Content -Path $manifestPath -Encoding utf8
    Write-Host "==> 已更新 dist\manifest.json 的 windows/amd64 条目（sha256=$($sha.Substring(0,12))…）"
}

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
& $iscc "/DMyAppVersion=$version" (Join-Path $root "winapp\installer\cshare.iss")
if ($LASTEXITCODE -ne 0) { throw "安装包编译失败" }

Get-ChildItem $dist -Filter "cshare-*.exe" | Select-Object Name, Length | Format-Table -AutoSize