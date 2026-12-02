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
	ProxyMode         string         // "auto" | "profile" | "none" (defaults to Host.ProxyMode)
	ProxyProfile      *ProxyProfile  // used when ProxyMode == "profile"
	AutoProxyProfiles []ProxyProfile // ordered candidates for ProxyMode == "auto"
	ProxyFlagOverride string         // optional CLI flag to forward ("none", "auto", or profile name)
}

func HarnessCommand(harness string) ([]string, error) {
	switch harness {
	case "agy":
		return []string{"agy", "--dangerously-skip-permissions"}, nil
	case "kimi":
		return []string{"kimi", "--auto"}, nil
	case "claude":
		return []string{"claude", "--dangerously-skip-permissions"}, nil
	default:
		return nil, NewAPIError(http.StatusBadRequest, "不支持的 Harness："+harness)
	}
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

func proxyExportArgs(httpVal, httpsVal, allVal string) []string {
	exports := []string{}
	if httpsVal != "" {
		exports = append(exports, "https_proxy="+ShellQuote(httpsVal))
	}
	if httpVal != "" {
		exports = append(exports, "http_proxy="+ShellQuote(httpVal))
	}
	if allVal != "" {
		exports = append(exports, "all_proxy="+ShellQuote(allVal))
	}
	return exports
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
	hrunTmuxConfContent = `set -qg default-terminal "xterm-256color"
set -qas terminal-overrides ",xterm*:Tc"
set -qg mouse on
set -qg history-limit 50000
set -qg status off
set -qg escape-time 10
set -qg focus-events on
set -qg set-clipboard on
set -qs extended-keys on
set -qas terminal-features ",xterm*:extkeys"
`
	hrunScreenRCContent = `term xterm-256color
termcapinfo xterm* ti@:te@
termcapinfo xterm-ghostty ti@:te@
defscrollback 50000
altscreen off
`
)

func buildRemoteInnerCommand(target LaunchTarget) (string, error) {
	cmdParts, err := HarnessCommand(target.Harness)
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
	// then prefer tmux (mouse trackpad scroll + extended keys + 50k scrollback, isolated -L hrun socket)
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
			`  exec tmux -L hrun -f "$TCFG" new-session -A -s %s %s; `+
			`fi; `+
			`if command -v screen >/dev/null 2>&1; then `+
			`  SCFG="/tmp/.hrun-screenrc-$(id -u)"; `+
			`  printf '%%s' %s > "$SCFG"; `+
			`  exec screen -c "$SCFG" -xRR %s "$RSH" -lc %s; `+
			`fi; `+
			`echo '远程主机未安装 tmux 或 screen。' >&2; exit 127`,
		ShellQuote(cmdParts[0]),
		target.Harness,
		muxInit,
		ShellQuote(sessionCmd),
		ShellQuote(hrunTmuxConfContent),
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
		cmdParts, err := HarnessCommand(target.Harness)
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
			env = applyEnvOverrides(env, map[string]string{
				"http_proxy":  httpVal,
				"https_proxy": httpsVal,
				"all_proxy":   allVal,
				"HTTP_PROXY":  httpVal,
				"HTTPS_PROXY": httpsVal,
				"ALL_PROXY":   allVal,
			})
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

// LaunchInGhostty opens a new Ghostty tab (or window if none open) and starts the target session.
func LaunchInGhostty(hrunBin string, target LaunchTarget) (string, string, error) {
	title := TabTitle(target)
	var shellCmd, displayCmd, initDir, proxyLabel string

	if target.Host.Kind == HostKindLocal {
		cmdParts, err := HarnessCommand(target.Harness)
		if err != nil {
			return "", "", err
		}
		initDir = target.Path
		var httpVal, httpsVal, allVal string
		proxyLabel, httpVal, httpsVal, allVal = resolveLocalProxyValues(target)
		exports := proxyExportArgs(httpVal, httpsVal, allVal)
		harnessCmd := ShellJoin(cmdParts)
		if len(exports) > 0 {
			shellCmd = fmt.Sprintf("export %s && %s", strings.Join(exports, " "), harnessCmd)
		} else {
			shellCmd = harnessCmd
		}
		displayCmd = fmt.Sprintf("cd %s && %s", ShellQuote(target.Path), shellCmd)
	} else {
		initDir = os.Getenv("HOME")
		args := []string{hrunBin, "-H", target.Host.Destination, "-a", target.Harness}
		if target.ProxyFlagOverride != "" {
			args = append(args, "-p", target.ProxyFlagOverride)
		}
		if target.ProjectSlug != "" {
			args = append(args, "--path", target.Path, target.ProjectSlug)
			displayCmd = fmt.Sprintf("hrun -H %s -a %s %s", ShellQuote(target.Host.Destination), ShellQuote(target.Harness), ShellQuote(target.ProjectSlug))
		} else {
			args = append(args, target.Path)
			displayCmd = fmt.Sprintf("hrun -H %s -a %s %s", ShellQuote(target.Host.Destination), ShellQuote(target.Harness), ShellQuote(target.Path))
		}
		// Web handler already records the launch event; suppress duplicate CLI launch log.
		shellCmd = "HRUN_NO_LOG=1 " + ShellJoin(args)
		switch target.ProxyMode {
		case ProxyModeNone:
			proxyLabel = "直连"
		case ProxyModeProfile:
			if target.ProxyProfile != nil {
				proxyLabel = target.ProxyProfile.Name
			}
		default:
			proxyLabel = "远端自动探测"
		}
	}

	script := `on run argv
  tell application "Ghostty"
    activate
    set cfg to new surface configuration
    set initial working directory of cfg to item 3 of argv
    if (count of windows) > 0 then
      set newTab to new tab in front window with configuration cfg
      set targetTerm to focused terminal of newTab
    else
      set newWin to new window with configuration cfg
      set targetTerm to focused terminal of selected tab of newWin
    end if
    perform action ("set_tab_title:" & item 2 of argv) on targetTerm
    input text (item 1 of argv) to targetTerm
    send key "enter" to targetTerm
  end tell
end run
`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "osascript", "-", shellCmd, title, initDir)
	cmd.Stdin = strings.NewReader(script)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", NewAPIError(http.StatusInternalServerError, fmt.Sprintf("无法打开 Ghostty：%s %s", err, strings.TrimSpace(string(output))))
	}
	return displayCmd, proxyLabel, nil
}
