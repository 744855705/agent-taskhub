#requires -Version 5.1
$ErrorActionPreference = 'Stop'

$Usage = @'
用法: scripts/build-release.ps1 [--targets <csv>] [--out-dir <目录>] [--version <版本>]

按端（taskhub-server）与按宿主（antigravity / dsh / codex / claude-code）构建独立发布压缩包：
  taskhub-server-<ver>-<os>-<arch>.(tar.gz|zip)
  taskhub-plugin-antigravity-<ver>-<os>-<arch>.(tar.gz|zip)
  taskhub-plugin-dsh-<ver>-<os>-<arch>.(tar.gz|zip)
  taskhub-plugin-codex-<ver>-<os>-<arch>.(tar.gz|zip)
  taskhub-plugin-claude-code-<ver>-<os>-<arch>.(tar.gz|zip)

每个压缩包内含对应二进制、manifest.json、INSTALL_FOR_AGENT.md 与宿主插件文件；
Linux / macOS 目标产出 .tar.gz，Windows 目标产出 .zip，并统一生成 SHA256SUMS.txt。
--targets 默认 linux/amd64,windows/amd64,darwin/arm64,darwin/amd64，可指定单平台加速验证，
例如 --targets linux/amd64。--out-dir 默认仓库根 dist/。
'@

function Fail([string]$Message) {
    [Console]::Error.WriteLine("错误：" + $Message)
    exit 1
}

function Write-Utf8NoBom([string]$Path, [string]$Content) {
    $encoding = New-Object System.Text.UTF8Encoding($false)
    [System.IO.File]::WriteAllText($Path, $Content, $encoding)
}

$TargetsRaw = 'linux/amd64,windows/amd64,darwin/arm64,darwin/amd64'
$OutDirArg = ''
$VersionArg = ''
$ShowHelp = $false
$parsedArgs = @($args)
for ($i = 0; $i -lt $parsedArgs.Count; $i++) {
    $arg = [string]$parsedArgs[$i]
    if ($arg -eq '--targets' -or $arg -eq '-Targets') {
        if ($i + 1 -ge $parsedArgs.Count) { Fail '--targets 需要一个逗号分隔的 os/arch 列表' }
        $TargetsRaw = [string]$parsedArgs[$i + 1]
        $i++
    } elseif ($arg -like '--targets=*') {
        $TargetsRaw = $arg.Substring('--targets='.Length)
    } elseif ($arg -eq '--out-dir' -or $arg -eq '-OutDir') {
        if ($i + 1 -ge $parsedArgs.Count) { Fail '--out-dir 需要一个目录参数' }
        $OutDirArg = [string]$parsedArgs[$i + 1]
        $i++
    } elseif ($arg -like '--out-dir=*') {
        $OutDirArg = $arg.Substring('--out-dir='.Length)
    } elseif ($arg -eq '--version' -or $arg -eq '-Version') {
        if ($i + 1 -ge $parsedArgs.Count) { Fail '--version 需要一个版本号' }
        $VersionArg = [string]$parsedArgs[$i + 1]
        $i++
    } elseif ($arg -like '--version=*') {
        $VersionArg = $arg.Substring('--version='.Length)
    } elseif ($arg -eq '-h' -or $arg -eq '--help') {
        $ShowHelp = $true
    } else {
        [Console]::Error.WriteLine("错误：未知参数 " + $arg)
        [Console]::Error.WriteLine($Usage)
        exit 2
    }
}
if ($ShowHelp) {
    Write-Host $Usage
    exit 0
}

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$CoreDir = Join-Path $RepoRoot 'core'
if ([string]::IsNullOrWhiteSpace($OutDirArg)) {
    $OutDir = Join-Path $RepoRoot 'dist'
} elseif ([System.IO.Path]::IsPathRooted($OutDirArg)) {
    $OutDir = $OutDirArg
} else {
    $OutDir = Join-Path (Get-Location).Path $OutDirArg
}
$OutDir = [System.IO.Path]::GetFullPath($OutDir)

if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
    Fail '未找到 go 命令，请先安装 Go 并加入 PATH。'
}
if (-not (Test-Path -LiteralPath $CoreDir -PathType Container)) {
    Fail "未找到 core 目录：$CoreDir"
}

if (-not [string]::IsNullOrWhiteSpace($VersionArg)) {
    $Version = $VersionArg.Trim()
} else {
    $VersionFile = Join-Path $RepoRoot 'VERSION'
    if (-not (Test-Path -LiteralPath $VersionFile -PathType Leaf)) {
        Fail "未找到版本文件：$VersionFile"
    }
    $Version = (Get-Content -LiteralPath $VersionFile -Raw).Trim()
}
if ([string]::IsNullOrWhiteSpace($Version)) {
    Fail '版本号为空。'
}

$BuildCommit = 'unknown'
try {
    $resolvedCommit = & git -C $RepoRoot rev-parse --short HEAD 2>$null
    if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace($resolvedCommit)) {
        $BuildCommit = ([string]$resolvedCommit).Trim()
    }
} catch {
    $BuildCommit = 'unknown'
}

if ([string]::IsNullOrWhiteSpace($env:GOPROXY)) {
    $env:GOPROXY = 'https://goproxy.cn,https://goproxy.io,direct'
}
if ([string]::IsNullOrWhiteSpace($env:GOSUMDB)) {
    $env:GOSUMDB = 'sum.golang.google.cn'
}
$env:CGO_ENABLED = '0'
$LdFlags = "-X github.com/744855705/agent-taskhub/core/internal/daemon.Version=$Version -X github.com/744855705/agent-taskhub/core/internal/daemon.Commit=$BuildCommit"

$requiredDirs = @(
    'plugins/antigravity',
    'plugins/dsh-taskhub-bridge',
    'dsh-kit/skills/taskhub',
    'plugins/codex-taskhub-bridge',
    'executor-kit/skills/taskhub',
    'architect-kit/core'
)
foreach ($rel in $requiredDirs) {
    if (-not (Test-Path -LiteralPath (Join-Path $RepoRoot $rel) -PathType Container)) {
        Fail ("缺少打包源目录 " + $rel)
    }
}

New-Item -ItemType Directory -Force -Path $OutDir | Out-Null
$BuildRoot = Join-Path ([System.IO.Path]::GetTempPath()) ("taskhub-release-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Force -Path $BuildRoot | Out-Null

function Copy-IntoStage([string]$Stage, [string]$RelPath) {
    $src = Join-Path $RepoRoot $RelPath
    if (-not (Test-Path -LiteralPath $src)) {
        throw ("缺少打包源路径：" + $RelPath)
    }
    $dest = Join-Path $Stage $RelPath
    $parent = Split-Path -Parent $dest
    if ($parent -and -not (Test-Path -LiteralPath $parent)) {
        New-Item -ItemType Directory -Force -Path $parent | Out-Null
    }
    Copy-Item -LiteralPath $src -Destination $dest -Recurse -Force
}

function Write-Manifest([string]$Path, [string]$PackageType, [string]$PackageName, [string]$HostName, [string]$Role, [string]$Binary, [object[]]$Files, [object]$MCPConfig, [string[]]$Contents) {
    $manifest = [ordered]@{
        package_type = $PackageType
        package_name = $PackageName
    }
    if (-not [string]::IsNullOrWhiteSpace($HostName)) {
        $manifest['host'] = $HostName
        $manifest['default_role'] = $Role
    }
    $manifest['version'] = $Version
    $manifest['os'] = $TargetOs
    $manifest['arch'] = $TargetArch
    $manifest['binary'] = $Binary
    $manifest['build_commit'] = $BuildCommit
    $manifest['created_at'] = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
    if ($null -ne $Files -and $Files.Count -gt 0) {
        $manifest['files'] = @($Files)
    }
    if ($null -ne $MCPConfig) {
        $manifest['mcp_config'] = $MCPConfig
    }
    $manifest['contents'] = @($Contents)
    $json = ($manifest | ConvertTo-Json -Depth 8)
    Write-Utf8NoBom $Path ($json + "`n")
}

$produced = New-Object System.Collections.Generic.List[string]

function New-Package([string]$Stage, [string]$BaseName) {
    $archive = Join-Path $OutDir ($BaseName + "." + $ext)
    if (Test-Path -LiteralPath $archive) {
        Remove-Item -Force -LiteralPath $archive
    }
    if ($ext -eq 'tar.gz') {
        & tar -czf $archive -C $Stage .
        if ($LASTEXITCODE -ne 0) {
            throw ("tar 打包失败：" + $archive)
        }
    } else {
        $items = @(Get-ChildItem -LiteralPath $Stage -Force | ForEach-Object { $_.FullName })
        Compress-Archive -LiteralPath $items -DestinationPath $archive -Force
    }
    if (-not (Test-Path -LiteralPath $archive) -or (Get-Item -LiteralPath $archive).Length -le 0) {
        throw ("压缩包生成失败或为空：" + $archive)
    }
    $produced.Add($BaseName + "." + $ext)
}

function New-PluginStage([string]$HostName, [string]$Role, [object[]]$Files, [object]$MCPConfig, [string[]]$Paths) {
    $base = "taskhub-plugin-$HostName-$Version-$TargetOs-$TargetArch"
    $stage = Join-Path $stageRoot $base
    New-Item -ItemType Directory -Force -Path $stage | Out-Null
    Copy-Item -LiteralPath (Join-Path $buildDir $agent) -Destination (Join-Path $stage $agent) -Force
    Copy-Item -LiteralPath $InstallDoc -Destination (Join-Path $stage 'INSTALL_FOR_AGENT.md') -Force
    $contents = New-Object System.Collections.Generic.List[string]
    foreach ($rel in $Paths) {
        Copy-IntoStage $stage $rel
        $contents.Add($rel + '/')
    }
    $contents.Add('manifest.json')
    $contents.Add('INSTALL_FOR_AGENT.md')
    Write-Manifest (Join-Path $stage 'manifest.json') 'plugin' ("taskhub-plugin-$HostName") $HostName $Role $agent $Files $MCPConfig $contents.ToArray()
    New-Package $stage $base
}

try {
    $InstallDoc = Join-Path $RepoRoot 'docs/AGENT_INSTALL_GUIDE.md'
    if (-not (Test-Path -LiteralPath $InstallDoc -PathType Leaf)) {
        $InstallDoc = Join-Path $BuildRoot 'INSTALL_FOR_AGENT.md.embedded'
        $template = @'
# TaskHub / TaskHub-Agent 自动化安装说明（Agent 专用）

本压缩包由 `scripts/build-release.ps1` 生成。请先读取同目录 `manifest.json` 判断包类型与宿主，再按对应流程安装。

## 1. 识别包类型

- `manifest.json` 中 `package_type` 为 `server`：TaskHub 中心服务端包，根目录含 `taskhub`（Windows 为 `taskhub.exe`），仅在 TaskHub 主机安装。
- `manifest.json` 中 `package_type` 为 `plugin`：宿主插件包，根目录含 `taskhub-agent`（Windows 为 `taskhub-agent.exe`），按 `host` 字段安装到对应宿主机。

## 2. 安装 TaskHub 中心服务端

```text
./taskhub install
taskhub auth init
taskhub up
taskhub status
taskhub version
```

- 首次安装执行 `taskhub auth init` 初始化/重置 Admin Key；已有 Admin Key 时未经用户确认不要重置。
- 默认仅监听 `127.0.0.1:7420`；局域网访问需由用户显式配置 `--listen 0.0.0.0:7420`。

## 3. 安装宿主插件与 taskhub-agent

```text
./taskhub-agent install --plugin . --role <architect|executor>
```

- 先核对 `manifest.json` 中的 `host` 与 `default_role`；用户未指定角色且无默认角色时先向用户确认。
- 安装过程自动检测本机 `taskhub-agent` 版本并无损升级，保留已有 `hubs.json` 与 `0600` 凭证文件。
- 禁止修改用户仓库的 `.git/config`、`origin`、hooks 或全局 `insteadOf`。

## 4. 绑定中心服务端并完成授权

```text
taskhub-agent hub add <url>
taskhub-agent hub pair <alias> --agent <agent-id> --code <pairing-code>
taskhub-agent hub wait-auth <alias> --agent <agent-id>
taskhub-agent hub test <alias> --agent <agent-id>
```

- 管理员可在 TaskHub Web 控制台「节点与授权」页使用 Admin Key 登录，对节点一键授权、生成一次性 Pairing Code、轮换或吊销令牌。
- Pairing Code 短时效且仅展示一次，禁止写入日志。

## 5. 安装后校验

- 回报实际安装路径、`taskhub version` / `taskhub-agent --version` 输出与节点授权状态。
- 无法确认参数或遇到安装失败时停止并如实报告，禁止猜测关键参数或破坏已有配置。
'@
        Write-Utf8NoBom $InstallDoc $template
    }

    $targetList = @($TargetsRaw.Split(',') | ForEach-Object { $_.Trim() } | Where-Object { $_ -ne '' })
    if ($targetList.Count -eq 0) {
        Fail '--targets 至少需要一个 os/arch。'
    }

    foreach ($target in $targetList) {
        $parts = $target.Split('/')
        if ($parts.Count -ne 2 -or [string]::IsNullOrWhiteSpace($parts[0]) -or [string]::IsNullOrWhiteSpace($parts[1])) {
            Fail ('非法目标 "' + $target + '"，应为 <os>/<arch>，例如 linux/amd64。')
        }
        $TargetOs = $parts[0]
        $TargetArch = $parts[1]
        if ($TargetOs -eq 'windows') {
            $ext = 'zip'
            $bin = 'taskhub.exe'
            $agent = 'taskhub-agent.exe'
        } else {
            $ext = 'tar.gz'
            $bin = 'taskhub'
            $agent = 'taskhub-agent'
        }

        $buildDir = Join-Path $BuildRoot ("build/" + $TargetOs + "-" + $TargetArch)
        New-Item -ItemType Directory -Force -Path $buildDir | Out-Null
        Write-Host ("==> 编译 " + $TargetOs + "/" + $TargetArch + "：taskhub 与 taskhub-agent")
        Push-Location $CoreDir
        try {
            $env:GOOS = $TargetOs
            $env:GOARCH = $TargetArch
            & go build -trimpath -ldflags $LdFlags -o (Join-Path $buildDir $bin) ./cmd/taskhub
            if ($LASTEXITCODE -ne 0) {
                throw ("go build taskhub 失败：" + $TargetOs + "/" + $TargetArch)
            }
            & go build -trimpath -o (Join-Path $buildDir $agent) ./cmd/taskhub-agent
            if ($LASTEXITCODE -ne 0) {
                throw ("go build taskhub-agent 失败：" + $TargetOs + "/" + $TargetArch)
            }
        } finally {
            Pop-Location
            Remove-Item Env:GOOS -ErrorAction SilentlyContinue
            Remove-Item Env:GOARCH -ErrorAction SilentlyContinue
        }
        if (-not (Test-Path -LiteralPath (Join-Path $buildDir $bin)) -or -not (Test-Path -LiteralPath (Join-Path $buildDir $agent))) {
            throw ("编译产物为空：" + $TargetOs + "/" + $TargetArch)
        }

        $stageRoot = Join-Path $BuildRoot ("stage/" + $TargetOs + "-" + $TargetArch)
        if (Test-Path -LiteralPath $stageRoot) {
            Remove-Item -Recurse -Force -LiteralPath $stageRoot
        }
        New-Item -ItemType Directory -Force -Path $stageRoot | Out-Null

        $serverStage = Join-Path $stageRoot ("taskhub-server-" + $Version + "-" + $TargetOs + "-" + $TargetArch)
        New-Item -ItemType Directory -Force -Path $serverStage | Out-Null
        Copy-Item -LiteralPath (Join-Path $buildDir $bin) -Destination (Join-Path $serverStage $bin) -Force
        Copy-Item -LiteralPath $InstallDoc -Destination (Join-Path $serverStage 'INSTALL_FOR_AGENT.md') -Force
        Write-Manifest (Join-Path $serverStage 'manifest.json') 'server' 'taskhub-server' '' '' $bin @() $null @($bin, 'manifest.json', 'INSTALL_FOR_AGENT.md')
        New-Package $serverStage ("taskhub-server-" + $Version + "-" + $TargetOs + "-" + $TargetArch)

        New-PluginStage 'antigravity' 'architect' `
            @([ordered]@{ source = 'plugins/antigravity'; target = '~/.gemini/config/plugins/plan-and-verify' }) `
            ([ordered]@{ config_path = '~/.gemini/settings.json'; format = 'json'; server_name = 'taskhub'; entry = [ordered]@{ command = 'taskhub-agent' } }) `
            @('plugins/antigravity')
        New-PluginStage 'dsh' 'executor' `
            @([ordered]@{ source = 'dsh-kit/skills/taskhub'; target = '~/.dsh/skills/taskhub' }, [ordered]@{ source = 'plugins/dsh-taskhub-bridge'; target = 'dsh-taskhub-bridge' }) `
            ([ordered]@{ config_path = '~/.dsh/taskhub/mcp.json'; format = 'json'; server_name = 'taskhub'; entry = [ordered]@{ command = 'taskhub-agent' } }) `
            @('plugins/dsh-taskhub-bridge', 'dsh-kit/skills/taskhub')
        New-PluginStage 'codex' 'executor' `
            @([ordered]@{ source = 'executor-kit/skills/taskhub'; target = '~/.codex/skills/taskhub-executor' }, [ordered]@{ source = 'plugins/codex-taskhub-bridge'; target = 'codex-taskhub-bridge' }, [ordered]@{ source = 'packages/taskhub-executor-sdk'; target = '~/.codex/packages/taskhub-executor-sdk' }) `
            ([ordered]@{ config_path = '~/.codex/config.toml'; format = 'toml'; server_name = 'taskhub'; entry = [ordered]@{ command = 'taskhub-agent' } }) `
            @('plugins/codex-taskhub-bridge', 'executor-kit/skills/taskhub', 'packages/taskhub-executor-sdk')
        New-PluginStage 'claude-code' 'architect' `
            @([ordered]@{ source = 'architect-kit/core'; target = '~/.claude/skills/taskhub' }) `
            ([ordered]@{ config_path = '~/.claude.json'; format = 'json'; server_name = 'taskhub'; entry = [ordered]@{ command = 'taskhub-agent' } }) `
            @('architect-kit/core')
    }

    if ($produced.Count -eq 0) {
        Fail '没有生成任何发布压缩包。'
    }

    $checksumLines = foreach ($name in $produced) {
        $filePath = Join-Path $OutDir $name
        $hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $filePath).Hash.ToLowerInvariant()
        "$hash  $name"
    }
    $checksumPath = Join-Path $OutDir 'SHA256SUMS.txt'
    Write-Utf8NoBom $checksumPath ((($checksumLines -join "`n")) + "`n")

    Write-Host ("构建完成：" + $OutDir)
    foreach ($name in $produced) {
        Write-Host ("  - " + $name)
    }
    Write-Host ("校验清单：" + $checksumPath)
} finally {
    Remove-Item -Recurse -Force -LiteralPath $BuildRoot -ErrorAction SilentlyContinue
}
