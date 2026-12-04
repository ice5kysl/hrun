package hrun

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	TerminalAuto     = "auto"
	TerminalGhostty  = "ghostty"
	TerminalITerm2   = "iterm2"
	TerminalWezTerm  = "wezterm"
	TerminalKitty    = "kitty"
	TerminalAppleApp = "terminal"
)

type TerminalInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	IsDefault bool   `json:"isDefault"`
	IsActive  bool   `json:"isActive"`
}

var terminalCatalog = []struct {
	ID       string
	Name     string
	AppNames []string
	Bins     []string
}{
	{ID: TerminalGhostty, Name: "Ghostty", AppNames: []string{"Ghostty.app"}, Bins: []string{"ghostty"}},
	{ID: TerminalITerm2, Name: "iTerm2", AppNames: []string{"iTerm.app", "iTerm2.app"}, Bins: nil},
	{ID: TerminalWezTerm, Name: "WezTerm", AppNames: []string{"WezTerm.app"}, Bins: []string{"wezterm"}},
	{ID: TerminalKitty, Name: "Kitty", AppNames: []string{"kitty.app", "Kitty.app"}, Bins: []string{"kitty"}},
	{ID: TerminalAppleApp, Name: "Terminal.app", AppNames: []string{"Terminal.app"}, Bins: nil},
}

func ValidateTerminal(id string) error {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "", TerminalAuto, TerminalGhostty, TerminalITerm2, TerminalWezTerm, TerminalKitty, TerminalAppleApp:
		return nil
	default:
		return NewAPIError(http.StatusBadRequest, "不支持的终端类型："+id+"（可选：auto、ghostty、iterm2、wezterm、kitty、terminal）")
	}
}

func isMacAppInstalled(appNames []string) bool {
	if runtime.GOOS != "darwin" || len(appNames) == 0 {
		return false
	}
	home := os.Getenv("HOME")
	roots := []string{"/Applications", "/System/Applications", "/System/Applications/Utilities"}
	if home != "" {
		roots = append(roots, filepath.Join(home, "Applications"))
	}
	for _, root := range roots {
		for _, app := range appNames {
			if st, err := os.Stat(filepath.Join(root, app)); err == nil && st.IsDir() {
				return true
			}
		}
	}
	return false
}

func isTerminalInstalled(id string) bool {
	for _, cat := range terminalCatalog {
		if cat.ID != id {
			continue
		}
		if isMacAppInstalled(cat.AppNames) {
			return true
		}
		for _, b := range cat.Bins {
			if resolveHarnessBinary(b) != "" {
				return true
			}
		}
		return false
	}
	return false
}

// ResolveTerminal returns the concrete terminal ID to use given the configured preference ("auto" or a terminal ID).
func ResolveTerminal(pref string) string {
	pref = strings.ToLower(strings.TrimSpace(pref))
	if env := strings.ToLower(strings.TrimSpace(os.Getenv("HRUN_TERMINAL"))); env != "" && ValidateTerminal(env) == nil {
		pref = env
	}
	if pref != "" && pref != TerminalAuto {
		return pref
	}
	for _, cat := range terminalCatalog {
		if isTerminalInstalled(cat.ID) {
			return cat.ID
		}
	}
	return TerminalGhostty
}

func InspectTerminals(pref string) ([]TerminalInfo, string) {
	pref = strings.ToLower(strings.TrimSpace(pref))
	if pref == "" {
		pref = TerminalAuto
	}
	resolved := ResolveTerminal(pref)
	out := make([]TerminalInfo, 0, len(terminalCatalog))
	for _, cat := range terminalCatalog {
		out = append(out, TerminalInfo{
			ID:        cat.ID,
			Name:      cat.Name,
			Installed: isTerminalInstalled(cat.ID),
			IsDefault: pref == cat.ID,
			IsActive:  resolved == cat.ID,
		})
	}
	return out, resolved
}

func buildTerminalLaunchSpec(hrunBin string, target LaunchTarget) (title, initDir, shellCmd, displayCmd, proxyLabel string, err error) {
	title = TabTitle(target)
	if target.Host.Kind == HostKindLocal {
		cmdParts, cerr := targetCommandParts(target)
		if cerr != nil {
			return "", "", "", "", "", cerr
		}
		initDir = target.Path
		var httpVal, httpsVal, allVal string
		proxyLabel, httpVal, httpsVal, allVal = resolveLocalProxyValues(target)

		// Prefer launching via the hrun CLI itself (just like remote SSH) so the terminal never
		// prints a giant inline `export ... && tmux ... env ...` command string.
		if bin := strings.TrimSpace(hrunBin); bin != "" {
			args := []string{bin, "-H", "local", "-a", target.Harness}
			if target.ProxyFlagOverride != "" {
				args = append(args, "-p", target.ProxyFlagOverride)
			}
			if target.ProjectSlug != "" {
				args = append(args, "--path", target.Path, target.ProjectSlug)
				displayCmd = fmt.Sprintf("hrun -H local -a %s %s", ShellQuote(target.Harness), ShellQuote(target.ProjectSlug))
			} else {
				args = append(args, target.Path)
				displayCmd = fmt.Sprintf("hrun -H local -a %s %s", ShellQuote(target.Harness), ShellQuote(target.Path))
			}
			shellCmd = "HRUN_NO_LOG=1 " + ShellJoin(args)
			return title, initDir, shellCmd, displayCmd, proxyLabel, nil
		}

		exports := proxyExportArgs(httpVal, httpsVal, allVal)
		clearProxy := target.ProxyMode == ProxyModeNone
		harnessCmd := ShellJoin(cmdParts)
		localMux := strings.ToLower(strings.TrimSpace(os.Getenv("HRUN_LOCAL_MUX")))
		if localMux == "" {
			localMux = strings.ToLower(strings.TrimSpace(target.LocalMux))
		}
		if localMux == "tmux" {
			if tmuxBin := resolveLocalTmuxBin(); tmuxBin != "" {
				sessionName := SessionName(target.ProjectSlug, target.Harness)
				confPath := filepath.Join(os.TempDir(), fmt.Sprintf(".hrun-tmux-%d.conf", os.Getuid()))
				_ = os.WriteFile(confPath, []byte(hrunLocalTmuxConf(target.TmuxMouse)), 0o600)
				paneCmd := wrapCmdWithProxyEnv(cmdParts, httpVal, httpsVal, allVal, clearProxy)
				tmuxArgs := []string{tmuxBin, "-L", "hrun", "-f", confPath, "new-session", "-A", "-s", sessionName, "-c", target.Path}
				tmuxArgs = append(tmuxArgs, paneCmd...)
				harnessCmd = fmt.Sprintf("(%s -L hrun source-file %s >/dev/null 2>&1 || true) && %s",
					ShellQuote(tmuxBin), ShellQuote(confPath), ShellJoin(tmuxArgs))
			}
		}
		if len(exports) > 0 {
			shellCmd = fmt.Sprintf("export %s && %s", strings.Join(exports, " "), harnessCmd)
		} else if clearProxy {
			shellCmd = fmt.Sprintf("unset http_proxy https_proxy all_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY && %s", harnessCmd)
		} else {
			shellCmd = harnessCmd
		}
		displayCmd = fmt.Sprintf("cd %s && %s", ShellQuote(target.Path), shellCmd)
		return title, initDir, shellCmd, displayCmd, proxyLabel, nil
	}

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
	return title, initDir, shellCmd, displayCmd, proxyLabel, nil
}

// LaunchInTerminal opens a new tab/window in the configured (or auto-detected) terminal runtime.
func LaunchInTerminal(hrunBin, terminalPref string, target LaunchTarget) (string, string, string, error) {
	title, initDir, shellCmd, displayCmd, proxyLabel, err := buildTerminalLaunchSpec(hrunBin, target)
	if err != nil {
		return "", "", "", err
	}
	termID := ResolveTerminal(terminalPref)
	switch termID {
	case TerminalITerm2:
		err = launchInITerm2(title, initDir, shellCmd)
	case TerminalWezTerm:
		err = launchInWezTerm(initDir, shellCmd)
	case TerminalKitty:
		err = launchInKitty(title, initDir, shellCmd)
	case TerminalAppleApp:
		err = launchInAppleTerminal(title, initDir, shellCmd)
	default:
		termID = TerminalGhostty
		err = launchInGhosttyApp(title, initDir, shellCmd)
	}
	if err != nil {
		return displayCmd, proxyLabel, termID, err
	}
	return displayCmd, proxyLabel, termID, nil
}

// LaunchHostShellInTerminal opens (or focuses) a plain SSH / local terminal tab for the host.
func LaunchHostShellInTerminal(terminalPref string, host Host) (displayCmd, termID string, err error) {
	var title, initDir, shellCmd string
	if host.Kind == HostKindLocal {
		title = fmt.Sprintf("Terminal · %s", host.Name)
		initDir = ExpandHomePath(host.PreferredStandardRoot())
		if fi, statErr := os.Stat(initDir); statErr != nil || !fi.IsDir() {
			initDir = os.Getenv("HOME")
		}
		shellCmd = ""
		displayCmd = "cd " + ShellQuote(initDir)
	} else {
		title = fmt.Sprintf("SSH · %s", host.Name)
		initDir = os.Getenv("HOME")
		args := []string{"ssh"}
		args = append(args, host.SSHCommonArgs()...)
		args = append(args, host.SSHTarget())
		shellCmd = ShellJoin(args)
		displayCmd = shellCmd
	}

	termID = ResolveTerminal(terminalPref)
	switch termID {
	case TerminalITerm2:
		err = launchInITerm2(title, initDir, shellCmd)
	case TerminalWezTerm:
		err = launchInWezTerm(initDir, shellCmd)
	case TerminalKitty:
		err = launchInKitty(title, initDir, shellCmd)
	case TerminalAppleApp:
		err = launchInAppleTerminal(title, initDir, shellCmd)
	default:
		termID = TerminalGhostty
		err = launchInGhosttyApp(title, initDir, shellCmd)
	}
	return displayCmd, termID, err
}

func ghosttyCommandArg(shellCmd string) string {
	trimmed := strings.TrimSpace(shellCmd)
	if trimmed == "" {
		return ""
	}
	shBin := os.Getenv("SHELL")
	if shBin == "" {
		shBin = "/bin/zsh"
	}
	return fmt.Sprintf("%s -lic %s", ShellQuote(shBin), ShellQuote(trimmed+"; exec "+ShellQuote(shBin)+" -l"))
}

func launchInGhosttyApp(title, initDir, shellCmd string) error {
	ghosttyCmd := ghosttyCommandArg(shellCmd)
	script := `on run argv
  tell application "Ghostty"
    activate
    repeat with w in windows
      repeat with tb in tabs of w
        if (name of tb) is (item 1 of argv) then
          select tab tb
          activate window w
          focus (focused terminal of tb)
          return "focused"
        end if
      end repeat
    end repeat
    set cfg to new surface configuration
    set initial working directory of cfg to item 3 of argv
    if (item 2 of argv) is not "" then
      set command of cfg to item 2 of argv
    end if
    if (count of windows) > 0 then
      set newTab to new tab in front window with configuration cfg
      set targetTerm to focused terminal of newTab
    else
      set newWin to new window with configuration cfg
      set targetTerm to focused terminal of selected tab of newWin
    end if
    perform action ("set_tab_title:" & item 1 of argv) on targetTerm
  end tell
end run
`
	return runAppleScript(script, title, ghosttyCmd, initDir, "Ghostty")
}

func launchInITerm2(title, initDir, shellCmd string) error {
	fullCmd := fmt.Sprintf("cd %s", ShellQuote(initDir))
	if shellCmd != "" {
		fullCmd += " && " + shellCmd
	}
	script := `on run argv
  tell application "iTerm"
    activate
    repeat with w in windows
      repeat with tb in tabs of w
        repeat with s in sessions of tb
          if (name of s) is (item 1 of argv) then
            select w
            select tb
            select s
            return "focused"
          end if
        end repeat
      end repeat
    end repeat
    if (count of windows) > 0 then
      tell current window
        create tab with default profile
        tell current session
          set name to item 1 of argv
          write text item 2 of argv
        end tell
      end tell
    else
      create window with default profile
      tell current session of current window
        set name to item 1 of argv
        write text item 2 of argv
      end tell
    end if
  end tell
end run
`
	return runAppleScript(script, title, fullCmd, "", "iTerm2")
}

func launchInAppleTerminal(title, initDir, shellCmd string) error {
	fullCmd := fmt.Sprintf("printf '\\033]2;%s\\007' && cd %s", strings.ReplaceAll(title, "'", ""), ShellQuote(initDir))
	if shellCmd != "" {
		fullCmd += " && " + shellCmd
	}
	script := `on run argv
  tell application "Terminal"
    activate
    do script item 1 of argv
  end tell
end run
`
	return runAppleScript(script, fullCmd, "", "", "Terminal.app")
}

func runAppleScript(script, arg1, arg2, arg3, appName string) error {
	osa, err := exec.LookPath("osascript")
	if err != nil {
		return fmt.Errorf("未找到 osascript，当前仅支持在 macOS 通过 Web 启动 %s", appName)
	}
	args := []string{"-", arg1}
	if arg2 != "" || arg3 != "" {
		args = append(args, arg2)
	}
	if arg3 != "" {
		args = append(args, arg3)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, osa, args...)
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("启动 %s 失败：%s", appName, msg)
	}
	return nil
}

func shellLoginExecArgs(shBin, shellCmd string) []string {
	if strings.TrimSpace(shellCmd) == "" {
		return []string{shBin, "-l"}
	}
	return []string{shBin, "-lc", shellCmd + "; exec " + ShellQuote(shBin)}
}

func launchInWezTerm(initDir, shellCmd string) error {
	shBin := os.Getenv("SHELL")
	if shBin == "" {
		shBin = "/bin/zsh"
	}
	shArgs := shellLoginExecArgs(shBin, shellCmd)
	wezBin := resolveHarnessBinary("wezterm")
	if wezBin != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cliArgs := append([]string{"cli", "spawn", "--cwd", initDir, "--"}, shArgs...)
		c := exec.CommandContext(ctx, wezBin, cliArgs...)
		err := c.Run()
		cancel()
		if err == nil {
			if runtime.GOOS == "darwin" {
				_ = exec.Command("open", "-a", "WezTerm").Run()
			}
			return nil
		}
	}
	if runtime.GOOS == "darwin" {
		openArgs := append([]string{"-na", "WezTerm", "--args", "start", "--cwd", initDir, "--"}, shArgs...)
		cmd := exec.Command("open", openArgs...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("启动 WezTerm 失败：%s", strings.TrimSpace(string(out)))
		}
		return nil
	}
	if wezBin == "" {
		return fmt.Errorf("未检测到 WezTerm")
	}
	startArgs := append([]string{"start", "--cwd", initDir, "--"}, shArgs...)
	return exec.Command(wezBin, startArgs...).Start()
}

func launchInKitty(title, initDir, shellCmd string) error {
	shBin := os.Getenv("SHELL")
	if shBin == "" {
		shBin = "/bin/zsh"
	}
	shArgs := shellLoginExecArgs(shBin, shellCmd)
	kittyBin := resolveHarnessBinary("kitty")
	if kittyBin != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		cliArgs := append([]string{"@", "launch", "--type=tab", "--tab-title", title, "--cwd", initDir}, shArgs...)
		c := exec.CommandContext(ctx, kittyBin, cliArgs...)
		err := c.Run()
		cancel()
		if err == nil {
			if runtime.GOOS == "darwin" {
				_ = exec.Command("open", "-a", "kitty").Run()
			}
			return nil
		}
	}
	if runtime.GOOS == "darwin" {
		openArgs := append([]string{"-na", "kitty", "--args", "--title", title, "--directory", initDir}, shArgs...)
		cmd := exec.Command("open", openArgs...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("启动 Kitty 失败：%s", strings.TrimSpace(string(out)))
		}
		return nil
	}
	if kittyBin == "" {
		return fmt.Errorf("未检测到 Kitty")
	}
	startArgs := append([]string{"--title", title, "--directory", initDir}, shArgs...)
	return exec.Command(kittyBin, startArgs...).Start()
}
