package hrun

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
)

type LaunchTarget struct {
	ProjectName       string
	ProjectSlug       string
	Host              Host
	Path              string
	Harness           string
	HarnessCmd        []string       // optional resolved command + args (falls back to HarnessCommand(Harness))
	ProxyMode         string         // "auto" | "profile" | "none" (defaults to Host.ProxyMode)
	ProxyProfile      *ProxyProfile  // used when ProxyMode == "profile"
	AutoProxyProfiles []ProxyProfile // ordered candidates for ProxyMode == "auto"
	ProxyFlagOverride string         // optional CLI flag to forward ("none", "auto", or profile name)
	LocalMux          string         // "direct" (default) | "tmux" (optional local tmux -L hrun for /sessions cockpit)
	TmuxMouse         string         // "off" (default, native drag+Cmd+C & Cmd+Click) | "on" (tmux mouse scroll)
}

// DetectLocalTmux checks if tmux is available on the local machine (including Homebrew paths).
func DetectLocalTmux() bool {
	if _, err := exec.LookPath("tmux"); err == nil {
		return true
	}
	for _, candidate := range []string{"/opt/homebrew/bin/tmux", "/usr/local/bin/tmux"} {
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

func resolveLocalTmuxBin() string {
	if p, err := exec.LookPath("tmux"); err == nil {
		return p
	}
	for _, candidate := range []string{"/opt/homebrew/bin/tmux", "/usr/local/bin/tmux"} {
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			return candidate
		}
	}
	return ""
}

func HarnessCommand(harness string) ([]string, error) {
	if cfg, ok := BuiltinHarnessByID(harness); ok {
		out := make([]string, 0, 1+len(cfg.Args))
		out = append(out, cfg.Command)
		out = append(out, cfg.Args...)
		return out, nil
	}
	return nil, NewAPIError(http.StatusBadRequest, "不支持的 Harness："+harness)
}

func targetCommandParts(target LaunchTarget) ([]string, error) {
	if len(target.HarnessCmd) > 0 && strings.TrimSpace(target.HarnessCmd[0]) != "" {
		return target.HarnessCmd, nil
	}
	return HarnessCommand(target.Harness)
}

func ShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func ShellJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = ShellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

var nonSessionChar = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func SessionName(projectSlug, harness string) string {
	slug := nonSessionChar.ReplaceAllString(projectSlug, "-")
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "project"
	}
	return fmt.Sprintf("hrun-%s-%s", slug, harness)
}

func TabTitle(target LaunchTarget) string {
	hostLabel := target.Host.Name
	if hostLabel == "" {
		hostLabel = target.Host.Destination
		if at := strings.LastIndex(hostLabel, "@"); at >= 0 {
			hostLabel = hostLabel[at+1:]
		}
	}
	label := target.ProjectSlug
	if label == "" {
		label = target.ProjectName
	}
	if label == "" {
		label = filepath.Base(target.Path)
	}
	return fmt.Sprintf("%s · %s · %s", label, target.Harness, hostLabel)
}

func SetTabTitle(title string) {
	if os.Getenv("HRUN_TAB_TITLE") == "0" {
		return
	}
	fi, err := os.Stdout.Stat()
	if err != nil || (fi.Mode()&os.ModeCharDevice) == 0 {
		return
	}
	if os.Getenv("TERM_PROGRAM") == "ghostty" {
		if osa, err := exec.LookPath("osascript"); err == nil {
			script := `on run argv
  tell application "Ghostty"
    set currentTab to selected tab of front window
    perform action ("set_tab_title:" & item 1 of argv) on focused terminal of currentTab
  end tell
end run
`
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			cmd := exec.CommandContext(ctx, osa, "-", title)
			cmd.Stdin = strings.NewReader(script)
			err := cmd.Run()
			cancel()
			if err == nil {
				return
			}
		}
	}
	fmt.Printf("\033]2;%s\007", title)
}

// ProxyProbeAddr extracts the TCP host:port to probe for a proxy profile.
func ProxyProbeAddr(p ProxyProfile) (string, string, bool) {
	for _, raw := range []string{p.HTTPSProxy, p.HTTPProxy, p.AllProxy} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Host == "" {
			continue
		}
		host := parsed.Hostname()
		port := parsed.Port()
		if host == "" {
			host = "127.0.0.1"
		}
		if port == "" {
			continue
		}
		return host, port, true
	}
	return "", "", false
}

// DetectLocalProxy returns the first proxy profile whose local port is currently listening.
func DetectLocalProxy(profiles []ProxyProfile) *ProxyProfile {
	for i := range profiles {
		host, port, ok := ProxyProbeAddr(profiles[i])
		if !ok {
			continue
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 80*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			matched := profiles[i]
			return &matched
		}
	}
	return nil
}

// PopulateTargetProxy resolves proxy configuration onto a LaunchTarget from store + optional override string ("auto", "none", or profile name).
func PopulateTargetProxy(store *Store, target *LaunchTarget, proxyOverride string) error {
	profiles, err := store.ListProxyProfiles()
	if err != nil {
		return err
	}
	target.AutoProxyProfiles = profiles

	override := strings.TrimSpace(proxyOverride)
	if override != "" {
		target.ProxyFlagOverride = override
		switch strings.ToLower(override) {
		case ProxyModeAuto:
			target.ProxyMode = ProxyModeAuto
			target.ProxyProfile = nil
			return nil
		case ProxyModeNone, "off", "direct":
			target.ProxyMode = ProxyModeNone
			target.ProxyProfile = nil
			return nil
		default:
			p, err := store.FindProxyProfileByName(override)
			if err != nil {
				return err
			}
			target.ProxyMode = ProxyModeProfile
			target.ProxyProfile = &p
			return nil
		}
	}

	mode := target.Host.ProxyMode
	if mode == "" {
		mode = ProxyModeAuto
	}
	target.ProxyMode = mode
	if mode == ProxyModeProfile && target.Host.ProxyProfileID != nil {
		if p, err := store.GetProxyProfile(*target.Host.ProxyProfileID); err == nil {
			target.ProxyProfile = &p
		} else {
			target.ProxyMode = ProxyModeAuto
		}
	}
	return nil
}

func envProxyOverride() (httpVal, httpsVal, allVal string, hasOverride bool) {
	vHTTP, okHTTP := os.LookupEnv("HRUN_HTTP_PROXY")
	vHTTPS, okHTTPS := os.LookupEnv("HRUN_HTTPS_PROXY")
	vAll, okAll := os.LookupEnv("HRUN_ALL_PROXY")
	if !okHTTP && !okHTTPS && !okAll {
		return "", "", "", false
	}
	return vHTTP, vHTTPS, vAll, true
}

const defaultNoProxy = "localhost,127.0.0.1,::1"

func proxyEnvPairs(httpVal, httpsVal, allVal string) [][2]string {
	pairs := make([][2]string, 0, 8)
	if httpsVal != "" {
		pairs = append(pairs,
			[2]string{"https_proxy", httpsVal},
			[2]string{"HTTPS_PROXY", httpsVal},
		)
	}
	if httpVal != "" {
		pairs = append(pairs,
			[2]string{"http_proxy", httpVal},
			[2]string{"HTTP_PROXY", httpVal},
		)
	}
	if allVal != "" {
		pairs = append(pairs,
			[2]string{"all_proxy", allVal},
			[2]string{"ALL_PROXY", allVal},
		)
	}
	if len(pairs) > 0 {
		pairs = append(pairs,
			[2]string{"no_proxy", defaultNoProxy},
			[2]string{"NO_PROXY", defaultNoProxy},
		)
	}
	return pairs
}

func proxyExportArgs(httpVal, httpsVal, allVal string) []string {
	pairs := proxyEnvPairs(httpVal, httpsVal, allVal)
	exports := make([]string, 0, len(pairs))
	for _, kv := range pairs {
		exports = append(exports, kv[0]+"="+ShellQuote(kv[1]))
	}
	return exports
}

func wrapCmdWithProxyEnv(cmdParts []string, httpVal, httpsVal, allVal string, clearProxy bool) []string {
	pairs := proxyEnvPairs(httpVal, httpsVal, allVal)
	if len(pairs) == 0 && !clearProxy {
		return cmdParts
	}
	wrapped := []string{"env"}
	if clearProxy {
		for _, k := range []string{"http_proxy", "https_proxy", "all_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
			wrapped = append(wrapped, "-u", k)
		}
	}
	for _, kv := range pairs {
		wrapped = append(wrapped, kv[0]+"="+kv[1])
	}
	return append(wrapped, cmdParts...)
}

func resolveLocalProxyValues(target LaunchTarget) (label, httpVal, httpsVal, allVal string) {
	if h, hs, a, ok := envProxyOverride(); ok {
		if h == "" && hs == "" && a == "" {
			return "直连（环境变量）", "", "", ""
		}
		return "环境变量代理", h, hs, a
	}
	mode := target.ProxyMode
	if mode == "" {
		mode = target.Host.ProxyMode
	}
	if mode == "" {
		mode = ProxyModeAuto
	}
	switch mode {
	case ProxyModeNone:
		return "直连", "", "", ""
	case ProxyModeProfile:
		if target.ProxyProfile != nil {
			return target.ProxyProfile.Name, target.ProxyProfile.HTTPProxy, target.ProxyProfile.HTTPSProxy, target.ProxyProfile.AllProxy
		}
		return "直连", "", "", ""
	default: // ProxyModeAuto
		if detected := DetectLocalProxy(target.AutoProxyProfiles); detected != nil {
			return detected.Name + "（自动探测）", detected.HTTPProxy, detected.HTTPSProxy, detected.AllProxy
		}
		return "直连（未检测到活跃 VPN）", "", "", ""
	}
}

func buildRemoteProxySnippet(target LaunchTarget) string {
	if h, hs, a, ok := envProxyOverride(); ok {
		exports := proxyExportArgs(h, hs, a)
		if len(exports) == 0 {
			return ""
		}
		return "export " + strings.Join(exports, " ")
	}
	mode := target.ProxyMode
	if mode == "" {
		mode = target.Host.ProxyMode
	}
	if mode == "" {
		mode = ProxyModeAuto
	}
	switch mode {
	case ProxyModeNone:
		return ""
	case ProxyModeProfile:
		if target.ProxyProfile == nil {
			return ""
		}
		exports := proxyExportArgs(target.ProxyProfile.HTTPProxy, target.ProxyProfile.HTTPSProxy, target.ProxyProfile.AllProxy)
		if len(exports) == 0 {
			return ""
		}
		return "export " + strings.Join(exports, " ")
	default: // ProxyModeAuto
		var clauses []string
		for _, p := range target.AutoProxyProfiles {
			host, port, ok := ProxyProbeAddr(p)
			if !ok {
				continue
			}
			exports := proxyExportArgs(p.HTTPProxy, p.HTTPSProxy, p.AllProxy)
			if len(exports) == 0 {
				continue
			}
			cond := fmt.Sprintf("nc -z -w 1 %s %s >/dev/null 2>&1", ShellQuote(host), ShellQuote(port))
			kw := "if"
			if len(clauses) > 0 {
				kw = "elif"
			}
			clauses = append(clauses, fmt.Sprintf("%s %s; then export %s", kw, cond, strings.Join(exports, " ")))
		}
		if len(clauses) == 0 {
			return ""
		}
		return strings.Join(clauses, "; ") + "; fi"
	}
}

const (
	// Default HRun tmux config keeps mouse on so trackpad/wheel smoothly scrolls tmux's
	// 50,000-line history across all TUI agents (agy/claude/codex/opencode) and reattaches
	// without ever triggering terminal Alternate Scroll Mode (Up Arrow / input history).
	// Mouse drag / double-click / triple-click auto-copies to the local system clipboard via
	// OSC 52; Shift+Drag selects natively; Cmd+Click (iTerm2) or Shift+Cmd+Click (Ghostty/WezTerm/Kitty)
	// opens URLs and OSC 8 hyperlinks.
	hrunTmuxConfContent = `set -qs default-terminal "xterm-256color"
set -qs terminal-overrides[0] "xterm*:Tc"
set -qs terminal-overrides[1] "wezterm*:Tc"
set -qs terminal-overrides[2] "alacritty*:Tc"
set -qs terminal-features[0] "xterm*:clipboard:ccolour:cstyle:focus:title:hyperlinks:extkeys:sync:RGB"
set -qs terminal-features[1] "wezterm*:clipboard:ccolour:cstyle:focus:title:hyperlinks:extkeys:sync:RGB"
set -qs terminal-features[2] "alacritty*:clipboard:ccolour:cstyle:focus:title:hyperlinks:extkeys:sync:RGB"
set -qg mouse on
set -qg history-limit 50000
set -qg status off
set -qs escape-time 10
set -qs focus-events on
set -qs set-clipboard on
set -qg allow-passthrough on
set -qs extended-keys on
set -ga update-environment " HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY http_proxy https_proxy all_proxy no_proxy"
bind-key -T root WheelUpPane if-shell -F "#{||:#{alternate_on},#{pane_in_mode},#{mouse_any_flag}}" "send-keys -M" "copy-mode -e; send-keys -X -N 2 scroll-up"
bind-key -T copy-mode WheelUpPane select-pane \; send-keys -X -N 2 scroll-up
bind-key -T copy-mode WheelDownPane select-pane \; send-keys -X -N 2 scroll-down
bind-key -T copy-mode-vi WheelUpPane select-pane \; send-keys -X -N 2 scroll-up
bind-key -T copy-mode-vi WheelDownPane select-pane \; send-keys -X -N 2 scroll-down
`
	// Opt-out native mouse mode (HRUN_TMUX_MOUSE=0): disables tmux mouse capture and strips
	// smcup/rmcup so native terminal drag+Cmd+C and plain Cmd+Click work without Shift, at
	// the cost of losing trackpad scrolling into tmux's internal scrollback history.
	hrunTmuxConfMouseOff = `set -qs default-terminal "xterm-256color"
set -qs terminal-overrides[0] "xterm*:Tc:smcup@:rmcup@"
set -qs terminal-overrides[1] "wezterm*:Tc:smcup@:rmcup@"
set -qs terminal-overrides[2] "alacritty*:Tc:smcup@:rmcup@"
set -qs terminal-features[0] "xterm*:clipboard:ccolour:cstyle:focus:title:hyperlinks:extkeys:sync:RGB"
set -qs terminal-features[1] "wezterm*:clipboard:ccolour:cstyle:focus:title:hyperlinks:extkeys:sync:RGB"
set -qs terminal-features[2] "alacritty*:clipboard:ccolour:cstyle:focus:title:hyperlinks:extkeys:sync:RGB"
set -qg mouse off
set -qg history-limit 50000
set -qg status off
set -qs escape-time 10
set -qs focus-events on
set -qs set-clipboard on
set -qg allow-passthrough on
set -qs extended-keys on
set -ga update-environment " HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY http_proxy https_proxy all_proxy no_proxy"
`
	hrunScreenRCContent = `defutf8 on
term xterm-256color
termcapinfo xterm* ti@:te@
termcapinfo xterm-ghostty ti@:te@
termcapinfo wezterm* ti@:te@
termcapinfo alacritty* ti@:te@
defscrollback 50000
altscreen off
`
)

func tmuxMouseEnabled(pref string) bool {
	if env := strings.ToLower(strings.TrimSpace(os.Getenv("HRUN_TMUX_MOUSE"))); env != "" {
		switch env {
		case "1", "true", "on", "yes":
			return true
		case "0", "false", "off", "no":
			return false
		}
	}
	switch strings.ToLower(strings.TrimSpace(pref)) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}

func hrunTmuxConf(pref string) string {
	if !tmuxMouseEnabled(pref) {
		return hrunTmuxConfMouseOff
	}
	return hrunTmuxConfContent
}

func hrunLocalTmuxConf(pref string) string {
	conf := hrunTmuxConf(pref)
	if tmuxMouseEnabled(pref) && runtime.GOOS == "darwin" {
		// On local macOS, also pipe tmux copy-mode selections to pbcopy so
		// Terminal.app (which lacks OSC 52) copies dragged text to the clipboard.
		conf += "set -qs copy-command \"pbcopy\"\n"
	}
	return conf
}

var skipLiveTmuxReload bool

// ReloadLocalTmuxConfig writes the active local tmux config and reloads any running local tmux -L hrun server.
func ReloadLocalTmuxConfig(pref string) {
	if skipLiveTmuxReload {
		return
	}
	tmuxBin := resolveLocalTmuxBin()
	if tmuxBin == "" {
		return
	}
	confPath := filepath.Join(os.TempDir(), fmt.Sprintf(".hrun-tmux-%d.conf", os.Getuid()))
	_ = os.WriteFile(confPath, []byte(hrunLocalTmuxConf(pref)), 0o600)
	_ = exec.Command(tmuxBin, "-L", "hrun", "source-file", confPath).Run()
}

// ReloadRemoteTmuxConfigAsync pushes the active tmux config to all configured SSH hosts in the background
// so already-running remote tmux -L hrun sessions immediately pick up mouse/copy mode changes.
func ReloadRemoteTmuxConfigAsync(hosts []Host, pref string) {
	if skipLiveTmuxReload {
		return
	}
	conf := hrunTmuxConf(pref)
	script := fmt.Sprintf(
		`PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"; `+
			`if command -v tmux >/dev/null 2>&1 && tmux -L hrun list-sessions >/dev/null 2>&1; then `+
			`  TCFG="/tmp/.hrun-tmux-$(id -u).conf"; `+
			`  printf '%%s' %s > "$TCFG"; `+
			`  tmux -L hrun source-file "$TCFG" >/dev/null 2>&1 || true; `+
			`fi`,
		ShellQuote(conf),
	)
	for _, h := range hosts {
		if h.Kind != HostKindSSH {
			continue
		}
		host := h
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			_, _ = runHostSSHScript(ctx, host, script, nil)
		}()
	}
}

func buildRemoteInnerCommand(target LaunchTarget) (string, error) {
	cmdParts, err := targetCommandParts(target)
	if err != nil {
		return "", err
	}
	sessionName := SessionName(target.ProjectSlug, target.Harness)
	proxySnippet := buildRemoteProxySnippet(target)

	var sessionCmd string
	if proxySnippet != "" {
		sessionCmd = fmt.Sprintf("cd %s && { %s; } && exec %s", ShellQuote(target.Path), proxySnippet, ShellJoin(cmdParts))
	} else {
		sessionCmd = fmt.Sprintf("cd %s && exec %s", ShellQuote(target.Path), ShellJoin(cmdParts))
	}

	muxInit := `MUX="${HRUN_REMOTE_MUX:-auto}"`
	switch localMux := strings.ToLower(strings.TrimSpace(os.Getenv("HRUN_REMOTE_MUX"))); localMux {
	case "auto", "tmux", "screen", "direct":
		muxInit = "MUX=" + ShellQuote(localMux)
	}

	tmuxShellCmd := fmt.Sprintf(`RSH="${SHELL:-/bin/zsh}"; [ -x "$RSH" ] || RSH=/bin/sh; exec "$RSH" -lc %s`, ShellQuote(sessionCmd))

	// Ensure remote TERM is valid (falls back to xterm-256color if remote lacks xterm-ghostty terminfo),
	// then prefer tmux (smooth trackpad scroll across 50k history + OSC 52 auto-copy + OSC 8 hyperlinks
	// by default, or HRUN_TMUX_MOUSE=0 for native mouse-off mode, isolated -L hrun socket)
	// and fall back to screen with ti@:te@ + altscreen off so Ghostty native scroll & Cmd+Backspace work.
	return fmt.Sprintf(
		`PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"; `+
			`infocmp "$TERM" >/dev/null 2>&1 || export TERM=xterm-256color; `+
			`if ! command -v %s >/dev/null 2>&1; then echo '远程主机未安装 Harness：%s' >&2; exit 127; fi; `+
			`RSH="${SHELL:-/bin/zsh}"; [ -x "$RSH" ] || RSH=/bin/sh; `+
			`%s; `+
			`if [ "$MUX" = "direct" ]; then exec "$RSH" -lc %s; fi; `+
			`if [ "$MUX" != "screen" ] && command -v tmux >/dev/null 2>&1; then `+
			`  TCFG="/tmp/.hrun-tmux-$(id -u).conf"; `+
			`  printf '%%s' %s > "$TCFG"; `+
			`  tmux -L hrun source-file "$TCFG" >/dev/null 2>&1 || true; `+
			`  exec tmux -L hrun -f "$TCFG" new-session -A -s %s %s; `+
			`fi; `+
			`if command -v screen >/dev/null 2>&1; then `+
			`  SCFG="/tmp/.hrun-screenrc-$(id -u)"; `+
			`  printf '%%s' %s > "$SCFG"; `+
			`  exec screen -U -c "$SCFG" -xRR %s "$RSH" -lc %s; `+
			`fi; `+
			`echo '远程主机未安装 tmux 或 screen。' >&2; exit 127`,
		ShellQuote(cmdParts[0]),
		target.Harness,
		muxInit,
		ShellQuote(sessionCmd),
		ShellQuote(hrunTmuxConf(target.TmuxMouse)),
		ShellQuote(sessionName),
		ShellQuote(tmuxShellCmd),
		ShellQuote(hrunScreenRCContent),
		ShellQuote(sessionName),
		ShellQuote(sessionCmd),
	), nil
}

func BuildRemoteCommand(target LaunchTarget) (string, error) {
	remoteInner, err := buildRemoteInnerCommand(target)
	if err != nil {
		return "", err
	}
	return "sh -c " + ShellQuote(`if [ -x /bin/zsh ]; then exec /bin/zsh -ic `+ShellQuote(remoteInner)+`; else exec /bin/bash -ic `+ShellQuote(remoteInner)+`; fi`), nil
}

func applyEnvOverrides(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		if _, replaced := overrides[key]; replaced {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		if v != "" {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// RunSession executes the target directly in the current terminal (replacing process via exec).
func RunSession(target LaunchTarget) error {
	if target.Host.Kind == HostKindLocal {
		cmdParts, err := targetCommandParts(target)
		if err != nil {
			return err
		}
		binary, err := exec.LookPath(cmdParts[0])
		if err != nil {
			return fmt.Errorf("本机未安装 Harness：%s", target.Harness)
		}
		if err := os.Chdir(target.Path); err != nil {
			return fmt.Errorf("无法进入本地目录 %s：%w", target.Path, err)
		}
		proxyLabel, httpVal, httpsVal, allVal := resolveLocalProxyValues(target)
		env := os.Environ()
		if httpVal != "" || httpsVal != "" || allVal != "" {
			overrides := map[string]string{}
			for _, kv := range proxyEnvPairs(httpVal, httpsVal, allVal) {
				overrides[kv[0]] = kv[1]
			}
			env = applyEnvOverrides(env, overrides)
		} else if target.ProxyMode == ProxyModeNone {
			env = applyEnvOverrides(env, map[string]string{
				"http_proxy":  "",
				"https_proxy": "",
				"all_proxy":   "",
				"HTTP_PROXY":  "",
				"HTTPS_PROXY": "",
				"ALL_PROXY":   "",
			})
		}
		SetTabTitle(TabTitle(target))
		localMux := strings.ToLower(strings.TrimSpace(os.Getenv("HRUN_LOCAL_MUX")))
		if localMux == "" {
			localMux = strings.ToLower(strings.TrimSpace(target.LocalMux))
		}
		if localMux == "tmux" {
			if tmuxBin := resolveLocalTmuxBin(); tmuxBin != "" {
				sessionName := SessionName(target.ProjectSlug, target.Harness)
				confPath := filepath.Join(os.TempDir(), fmt.Sprintf(".hrun-tmux-%d.conf", os.Getuid()))
				_ = os.WriteFile(confPath, []byte(hrunLocalTmuxConf(target.TmuxMouse)), 0o600)
				_ = exec.Command(tmuxBin, "-L", "hrun", "source-file", confPath).Run()
				fmt.Printf("本机启动（tmux 可监控） %s · %s · %s\n", target.Path, target.Harness, proxyLabel)
				paneCmd := wrapCmdWithProxyEnv(cmdParts, httpVal, httpsVal, allVal, target.ProxyMode == ProxyModeNone)
				tmuxArgs := []string{"tmux", "-L", "hrun", "-f", confPath, "new-session", "-A", "-s", sessionName, "-c", target.Path}
				tmuxArgs = append(tmuxArgs, paneCmd...)
				return syscall.Exec(tmuxBin, tmuxArgs, env)
			}
		}
		fmt.Printf("本机启动 %s · %s · %s\n", target.Path, target.Harness, proxyLabel)
		return syscall.Exec(binary, cmdParts, env)
	}

	remoteCmd, err := BuildRemoteCommand(target)
	if err != nil {
		return err
	}
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		return fmt.Errorf("未找到 ssh 命令：%w", err)
	}
	SetTabTitle(TabTitle(target))
	fmt.Printf("连接 %s · %s · %s（断线保活：tmux Ctrl+B D / screen Ctrl+A D）\n", target.Host.Destination, target.Path, target.Harness)
	sshArgs := []string{"ssh", "-t"}
	sshArgs = append(sshArgs, target.Host.SSHCommonArgs()...)
	sshArgs = append(sshArgs, target.Host.SSHTarget(), remoteCmd)
	return syscall.Exec(sshBin, sshArgs, os.Environ())
}

// LaunchInBackgroundTmux starts (or keeps) a detached tmux -L hrun session without opening any GUI terminal window.
// Ideal for headless servers (e.g. MacStudio under launchd) and remote triggers such as hrun-bot.
func LaunchInBackgroundTmux(ctx context.Context, target LaunchTarget) (displayCmd, proxyLabel string, err error) {
	cmdParts, err := targetCommandParts(target)
	if err != nil {
		return "", "", err
	}
	sessionName := SessionName(target.ProjectSlug, target.Harness)
	if target.Host.Kind == HostKindLocal {
		tmuxBin := resolveLocalTmuxBin()
		if tmuxBin == "" {
			return "", "", NewAPIError(http.StatusBadRequest, "本机未安装 tmux，无法后台静默拉起会话")
		}
		if fi, statErr := os.Stat(target.Path); statErr != nil || !fi.IsDir() {
			return "", "", NewAPIError(http.StatusBadRequest, "本地目录不存在："+target.Path)
		}
		var httpVal, httpsVal, allVal string
		proxyLabel, httpVal, httpsVal, allVal = resolveLocalProxyValues(target)
		confPath := filepath.Join(os.TempDir(), fmt.Sprintf(".hrun-tmux-%d.conf", os.Getuid()))
		_ = os.WriteFile(confPath, []byte(hrunLocalTmuxConf(target.TmuxMouse)), 0o600)
		_ = exec.CommandContext(ctx, tmuxBin, "-L", "hrun", "source-file", confPath).Run()

		// If session already exists, keep it untouched.
		if exec.CommandContext(ctx, tmuxBin, "-L", "hrun", "has-session", "-t", sessionName).Run() == nil {
			return fmt.Sprintf("tmux -L hrun attach -t %s", sessionName), proxyLabel, nil
		}

		// Resolve harness binary under standard macOS/Homebrew/user PATHs so headless launchd finds it cleanly.
		if _, lpErr := exec.LookPath(cmdParts[0]); lpErr != nil {
			if resolved := resolveHarnessBinary(cmdParts[0]); resolved != "" {
				cmdParts[0] = resolved
			}
		}
		paneCmd := wrapCmdWithProxyEnv(cmdParts, httpVal, httpsVal, allVal, target.ProxyMode == ProxyModeNone)
		tmuxArgs := []string{"-L", "hrun", "-f", confPath, "new-session", "-d", "-s", sessionName, "-c", target.Path}
		tmuxArgs = append(tmuxArgs, paneCmd...)
		out, runErr := exec.CommandContext(ctx, tmuxBin, tmuxArgs...).CombinedOutput()
		if runErr != nil {
			return "", proxyLabel, NewAPIError(http.StatusInternalServerError, fmt.Sprintf("后台启动 tmux 会话失败：%s", trimCommandOutput(out)))
		}
		return fmt.Sprintf("tmux -L hrun attach -t %s", sessionName), proxyLabel, nil
	}

	proxySnippet := buildRemoteProxySnippet(target)
	var sessionCmd string
	if proxySnippet != "" {
		sessionCmd = fmt.Sprintf("cd %s && { %s; } && exec %s", ShellQuote(target.Path), proxySnippet, ShellJoin(cmdParts))
	} else {
		sessionCmd = fmt.Sprintf("cd %s && exec %s", ShellQuote(target.Path), ShellJoin(cmdParts))
	}
	tmuxShellCmd := fmt.Sprintf(`RSH="${SHELL:-/bin/zsh}"; [ -x "$RSH" ] || RSH=/bin/sh; exec "$RSH" -lc %s`, ShellQuote(sessionCmd))
	script := fmt.Sprintf(
		`PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"; `+
			`if ! command -v tmux >/dev/null 2>&1; then echo '远端未安装 tmux' >&2; exit 127; fi; `+
			`if tmux -L hrun has-session -t %s 2>/dev/null; then exit 0; fi; `+
			`TCFG="/tmp/.hrun-tmux-$(id -u).conf"; printf '%%s' %s > "$TCFG"; `+
			`tmux -L hrun source-file "$TCFG" >/dev/null 2>&1 || true; `+
			`tmux -L hrun -f "$TCFG" new-session -d -s %s %s`,
		ShellQuote(sessionName),
		ShellQuote(hrunTmuxConf(target.TmuxMouse)),
		ShellQuote(sessionName),
		ShellQuote(tmuxShellCmd),
	)
	sshCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, runErr := runHostSSHScript(sshCtx, target.Host, script, nil)
	if runErr != nil {
		return "", "远端代理", NewAPIError(http.StatusBadGateway, fmt.Sprintf("远端后台启动 tmux 会话失败：%s", trimCommandOutput(out)))
	}
	return fmt.Sprintf("ssh %s tmux -L hrun attach -t %s", target.Host.SSHTarget(), sessionName), "远端自动探测", nil
}

// LaunchInGhostty opens a new Ghostty tab (or window if none open) and starts the target session.
func LaunchInGhostty(hrunBin string, target LaunchTarget) (string, string, error) {
	displayCmd, proxyLabel, _, err := LaunchInTerminal(hrunBin, TerminalGhostty, target)
	return displayCmd, proxyLabel, err
}
