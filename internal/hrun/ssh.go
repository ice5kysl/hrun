package hrun

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type SSHKeyInfo struct {
	Name        string `json:"name"`
	PrivatePath string `json:"privatePath"`
	PublicPath  string `json:"publicPath"`
	KeyType     string `json:"keyType"`
	Comment     string `json:"comment"`
	PublicKey   string `json:"publicKey"`
}

type SSHBootstrapResult struct {
	OK           bool   `json:"ok"`
	KeyPath      string `json:"keyPath"`
	PublicPath   string `json:"publicPath"`
	KeyGenerated bool   `json:"keyGenerated"`
	Verified     bool   `json:"verified"`
	LatencyMs    int64  `json:"latencyMs"`
	Error        string `json:"error,omitempty"`
}

type HostHealthResult struct {
	HostID        int64    `json:"hostId"`
	HostName      string   `json:"hostName"`
	Kind          string   `json:"kind"`
	SSHOK         bool     `json:"sshOk"`
	LatencyMs     int64    `json:"latencyMs"`
	HasScreen     bool     `json:"hasScreen"`
	Harnesses     []string `json:"harnesses"`
	ActiveProxies []string `json:"activeProxies"`
	Error         string   `json:"error,omitempty"`
	NeedBootstrap bool     `json:"needBootstrap"`
}

func sshDir() string {
	return filepath.Join(os.Getenv("HOME"), ".ssh")
}

// ListLocalSSHKeys inspects ~/.ssh/*.pub and returns metadata (never reads or exposes private key material).
func ListLocalSSHKeys() ([]SSHKeyInfo, error) {
	dir := sshDir()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return []SSHKeyInfo{}, nil
	}
	if err != nil {
		return nil, err
	}
	keys := []SSHKeyInfo{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".pub") {
			continue
		}
		pubPath := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(pubPath)
		if err != nil {
			continue
		}
		line := strings.TrimSpace(string(raw))
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		keyType := ""
		comment := ""
		if len(fields) >= 1 {
			keyType = fields[0]
		}
		if len(fields) >= 3 {
			comment = strings.Join(fields[2:], " ")
		}
		baseName := strings.TrimSuffix(entry.Name(), ".pub")
		privPath := filepath.Join(dir, baseName)
		displayPriv := "~/.ssh/" + baseName
		if _, err := os.Stat(privPath); err != nil {
			displayPriv = ""
		}
		keys = append(keys, SSHKeyInfo{
			Name:        baseName,
			PrivatePath: displayPriv,
			PublicPath:  "~/.ssh/" + entry.Name(),
			KeyType:     keyType,
			Comment:     comment,
			PublicKey:   line,
		})
	}
	sort.Slice(keys, func(i, j int) bool {
		// Put id_ed25519 first if present.
		if keys[i].Name == "id_ed25519" {
			return true
		}
		if keys[j].Name == "id_ed25519" {
			return false
		}
		return keys[i].Name < keys[j].Name
	})
	return keys, nil
}

var safeKeyNameRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func GenerateSSHKey(name, comment string) (SSHKeyInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "id_ed25519_hrun"
	}
	if !safeKeyNameRegex.MatchString(name) || strings.HasSuffix(name, ".pub") {
		return SSHKeyInfo{}, NewAPIError(http.StatusBadRequest, "密钥文件名只能包含字母、数字、点、下划线和连字符")
	}
	comment = strings.TrimSpace(comment)
	if comment == "" {
		hostName, _ := os.Hostname()
		comment = "hrun@" + hostName
	}
	dir := sshDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return SSHKeyInfo{}, err
	}
	privPath := filepath.Join(dir, name)
	pubPath := privPath + ".pub"
	if _, err := os.Stat(privPath); err == nil {
		return SSHKeyInfo{}, NewAPIError(http.StatusConflict, "密钥文件已存在：~/.ssh/"+name)
	}
	if _, err := os.Stat(pubPath); err == nil {
		return SSHKeyInfo{}, NewAPIError(http.StatusConflict, "公钥文件已存在：~/.ssh/"+name+".pub")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh-keygen", "-t", "ed25519", "-N", "", "-C", comment, "-f", privPath)
	if output, err := cmd.CombinedOutput(); err != nil {
		return SSHKeyInfo{}, NewAPIError(http.StatusInternalServerError, fmt.Sprintf("生成 SSH Key 失败：%s %s", err, strings.TrimSpace(string(output))))
	}
	_ = os.Chmod(privPath, 0o600)
	raw, _ := os.ReadFile(pubPath)
	line := strings.TrimSpace(string(raw))
	return SSHKeyInfo{
		Name:        name,
		PrivatePath: "~/.ssh/" + name,
		PublicPath:  "~/.ssh/" + name + ".pub",
		KeyType:     "ssh-ed25519",
		Comment:     comment,
		PublicKey:   line,
	}, nil
}

// LaunchSSHCopyIDInGhostty opens a Ghostty tab running ssh-copy-id so the user enters their password once natively.
func LaunchSSHCopyIDInGhostty(host Host, publicKeyPath string) (string, error) {
	if host.Kind != HostKindSSH {
		return "", NewAPIError(http.StatusBadRequest, "本机端不需要初始化免密登录")
	}
	pubPath := strings.TrimSpace(publicKeyPath)
	if pubPath == "" && host.IdentityFile != "" {
		pubPath = host.IdentityFile
		if !strings.HasSuffix(pubPath, ".pub") {
			pubPath += ".pub"
		}
	}
	if pubPath == "" {
		keys, _ := ListLocalSSHKeys()
		if len(keys) > 0 {
			pubPath = keys[0].PublicPath
		}
	}
	if pubPath == "" {
		return "", NewAPIError(http.StatusBadRequest, "本机 ~/.ssh/ 下还没有公钥，请先点击「生成新 SSH Key」")
	}
	expandedPub := ExpandHomePath(pubPath)
	if _, err := os.Stat(expandedPub); err != nil {
		return "", NewAPIError(http.StatusBadRequest, "找不到指定的公钥文件："+pubPath)
	}

	args := []string{"ssh-copy-id", "-i", expandedPub}
	if host.SSHPort > 0 && host.SSHPort != 22 {
		args = append(args, "-p", fmt.Sprintf("%d", host.SSHPort))
	}
	args = append(args, host.SSHTarget())
	shellCmd := ShellJoin(args)
	title := fmt.Sprintf("初始化免密 · %s", host.Name)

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
	cmd := exec.CommandContext(ctx, "osascript", "-", shellCmd, title, os.Getenv("HOME"))
	cmd.Stdin = strings.NewReader(script)
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", NewAPIError(http.StatusInternalServerError, fmt.Sprintf("无法打开 Ghostty：%s %s", err, strings.TrimSpace(string(output))))
	}
	return shellCmd, nil
}

// resolveOrCreateBootstrapKey picks the host's configured key, or the first local ~/.ssh key,
// or auto-generates ~/.ssh/id_ed25519 so password bootstrap always has a valid Ed25519 key pair.
func resolveOrCreateBootstrapKey(host Host, publicKeyPath string) (privDisplay, pubDisplay, pubContent string, generated bool, err error) {
	pubPath := strings.TrimSpace(publicKeyPath)
	privPath := strings.TrimSpace(host.IdentityFile)

	if pubPath == "" && privPath != "" {
		if strings.HasSuffix(privPath, ".pub") {
			pubPath = privPath
			privPath = strings.TrimSuffix(privPath, ".pub")
		} else {
			pubPath = privPath + ".pub"
		}
	}
	if pubPath == "" {
		keys, _ := ListLocalSSHKeys()
		for _, k := range keys {
			if k.PrivatePath != "" && k.PublicPath != "" {
				privPath = k.PrivatePath
				pubPath = k.PublicPath
				break
			}
		}
	}
	if pubPath == "" {
		gen, gerr := GenerateSSHKey("id_ed25519", "")
		if gerr != nil {
			return "", "", "", false, gerr
		}
		return gen.PrivatePath, gen.PublicPath, gen.PublicKey, true, nil
	}

	expandedPub := ExpandHomePath(pubPath)
	raw, rerr := os.ReadFile(expandedPub)
	if rerr != nil {
		return "", "", "", false, NewAPIError(http.StatusBadRequest, "找不到指定的公钥文件："+pubPath)
	}
	pubLine := strings.TrimSpace(string(raw))
	if pubLine == "" {
		return "", "", "", false, NewAPIError(http.StatusBadRequest, "公钥文件内容为空："+pubPath)
	}
	if privPath == "" {
		privPath = strings.TrimSuffix(pubPath, ".pub")
	}
	return privPath, pubPath, pubLine, false, nil
}

func buildRemoteInstallKeyCommand(pubKeyLine string) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(strings.TrimSpace(pubKeyLine)))
	return fmt.Sprintf(
		`umask 077 && mkdir -p ~/.ssh && chmod 700 ~/.ssh && touch ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys && PUB=$(printf '%%s' %s | base64 -d 2>/dev/null || printf '%%s' %s | base64 -D) && (grep -qxF "$PUB" ~/.ssh/authorized_keys || printf '%%s\n' "$PUB" >> ~/.ssh/authorized_keys) && echo "__HRUN_KEY_INSTALLED__"`,
		ShellQuote(b64), ShellQuote(b64),
	)
}

// BootstrapSSHWithPassword logs in once using a transient password (passed via env var, never persisted),
// installs the local SSH public key into ~/.ssh/authorized_keys, and verifies passwordless key login.
func BootstrapSSHWithPassword(ctx context.Context, host Host, password, publicKeyPath string) (SSHBootstrapResult, error) {
	if host.Kind != HostKindSSH {
		return SSHBootstrapResult{}, NewAPIError(http.StatusBadRequest, "本机端不需要初始化免密登录")
	}
	if password == "" {
		return SSHBootstrapResult{}, NewAPIError(http.StatusBadRequest, "请填写一次性 SSH 登录密码")
	}
	target := host.SSHTarget()
	if target == "" {
		return SSHBootstrapResult{}, NewAPIError(http.StatusBadRequest, "请先填写 SSH IP / 主机名")
	}
	if _, err := exec.LookPath("expect"); err != nil {
		return SSHBootstrapResult{}, NewAPIError(http.StatusInternalServerError, "系统未安装 expect，无法自动执行密码初始化")
	}

	privDisplay, pubDisplay, pubContent, generated, err := resolveOrCreateBootstrapKey(host, publicKeyPath)
	if err != nil {
		return SSHBootstrapResult{}, err
	}

	start := time.Now()
	remoteCmd := buildRemoteInstallKeyCommand(pubContent)
	sshArgs := []string{
		"-o", "PubkeyAuthentication=no",
		"-o", "PreferredAuthentications=password,keyboard-interactive",
		"-o", "NumberOfPasswordPrompts=1",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=8",
	}
	if host.SSHPort > 0 && host.SSHPort != 22 {
		sshArgs = append(sshArgs, "-p", fmt.Sprintf("%d", host.SSHPort))
	}
	sshArgs = append(sshArgs, target, "/bin/sh -c "+ShellQuote(remoteCmd))

	expectScript := `
set timeout 20
log_user 1
set pass $env(HRUN_SSH_INIT_PASS)
set installed 0
set auth_failed 0
spawn ssh {*}$argv
expect {
  -re "(yes/no|fingerprint)" {
    send "yes\r"
    exp_continue
  }
  -re "(?i)(password|passcode|verification code).*: *$" {
    send -- "$pass\r"
    exp_continue
  }
  "__HRUN_KEY_INSTALLED__" {
    set installed 1
    exp_continue
  }
  -re "(?i)permission denied" {
    set auth_failed 1
    exp_continue
  }
  timeout {
    exit 124
  }
  eof {
    catch wait result
    set code [lindex $result 3]
    if {$installed == 1} {
      exit 0
    }
    if {$auth_failed == 1} {
      exit 41
    }
    if {$code == 0} {
      exit 42
    }
    exit $code
  }
}
`
	runCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	args := append([]string{"-c", expectScript, "--"}, sshArgs...)
	cmd := exec.CommandContext(runCtx, "expect", args...)
	cmd.Env = append(os.Environ(), "HRUN_SSH_INIT_PASS="+password)
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	runErr := cmd.Run()

	res := SSHBootstrapResult{
		KeyPath:      privDisplay,
		PublicPath:   pubDisplay,
		KeyGenerated: generated,
		LatencyMs:    time.Since(start).Milliseconds(),
	}

	if runErr != nil {
		rawOut := outBuf.String()
		lower := strings.ToLower(rawOut)
		msg := "密码登录失败，请检查账号、密码、端口或网络"
		if exitErr, ok := runErr.(*exec.ExitError); ok {
			switch exitErr.ExitCode() {
			case 41:
				msg = "SSH 密码认证失败（Permission denied），请确认账号与密码正确且远端开启密码登录"
			case 124:
				msg = "SSH 连接或认证超时，请检查主机地址、端口与网络连通性"
			}
		}
		if strings.Contains(lower, "connection refused") {
			msg = "目标主机拒绝连接（Connection refused），请检查 SSH 端口"
		} else if strings.Contains(lower, "could not resolve hostname") {
			msg = "无法解析主机名，请检查 IP 或域名"
		} else if strings.Contains(lower, "no route to host") || strings.Contains(lower, "operation timed out") {
			msg = "网络不可达或连接超时，请检查目标主机网络"
		}
		res.Error = msg
		return res, NewAPIError(http.StatusBadRequest, msg)
	}

	// Verify key-based passwordless login immediately.
	verifyHost := host
	verifyHost.IdentityFile = privDisplay
	verifyArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=6", "-o", "StrictHostKeyChecking=accept-new"}
	verifyArgs = append(verifyArgs, verifyHost.SSHCommonArgs()...)
	verifyArgs = append(verifyArgs, verifyHost.SSHTarget(), "echo __HRUN_KEY_OK__")
	vCtx, vCancel := context.WithTimeout(ctx, 10*time.Second)
	defer vCancel()
	vOut, vErr := exec.CommandContext(vCtx, "ssh", verifyArgs...).CombinedOutput()
	res.LatencyMs = time.Since(start).Milliseconds()
	if vErr == nil && strings.Contains(string(vOut), "__HRUN_KEY_OK__") {
		res.OK = true
		res.Verified = true
		return res, nil
	}
	res.OK = true
	res.Verified = false
	res.Error = "公钥已写入远端 ~/.ssh/authorized_keys，但密钥验证暂未通过（请检查远端 sshd PubkeyAuthentication 配置或 ~/.ssh 权限）"
	return res, nil
}

// TestHostHealth checks connectivity, passwordless SSH, screen, installed harnesses, and listening proxies.
func TestHostHealth(ctx context.Context, host Host, proxies []ProxyProfile) HostHealthResult {
	start := time.Now()
	res := HostHealthResult{
		HostID:        host.ID,
		HostName:      host.Name,
		Kind:          host.Kind,
		Harnesses:     []string{},
		ActiveProxies: []string{},
	}

	if host.Kind == HostKindLocal {
		res.SSHOK = true
		if _, err := exec.LookPath("screen"); err == nil {
			res.HasScreen = true
		}
		for _, h := range []string{"agy", "kimi", "claude"} {
			if _, err := exec.LookPath(h); err == nil {
				res.Harnesses = append(res.Harnesses, h)
			}
		}
		for _, p := range proxies {
			if hAddr, port, ok := ProxyProbeAddr(p); ok {
				if DetectLocalProxy([]ProxyProfile{p}) != nil {
					_ = hAddr
					_ = port
					res.ActiveProxies = append(res.ActiveProxies, p.Name)
				}
			}
		}
		res.LatencyMs = time.Since(start).Milliseconds()
		return res
	}

	var probeLines []string
	probeLines = append(probeLines,
		`command -v screen >/dev/null 2>&1 && echo "SCREEN=1" || echo "SCREEN=0"`,
		`for h in agy kimi claude; do command -v "$h" >/dev/null 2>&1 && echo "HARNESS=$h"; done`,
	)
	for _, p := range proxies {
		if hAddr, port, ok := ProxyProbeAddr(p); ok {
			probeLines = append(probeLines, fmt.Sprintf(
				`nc -z -w 1 %s %s >/dev/null 2>&1 && echo %s`,
				ShellQuote(hAddr), ShellQuote(port), ShellQuote("PROXY="+p.Name),
			))
		}
	}
	remoteScript := strings.Join(probeLines, "; ")

	sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=6", "-o", "StrictHostKeyChecking=accept-new"}
	sshArgs = append(sshArgs, host.SSHControlArgs()...)
	sshArgs = append(sshArgs, host.SSHCommonArgs()...)
	sshArgs = append(sshArgs, host.SSHTarget(), "/bin/zsh -ic "+ShellQuote(remoteScript))

	testCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(testCtx, "ssh", sshArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res.LatencyMs = time.Since(start).Milliseconds()

	if err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		lower := strings.ToLower(errMsg)
		if strings.Contains(lower, "permission denied") || strings.Contains(lower, "publickey") {
			res.NeedBootstrap = true
			res.Error = "免密登录未配置（Permission denied），可点击「初始化免密」一键推送公钥"
		} else {
			res.Error = errMsg
		}
		return res
	}

	res.SSHOK = true
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "SCREEN=1":
			res.HasScreen = true
		case strings.HasPrefix(line, "HARNESS="):
			res.Harnesses = append(res.Harnesses, strings.TrimPrefix(line, "HARNESS="))
		case strings.HasPrefix(line, "PROXY="):
			res.ActiveProxies = append(res.ActiveProxies, strings.TrimPrefix(line, "PROXY="))
		}
	}
	return res
}
