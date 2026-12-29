# TaskHub / TaskHub-Agent 自动化安装执行指南（Agent 专用）

> **适用对象**：架构师/执行器智能体（AI Agent），用于读取后直接、确定性地完成 TaskHub 服务端或各宿主插件包的安装、升级、注册与连通性验证。  
> **分发要求**：本文件（或精简裁剪版 `INSTALL_FOR_AGENT.md`）会随每个发布压缩包一并打包在压缩包根目录中。

---

## 0. 执行红线（Agent 必须遵守）

1. **禁止使用外部 shell 脚本**：所有安装、升级、注册、卸载操作一律通过包内自带的 `taskhub` 或 `taskhub-agent` 原生二进制命令执行。
2. **禁止猜测关键参数**：若用户未明确指定安装角色（`architect` 或 `executor`）或目标 TaskHub 地址（URL），必须先向用户询问确认，禁止静默猜测。
3. **禁止破坏已有配置**：升级 `taskhub-agent` 或新增宿主插件时，严禁删除、清空或覆盖已有 `hubs.json`、其他宿主插件目录及 `0600` 凭证文件。
4. **禁止侵入用户 Git 仓库**：安装与配置全程不得修改任何本地仓库的 `.git/config`、`origin`、hooks 或全局 `insteadOf`。
5. **必须执行安装后验证**：每一步完成后运行校验命令，并向用户回报实际安装路径、版本号与状态。

---

## 1. 第一步：识别当前压缩包类型与运行环境

在当前解压目录检查文件清单（如 `manifest.json` 及目录内可执行文件），确定包类型与平台：

| 识别特征 | 包类型 | 目标执行流程 |
|---|---|---|
| 目录包含 `taskhub` / `taskhub.exe`（且 `manifest.json` 中 `package_type: "server"`） | **TaskHub 中心服务端包** | 执行 **第 2 节** |
| 目录包含 `taskhub-agent` / `taskhub-agent.exe` 与 `manifest.json`（`package_type: "plugin"`） | **宿主插件包**（Antigravity / DSH / Codex 等） | 执行 **第 3 节** |

平台命令前缀说明：
- **Linux / macOS**：使用 `./taskhub` 或 `./taskhub-agent`（若无执行权限，先执行 `chmod +x ./taskhub` 或 `chmod +x ./taskhub-agent`）。
- **Windows (PowerShell / CMD)**：使用 `.\taskhub.exe` 或 `.\taskhub-agent.exe`。

---

## 2. 安装 TaskHub 中心服务端（`taskhub-server-*`）

> 仅在充当 **TaskHub 中心主机** 的机器上执行；纯执行器/架构师机器**不要**执行本节。

### 2.1 执行原生安装
```text
# Linux / macOS
./taskhub install

# Windows
.\taskhub.exe install
```
- 该命令自动将 `taskhub` 安装到标准用户/系统二进制目录并检查 `PATH`；若已安装旧版则原地无损升级（保留已有 SQLite 数据库与鉴权配置）。

### 2.2 初始化管理员密钥（首次安装必须执行）
```text
taskhub auth init
```
- 若本机已初始化过 `Admin Key`，请勿在未经用户确认的情况下重置。

### 2.3 启动服务端并验证
```text
taskhub up
taskhub status
taskhub version
```
- **验收**：确认服务已监听预期端口（本机默认 `127.0.0.1:7420`；若需局域网跨机访问，提醒用户配置 `--listen 0.0.0.0:7420`），向用户报告控制台访问地址（`http://127.0.0.1:<port>/` 或 `http://<主机IP>:<port>/`）与 `taskhub` 版本号。

---

## 3. 安装宿主插件与 `taskhub-agent`（`taskhub-plugin-<host>-*`）

> 在 **架构师或执行器主机** 上执行；同一台机器支持先后安装多个不同宿主的插件包，彼此完全隔离。

### 3.1 读取包清单并确认参数
1. 读取当前目录下的 `manifest.json`，提取 `host`（如 `antigravity`、`dsh`、`codex`、`claude-code`）及 `default_role`。
2. 若用户未指定角色（`architect` 或 `executor`）且 `manifest.json` 未锁定唯一角色，向用户确认角色后再执行下一步。

### 3.2 执行幂等安装 / 自动检测升级
```text
# Linux / macOS
./taskhub-agent install --plugin . --role <architect|executor>

# Windows
.\taskhub-agent.exe install --plugin . --role <architect|executor>
```
该命令内部自动完成以下全部逻辑（Agent 无需手动拷贝文件）：
1. **检测本机 `taskhub-agent`**：
   - 未安装 → 安装到标准目录（Linux/macOS `~/.local/bin/taskhub-agent`，Windows `%LOCALAPPDATA%\taskhub-agent\bin\taskhub-agent.exe`）并配置/提示 `PATH`；
   - 已安装且旧版 → 原地原子升级，完整保留所有已有 Hub 列表、已注册身份与 `0600` 凭证；
   - 已安装且同版或新版 → 跳过覆盖，不降级。
2. **部署当前宿主插件与 MCP 入口**：仅写入 `manifest.json` 指定的宿主插件目录与配置目录（如 `~/.dsh/taskhub/`），并按清单安全接入 `taskhub-agent mcp`（不覆盖其他无关 MCP Server），不触碰其他宿主。
3. **注册本机身份**：向 `taskhub-agent` 注册当前 `host + role` 身份。

### 3.3 安装后验证
```text
taskhub-agent version
taskhub-agent agents
```
- **验收**：
  - `taskhub-agent version` 输出的版本号 >= 包内版本；
  - `taskhub-agent agents` 列表中已出现本次安装的 `host` 与 `role`（且同机原有其他已注册身份仍然完整存在）。

---

## 4. 绑定 TaskHub 并完成授权（安装后可选继续执行）

若用户同时提供了目标 TaskHub URL（及可选的 `Pairing Code`），按以下顺序完成接入：

1. **添加目标 Hub**（若该 URL 已存在则直接复用其 `alias`）：
   ```text
   taskhub-agent hub add <taskhub-url> --name <alias>
   ```
2. **完成节点鉴权（二选一）**：
   - **用户提供了 Pairing Code（通道 B）**：
     ```text
     taskhub-agent hub pair <alias> --agent <agent-id> --code <pairing-code>
     ```
   - **用户选择在控制台一键授权（通道 A）**：
     ```text
     taskhub-agent hub wait-auth <alias> --agent <agent-id>
     ```
     同时提示用户在浏览器打开 `<taskhub-url>` 登录控制台并点击「一键授权」。
3. **连通性与版本能力校验**：
   ```text
   taskhub-agent hub test <alias> --agent <agent-id>
   ```
4. **告知用户本机设置页入口**：
   - 随时可运行 `taskhub-agent ui` 打开本机统一可视化设置页管理所有 Hub 与本机身份。

---

## 5. 卸载流程（仅在用户明确要求卸载时执行）

- **卸载单个宿主插件**（不影响同机其他执行器/架构师）：
  ```text
  taskhub-agent uninstall --host <host>
  ```
- **彻底卸载 `taskhub-agent`**（仅当本机无其他已注册宿主时执行）：
  ```text
  taskhub-agent uninstall
  ```
- **卸载 TaskHub 中心服务端**：
  ```text
  taskhub uninstall
  ```

---

## 6. 常见异常与处理规则

| 异常现象 | Agent 处理动作 |
|---|---|
| 安装后直接调用 `taskhub` / `taskhub-agent` 提示 `command not found` | 检查标准安装目录是否在当前 Shell 的 `PATH` 中，使用绝对路径完成校验，并明确提示用户重启终端或将安装目录加入 `PATH`。 |
| Linux/macOS 提示 `permission denied` | 对压缩包内二进制执行 `chmod +x` 后重试安装命令。 |
| `taskhub-agent hub test` 报 `401 unauthorized` 或 `revoked` | 告知用户当前身份尚未授权或已被吊销，请管理员在控制台重新一键授权或生成新的 `Pairing Code`。 |
| `taskhub-agent hub test` 报 `incompatible version` | 提示用户升级服务端或拉取新版插件压缩包重新运行 `install` 升级。 |
