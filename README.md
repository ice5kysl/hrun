# HRun

> **Harness Run** — A single-binary Go CLI & local Linear-style Web workspace for multi-machine AI coding (`agy`, `claude`, `codex`, `gemini`, `opencode`, `kimi`, `aider` + custom harnesses) across your Local Mac and remote SSH hosts.

[English](./README.md) · [简体中文](./README.zh-CN.md) · [Website & Screenshots](https://ice5kysl.github.io/hrun/) · [hrun-bot Feishu Companion](https://ice5kysl.github.io/hrun/#bot)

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
  <img src="./docs/assets/projects-dark.png" alt="HRun Projects & Multi-Select Filters" width="92%">
</p>
<p align="center">
  <img src="./docs/assets/analytics-dark.png" alt="HRun Visual Analytics Dashboard" width="92%">
</p>

---

## Why HRun?

When you develop with AI coding harnesses (`agy`, `claude`, `codex`, `gemini`, `opencode`, `kimi`, `aider`, or custom CLIs) across a laptop and one or more remote dev/GPU servers, jumping into the right directory, keeping remote sessions alive over disconnects, syncing non-Git context like `.env`, managing SSH keys, and switching active VPN proxies quickly gets repetitive.

**HRun** unifies your multi-machine project inventory into **one zero-CGO Go binary** backed by a local SQLite database (`~/.hrun/hrun.db`):

- **Single Binary (`hrun`)**: CLI + embedded Web workspace (`hrun web`), zero external runtime dependencies, zero background daemon, zero CDN assets.
- **Local + Remote Multi-Endpoint & Multi-Terminal**:
  - **Local Mac (`local`)**: Launches directly in your chosen terminal (`Ghostty`, `iTerm2`, `WezTerm`, `Kitty`, or `Terminal.app` — auto-detected or configured in `/settings`).
  - **Remote SSH (`ssh`)**: Prefers an isolated `tmux -L hrun` session (`mouse on`, 50k scrollback, `extended-keys`, OSC 52 clipboard) with automatic `screen` fallback so closing your laptop or losing Wi-Fi never kills your agent session.
- **Live Sessions Cockpit, Quick Reply, SSH ControlMaster & Per-Host Standard Root (`v2.4.x`)**:
  - **Live Sessions Cockpit (`/sessions`, shortcut `L`)**: Zero-daemon centralized monitoring wall capturing live terminal output from all HRun-managed `tmux` and `screen` sessions across Local Mac and SSH hosts. Automatically flags **Waiting for Input** (contextual approval pills + opt-in desktop alerts), **Running**, and **Idle**, distinguishes **Attached** vs **Background**, supports a **floating maximize modal** (double-click pane, `Esc` to restore), a unified dark command bar, crisp horizontal-scrolling terminal alignment, and **re-focuses your existing Ghostty/iTerm2 tab** without opening duplicate connections.
  - **SSH ControlMaster Multiplexing**: Automatic 5-minute socket reuse (`~/.hrun/sockets/%C`) cuts remote session capture, file browser, and health probe latency to ~15ms with zero remote daemon (`HRUN_SSH_MULTIPLEX=0` to disable).
  - **Per-Host Standard Code Root & 1-Click Host Shell**: Configure a preferred `standardRoot` (`/` or `~/`) per machine to drive multi-host Workspace Advisor move commands, cross-host pull defaults, and auto-included scans; plus 1-click `>_ SSH` / terminal shell launch from `/hosts` and optional Local Mac `tmux` monitoring in `/settings`.
- **Live Session Radar, Context Sync, Workspace Advisor & Visual Guide (`v2.3.0`)**:
  - **Live Session Radar (`GET /api/sessions`)**: Zero-daemon on-demand probing of active `tmux`/`screen` sessions across Local Mac and SSH hosts — running projects light up with breathing green `Live · Host · harness` pills for 1-click reattach, plus a `Live` filter.
  - **Cross-Host Non-Git Context Sync**: Push `.env`, `_local-docs/`, or any untracked/ignored file or folder directly between two endpoints of a project over a single `tar | ssh` pipe without polluting Git.
  - **Workspace Advisor**: Deterministic hygiene recommendations inside `/analytics` flagging iCloud / macOS TCC-protected paths (with safe copyable `mv` commands), single-host no-Git orphan risks, fragmented roots, and duplicate host paths.
  - **Visual Interactive Guide (`/guide`) & Ecosystem**: Interactive architecture diagram, 4 live setup steps, 6 scenario cards, `?` shortcut, CLI recency+star smart sorting, Raycast Script Command (`scripts/raycast/hrun-launch.sh`), and optional MuM Markdown reader integration.
- **Custom Harnesses, Multi-Terminal & Settings (`v2.2.0`)**: 7 built-in AI coding presets (`agy`, `claude`, `codex`, `gemini`, `opencode`, `kimi`, `aider`) plus SQLite-backed custom harness templates with multi-host SSH availability probing; dedicated `/settings` and `/changelog` pages; and automated Homebrew Formula releases.
- **Project File Browser & Non-Git Reference Docs (`v2.1.0`)**: Browse project directories on any Local Mac or remote SSH host with per-entry Git status badges (`Git`, `Modified`, `Untracked`, `Ignored`). Drag & drop files or entire folders straight from Finder over a single `tar | ssh` stream, initialize a dedicated `_local-docs/` folder (auto-added to `.git/info/exclude` without touching `.gitignore`), download remote artifacts, safely delete files/empty folders, and copy full or relative paths in one click to paste directly into your AI coding agent.
- **One-Click Cross-Machine Pull**: Migrate or replicate any repo onto another host directly from the project drawer via `git clone` (with live VPN proxy) or `rsync` (skipping `node_modules` / `.venv` / `target`).
- **One-Time Password SSH Key Bootstrap**: Adding a brand-new SSH host? Enter the SSH password once — HRun automatically picks or generates an Ed25519 key in `~/.ssh/`, pushes the public key to `~/.ssh/authorized_keys`, verifies passwordless key login, and discards the password immediately (never saved to disk or SQLite).
- **Groups, 2-Level Subprojects & M:N Tags**: Organize repos with single-owner groups, parent/child subprojects, many-to-many colored tags, semantic smart grouping, and local tech-stack auto-tagging (`go`, `python`, `typescript`, `docker`, `multi-host`, etc.).
- **Slide-Over Directory Scan, Smart Relocation & Auto-Describe**: Scan local and remote code roots (including depth 3–4 nested workspaces), auto-merge cross-machine Git clones, detect moved folders in place (`Relocate`) while preserving stars/tags/logs, and extract project summaries from `README.md` / manifests.
- **Auto VPN Proxy Detection**: Configure reusable proxy profiles (e.g. Clash, V2Ray) and let HRun automatically inject whichever local or remote proxy port is listening at launch time.
- **Rich Visual Analytics & Bilingual UI**: Built-in SVG charts (group donut, 4-KPI health rings, stacked breakdowns, 14-day launch trend), deep-linked SPA URLs (`/projects`, `/groups`, `/tags`, `/analytics`, `/hosts`, `/harnesses`, `/settings`, `/guide`, `/changelog`, `/about`), Light/Auto/Dark themes, and instant English / 中文 switching.

---

## Quick Install

### Option 1: Homebrew (Recommended on macOS / Linux)

```bash
brew install ice5kysl/tap/hrun
```

Upgrade anytime with `brew upgrade hrun`.

### Option 2: One-Line Installer

Downloads the prebuilt binary for macOS/Linux (`arm64` / `amd64`), or automatically falls back to `go install`:

```bash
curl -fsSL https://raw.githubusercontent.com/ice5kysl/hrun/main/install.sh | bash
```

### Option 3: `go install` (Go 1.22+)

```bash
go install github.com/ice5kysl/hrun/cmd/hrun@latest
```

### Option 4: Build from Source

```bash
git clone https://github.com/ice5kysl/hrun.git
cd hrun
./install.sh
```

> Ensure `~/.local/bin` (or `$(go env GOPATH)/bin`) is in your `PATH`.

---

## 30-Second Quick Start

```bash
hrun web
```

1. Open the printed `http://127.0.0.1:8765/?token=...` URL in your browser.
2. Go to **Endpoints (`/hosts`)** to configure your local scan root (e.g. `~/Codes`) and optionally add a remote SSH host (enter a one-time password to set up keyless Ed25519 login automatically).
3. Click **Scan Dirs** (slide-over drawer) to discover your projects, auto-merge cross-machine Git repos, and import them with auto-extracted descriptions.
4. Click any endpoint pill or press `Enter` to launch Ghostty + your AI harness immediately — or launch from any terminal with `hrun <slug>`.

---

## Companion: `hrun-bot` (Feishu Mobile Remote Control)

HRun stays **100% local (`127.0.0.1`) with zero background daemons**. If you want to monitor running agents, approve `[y/n]` prompts, transfer files, or collaborate in project groups from mobile **Feishu / Lark** while away from your desk, you can optionally pair it with the standalone companion binary **`hrun-bot`**:

- **Zero Public Port**: Connects outbound via Feishu's official WebSocket long-connection SDK and auto-reloads HRun's local API token from `~/.hrun/hrun.db.web.json`.
- **Quiet State-Change Alerts & 1-Tap Approvals**: Sends interactive cards when an agent waits for confirmation or finishes a long run (`Allow (y)`, `Skip (n)`, `Ctrl+C`, `Peek`, per-project mute).
- **Bidirectional File Transfer**: Drop PDFs/docs/images in Feishu to save directly into `_local-docs/feishu/` on Local Mac or remote SSH hosts, or send project artifacts back with `/files`, `/get`, and `hrun-bot send`.
- **Dedicated Project Groups & Safe RBAC**: Create bound project groups via `/newgroup`, keep casual chat quiet (`@mention` / card-reply required), and grant scoped collaborator access via `/member add`.

### Install `hrun-bot` (macOS / Linux prebuilt binaries)

```bash
# Homebrew (Recommended)
brew install ice5kysl/tap/hrun-bot

# Or one-line installer
curl -fsSL https://raw.githubusercontent.com/ice5kysl/homebrew-tap/main/install-hrun-bot.sh | bash
```

> 📖 Full 3-minute setup & command guide: **[Online Interactive Guide](https://ice5kysl.github.io/hrun/bot-guide.html)** · **[Long-Image Cheat Sheet](https://ice5kysl.github.io/hrun/assets/hrun-bot-guide.png)** · **[Binary Releases](https://github.com/ice5kysl/homebrew-tap/releases)**

---

## CLI Reference

```bash
hrun                                             # Interactive project & endpoint picker
hrun -l                                          # List all projects, groups, tags & endpoints
hrun -l --tag go                                 # Filter project list by tag
hrun myapp                                       # Launch myapp on its default endpoint
hrun myapp@local                                 # Launch myapp directly on Local Mac
hrun myapp/client@dev-server                     # Launch a subproject on a specific SSH host
hrun -a claude myapp                             # Override harness for this session (agy|kimi|claude)
hrun -p Clash myapp                              # Override proxy policy (auto|none|<profile>)
hrun -H local /path/to/project                   # Launch any local absolute path directly
hrun web [--port 8765] [--no-browser]            # Start the local Web workspace
hrun scan [--import] [--host <name>]             # Scan configured roots & optionally import
hrun group [--strategy smart|root|git] [--apply] # Preview or apply smart grouping
hrun tag [--auto] [--apply]                      # List tags or auto-detect tech stacks
hrun tag myapp active,go                         # Attach tags to a project
hrun enrich [--all]                              # Extract descriptions from README / manifests
hrun --version                                   # Print version
```

### Environment Variables

| Variable | Description | Default |
| --- | --- | --- |
| `HRUN_HOME` | Data directory | `~/.hrun` |
| `HRUN_DB_FILE` | Explicit SQLite database file path | `~/.hrun/hrun.db` |
| `HRUN_HOST` | Default CLI target host | `user@dev-server` |
| `HRUN_HARNESS` | Default CLI harness (`agy` / `claude` / `codex` / `gemini` / `opencode` / `kimi` / `aider` / custom) | `agy` |
| `HRUN_TERMINAL` | Override terminal app (`auto` / `ghostty` / `iterm2` / `wezterm` / `kitty` / `terminal`) | Auto-detect |
| `HRUN_REMOTE_MUX` | Remote session multiplexer (`auto` / `tmux` / `screen` / `direct`) | `auto` (`tmux` preferred) |
| `HRUN_LOCAL_MUX` | Local Mac launch mode (`direct` / `tmux` for `/sessions` cockpit) | `direct` |
| `HRUN_SSH_MULTIPLEX` | Set to `0` to disable SSH ControlMaster socket reuse | Enabled (`1`) |
| `HRUN_PROXY` | Override proxy policy (`auto` / `none` / profile) | Per-host setting |
| `HRUN_TAB_TITLE` | Set to `0` to disable automatic tab titles | Enabled |

---

## Built-in Harnesses & Session Recovery

| Harness | Default Command |
| --- | --- |
| `agy` | `agy --dangerously-skip-permissions` |
| `claude` | `claude --dangerously-skip-permissions` |
| `codex` | `codex --full-auto` |
| `gemini` | `gemini --yolo` |
| `opencode` | `opencode` |
| `kimi` | `kimi --auto` |
| `aider` | `aider` |

> You can customize any preset or register additional CLI harnesses (e.g. `amp`, `goose`, custom scripts) in **Harnesses (`/harnesses`)**. Autonomous flags enable tool execution — only use them in trusted project directories.

- **Detach from a remote session**: Press `Ctrl+B` then `D` (`tmux`), or `Ctrl+A` then `D` (`screen`).
- **Reattach after disconnect**: Click the glowing `Live` pill in Web UI, or re-run the same `hrun` command.
- **End session cleanly**: Run `/exit` inside the harness.

---

## Security Model

- **Localhost-only Web server**: Binds strictly to `127.0.0.1` with a per-launch random 256-bit token verified via `HttpOnly` cookie and `X-HRun-Token` header.
- **No private keys or passwords in SQLite**: SSH private keys remain exclusively in `~/.ssh/` (`0600`). One-time SSH bootstrap passwords are passed transiently in memory/environment to push your public key and are never logged or persisted.
- **Database permissions**: `~/.hrun/hrun.db` and runtime state files are created with `0600` permissions.

---

## Development & Testing

```bash
go vet ./...
go test -race -v ./...
bash tests/web_e2e.sh
```

---

## Author & License

Created by **[ice5kysl](https://github.com/ice5kysl)**.  
Licensed under the [MIT License](./LICENSE).
