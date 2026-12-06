# Changelog

All notable changes to **HRun** are documented in this file.
We follow [Semantic Versioning](https://semver.org/) and keep release pacing calm and deliberate.

## [v2.5.1] - 2026-12-06

### Fixed
- **Reduce TUI Text Flicker in `tmux` (DEC Mode 2026 `:sync`)**: Added `:sync` (synchronized output) to `terminal-features` across `xterm*` (Ghostty / iTerm2 / Kitty), `wezterm*`, and `alacritty*` in both `mouse off` and `mouse on` tmux configs so tmux 3.4+/3.8 coalesces rapid TUI agent redraws into atomic frames.
- **Prevent Unit Tests from Mutating Live `tmux -L hrun`**: Guarded `ReloadLocalTmuxConfig` and `ReloadRemoteTmuxConfigAsync` during `go test` so running tests never silently flips an active local `tmux -L hrun` server to `mouse on` (which broke native drag+`⌘C` copy and plain `⌘+Click` links).
- **Deterministic macOS CI for Ghostty Launch Test**: Pinned `TerminalGhostty` explicitly in `TestLaunchInGhosttyLocalAndRemote` so GitHub Actions `macos-latest` runners without `Ghostty.app` installed still pass CI cleanly.

---

## [v2.5.0] - 2026-12-06

### Added
- **Multi-Level Project Hierarchy (Up to 6 Levels)**: Removed the previous 2-level parent/child limit in favor of full multi-level trees with cycle detection, recursive group inheritance (`WITH RECURSIVE`), subtree reparenting, recursive descendant propagation for rsync pulls & disk-delete safety checks, and recursive ancestor-aware analytics.
- **Intermediate Container Auto-Discovery in Scanner**: Local and remote SSH directory scanners now automatically emit intermediate non-Git workspace containers along the path to nested Git repositories (e.g. `LLM` → `LLMPool` → `llmpool_client` / `llmpool_io`, `Yao.energy` → `apps` → `portal`, `Lab` → `Rencai` → `Matou`) while ignoring empty plain directories, so you can launch SSH/Harness sessions directly at any intermediate level.
- **Seamless Legacy 2-Level Upgrade**: Running `hrun scan --import` automatically inserts intermediate container nodes and reparents existing subprojects underneath them in topological order while preserving their IDs, priorities, tags, and default hosts.
- **Recursive Tree UI & CLI**: Updated `hrun -l`, `hrun scan`, and the Web UI (`index.html`) with multi-level indentation, per-level expand/collapse, ancestor breadcrumbs alongside subprojects in the detail drawer, and indented multi-level parent selection in the project editor.

---

## [v2.4.6] - 2026-12-05

### Improved
- **Preserve Nested Subpaths on Cross-Host Pull**: Smart target-path suggestion (`suggestSyncTargetPath`) now preserves relative subdirectories under the source host's `standardRoot` / `scanRoots` (e.g. `~/Code/msg9/msg9-feedback-relay` → `~/Ice/Codes/msg9/msg9-feedback-relay`, normalizing `~/` and `/Users/<user>/` seamlessly) and automatically aligns subprojects under the target host's existing parent project directory.

---

## [v2.4.5] - 2026-12-05

### Fixed
- **Release CI & Homebrew Tap Sync**: Fixed `TestSyncJobManagerAsyncGitCloneAndProgress` on Linux/Ubuntu CI runners where `git init --bare` defaults `HEAD` to `master` instead of `main`, unblocking automated GitHub Release builds and `ice5kysl/homebrew-tap` Formula sync (now including `hrun-bot` companion `caveats`).

---

## [v2.4.4] - 2026-12-05

### Added
- **Headless `tmux` Background Launch & Async Sync Manager**: Support headless background `tmux` launches (ideal for `launchd` MacStudio servers and remote triggers such as `hrun-bot`), background asynchronous cross-host sync jobs with live progress tracking, and automatic child project location propagation.
- **`hrun-bot` Feishu Companion Integration**: Added companion documentation, interactive setup guide (`docs/bot-guide.html`), install hints (`install.sh` & Homebrew `caveats`), and Web UI companion cards across `/guide`, `/about`, and `/settings`.

### Fixed
- **tmux 3.8 & Session Status Stability**: Improved `tmux` 3.8 compatibility, live session status detection accuracy, and non-Git file upload/browsing stability across Local Mac and remote SSH endpoints.

---

## [v2.4.3] - 2026-12-03

### Fixed
- **Restore Smooth Trackpad Scrollback & Fix Up-Arrow History Regression**: Restored `mouse on` (removing `smcup@:rmcup@`) as HRun's default `tmux -L hrun` mode so macOS trackpad scrolling smoothly scrolls tmux's 50,000-line history across all TUI agents (`agy`, `claude`, `codex`, `opencode`) and reattached sessions without triggering terminal Alternate Scroll Mode (which cycled prompt input history).
- **Tuned Trackpad Scroll Speed, OSC 52 Auto-Copy & Hyperlinks**: Tuned `WheelUpPane` / `WheelDownPane` to scroll immediately by 2 lines per tick and auto-exit copy-mode at the bottom; kept `set-clipboard on`, `allow-passthrough on`, and `clipboard` / `hyperlinks` / `extkeys` / `RGB` across `xterm*`, `wezterm*`, and `alacritty*` (plus local macOS `copy-command "pbcopy"` for Terminal.app). Drag-select / double-click / triple-click auto-copies via OSC 52; `Shift+Cmd+Click` (Ghostty/WezTerm/Kitty) or `Cmd+Click` (iTerm2) opens URLs. Opt-out remains available via `HRUN_TMUX_MOUSE=0`.

---

## [v2.4.2] - 2026-12-03

### Fixed
- **Native Text Copy & `Cmd + Click` URLs Across All Terminals**: Switched HRun's default `tmux -L hrun` config to `mouse off` with `smcup@:rmcup@` and enabled `clipboard`, `hyperlinks`, `extkeys`, `RGB`, and `allow-passthrough on` across `xterm*` (Ghostty, iTerm2, Kitty, Terminal.app), `wezterm*`, and `alacritty*` (plus matching `screen` `ti@:te@` rules). Native mouse selection + `Cmd+C`, plain `Cmd+Click` link opening (including OSC 8 hyperlinks), and native scrollback now work out of the box without holding `Shift`.
- **Automatic Live `tmux` Config Reload**: Runs `tmux -L hrun source-file "$TCFG"` before `new-session -A` on both remote SSH and local tmux launches so already-running sessions pick up config updates on reattach without killing active agents. Opt-in tmux mouse scroll remains available via `HRUN_TMUX_MOUSE=1`.
- **WezTerm & Kitty Local Shell Launch**: Fixed a leading `;` shell syntax error when launching a plain local host terminal (`shellCmd == ""`) via WezTerm or Kitty.

---

## [v2.4.1] - 2026-12-03

### Improved
- **Floating Maximize Modal in `/sessions`**: Click `⛶` or double-click any terminal preview to pop out a centered frosted-glass floating window (`1100px × 84vh`, 50 captured lines) with auto-focused command input and instant `Esc` restore.
- **Unified Dark Terminal Command Bar**: Replaced the stacked button rows and light input box with a sleek integrated dark command bar (`❯` prompt + borderless input + subtle `↵` / `^C` micro-keycaps). Approval pills (`✓ Yes`, `↵ Confirm`, `Esc`) appear contextually inside the amber alert banner only when a session is waiting for input, and full quick keys expand inside the maximized modal.
- **Crisp Terminal Column Alignment**: Switched `/sessions` terminal panes to horizontal-scrolling `white-space: pre` with thin dark scrollbars, common leading-space dedent (preserving internal TUI column alignment), and 68-character horizontal divider capping.

---

## [v2.4.0] - 2026-12-03

### Added
- **Live Sessions Cockpit (`/sessions`, shortcut `L`)**: Centralized live monitoring wall for all HRun-managed `tmux` and `screen` sessions across Local Mac and remote SSH hosts. Captures terminal output in parallel (`GET /api/sessions?capture=1&lines=36`), classifies **Waiting for Input** / **Running** / **Idle** states (with opt-in browser desktop notifications), clearly distinguishes **Attached** vs **Background (Detached)** sessions, keeps deterministic card ordering with hover/selection freeze, caps wide TUI dividers, and shows OS-aware `tmux` hints.
- **Safe Web Quick Reply & Native Tab Focus (`POST /api/sessions/input`, `POST /api/sessions/kill`)**: 1-click preset keys (`Yes`, `No`, `Enter`, `1`, `2`, `Esc`, `Ctrl+C`) and literal text replies (`tmux send-keys -l` / `screen readreg+paste`) strictly scoped to `hrun-*` sessions. Clicking **Terminal** now focuses your existing Ghostty/iTerm2 tab automatically instead of opening duplicate connections.
- **SSH ControlMaster Connection Multiplexing**: Enabled automatic 5-minute `ControlMaster` socket reuse (`~/.hrun/sockets/%C`) across non-interactive SSH probes, file browser operations, and session captures (~15ms latency with zero remote daemon; disable via `HRUN_SSH_MULTIPLEX=0`).
- **Per-Host Standard Code Root & `~/` Path Support**: Each host now has an optional **Standard Code Root** (`standardRoot`) used by cross-host pull, multi-host Workspace Advisor per-host move commands, and auto-included in directory scans; both `standardRoot` and `scanRoots` support `/` and `~/` paths on Local Mac and SSH hosts.
- **1-Click Host SSH / Terminal Shell (`POST /api/hosts/{id}/shell`) & Optional Local `tmux` Mode (`PUT /api/settings/local-mux`)**: Open or focus a plain SSH shell (or local terminal) straight from any machine row in `/hosts`; optionally enable Local Mac `tmux` mode in `/settings` so local sessions also appear in `/sessions`.

---

## [v2.3.0] - 2026-12-02

### Added
- **Live Session Radar (`GET /api/sessions`)**: Zero-daemon on-demand probing of active `tmux -L hrun` and `screen` sessions across Local Mac and remote SSH hosts. Active projects display breathing green `Live · Host · harness` badges for 1-click reattach, plus a `Live` filter in the project toolbar.
- **Cross-Host Non-Git Context Sync (`POST /api/projects/{id}/sync-context`)**: Push `.env`, `_local-docs/`, or any untracked/ignored file or folder directly from one endpoint to another over a single `tar | ssh` pipe without polluting Git.
- **Workspace Advisor in `/analytics`**: Deterministic local hygiene recommendations detecting iCloud / macOS TCC-protected directories (with safe copyable `mv` commands), single-host no-Git orphan risks, fragmented code roots, duplicate same-host paths, and unorganized/deprecated projects.
- **Visual Interactive Guide (`/guide`) & Refined 3-Group Sidebar**: Added a visual Guide page featuring an inline SVG architecture diagram, 4 live interactive setup steps, 6 pill-flow scenario cards, copyable CLI cheatsheet, and shortcut keycaps (`?` shortcut); reorganized sidebar navigation into **Workspace**, **Configure**, and **Help & Info**.
- **CLI Smart Sort, Raycast Script & MuM Integration**: Interactive `hrun` now sorts by recent launches and stars (default Enter launches #1); added ready-to-use `scripts/raycast/hrun-launch.sh`; and added lightweight MuM Markdown reader integration (`POST /api/projects/{id}/files/open-mum`) for both local and SSH `.md` files when MuM is installed.

---

## [v2.2.0] - 2026-12-02

### Added
- **7 Built-in AI Harness Presets + Custom Harness Templates**: Expanded built-in presets to `agy`, `claude`, `codex`, `gemini`, `opencode`, `kimi`, and `aider`. Added SQLite-backed custom harness templates (`POST/PUT/DELETE /api/harnesses`) so you can register any CLI agent (e.g. `amp`, `goose`, custom scripts) or override preset command arguments, reflected across Web UI, CLI (`hrun -a <id>`), and Analytics.
- **Multi-Terminal Support**: Added auto-detection and configurable default terminal runtime (`auto`, `Ghostty`, `iTerm2`, `WezTerm`, `Kitty`, `Terminal.app`) via `GET /api/terminals`, `PUT /api/terminals/default`, `HRUN_TERMINAL`, and a 1-click Terminal Runtime bar in the Web console.
- **Homebrew Tap & Automated Release Pipeline**: Added `.goreleaser.yaml`, `Formula/hrun.rb`, and upgraded `.github/workflows/release.yml` to run tests, publish cross-platform binaries & `.tar.gz` archives with SHA256 checksums, and automatically sync `Formula/hrun.rb` to `ice5kysl/homebrew-tap` on `v*` tags.

---

## [v2.1.1] - 2026-12-02

### Fixed
- **Remote Ghostty Scroll & Shortcuts**: Fixed remote SSH sessions where Mac trackpad scroll cycled AI prompt history and `Cmd+Backspace` / `Option+Backspace` failed. HRun now prefers an isolated `tmux -L hrun` session (`mouse on`, 50k scrollback, `extended-keys on`, `set-clipboard on`), improves `screen` fallback with `ti@:te@` and `altscreen off`, and falls back to `TERM=xterm-256color` when remote hosts lack `xterm-ghostty` terminfo. Also supports `HRUN_REMOTE_MUX=auto|tmux|screen|direct`.
- **Nested Workspace Directory Scanning**: Fixed local and remote directory scanners missing depth 3–4 Git repositories nested inside non-Git workspace folders (e.g., `Workspace/{apps,pipelines,hub,case}/*`). Preserves intermediate category prefixes to prevent slug collisions while skipping hidden/cache directories (`.tmp`, `node_modules`, `venv`, etc.).
- **Analytics Accuracy**: Fixed 4 discrepancies in `/analytics`:
  - Prevented duplicate launch logging when launching remote SSH sessions from the Web console (`HRUN_NO_LOG=1`).
  - Converted SQLite UTC launch timestamps to local timezone for 14-day trend and 7-day launch counts.
  - Unified Git coverage denominator between top KPI rings and per-group table (`gitEligibleCount`).
  - Clarified multi-host endpoint distribution header (`N projects · M locs`).

### Added
- **Smart Directory Relocation & Stale Path Reconciliation**: Re-scanning now safely verifies existing paths on reachable hosts (never false-positiving on offline or permission-restricted folders). Moved folders are automatically detected as in-place **Relocate** proposals (even across workspace hierarchy levels via Git URL), preserving stars, tags, groups, descriptions, and launch logs. Truly dead paths appear in a **Stale Paths** review box with 1-click removal (`DELETE /api/locations/{id}`) or manual edit, alongside clearer macOS TCC permission hints.
- **Built-in Changelog View**: Added a bilingual `/changelog` view in the local Web console and this repository `CHANGELOG.md`.

---

## [v2.1.0] - 2026-12-02

### Added
- **Multi-Host Project File Browser**: Browse project directories on Local Mac or remote SSH hosts right inside the project drawer with live Git status badges (`tracked`, `modified`, `untracked`, `ignored`).
- **Drag & Drop Upload Over SSH**: Drop files or nested folders straight into Local Mac or remote SSH projects via a single `tar | ssh` pipe, plus 1-click `_local-docs/` setup auto-appended to `.git/info/exclude`.
- **File Quick Actions**: Single-file download, safe delete (files and empty folders only), and 1-click path copy (`Shift+click` for relative path).

### Improved
- **Minimalist Icon Action Bars**: Replaced verbose repeated action labels across project/host drawers and the file browser with hover-reveal SVG icon buttons and instant tooltips.
- **Refreshed Brand Identity**: Updated the Obsidian Black + Jiker Green (`#28cc18`) double-window terminal logo across Web UI, landing page, and launch assets.

---

## [v2.0.0] - 2026-12-01

### Added
- **Cross-Machine Project Pull**: Clone or sync any project onto another host from the project drawer via `git clone` (with live proxy detection) or `rsync` (automatically skipping build caches).
- **One-Time Password SSH Onboarding**: Push your local Ed25519 key to a new host with a one-time password that is never saved to disk.
- **Proxy Profile Auto-Probing**: Manage ordered VPN proxy profiles with automatic live port probing on both local Mac and remote SSH hosts.
- **Organization & Analytics**: Added 1–5★ priorities, `active`/`archived`/`deprecated` lifecycle states, M:N tags, automatic README description extraction (`hrun enrich`), SVG Analytics dashboard, and full English/Chinese i18n.

---

## [v1.0.0] - 2026-11-28

### Added
- **Single-Binary Go Launcher**: 15 MB zero-CGO Go binary (`<10 ms` CLI startup) backed by local SQLite (`~/.hrun/hrun.db`) — zero Electron, zero cloud account, zero background daemon.
- **Ghostty Integration & Local Web Console**: Instant Ghostty launch for `agy`, `claude`, and `kimi`, paired with a localhost-only 256-bit token-protected Web UI and directory scanner.
