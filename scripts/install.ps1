#!/usr/bin/env pwsh
<#
.SYNOPSIS
    TaskHub 统一安装脚本（Windows PowerShell 版，与 scripts/install.sh 功能对齐）。
.EXAMPLE
    .\scripts\install.ps1 -Architects all -Executors all
    .\scripts\install.ps1 -Architects codex,antigravity -WithCodexBridge -DryRun
#>
[CmdletBinding()]
param(
    [switch]$DryRun,
    [string]$Architects = '',
    [string]$Executors = '',
    [switch]$WithCodexBridge
)

$ErrorActionPreference = 'Stop'

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$HomeDir = $HOME
if ([string]::IsNullOrWhiteSpace([string]$HomeDir)) {
    throw 'HOME 未设置，无法确定安装目录。'
}

$BinDir = Join-Path $HomeDir '.local\bin'
$BinPath = Join-Path $BinDir 'taskhub.exe'
$PluginLink = Join-Path $HomeDir '.gemini\config\plugins\plan-and-verify'
$PluginSrc = Join-Path $RepoRoot 'plugins\antigravity'
$DshSkillLink = Join-Path $HomeDir '.dsh\skills\taskhub'
$DshSkillSrc = Join-Path $RepoRoot 'dsh-kit\skills\taskhub'
$BridgeDir = Join-Path $RepoRoot 'plugins\dsh-taskhub-bridge'
$ExecInstaller = Join-Path $PSScriptRoot 'install-executors.ps1'

$ArchitectsSet = -not [string]::IsNullOrWhiteSpace($Architects)
$ExecutorsSet = -not [string]::IsNullOrWhiteSpace($Executors)

function Resolve-HomeRelativePath {
    param([string]$TildePath)
    $rel = $TildePath -replace '^~[\\/]', ''
    $rel = $rel -replace '/', '\'
    return Join-Path $HomeDir $rel
}

# 解析并校验 architect-kit/adapters/*.json
$SelectedAdapters = @()
if ($ArchitectsSet) {
    $AdapterDir = Join-Path $RepoRoot 'architect-kit\adapters'
    if (-not (Test-Path -LiteralPath $AdapterDir -PathType Container)) {
        throw "未找到架构师适配器目录：$AdapterDir"
    }
    $AdapterMap = @{}
    $AdapterOrder = New-Object System.Collections.Generic.List[string]
    foreach ($file in (Get-ChildItem -LiteralPath $AdapterDir -Filter '*.json' | Sort-Object Name)) {
        $data = Get-Content -LiteralPath $file.FullName -Raw -Encoding UTF8 | ConvertFrom-Json
        $aid = if ($data.architect_id) { [string]$data.architect_id } else { $file.BaseName }
        $aid = $aid.Trim()
        if (-not $AdapterMap.ContainsKey($aid)) { $AdapterMap[$aid] = $data }
        if (-not $AdapterMap.ContainsKey($file.BaseName)) { $AdapterMap[$file.BaseName] = $data }
        if (-not $AdapterOrder.Contains($aid)) { [void]$AdapterOrder.Add($aid) }
    }

    $rawArch = $Architects.Trim()
    if ($rawArch -eq 'all') {
        $wanted = @($AdapterOrder)
    } else {
        $wanted = @($rawArch -split ',' | ForEach-Object { $_.Trim() } | Where-Object { $_ -ne '' })
    }
    if ($wanted.Count -eq 0) {
        [Console]::Error.WriteLine('错误：-Architects 列表为空；用法 -Architects <csv|all>')
        exit 2
    }

    $seen = @{}
    foreach ($name in $wanted) {
        if (-not $AdapterMap.ContainsKey($name)) {
            $avail = ($AdapterOrder | Sort-Object) -join ', '
            [Console]::Error.WriteLine("错误：不支持的架构师 `"$name`"；可用适配器：$avail")
            exit 2
        }
        $data = $AdapterMap[$name]
        $aid = ([string]$data.architect_id).Trim()
        if ($seen.ContainsKey($aid)) { continue }
        $seen[$aid] = $true
        if ($null -eq $data.skill_target -or $null -eq $data.mcp_config) {
            throw "适配器 $name 缺少 skill_target 或 mcp_config"
        }
        $SelectedAdapters += $data
    }
}

# 合并 -Executors 与 -WithCodexBridge
$EffectiveExecutors = ''
if ($ExecutorsSet -and $WithCodexBridge) {
    $EffectiveExecutors = "$Executors,codex"
} elseif ($ExecutorsSet) {
    $EffectiveExecutors = $Executors
} elseif ($WithCodexBridge) {
    $EffectiveExecutors = 'codex'
}

function Show-NextSteps {
    Write-Host ''
    Write-Host '下一步：'
    if (-not $ArchitectsSet) {
        Write-Host '  1) 安装并启用 DSH 桥接插件（按当前宿主 profile 选择）：'
        Write-Host ('     dsh plugin --profile web add "' + $BridgeDir + '"')
        Write-Host ('     dsh plugin --profile desktop add "' + $BridgeDir + '"')
        Write-Host '     注意：dsh plugin add 仅写入 dependencies；还需在 %USERPROFILE%\.dsh\profiles\<profile>\package.json'
        Write-Host '     的 dsh.profile.bundles 数组中加入 "dsh-taskhub-bridge"（或在 DSH 插件管理页启用）。'
    } else {
        Write-Host '  已按 architect-kit/adapters/*.json 挂载所选架构师适配器：'
        foreach ($ad in $SelectedAdapters) {
            $mcp = $ad.mcp_config
            Write-Host ("  - $($ad.architect_id) ($($ad.display_name)): MCP -> $($mcp.config_path) (strategy=$($mcp.strategy), server=$($mcp.server_name))")
        }
    }
    Write-Host '  2) 若 %USERPROFILE%\.local\bin 尚未加入 PATH，请先加入；然后启动本地 Web 看板：'
    Write-Host '     taskhub ui'
    Write-Host ('     # 或直接执行 "' + $BinPath + '" ui')
    Write-Host '  3) 打开 http://127.0.0.1:7420 ，按需配置企业微信推送并查看在线执行器状态。'
}

if ($DryRun) {
    Write-Host '[dry-run] 不会创建或修改任何文件'
    Write-Host "[dry-run] 将编译当前平台 taskhub 并安装到 $BinPath"
    if ($ArchitectsSet) {
        foreach ($ad in $SelectedAdapters) {
            $target = Resolve-HomeRelativePath ([string]$ad.skill_target.path)
            $src = Join-Path $RepoRoot (([string]$ad.skill_target.source) -replace '/', '\')
            Write-Host "[dry-run] 架构师适配器 $($ad.architect_id)（$($ad.display_name)，event_loop_mode=$($ad.event_loop_mode)）"
            Write-Host "[dry-run]   将创建/替换目录联接 $target -> $src（kind=$($ad.skill_target.kind)）"
            Write-Host "[dry-run]   MCP 接入：$($ad.mcp_config.config_path)（strategy=$($ad.mcp_config.strategy)，server=$($ad.mcp_config.server_name)）"
        }
    } else {
        Write-Host "[dry-run] 将创建/替换插件联接 $PluginLink -> $PluginSrc"
        Write-Host "[dry-run] 将创建/替换执行端 Skill 联接 $DshSkillLink -> $DshSkillSrc"
    }
    if (-not [string]::IsNullOrWhiteSpace($EffectiveExecutors)) {
        & $ExecInstaller -Executors $EffectiveExecutors -DryRun
        if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    }
    Show-NextSteps
    exit 0
}

function Assert-SafeJunction {
    param([string]$TargetPath, [string]$Label)
    $existing = Get-Item -LiteralPath $TargetPath -Force -ErrorAction SilentlyContinue
    if ($null -ne $existing) {
        $isReparse = (($existing.Attributes -band [System.IO.FileAttributes]::ReparsePoint) -ne 0)
        if (-not $isReparse) {
            throw "$TargetPath 已存在且不是软链/目录联接；为保护现有内容已中止。请先手工移走或备份该路径后重试。"
        }
        Write-Host "==> 将替换已有${Label}联接：$TargetPath -> $($existing.Target)"
    }
}

function Set-DirectoryJunction {
    param([string]$LinkPath, [string]$SourcePath, [string]$Label)
    $parent = Split-Path -Parent $LinkPath
    New-Item -ItemType Directory -Force -Path $parent | Out-Null
    $existing = Get-Item -LiteralPath $LinkPath -Force -ErrorAction SilentlyContinue
    if ($null -ne $existing) {
        [System.IO.Directory]::Delete($LinkPath, $false)
    }
    New-Item -ItemType Junction -Path $LinkPath -Target $SourcePath | Out-Null
    Write-Host "==> 已创建${Label}联接：$LinkPath -> $SourcePath"
}

if (-not (Get-Command go -ErrorAction SilentlyContinue)) { throw '未找到 go 命令，请先安装 Go 并加入 PATH。' }

$existingBin = Get-Item -LiteralPath $BinPath -Force -ErrorAction SilentlyContinue
if ($null -ne $existingBin) {
    if (($existingBin.Attributes -band [System.IO.FileAttributes]::Directory) -ne 0) {
        throw "$BinPath 已存在且是目录，请先手工移走后再安装。"
    }
    if (($existingBin.Attributes -band [System.IO.FileAttributes]::ReparsePoint) -ne 0) {
        throw "$BinPath 已存在且是软链/目录联接，请先手工移走后再安装。"
    }
}

# 前置检查所有目标联接
if ($ArchitectsSet) {
    foreach ($ad in $SelectedAdapters) {
        $src = Join-Path $RepoRoot (([string]$ad.skill_target.source) -replace '/', '\')
        if (-not (Test-Path -LiteralPath $src -PathType Container)) {
            throw "未找到适配器 $($ad.architect_id) 的源目录：$src"
        }
        $target = Resolve-HomeRelativePath ([string]$ad.skill_target.path)
        Assert-SafeJunction -TargetPath $target -Label "架构师 $($ad.architect_id)"
    }
} else {
    if (-not (Test-Path -LiteralPath $PluginSrc -PathType Container)) { throw "未找到插件目录：$PluginSrc" }
    if (-not (Test-Path -LiteralPath $DshSkillSrc -PathType Container)) { throw "未找到执行端 Skill 目录：$DshSkillSrc" }
    Assert-SafeJunction -TargetPath $PluginLink -Label '插件'
    Assert-SafeJunction -TargetPath $DshSkillLink -Label 'DSH 执行端 Skill'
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

New-Item -ItemType Directory -Force -Path $BinDir | Out-Null
$tmpBin = Join-Path $BinDir ('.taskhub.tmp.' + [Guid]::NewGuid().ToString('N') + '.exe')
try {
    Push-Location (Join-Path $RepoRoot 'core')
    try {
        Write-Host '==> 编译当前平台 taskhub...'
        & go build -trimpath -ldflags $LdFlags -o $tmpBin ./cmd/taskhub
        if ($LASTEXITCODE -ne 0) {
            throw "go build 失败 (exit $LASTEXITCODE)"
        }
    } finally {
        Pop-Location
    }
    if (-not (Test-Path -LiteralPath $tmpBin)) {
        throw "构建产物不存在：$tmpBin"
    }
    Move-Item -LiteralPath $tmpBin -Destination $BinPath -Force
    $tmpBin = $null
    Write-Host "==> 已安装 $BinPath"
} finally {
    if ($null -ne $tmpBin -and (Test-Path -LiteralPath $tmpBin)) {
        Remove-Item -LiteralPath $tmpBin -Force -ErrorAction SilentlyContinue
    }
}

if ($ArchitectsSet) {
    foreach ($ad in $SelectedAdapters) {
        $src = Join-Path $RepoRoot (([string]$ad.skill_target.source) -replace '/', '\')
        $target = Resolve-HomeRelativePath ([string]$ad.skill_target.path)
        Set-DirectoryJunction -LinkPath $target -SourcePath $src -Label "架构师 $($ad.architect_id)"
    }
} else {
    Set-DirectoryJunction -LinkPath $PluginLink -SourcePath $PluginSrc -Label '插件'
    Set-DirectoryJunction -LinkPath $DshSkillLink -SourcePath $DshSkillSrc -Label 'DSH 执行端 Skill'
}

if (-not [string]::IsNullOrWhiteSpace($EffectiveExecutors)) {
    & $ExecInstaller -Executors $EffectiveExecutors
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
}

Show-NextSteps
