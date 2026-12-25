#!/usr/bin/env pwsh
[CmdletBinding()]
param(
    [switch]$DryRun
)

$ErrorActionPreference = 'Stop'

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$HomeDir = $HOME
if ([string]::IsNullOrWhiteSpace([string]$HomeDir)) { throw 'HOME 未设置，无法确定安装目录。' }

$BinDir = Join-Path $HomeDir '.local\bin'
$BinPath = Join-Path $BinDir 'taskhub.exe'
$PluginLink = Join-Path $HomeDir '.gemini\config\plugins\plan-and-verify'
$PluginSrc = Join-Path $RepoRoot 'plugins\antigravity'
$DshSkillLink = Join-Path $HomeDir '.dsh\skills\taskhub'
$DshSkillSrc = Join-Path $RepoRoot 'dsh-kit\skills\taskhub'
$BridgeDir = Join-Path $RepoRoot 'plugins\dsh-taskhub-bridge'

function Show-NextSteps {
    Write-Host ''
    Write-Host '下一步：'
    Write-Host '  1) 安装并启用桥接插件（按当前宿主 profile 选择，可同时安装）：'
    Write-Host '     # Web profile：'
    Write-Host ('     dsh plugin --profile web add "' + $BridgeDir + '"')
    Write-Host '     # Desktop profile（须先启动 Desktop 一次初始化、用菜单「管理 dsh 命令…」安装内置 dsh、并从托盘完全退出 Desktop 后执行）：'
    Write-Host ('     dsh plugin --profile desktop add "' + $BridgeDir + '"')
    Write-Host '     注意：dsh plugin add 仅写入 dependencies；还需在对应 %USERPROFILE%\.dsh\profiles\<profile>\package.json'
    Write-Host '     的 dsh.profile.bundles 数组中加入 "dsh-taskhub-bridge"（或在 DSH 插件管理页启用）才会挂载生效。'
    Write-Host '  2) 若 %USERPROFILE%\.local\bin 尚未加入 PATH，请先加入；然后启动本地 Web 看板：'
    Write-Host '     taskhub ui'
    Write-Host ('     # 或直接执行 "' + $BinPath + '" ui')
    Write-Host '  3) 打开 http://127.0.0.1:7420 ，在推送/绑定页配置单向企业微信机器人并发送测试消息。'
}

if ($DryRun) {
    Write-Host '[dry-run] 不会创建或修改任何文件'
    Write-Host "[dry-run] 将编译当前平台 taskhub 并安装到 $BinPath"
    Write-Host "[dry-run] 将创建/替换插件联接 $PluginLink -> $PluginSrc"
    Write-Host "[dry-run] 将创建/替换执行端 Skill 联接 $DshSkillLink -> $DshSkillSrc"
    Show-NextSteps
    exit 0
}

if (-not (Get-Command go -ErrorAction SilentlyContinue)) { throw '未找到 go 命令，请先安装 Go 并加入 PATH。' }
if (-not (Test-Path -LiteralPath $PluginSrc -PathType Container)) { throw "未找到插件目录：$PluginSrc" }
if (-not (Test-Path -LiteralPath $DshSkillSrc -PathType Container)) { throw "未找到执行端 Skill 目录：$DshSkillSrc" }
$existingBin = Get-Item -LiteralPath $BinPath -Force -ErrorAction SilentlyContinue
if ($null -ne $existingBin) {
    if (($existingBin.Attributes -band [System.IO.FileAttributes]::Directory) -ne 0) {
        throw "$BinPath 已存在且是目录，请先手工移走后再安装。"
    }
    if (($existingBin.Attributes -band [System.IO.FileAttributes]::ReparsePoint) -ne 0) {
        throw "$BinPath 已存在且是软链/目录联接，请先手工移走后再安装。"
    }
}

$existingLink = Get-Item -LiteralPath $PluginLink -Force -ErrorAction SilentlyContinue
if ($null -ne $existingLink) {
    $isReparsePoint = (($existingLink.Attributes -band [System.IO.FileAttributes]::ReparsePoint) -ne 0)
    if (-not $isReparsePoint) {
        throw "$PluginLink 已存在且不是软链/目录联接；为保护现有内容已中止。请先手工移走或备份该路径后重试。"
    }
    Write-Host "==> 将替换已有插件联接：$PluginLink -> $($existingLink.Target)"
}

$existingSkillLink = Get-Item -LiteralPath $DshSkillLink -Force -ErrorAction SilentlyContinue
if ($null -ne $existingSkillLink) {
    $isSkillReparsePoint = (($existingSkillLink.Attributes -band [System.IO.FileAttributes]::ReparsePoint) -ne 0)
    if (-not $isSkillReparsePoint) {
        throw "$DshSkillLink 已存在且不是软链/目录联接；为保护现有内容已中止。请先手工移走或备份该路径后重试。"
    }
    Write-Host "==> 将替换已有执行端 Skill 联接：$DshSkillLink -> $($existingSkillLink.Target)"
}

if ([string]::IsNullOrWhiteSpace($env:GOPROXY)) {
    $env:GOPROXY = 'https://goproxy.cn,https://goproxy.io,direct'
}
if ([string]::IsNullOrWhiteSpace($env:GOSUMDB)) {
    $env:GOSUMDB = 'sum.golang.google.cn'
}
$env:CGO_ENABLED = '0'

New-Item -ItemType Directory -Force -Path $BinDir | Out-Null
$tmpBin = Join-Path $BinDir ('.taskhub.tmp.' + [Guid]::NewGuid().ToString('N') + '.exe')
try {
    Push-Location (Join-Path $RepoRoot 'core')
    try {
        Write-Host '==> 编译当前平台 taskhub...'
        & go build -trimpath -o $tmpBin ./cmd/taskhub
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

$pluginParent = Split-Path -Parent $PluginLink
New-Item -ItemType Directory -Force -Path $pluginParent | Out-Null
if ($null -ne $existingLink) {
    if (($existingLink.Attributes -band [System.IO.FileAttributes]::Directory) -ne 0) {
        [System.IO.Directory]::Delete($PluginLink, $false)
    } else {
        [System.IO.File]::Delete($PluginLink)
    }
    Write-Host "==> 已移除旧插件联接 $PluginLink"
}
New-Item -ItemType Junction -Path $PluginLink -Target $PluginSrc | Out-Null
Write-Host "==> 已创建插件联接 $PluginLink -> $PluginSrc"

$skillParent = Split-Path -Parent $DshSkillLink
New-Item -ItemType Directory -Force -Path $skillParent | Out-Null
if ($null -ne $existingSkillLink) {
    if (($existingSkillLink.Attributes -band [System.IO.FileAttributes]::Directory) -ne 0) {
        [System.IO.Directory]::Delete($DshSkillLink, $false)
    } else {
        [System.IO.File]::Delete($DshSkillLink)
    }
    Write-Host "==> 已移除旧执行端 Skill 联接 $DshSkillLink"
}
New-Item -ItemType Junction -Path $DshSkillLink -Target $DshSkillSrc | Out-Null
Write-Host "==> 已创建执行端 Skill 联接 $DshSkillLink -> $DshSkillSrc"

Show-NextSteps
