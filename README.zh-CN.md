# HRun

> **Harness Run** — 面向多机 AI 编程工作流的单二进制 Go CLI 与 Linear 风格本机 Web 工作台，在本机 Mac 与远端 SSH 机器间无缝管理项目并启动主流 AI Harness（`agy`、`claude`、`codex`、`gemini`、`opencode`、`kimi`、`aider` 及自定义工具）。

[English](./README.md) · [简体中文](./README.zh-CN.md) · [官网与界面预览](https://ice5kysl.github.io/hrun/) · [飞书伴生机器人 hrun-bot](https://ice5kysl.github.io/hrun/#bot)

[![CI](https://github.com/ice5kysl/hrun/actions/workflows/ci.yml/badge.svg)](https://github.com/ice5kysl/hrun/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/ice5kysl/hrun)](https://github.com/ice5kysl/hrun/releases)
[![Go Version](https://img.shields.io/badge/Go-1.22+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-6366f1.svg)](./LICENSE)

<p>
  <a href="https://www.producthunt.com/posts/hrun?embed=true&utm_source=badge-featured&utm_medium=badge&utm_campaign=badge-hrun" target="_blank" rel="noopener">
    <img src="https://api.producthunt.com/widgets/embed-image/v1/featured.svg?post_id=1338806&theme=neutral" alt="HRun - Launch AI coding sessions across Mac &amp; SSH hosts in 1 click | Product Hunt" width="220" height="48">
  </a>
</p>

<p align="center">
  <img src="./docs/assets/projects-dark.png" alt="HRun 项目列表与多选筛选" width="92%">
</p>
<p align="center">
  <img src="./docs/assets/analytics-dark.png" alt="HRun 可视化分析看板" width="92%">
</p>

---

## 核心特性

- **单二进制 `hrun` + 零 CGO SQLite**：CLI 与内嵌 Web 工作台（`hrun web`）完全合二为一，共用 `~/.hrun/hrun.db`（权限 `0600`），无常驻后台、无外部服务与 CDN 依赖。
- **本机 + 远端多端协同与多终端适配**：
  - **本机端（`local`）**：直接在你偏好的终端（`Ghostty` / `iTerm2` / `WezTerm` / `Kitty` / `Terminal.app`）打开项目目录启动 Harness。
  - **远端 SSH 端（`ssh`）**：优先启用独立 `tmux -L hrun` 会话（支持触控板滚屏、5 万行回滚、扩展按键与剪贴板），自动兜底 `screen`，合盖或断网后一键恢复。
- **Live Sessions 集中监控墙、快捷回复、SSH 长连接加速与多机标准目录（`v2.4.x`）**：
  - **活跃会话监控墙（`/sessions`，快捷键 `L`）**：零常驻后台，按需并行抓取本机与远端全部 HRun 托管 `tmux`/`screen` 会话的实时终端画面；自动识别 **等待人工确认**（附按需确认微按钮与桌面通知）、**运行中**、**空闲**，清晰区分 **终端已连接** 与 **后台保活**；支持 **悬浮最大化窗口**（双击画面放大、`Esc` 瞬间归位）、暗色一体命令栏、水平滚动原汁对齐，以及在 Ghostty / iTerm2 中**自动聚焦原 Tab** 不重复开连接。
  - **SSH `ControlMaster` 长连接复用**：自动复用 5 分钟持久化 Socket（`~/.hrun/sockets/%C`），远端零安装即可将抓屏、文件浏览与体检延迟降至 ~15ms（`HRUN_SSH_MULTIPLEX=0` 可关闭）。
  - **每机标准代码目录与一键 SSH 直连**：为每台主机设定标准代码目录（全面支持 `/` 与 `~/` 路径，自动纳入扫描，联动跨机拉取与多机 Workspace Advisor 独立迁移命令）；`/hosts` 新增一键 `>_ SSH` / `>_ 终端` 快捷入口，`/settings` 支持开启可选本机 `tmux` 监控模式。
- **Live 会话雷达、跨机上下文同步、工作区建议与可视化指南（`v2.3.0`）**：
  - **Live Session Radar（活跃会话雷达）**：零常驻守护进程，按需并行探测本机与远端 SSH 存活的 `tmux`/`screen` 会话，项目行亮起呼吸绿点 `Live · 主机 · harness` 一键重连，支持「运行中」筛选。
  - **跨机非 Git 上下文同步**：在项目文件浏览器中，把 `.env`、`_local-docs/` 或任意未入库文件/目录通过单条 `tar | ssh` 管道定向推到另一台机器的同项目目录，不污染 Git。
  - **工作区整理建议（Workspace Advisor）**：在 `/analytics` 中自动识别 iCloud / macOS 受保护目录风险（附安全 `mv` 命令）、单机无 Git 孤本风险、根目录碎片化、同机重复路径与待整理资产。
  - **可视化使用指南（`/guide`）与生态联动**：内置 SVG 架构流程图、4 步实时引导、6 大场景卡片与 `?` 快捷键；侧边栏重构为「工作区 / 环境与配置 / 帮助与版本」三组；CLI 支持按最近启动与星级智能排序，附带 Raycast 脚本（`scripts/raycast/hrun-launch.sh`）及 MuM Markdown 阅读器轻量联动。
- **自定义 Harness、多终端适配与设置中心（`v2.2.0`）**：内置 7 大主流 AI Agent 预设（`agy` / `claude` / `codex` / `gemini` / `opencode` / `kimi` / `aider`）与自定义命令模板，支持本机与远端 SSH 并行安装探测；支持多终端自动探测与切换；新增独立「设置（`/settings`）」与「更新日志（`/changelog`）」页面及 Homebrew 自动化发版流水线。
- **跨机项目文件浏览器与非 Git 资料直传（`v2.1.0`）**：
  - 无需手工 `scp` / `sftp`，直接在 Web 界面浏览本机或任意 SSH 机器上的项目目录，并实时标注每个条目的 Git 状态（`Git 已跟踪` / `Git 已修改` / `未入 Git` / `Git 已忽略`）。
  - 支持多选或从 Finder 直接拖拽文件/整文件夹通过单条 `tar | ssh` 管道直传，一键初始化专用非 Git 资料目录 `_local-docs/`（自动写入 `.git/info/exclude`，不污染项目 `.gitignore`），支持单文件下载、文件/空目录安全删除，以及一键复制完整/相对路径发给 AI 模型。
- **一键跨主机拉取迁移**：
  - 在项目抽屉里直接选目标主机，一键走 `git clone`（自动挂活代理）或 `rsync`（自动跳过 `node_modules` / `.venv` / `target`）将仓库拉取到另一台机器并自动关联端点。
- **新建 SSH 端一键密码免密初始化**：
  - 首次接入新服务器时填写一次 SSH 登录密码，HRun 会自动选用本机密钥（或自动生成 `~/.ssh/id_ed25519`）、写入远端 `~/.ssh/authorized_keys` 并立即验证免密连通；**密码绝不写入数据库或日志**，后续全程走 SSH Key 免密登录。
- **独立业务页 + 顶部多维筛选**：
  - 侧边栏清晰分为三组：工作区（`/projects`、`/groups`、`/tags`、`/analytics`）、环境与配置（`/hosts`、`/harnesses`、`/settings`）、帮助与版本（`/guide`、`/changelog`、`/about`），所有页面与详情抽屉均拥有独立可分享 URL。
  - `/projects` 顶部支持按运行状态（Live）、分组、标签、端、Harness 及关键词组合筛选，目录扫描支持智能路径迁移对账（Relocate）与深层嵌套工作区扫描。
- **父子项目树 · 单归属分组 · 多对多标签 · 自动简介提取**：
  - 支持一项目多机目录、2 级父/子项目结构、智能语义分组、多对多彩色标签与本地技术栈自动打标，并在扫描或 `hrun enrich` 时自动从 `README.md` / `package.json` / `pyproject.toml` / `Cargo.toml` 提取项目简介。
- **多 VPN 代理自动探测**：
  - 维护可复用代理方案库（默认预置 Clash / V2Ray 等），支持自动探测当前活跃端口并自动注入环境变量。
- **可视化分析看板 + 中英双语 + 三态主题**：
  - 纯内置 SVG 多图看板（分组环形图、4 项健康度径向环、多维堆叠占比条、14 天启动趋势面积图、分组明细表、配置健康审计与工作区整理建议），支持中文 / English 与浅色 / 跟随系统 / 深色无缝切换。

---

## 快速安装

### 方式一：Homebrew（macOS / Linux 推荐）

```bash
brew install ice5kysl/tap/hrun
```

后续升级只需 `brew upgrade hrun`。

### 方式二：一键安装脚本

自动识别 macOS / Linux（`arm64` / `amd64`），优先下载 GitHub Releases 预编译单二进制，若未发布则自动回退 `go install`：

```bash
curl -fsSL https://raw.githubusercontent.com/ice5kysl/hrun/main/install.sh | bash
```

### 方式三：`go install`（需 Go 1.22+）

```bash
go install github.com/ice5kysl/hrun/cmd/hrun@latest
```

### 方式四：源码编译安装

```bash
git clone https://github.com/ice5kysl/hrun.git
cd hrun
./install.sh
```

> 请确保 `~/.local/bin`（或 `$(go env GOPATH)/bin`）已加入 `PATH`。

---

## 30 秒上手

```bash
hrun web
```

1. 打开终端输出的地址 `http://127.0.0.1:8765/?token=...`。
2. 进入 **端与机器（`/hosts`）**，为本机设置代码根目录（如 `~/Codes`），按需点击「+ 新建 SSH 端」并填入一次性密码自动完成免密初始化。
3. 点击「扫描目录」拉出右侧抽屉，勾选扫描到的项目一键导入（跨机器相同 Git 仓库会自动合并为多端项目，并自动提取简介）。
4. 点击项目行内端按钮或按 `Enter` 直接在 Ghostty 中启动，或在任意终端执行 `hrun <别名>`。

---

## 伴生生态：`hrun-bot`（手机飞书远程操控）

HRun 本体始终坚持 **纯本地 `127.0.0.1`、零常驻后台、零第三方密钥**。如果你希望出门在外也能通过**手机飞书**接收多机 Agent 待确认提醒、一键审批、收发项目文件或拉项目群协作，可以按需搭配独立伴生守护进程 **`hrun-bot`**：

- **零公网端口 / 零域名**：基于飞书官方 WebSocket 长连接纯出站运行，自动读取并热重载 `~/.hrun/hrun.db.web.json` 本地令牌，重启 `hrun web` 无感恢复。
- **状态跳变推送与一键审批**：仅在 Agent 等待确认（`[y/n]`）或长任务完成时推送交互卡片，支持一键 `允许 (y)` / `跳过 (n)` / `Ctrl+C` / `看尾屏` 以及按项目静音降噪。
- **飞书 ↔ 项目双向文件直传**：在飞书发 PDF/文档/图片自动上传至本机或 SSH 项目的 `_local-docs/feishu/`（不污染 Git）；支持 `/files`、`/get`、口语要文件及 `hrun-bot send` 回传产物。
- **专属项目群与协作成员分权**：支持 `/newgroup` 一键建群绑定，群内默认防误触（需 `@机器人` 或引用卡片），管理员可用 `/member add` 授权同事仅在当前项目群内安全协作。

### 安装 `hrun-bot`（macOS / Linux 预编译单二进制）

```bash
# 方式一：Homebrew（推荐）
brew install ice5kysl/tap/hrun-bot

# 方式二：一行免编译安装脚本
curl -fsSL https://raw.githubusercontent.com/ice5kysl/homebrew-tap/main/install-hrun-bot.sh | bash
```

> 📖 3 分钟接入与指令速查：**[在线交互式使用指南](https://ice5kysl.github.io/hrun/bot-guide.html)** · **[高清长图速查手册](https://ice5kysl.github.io/hrun/assets/hrun-bot-guide.png)** · **[预编译二进制发布页](https://github.com/ice5kysl/homebrew-tap/releases)**

---

## CLI 常用命令

```bash
hrun                                             # 交互选择项目与端并启动
hrun -l                                          # 列出全部项目、分组、标签与多端路径
hrun -l --tag go                                 # 按标签筛选项目列表
hrun myapp                                       # 使用默认端启动 myapp
hrun myapp@local                                 # 在本机 Mac 直接启动（不套 screen）
hrun myapp/client@dev-server                     # 启动指定端上的子项目
hrun -a claude myapp                             # 临时改用 Claude Code
hrun -p Clash myapp                              # 临时指定代理方案（auto / none / 方案名）
hrun -H local /path/to/your/project              # 本机直启任意绝对路径
hrun web [--port 8765] [--no-browser]            # 启动本机 Web 工作台
hrun scan [--import] [--host 端名]               # 扫描代码目录并可选自动归并导入
hrun group [--strategy smart|root|git] [--apply] # 生成并应用智能项目分组
hrun tag [--auto] [--apply]                      # 查看全部标签或自动识别技术栈标签
hrun tag myapp active,go                         # 为指定项目追加标签
hrun enrich [--all]                              # 从本机/远端 README 与清单自动提取项目简介
hrun --version                                   # 查看版本号
```

### 环境变量

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `HRUN_HOME` | 数据目录路径 | `~/.hrun` |
| `HRUN_DB_FILE` | 直接指定 SQLite 数据库路径 | `~/.hrun/hrun.db` |
| `HRUN_HOST` | CLI 默认目标端 | `user@dev-server` |
| `HRUN_HARNESS` | CLI 默认 Harness（`agy` / `claude` / `codex` / `gemini` / `opencode` / `kimi` / `aider` / 自定义） | `agy` |
| `HRUN_TERMINAL` | 指定默认终端（`auto` / `ghostty` / `iterm2` / `wezterm` / `kitty` / `terminal`） | 自动探测 |
| `HRUN_REMOTE_MUX` | 远端会话复用方式（`auto` / `tmux` / `screen` / `direct`） | `auto`（优先 `tmux`） |
| `HRUN_LOCAL_MUX` | 本机 Mac 启动模式（`direct` 直启 / `tmux` 接入 `/sessions`） | `direct` |
| `HRUN_SSH_MULTIPLEX` | 设为 `0` 可关闭 SSH ControlMaster 复用 Socket | 开启（`1`） |
| `HRUN_PROXY` | 临时覆盖代理策略（`auto` / `none` / 方案名） | 按端配置 |
| `HRUN_TAB_TITLE` | 设为 `0` 可关闭自动 Tab 标题 | 开启 |

---

## 安全设计

- **仅限本机访问**：Web 服务严格监听 `127.0.0.1`，每次启动生成随机 256-bit 管理令牌，通过 `HttpOnly` Cookie 与 `X-HRun-Token` 双重校验。
- **密钥与密码零落盘泄露**：SSH 私钥始终保留在本机 `~/.ssh/`（`0600`），一次性免密初始化密码仅在内存中短暂用于推送公钥，绝不写入数据库、参数或日志。
- **权限隔离**：SQLite 数据库 `~/.hrun/hrun.db` 与运行态文件均默认设为 `0600` 权限。

---

## 开发与测试

```bash
go vet ./...
go test -race -v ./...
bash tests/web_e2e.sh
```

---

## 作者与开源协议

作者：**[ice5kysl](https://github.com/ice5kysl)**  
基于 [MIT License](./LICENSE) 开源。
