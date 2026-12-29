#!/usr/bin/env pwsh
[CmdletBinding()]
param(
    [string]$OutDir = ''
)

$ErrorActionPreference = 'Stop'

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$CoreDir = Join-Path $RepoRoot 'core'

if ([string]::IsNullOrWhiteSpace($OutDir)) {
    $DistDir = Join-Path $RepoRoot 'dist'
} elseif ([System.IO.Path]::IsPathRooted($OutDir)) {
    $DistDir = $OutDir
} else {
    $DistDir = Join-Path (Get-Location).Path $OutDir
}
$DistDir = [System.IO.Path]::GetFullPath($DistDir)

if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
    throw '未找到 go 命令，请先安装 Go 并加入 PATH。'
}

if ([string]::IsNullOrWhiteSpace($env:GOPROXY)) {
    $env:GOPROXY = 'https://goproxy.cn,https://goproxy.io,direct'
}
if ([string]::IsNullOrWhiteSpace($env:GOSUMDB)) {
    $env:GOSUMDB = 'sum.golang.google.cn'
}
$env:CGO_ENABLED = '0'

$VersionFile = Join-Path $RepoRoot 'VERSION'
if (-not (Test-Path -LiteralPath $VersionFile -PathType Leaf)) {
    throw "未找到版本文件：$VersionFile"
}
$BuildVersion = (Get-Content -LiteralPath $VersionFile -Raw).Trim()
if ([string]::IsNullOrWhiteSpace($BuildVersion)) {
    throw "VERSION 文件为空：$VersionFile"
}
$BuildCommit = 'unknown'
try {
    $resolvedCommit = & git -C $RepoRoot rev-parse --short HEAD 2>$null
    if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace($resolvedCommit)) {
        $BuildCommit = $resolvedCommit.Trim()
    }
} catch {
    $BuildCommit = 'unknown'
}
$LdFlags = "-X github.com/744855705/agent-taskhub/core/internal/daemon.Version=$BuildVersion -X github.com/744855705/agent-taskhub/core/internal/daemon.Commit=$BuildCommit"

New-Item -ItemType Directory -Force -Path $DistDir | Out-Null

$targets = @(
    @{ GOOS = 'linux';   GOARCH = 'amd64'; File = 'taskhub-linux-amd64' },
    @{ GOOS = 'windows'; GOARCH = 'amd64'; File = 'taskhub-windows-amd64.exe' },
    @{ GOOS = 'darwin';  GOARCH = 'arm64'; File = 'taskhub-darwin-arm64' },
    @{ GOOS = 'darwin';  GOARCH = 'amd64'; File = 'taskhub-darwin-amd64' }
)

Push-Location $CoreDir
try {
    foreach ($target in $targets) {
        $env:GOOS = $target.GOOS
        $env:GOARCH = $target.GOARCH
        $outFile = Join-Path $DistDir $target.File
        Write-Host "==> 编译 $($target.GOOS)/$($target.GOARCH) -> $outFile"
        & go build -trimpath -ldflags $LdFlags -o $outFile ./cmd/taskhub
        if ($LASTEXITCODE -ne 0) {
            throw "go build 失败：$($target.GOOS)/$($target.GOARCH) (exit $LASTEXITCODE)"
        }
        if (-not (Test-Path -LiteralPath $outFile) -or (Get-Item -LiteralPath $outFile).Length -le 0) {
            throw "构建产物不存在或为空：$outFile"
        }
    }
} finally {
    Pop-Location
    Remove-Item Env:GOOS -ErrorAction SilentlyContinue
    Remove-Item Env:GOARCH -ErrorAction SilentlyContinue
}

$hashLines = foreach ($target in $targets) {
    $filePath = Join-Path $DistDir $target.File
    $hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $filePath).Hash.ToLowerInvariant()
    "$hash  $($target.File)"
}
$checksumPath = Join-Path $DistDir 'SHA256SUMS.txt'
$checksumContent = (($hashLines -join "`n") + "`n")
[System.IO.File]::WriteAllText($checksumPath, $checksumContent, [System.Text.Encoding]::ASCII)

Write-Host "构建完成：$DistDir"
Write-Host "校验清单：$checksumPath"
