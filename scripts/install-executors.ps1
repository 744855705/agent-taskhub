#!/usr/bin/env pwsh
<#
.SYNOPSIS
    独立安装 TaskHub v2.0 执行器（Windows PowerShell 版，与 scripts/install-executors.sh 行为一致）。
.EXAMPLE
    .\scripts\install-executors.ps1 -Executors codex
    .\scripts\install-executors.ps1 -Executors all -DryRun
#>
[CmdletBinding()]
param(
    [string]$Executors = 'all',
    [switch]$DryRun
)

$ErrorActionPreference = 'Stop'

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$HomeDir = $HOME
if ([string]::IsNullOrWhiteSpace([string]$HomeDir)) {
    throw 'HOME 未设置，无法确定安装目录。'
}

$RawTokens = @($Executors -split ',' | ForEach-Object { $_.Trim().ToLowerInvariant() } | Where-Object { $_ -ne '' })
if ($RawTokens.Count -eq 0) {
    [Console]::Error.WriteLine('错误：-Executors 不能为空（可选：dsh, codex, all）')
    exit 2
}

$InstallDsh = $false
$InstallCodex = $false
foreach ($token in $RawTokens) {
    switch ($token) {
        'all' {
            $InstallDsh = $true
            $InstallCodex = $true
        }
        'dsh' {
            $InstallDsh = $true
        }
        'codex' {
            $InstallCodex = $true
        }
        default {
            [Console]::Error.WriteLine("错误：不支持的执行器名称 '$token'（当前仅支持 dsh、codex、all）")
            exit 2
        }
    }
}

$BinDir = Join-Path $HomeDir '.local\bin'
$DshSkillLink = Join-Path $HomeDir '.dsh\skills\taskhub'
$DshSkillSrc = Join-Path $RepoRoot 'dsh-kit\skills\taskhub'
$DshBridgeDir = Join-Path $RepoRoot 'plugins\dsh-taskhub-bridge'

$CodexWrapperPath = Join-Path $BinDir 'codex-taskhub-bridge.cmd'
$CodexBinSrc = Join-Path $RepoRoot 'plugins\codex-taskhub-bridge\bin\codex-taskhub-bridge.mjs'
$CodexSkillLink = Join-Path $HomeDir '.codex\skills\taskhub-executor'
$CodexSkillSrc = Join-Path $RepoRoot 'executor-kit\skills\taskhub'

if ($DryRun) {
    Write-Host '[dry-run] 不会创建或修改任何文件'
    if ($InstallDsh) {
        Write-Host '[dry-run] 执行器 dsh：'
        Write-Host "[dry-run]   将创建/替换执行端 Skill 目录联接 $DshSkillLink -> $DshSkillSrc"
        Write-Host "[dry-run]   桥接插件目录：$DshBridgeDir"
    }
    if ($InstallCodex) {
        Write-Host '[dry-run] 执行器 codex：'
        Write-Host "[dry-run]   将生成命令包装器 $CodexWrapperPath -> $CodexBinSrc"
        Write-Host "[dry-run]   将创建/替换执行端 Skill 目录联接 $CodexSkillLink -> $CodexSkillSrc"
        Write-Host '[dry-run]   后台启动命令：codex-taskhub-bridge up'
    }
    exit 0
}

function Assert-SafeJunctionSlot {
    param(
        [string]$TargetPath,
        [string]$Label
    )
    $existing = Get-Item -LiteralPath $TargetPath -Force -ErrorAction SilentlyContinue
    if ($null -ne $existing) {
        $isReparse = (($existing.Attributes -band [System.IO.FileAttributes]::ReparsePoint) -ne 0)
        if (-not $isReparse) {
            throw "$TargetPath 已存在且不是软链/目录联接；为保护现有内容已中止。请先手工移走或备份后重试。"
        }
        Write-Host "==> 将替换已有${Label}联接：$TargetPath -> $($existing.Target)"
    }
}

function Install-DirectoryJunction {
    param(
        [string]$LinkPath,
        [string]$SourcePath,
        [string]$Label
    )
    $parent = Split-Path -Parent $LinkPath
    New-Item -ItemType Directory -Force -Path $parent | Out-Null
    $existing = Get-Item -LiteralPath $LinkPath -Force -ErrorAction SilentlyContinue
    if ($null -ne $existing) {
        [System.IO.Directory]::Delete($LinkPath, $false)
    }
    New-Item -ItemType Junction -Path $LinkPath -Target $SourcePath | Out-Null
    Write-Host "==> 已挂载${Label}联接：$LinkPath -> $SourcePath"
}

# 前置校验，避免半途写入
if ($InstallDsh) {
    if (-not (Test-Path -LiteralPath $DshSkillSrc -PathType Container)) {
        throw "未找到 DSH 执行端 Skill 目录：$DshSkillSrc"
    }
    Assert-SafeJunctionSlot -TargetPath $DshSkillLink -Label 'DSH 执行端 Skill'
}

if ($InstallCodex) {
    if (-not (Test-Path -LiteralPath $CodexBinSrc -PathType Leaf)) {
        throw "未找到 Codex 桥接脚本：$CodexBinSrc"
    }
    if (-not (Test-Path -LiteralPath $CodexSkillSrc -PathType Container)) {
        throw "未找到 Codex 执行端 Skill 目录：$CodexSkillSrc"
    }
    $existingWrapper = Get-Item -LiteralPath $CodexWrapperPath -Force -ErrorAction SilentlyContinue
    if ($null -ne $existingWrapper -and (($existingWrapper.Attributes -band [System.IO.FileAttributes]::Directory) -ne 0)) {
        throw "$CodexWrapperPath 已存在且是目录，请先手工移走后重试。"
    }
    Assert-SafeJunctionSlot -TargetPath $CodexSkillLink -Label 'Codex 执行端 Skill'
}

if ($InstallDsh) {
    Install-DirectoryJunction -LinkPath $DshSkillLink -SourcePath $DshSkillSrc -Label 'DSH 执行端 Skill'
}

if ($InstallCodex) {
    New-Item -ItemType Directory -Force -Path $BinDir | Out-Null
    $wrapperLines = @(
        '@echo off',
        'setlocal',
        ('node "' + $CodexBinSrc + '" %*')
    )
    Set-Content -LiteralPath $CodexWrapperPath -Value ($wrapperLines -join "`r`n") -Encoding ASCII
    Write-Host "==> 已写入命令包装器：$CodexWrapperPath"
    Install-DirectoryJunction -LinkPath $CodexSkillLink -SourcePath $CodexSkillSrc -Label 'Codex 执行端 Skill'
}

Write-Host ''
Write-Host '执行器安装完成！常用运维命令（三平台一致）：'
if ($InstallCodex) {
    Write-Host '  # 启动 / 查看 / 停止 Codex 执行器后台守护进程（需确保 %USERPROFILE%\.local\bin 已加入 PATH）：'
    Write-Host '  codex-taskhub-bridge up'
    Write-Host '  codex-taskhub-bridge status'
    Write-Host '  codex-taskhub-bridge down'
    Write-Host '  # 如需同时自动打开 Codex 桌面端（默认不自动打开，可手动启动）：'
    Write-Host '  codex-taskhub-bridge up --launch-app'
}
if ($InstallDsh) {
    Write-Host '  # DSH 桥接插件（按当前 profile 选择）：'
    Write-Host ('  dsh plugin --profile desktop add "' + $DshBridgeDir + '"')
    Write-Host ('  dsh plugin --profile web add "' + $DshBridgeDir + '"')
}
Write-Host '  # 查看当前全部在线执行器：'
Write-Host '  taskhub list-executors --online'
