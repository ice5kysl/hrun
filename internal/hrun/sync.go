package hrun

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	SyncMethodGit   = "git"
	SyncMethodRsync = "rsync"
)

type ProjectSyncRequest struct {
	TargetHostID  int64  `json:"targetHostId"`
	TargetPath    string `json:"targetPath"`
	Method        string `json:"method"` // "git" | "rsync" (optional; auto-selected)
	SourceHostID  int64  `json:"sourceHostId,omitempty"`
	ExcludeCaches bool   `json:"excludeCaches"`
	SetDefault    bool   `json:"setDefault"`
}

type ProjectSyncResult struct {
	Method         string `json:"method"`
	TargetHostID   int64  `json:"targetHostId"`
	TargetHostName string `json:"targetHostName"`
	TargetPath     string `json:"targetPath"`
	AlreadyExisted bool   `json:"alreadyExisted"`
	DurationMs     int64  `json:"durationMs"`
	Output         string `json:"output,omitempty"`
}

var defaultRsyncExcludes = []string{
	".git/index.lock",
	".DS_Store",
	"node_modules",
	".venv",
	"venv",
	"__pycache__",
	"target",
	".next",
	"dist",
}

// remotePathExpr safely quotes a remote path, expanding a leading "~/" via $HOME.
func remotePathExpr(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "~" {
		return `"$HOME"`
	}
	if strings.HasPrefix(p, "~/") {
		rest := strings.TrimPrefix(p, "~/")
		return `"$HOME/"` + ShellQuote(rest)
	}
	return ShellQuote(p)
}

// validateSyncTargetPath ensures targetPath is safe and normalized.
func validateSyncTargetPath(raw string, isLocal bool) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", NewAPIError(http.StatusBadRequest, "请填写目标目录路径")
	}
	if strings.ContainsAny(p, "\r\n\x00") {
		return "", NewAPIError(http.StatusBadRequest, "目标目录路径包含非法字符")
	}
	if !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "~/") {
		return "", NewAPIError(http.StatusBadRequest, "目标目录必须是绝对路径（以 / 或 ~/ 开头）")
	}
	if isLocal {
		p = ExpandHomePath(p)
		p = filepath.Clean(p)
	} else {
		if strings.HasPrefix(p, "~/") {
			rest := path.Clean(strings.TrimPrefix(p, "~/"))
			if rest == "." || rest == "/" || strings.HasPrefix(rest, "..") {
				return "", NewAPIError(http.StatusBadRequest, "目标目录路径无效")
			}
			p = "~/" + rest
		} else {
			p = path.Clean(p)
		}
	}
	if p == "/" || p == "~" {
		return "", NewAPIError(http.StatusBadRequest, "目标目录不能是根目录或家目录本身")
	}
	return p, nil
}

// buildRemoteGitCloneScript creates an idempotent remote shell script that clones gitURL into targetPath,
// injecting proxy env vars when configured on targetHost.
func buildRemoteGitCloneScript(gitURL, targetPath, proxySnippet string) string {
	destExpr := remotePathExpr(targetPath)
	parentRaw := path.Dir(targetPath)
	parentExpr := remotePathExpr(parentRaw)
	proxyPrefix := ""
	if strings.TrimSpace(proxySnippet) != "" {
		proxyPrefix = "{ " + proxySnippet + "; }; "
	}
	return fmt.Sprintf(
		`set -e; DEST=%s; `+
			`if [ -d "$DEST/.git" ]; then echo "__HRUN_ALREADY_GIT__"; exit 0; fi; `+
			`if [ -e "$DEST" ] && [ -n "$(ls -A "$DEST" 2>/dev/null)" ]; then echo "目标目录已存在且非空，已取消覆盖：$DEST" >&2; exit 2; fi; `+
			`mkdir -p %s; %sgit clone -- %s "$DEST"`,
		destExpr,
		parentExpr,
		proxyPrefix,
		ShellQuote(gitURL),
	)
}

// buildRsyncSSHCommand builds the -e value for rsync over SSH using a host's port & key settings.
func buildRsyncSSHCommand(host Host) string {
	parts := []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
	parts = append(parts, host.SSHCommonArgs()...)
	return ShellJoin(parts)
}

func trimCommandOutput(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 1200 {
		s = s[len(s)-1200:]
	}
	return s
}

func dirNonEmpty(p string) bool {
	entries, err := os.ReadDir(p)
	return err == nil && len(entries) > 0
}

// SyncProjectToHost clones or rsyncs a project onto targetHost, then registers the new endpoint location in SQLite.
func SyncProjectToHost(store *Store, projectID int64, req ProjectSyncRequest) (Project, ProjectSyncResult, error) {
	started := time.Now()
	project, err := store.GetProject(projectID)
	if err != nil {
		return Project{}, ProjectSyncResult{}, err
	}
	targetHost, err := store.GetHost(req.TargetHostID)
	if err != nil {
		return Project{}, ProjectSyncResult{}, err
	}
	for _, loc := range project.Locations {
		if loc.HostID == targetHost.ID {
			return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusConflict, fmt.Sprintf("项目「%s」已经挂载在「%s」（%s）", project.Name, targetHost.Name, loc.Path))
		}
	}

	targetPath, err := validateSyncTargetPath(req.TargetPath, targetHost.Kind == HostKindLocal)
	if err != nil {
		return Project{}, ProjectSyncResult{}, err
	}

	method := strings.ToLower(strings.TrimSpace(req.Method))
	if method == "" {
		if strings.TrimSpace(project.GitURL) != "" {
			method = SyncMethodGit
		} else {
			method = SyncMethodRsync
		}
	}
	if method != SyncMethodGit && method != SyncMethodRsync {
		return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadRequest, "同步方式仅支持 git 或 rsync")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if targetHost.Kind == HostKindSSH && strings.HasPrefix(targetPath, "~/") {
		resolved, rerr := resolveRemoteHomePath(ctx, targetHost, targetPath)
		if rerr != nil {
			return Project{}, ProjectSyncResult{}, rerr
		}
		targetPath = resolved
	}

	result := ProjectSyncResult{
		Method:         method,
		TargetHostID:   targetHost.ID,
		TargetHostName: targetHost.Name,
		TargetPath:     targetPath,
	}

	switch method {
	case SyncMethodGit:
		gitURL := strings.TrimSpace(project.GitURL)
		if gitURL == "" {
			return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadRequest, "该项目尚未关联 Git 仓库地址，请改用「rsync 同步代码」或先补充 Git 地址")
		}
		target := LaunchTarget{Host: targetHost}
		_ = PopulateTargetProxy(store, &target, "")

		if targetHost.Kind == HostKindLocal {
			if _, statErr := os.Stat(filepath.Join(targetPath, ".git")); statErr == nil {
				result.AlreadyExisted = true
				result.Output = "检测到本机目录已存在 Git 仓库，已直接关联"
			} else if dirNonEmpty(targetPath) {
				return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusConflict, "本机目标目录已存在且非空，已取消覆盖："+targetPath)
			} else {
				if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
					return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusInternalServerError, "创建本地父目录失败："+err.Error())
				}
				cmd := exec.CommandContext(ctx, "git", "clone", "--", gitURL, targetPath)
				_, httpVal, httpsVal, allVal := resolveLocalProxyValues(target)
				if httpVal != "" || httpsVal != "" || allVal != "" {
					cmd.Env = applyEnvOverrides(os.Environ(), map[string]string{
						"http_proxy":  httpVal,
						"https_proxy": httpsVal,
						"all_proxy":   allVal,
						"HTTP_PROXY":  httpVal,
						"HTTPS_PROXY": httpsVal,
						"ALL_PROXY":   allVal,
					})
				}
				out, runErr := cmd.CombinedOutput()
				result.Output = trimCommandOutput(out)
				if runErr != nil {
					return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("本机 git clone 失败：%s", firstNonEmptyLine(result.Output, runErr.Error())))
				}
			}
		} else {
			proxySnippet := buildRemoteProxySnippet(target)
			script := buildRemoteGitCloneScript(gitURL, targetPath, proxySnippet)
			sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
			sshArgs = append(sshArgs, targetHost.SSHCommonArgs()...)
			sshArgs = append(sshArgs, targetHost.SSHTarget(), "sh", "-c", ShellQuote(script))
			cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
			out, runErr := cmd.CombinedOutput()
			trimmed := trimCommandOutput(out)
			if strings.Contains(trimmed, "__HRUN_ALREADY_GIT__") {
				result.AlreadyExisted = true
				result.Output = "检测到远端目录已存在 Git 仓库，已直接关联"
			} else {
				result.Output = trimmed
				if runErr != nil {
					return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("远端 git clone 失败（%s）：%s", targetHost.Name, firstNonEmptyLine(trimmed, runErr.Error())))
				}
			}
		}

	case SyncMethodRsync:
		if _, err := exec.LookPath("rsync"); err != nil {
			return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadRequest, "本机未找到 rsync 命令，请先安装 rsync 或改用 Git 克隆")
		}
		// Pick source location (prefer explicit SourceHostID -> local location -> first location)
		var srcLoc *ProjectLocation
		var srcHost Host
		if req.SourceHostID > 0 {
			for i := range project.Locations {
				if project.Locations[i].HostID == req.SourceHostID {
					srcLoc = &project.Locations[i]
					break
				}
			}
		}
		if srcLoc == nil {
			for i := range project.Locations {
				h, herr := store.GetHost(project.Locations[i].HostID)
				if herr == nil && h.Kind == HostKindLocal {
					srcLoc = &project.Locations[i]
					srcHost = h
					break
				}
			}
		}
		if srcLoc == nil && len(project.Locations) > 0 {
			srcLoc = &project.Locations[0]
		}
		if srcLoc == nil {
			return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadRequest, "项目当前没有任何源端目录可供同步")
		}
		if srcHost.ID == 0 {
			h, herr := store.GetHost(srcLoc.HostID)
			if herr != nil {
				return Project{}, ProjectSyncResult{}, herr
			}
			srcHost = h
		}
		if srcHost.Kind == HostKindSSH && targetHost.Kind == HostKindSSH {
			return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadRequest, "两台远端 SSH 机器之间不支持直接 rsync，请使用「Git 克隆」或先同步到本机")
		}

		args := []string{"-az"}
		if req.ExcludeCaches {
			for _, ex := range defaultRsyncExcludes {
				args = append(args, "--exclude", ex)
			}
		} else {
			args = append(args, "--exclude", ".git/index.lock")
		}

		if srcHost.Kind == HostKindLocal && targetHost.Kind == HostKindLocal {
			srcPath := ExpandHomePath(srcLoc.Path)
			if _, statErr := os.Stat(srcPath); statErr != nil {
				return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadRequest, "本机源目录不存在："+srcPath)
			}
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusInternalServerError, "创建目标目录失败："+err.Error())
			}
			args = append(args, strings.TrimRight(srcPath, "/")+"/", strings.TrimRight(targetPath, "/")+"/")
		} else if srcHost.Kind == HostKindLocal && targetHost.Kind == HostKindSSH {
			srcPath := ExpandHomePath(srcLoc.Path)
			if _, statErr := os.Stat(srcPath); statErr != nil {
				return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadRequest, "本机源目录不存在："+srcPath)
			}
			// Ensure target directory exists on remote host first
			mkScript := fmt.Sprintf("mkdir -p %s", remotePathExpr(targetPath))
			mkArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
			mkArgs = append(mkArgs, targetHost.SSHCommonArgs()...)
			mkArgs = append(mkArgs, targetHost.SSHTarget(), "sh", "-c", ShellQuote(mkScript))
			if out, mkErr := exec.CommandContext(ctx, "ssh", mkArgs...).CombinedOutput(); mkErr != nil {
				return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("无法在远端创建目录（%s）：%s", targetHost.Name, firstNonEmptyLine(trimCommandOutput(out), mkErr.Error())))
			}
			rsyncDest := strings.TrimRight(targetPath, "/") + "/"
			args = append(args, "-e", buildRsyncSSHCommand(targetHost), strings.TrimRight(srcPath, "/")+"/", targetHost.SSHTarget()+":"+rsyncDest)
		} else {
			// SSH -> Local
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusInternalServerError, "创建本机目标目录失败："+err.Error())
			}
			rsyncSrc := strings.TrimRight(srcLoc.Path, "/") + "/"
			args = append(args, "-e", buildRsyncSSHCommand(srcHost), srcHost.SSHTarget()+":"+rsyncSrc, strings.TrimRight(targetPath, "/")+"/")
		}

		cmd := exec.CommandContext(ctx, "rsync", args...)
		out, runErr := cmd.CombinedOutput()
		result.Output = trimCommandOutput(out)
		if runErr != nil {
			return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("rsync 同步失败：%s", firstNonEmptyLine(result.Output, runErr.Error())))
		}
	}

	// Register new location on the project in SQLite
	project.Locations = append(project.Locations, ProjectLocation{
		HostID: targetHost.ID,
		Path:   targetPath,
	})
	if req.SetDefault {
		tid := targetHost.ID
		project.DefaultHostID = &tid
	}
	updated, err := store.UpdateProject(project.ID, project)
	if err != nil {
		return Project{}, ProjectSyncResult{}, err
	}
	result.DurationMs = time.Since(started).Milliseconds()
	return updated, result, nil
}

func firstNonEmptyLine(text, fallback string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "Warning: Permanently added") {
			return line
		}
	}
	return fallback
}

func resolveRemoteHomePath(ctx context.Context, host Host, raw string) (string, error) {
	expr := remotePathExpr(raw)
	sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
	sshArgs = append(sshArgs, host.SSHCommonArgs()...)
	sshArgs = append(sshArgs, host.SSHTarget(), "sh", "-c", ShellQuote("printf '%s\\n' "+expr))
	out, err := exec.CommandContext(ctx, "ssh", sshArgs...).CombinedOutput()
	if err != nil {
		return "", NewAPIError(http.StatusBadGateway, fmt.Sprintf("无法解析远端目录路径（%s）：%s", host.Name, firstNonEmptyLine(trimCommandOutput(out), err.Error())))
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "/") {
			return path.Clean(line), nil
		}
	}
	return "", NewAPIError(http.StatusBadRequest, "请填写远端绝对路径（以 / 开头）")
}
