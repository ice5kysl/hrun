package hrun

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	SyncMethodGit   = "git"
	SyncMethodRsync = "rsync"

	SyncJobStatusRunning   = "running"
	SyncJobStatusDone      = "done"
	SyncJobStatusError     = "error"
	SyncJobStatusCancelled = "cancelled"
)

type ProjectSyncRequest struct {
	TargetHostID  int64  `json:"targetHostId"`
	TargetPath    string `json:"targetPath"`
	Method        string `json:"method"` // "git" | "rsync" (optional; auto-selected)
	SourceHostID  int64  `json:"sourceHostId,omitempty"`
	ExcludeCaches bool   `json:"excludeCaches"`
	SetDefault    bool   `json:"setDefault"`
	Async         bool   `json:"async,omitempty"`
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

type SyncJob struct {
	ID               string             `json:"id"`
	ProjectID        int64              `json:"projectId"`
	ProjectName      string             `json:"projectName"`
	TargetHostID     int64              `json:"targetHostId"`
	TargetHostName   string             `json:"targetHostName"`
	TargetPath       string             `json:"targetPath"`
	Method           string             `json:"method"`
	Status           string             `json:"status"` // "running" | "done" | "error" | "cancelled"
	Stage            string             `json:"stage"`
	CurrentItem      string             `json:"currentItem"`
	FilesTransferred int                `json:"filesTransferred"`
	FilesTotal       int                `json:"filesTotal,omitempty"`
	Speed            string             `json:"speed,omitempty"`
	Percent          int                `json:"percent"` // -1 when indeterminate
	LogLines         []string           `json:"logLines"`
	Error            string             `json:"error,omitempty"`
	StartedAt        string             `json:"startedAt"`
	FinishedAt       string             `json:"finishedAt,omitempty"`
	DurationMs       int64              `json:"durationMs"`
	Result           *ProjectSyncResult `json:"result,omitempty"`
}

type syncJobRecord struct {
	job       SyncJob
	startedAt time.Time
	cancel    context.CancelFunc
}

type SyncJobManager struct {
	mu   sync.Mutex
	jobs map[string]*syncJobRecord
}

func NewSyncJobManager() *SyncJobManager {
	return &SyncJobManager{
		jobs: make(map[string]*syncJobRecord),
	}
}

func newSyncJobID() string {
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "sync-" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("sync-%d", time.Now().UnixNano())
}

func (m *SyncJobManager) List() []SyncJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	out := make([]SyncJob, 0, len(m.jobs))
	for _, rec := range m.jobs {
		j := cloneSyncJob(rec.job)
		if j.Status == SyncJobStatusRunning {
			j.DurationMs = now.Sub(rec.startedAt).Milliseconds()
		}
		out = append(out, j)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Status == SyncJobStatusRunning) != (out[j].Status == SyncJobStatusRunning) {
			return out[i].Status == SyncJobStatusRunning
		}
		return out[i].StartedAt > out[j].StartedAt
	})
	return out
}

func (m *SyncJobManager) Get(id string) (SyncJob, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.jobs[id]
	if !ok {
		return SyncJob{}, false
	}
	j := cloneSyncJob(rec.job)
	if j.Status == SyncJobStatusRunning {
		j.DurationMs = time.Since(rec.startedAt).Milliseconds()
	}
	return j, true
}

func (m *SyncJobManager) Cancel(id string) (SyncJob, error) {
	m.mu.Lock()
	rec, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return SyncJob{}, NewAPIError(http.StatusNotFound, "同步任务不存在")
	}
	cancel := rec.cancel
	if rec.job.Status == SyncJobStatusRunning {
		rec.job.Status = SyncJobStatusCancelled
		rec.job.Stage = "已取消"
		rec.job.Error = "用户已取消同步"
		rec.job.FinishedAt = time.Now().Format(time.RFC3339)
		rec.job.DurationMs = time.Since(rec.startedAt).Milliseconds()
	}
	j := cloneSyncJob(rec.job)
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return j, nil
}

func (m *SyncJobManager) Start(store *Store, projectID int64, req ProjectSyncRequest) (SyncJob, bool, error) {
	plan, err := prepareProjectSyncPlan(store, projectID, req)
	if err != nil {
		return SyncJob{}, false, err
	}

	m.mu.Lock()
	for _, rec := range m.jobs {
		if rec.job.Status == SyncJobStatusRunning && rec.job.ProjectID == projectID && rec.job.TargetHostID == plan.targetHost.ID {
			existing := cloneSyncJob(rec.job)
			existing.DurationMs = time.Since(rec.startedAt).Milliseconds()
			m.mu.Unlock()
			return existing, true, nil
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	now := time.Now()
	rec := &syncJobRecord{
		startedAt: now,
		cancel:    cancel,
		job: SyncJob{
			ID:             newSyncJobID(),
			ProjectID:      plan.project.ID,
			ProjectName:    plan.project.Name,
			TargetHostID:   plan.targetHost.ID,
			TargetHostName: plan.targetHost.Name,
			TargetPath:     plan.targetPath,
			Method:         plan.method,
			Status:         SyncJobStatusRunning,
			Stage:          "准备同步…",
			Percent:        -1,
			LogLines:       []string{},
			StartedAt:      now.Format(time.RFC3339),
		},
	}
	m.jobs[rec.job.ID] = rec
	m.pruneLocked()
	initial := cloneSyncJob(rec.job)
	m.mu.Unlock()

	go func() {
		defer cancel()
		onUpdate := func(fn func(*SyncJob)) {
			m.mu.Lock()
			if cur, ok := m.jobs[rec.job.ID]; ok && cur.job.Status == SyncJobStatusRunning {
				fn(&cur.job)
				cur.job.DurationMs = time.Since(cur.startedAt).Milliseconds()
			}
			m.mu.Unlock()
		}

		_, syncRes, runErr := executeProjectSyncPlan(ctx, store, plan, onUpdate)

		m.mu.Lock()
		defer m.mu.Unlock()
		cur, ok := m.jobs[rec.job.ID]
		if !ok {
			return
		}
		cur.cancel = nil
		cur.job.FinishedAt = time.Now().Format(time.RFC3339)
		cur.job.DurationMs = time.Since(cur.startedAt).Milliseconds()
		if cur.job.Status == SyncJobStatusCancelled || errors.Is(ctx.Err(), context.Canceled) {
			cur.job.Status = SyncJobStatusCancelled
			if cur.job.Error == "" {
				cur.job.Error = "用户已取消同步"
			}
			cur.job.Stage = "已取消"
			return
		}
		if runErr != nil {
			cur.job.Status = SyncJobStatusError
			cur.job.Stage = "同步失败"
			cur.job.Error = runErr.Error()
			return
		}
		cur.job.Status = SyncJobStatusDone
		cur.job.Stage = "同步完成"
		cur.job.Percent = 100
		resCopy := syncRes
		cur.job.Result = &resCopy
		cur.job.TargetPath = syncRes.TargetPath
	}()

	return initial, false, nil
}

func (m *SyncJobManager) pruneLocked() {
	if len(m.jobs) <= 30 {
		return
	}
	type pair struct {
		id string
		at time.Time
	}
	var finished []pair
	for id, rec := range m.jobs {
		if rec.job.Status != SyncJobStatusRunning {
			finished = append(finished, pair{id: id, at: rec.startedAt})
		}
	}
	sort.Slice(finished, func(i, j int) bool {
		return finished[i].at.Before(finished[j].at)
	})
	for len(m.jobs) > 30 && len(finished) > 0 {
		delete(m.jobs, finished[0].id)
		finished = finished[1:]
	}
}

func cloneSyncJob(j SyncJob) SyncJob {
	cp := j
	if len(j.LogLines) > 0 {
		cp.LogLines = append([]string(nil), j.LogLines...)
	} else {
		cp.LogLines = []string{}
	}
	if j.Result != nil {
		r := *j.Result
		cp.Result = &r
	}
	return cp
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
	"build",
	".build",
	"DerivedData",
	"Pods",
	"oh_modules",
	".hvigor",
	".gradle",
	"vendor",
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
			`mkdir -p %s; %sgit clone --progress -- %s "$DEST"`,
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

type projectSyncPlan struct {
	req        ProjectSyncRequest
	project    Project
	targetHost Host
	targetPath string
	method     string
	srcHost    Host
	srcLoc     *ProjectLocation
}

func prepareProjectSyncPlan(store *Store, projectID int64, req ProjectSyncRequest) (projectSyncPlan, error) {
	project, err := store.GetProject(projectID)
	if err != nil {
		return projectSyncPlan{}, err
	}
	targetHost, err := store.GetHost(req.TargetHostID)
	if err != nil {
		return projectSyncPlan{}, err
	}
	for _, loc := range project.Locations {
		if loc.HostID == targetHost.ID {
			return projectSyncPlan{}, NewAPIError(http.StatusConflict, fmt.Sprintf("项目「%s」已经挂载在「%s」（%s）", project.Name, targetHost.Name, loc.Path))
		}
	}

	targetPath, err := validateSyncTargetPath(req.TargetPath, targetHost.Kind == HostKindLocal)
	if err != nil {
		return projectSyncPlan{}, err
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
		return projectSyncPlan{}, NewAPIError(http.StatusBadRequest, "同步方式仅支持 git 或 rsync")
	}

	plan := projectSyncPlan{
		req:        req,
		project:    project,
		targetHost: targetHost,
		targetPath: targetPath,
		method:     method,
	}

	if method == SyncMethodGit {
		if strings.TrimSpace(project.GitURL) == "" {
			return projectSyncPlan{}, NewAPIError(http.StatusBadRequest, "该项目尚未关联 Git 仓库地址，请改用「rsync 同步代码」或先补充 Git 地址")
		}
		return plan, nil
	}

	if _, err := exec.LookPath("rsync"); err != nil {
		return projectSyncPlan{}, NewAPIError(http.StatusBadRequest, "本机未找到 rsync 命令，请先安装 rsync 或改用 Git 克隆")
	}

	var srcLoc *ProjectLocation
	var srcHost Host
	if req.SourceHostID > 0 {
		for i := range project.Locations {
			if project.Locations[i].HostID == req.SourceHostID {
				locCopy := project.Locations[i]
				srcLoc = &locCopy
				break
			}
		}
	}
	if srcLoc == nil {
		for i := range project.Locations {
			h, herr := store.GetHost(project.Locations[i].HostID)
			if herr == nil && h.Kind == HostKindLocal {
				locCopy := project.Locations[i]
				srcLoc = &locCopy
				srcHost = h
				break
			}
		}
	}
	if srcLoc == nil && len(project.Locations) > 0 {
		locCopy := project.Locations[0]
		srcLoc = &locCopy
	}
	if srcLoc == nil {
		return projectSyncPlan{}, NewAPIError(http.StatusBadRequest, "项目当前没有任何源端目录可供同步")
	}
	if srcHost.ID == 0 {
		h, herr := store.GetHost(srcLoc.HostID)
		if herr != nil {
			return projectSyncPlan{}, herr
		}
		srcHost = h
	}
	if srcHost.Kind == HostKindSSH && targetHost.Kind == HostKindSSH {
		return projectSyncPlan{}, NewAPIError(http.StatusBadRequest, "两台远端 SSH 机器之间不支持直接 rsync，请使用「Git 克隆」或先同步到本机")
	}
	if srcHost.Kind == HostKindLocal {
		srcPath := ExpandHomePath(srcLoc.Path)
		if _, statErr := os.Stat(srcPath); statErr != nil {
			return projectSyncPlan{}, NewAPIError(http.StatusBadRequest, "本机源目录不存在："+srcPath)
		}
	}
	plan.srcHost = srcHost
	plan.srcLoc = srcLoc
	return plan, nil
}

var (
	pctRe            = regexp.MustCompile(`(\d{1,3})%`)
	rsyncTotalRe     = regexp.MustCompile(`(?i)transfer starting:\s*(\d+)\s+file`)
	openRsyncCheckRe = regexp.MustCompile(`to-check=(\d+)/(\d+)`)
	gnuRsyncChkRe    = regexp.MustCompile(`to-chk=(\d+)/(\d+)`)
	rsyncSpeedRe     = regexp.MustCompile(`(\d+(?:\.\d+)?[kMGT]?B/s)`)
)

type syncStreamCollector struct {
	mu          sync.Mutex
	method      string
	onUpdate    func(func(*SyncJob))
	allBuf      bytes.Buffer
	pending     bytes.Buffer
	lastWasCR   bool
	filesCount  int
	filesTotal  int
	lastSpeed   string
	lastPercent int
}

func newSyncStreamCollector(method string, onUpdate func(func(*SyncJob))) *syncStreamCollector {
	return &syncStreamCollector{
		method:      method,
		onUpdate:    onUpdate,
		lastPercent: -1,
	}
}

func (c *syncStreamCollector) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.allBuf.Len() < 64*1024 {
		c.allBuf.Write(p)
	}
	for _, b := range p {
		if b == '\r' || b == '\n' {
			line := strings.TrimSpace(c.pending.String())
			c.pending.Reset()
			if line != "" {
				c.handleLineLocked(line, b == '\r')
			}
		} else {
			c.pending.WriteByte(b)
		}
	}
	return len(p), nil
}

func (c *syncStreamCollector) Flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if line := strings.TrimSpace(c.pending.String()); line != "" {
		c.pending.Reset()
		c.handleLineLocked(line, false)
	}
}

func (c *syncStreamCollector) Output() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.allBuf.Bytes()...)
}

func (c *syncStreamCollector) handleLineLocked(line string, isCR bool) {
	if strings.HasPrefix(line, "__HRUN_") {
		return
	}
	var currentItem string
	var stage string
	pct := -1
	if m := pctRe.FindStringSubmatch(line); len(m) == 2 {
		if v, err := strconv.Atoi(m[1]); err == nil && v >= 0 && v <= 100 {
			pct = v
		}
	}

	if c.method == SyncMethodGit {
		switch {
		case strings.Contains(line, "Counting objects"):
			stage = "统计对象…"
		case strings.Contains(line, "Compressing objects"):
			stage = "压缩对象…"
		case strings.Contains(line, "Receiving objects"):
			stage = "拉取仓库对象…"
		case strings.Contains(line, "Resolving deltas"):
			stage = "解析差异…"
		case strings.Contains(line, "Updating files"):
			stage = "检出文件…"
		}
		currentItem = line
	} else {
		// rsync -av --progress output (supports both macOS openrsync and GNU rsync)
		low := strings.ToLower(line)
		if m := rsyncTotalRe.FindStringSubmatch(line); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				c.filesTotal = n
			}
		}
		if m := openRsyncCheckRe.FindStringSubmatch(line); len(m) == 3 {
			done, _ := strconv.Atoi(m[1])
			total, _ := strconv.Atoi(m[2])
			if total > 0 {
				c.filesTotal = total
				p := (done * 100) / total
				if p > 99 {
					p = 99
				}
				c.lastPercent = p
			}
		} else if m := gnuRsyncChkRe.FindStringSubmatch(line); len(m) == 3 {
			rem, _ := strconv.Atoi(m[1])
			total, _ := strconv.Atoi(m[2])
			if total > 0 {
				c.filesTotal = total
				p := ((total - rem) * 100) / total
				if p < 0 {
					p = 0
				} else if p > 99 {
					p = 99
				}
				c.lastPercent = p
			}
		}
		if m := rsyncSpeedRe.FindStringSubmatch(line); len(m) == 2 {
			c.lastSpeed = m[1]
		}
		isMeta := strings.HasPrefix(low, "building file list") ||
			strings.HasPrefix(low, "sending incremental") ||
			strings.HasPrefix(low, "receiving incremental") ||
			strings.HasPrefix(low, "sent ") ||
			strings.HasPrefix(low, "total size") ||
			strings.HasPrefix(low, "transfer starting") ||
			strings.HasPrefix(low, "created directory") ||
			strings.HasPrefix(low, "warning:") ||
			pct >= 0 ||
			strings.Contains(line, "B/s") ||
			strings.Contains(line, "xfer#") ||
			strings.Contains(line, "xfr#")
		if isMeta {
			if strings.HasPrefix(low, "building file list") || strings.HasPrefix(low, "sending incremental") {
				stage = "扫描文件清单…"
			} else if pct >= 0 || strings.Contains(line, "B/s") {
				stage = "正在传输文件…"
			}
		} else if !strings.HasSuffix(line, "/") && line != "./" {
			c.filesCount++
			currentItem = line
			stage = "正在传输文件…"
		}
	}

	if pct >= 0 && c.method == SyncMethodGit {
		c.lastPercent = pct
	}
	replaceLast := isCR || c.lastWasCR
	c.lastWasCR = isCR

	if c.onUpdate == nil {
		return
	}
	filesNow := c.filesCount
	totalNow := c.filesTotal
	speedNow := c.lastSpeed
	pctNow := c.lastPercent
	c.onUpdate(func(j *SyncJob) {
		if stage != "" {
			j.Stage = stage
		}
		if currentItem != "" {
			j.CurrentItem = currentItem
		}
		j.FilesTransferred = filesNow
		if totalNow > 0 {
			j.FilesTotal = totalNow
		}
		if speedNow != "" {
			j.Speed = speedNow
		}
		if pctNow >= 0 {
			j.Percent = pctNow
		}
		if replaceLast && len(j.LogLines) > 0 && (pct >= 0 || strings.Contains(line, "B/s")) {
			j.LogLines[len(j.LogLines)-1] = line
		} else {
			j.LogLines = append(j.LogLines, line)
			if len(j.LogLines) > 30 {
				j.LogLines = j.LogLines[len(j.LogLines)-30:]
			}
		}
	})
}

func runStreamingCommand(ctx context.Context, cmd *exec.Cmd, method string, onUpdate func(func(*SyncJob))) ([]byte, error) {
	collector := newSyncStreamCollector(method, onUpdate)
	cmd.Stdout = collector
	cmd.Stderr = collector
	err := cmd.Run()
	collector.Flush()
	return collector.Output(), err
}

// SyncProjectToHost clones or rsyncs a project onto targetHost synchronously, then registers the new endpoint location in SQLite.
func SyncProjectToHost(store *Store, projectID int64, req ProjectSyncRequest) (Project, ProjectSyncResult, error) {
	plan, err := prepareProjectSyncPlan(store, projectID, req)
	if err != nil {
		return Project{}, ProjectSyncResult{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	return executeProjectSyncPlan(ctx, store, plan, nil)
}

func executeProjectSyncPlan(ctx context.Context, store *Store, plan projectSyncPlan, onUpdate func(func(*SyncJob))) (Project, ProjectSyncResult, error) {
	started := time.Now()
	project := plan.project
	targetHost := plan.targetHost
	targetPath := plan.targetPath
	method := plan.method
	req := plan.req

	emitStage := func(stage string) {
		if onUpdate != nil {
			onUpdate(func(j *SyncJob) {
				j.Stage = stage
			})
		}
	}

	if targetHost.Kind == HostKindSSH && strings.HasPrefix(targetPath, "~/") {
		emitStage("解析远端路径…")
		resolved, rerr := resolveRemoteHomePath(ctx, targetHost, targetPath)
		if rerr != nil {
			return Project{}, ProjectSyncResult{}, rerr
		}
		targetPath = resolved
		if onUpdate != nil {
			onUpdate(func(j *SyncJob) {
				j.TargetPath = targetPath
			})
		}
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
				emitStage("正在本机 git clone…")
				cmd := exec.CommandContext(ctx, "git", "clone", "--progress", "--", gitURL, targetPath)
				_, httpVal, httpsVal, allVal := resolveLocalProxyValues(target)
				if httpVal != "" || httpsVal != "" || allVal != "" {
					overrides := map[string]string{}
					for _, kv := range proxyEnvPairs(httpVal, httpsVal, allVal) {
						overrides[kv[0]] = kv[1]
					}
					cmd.Env = applyEnvOverrides(os.Environ(), overrides)
				}
				out, runErr := runStreamingCommand(ctx, cmd, SyncMethodGit, onUpdate)
				result.Output = trimCommandOutput(out)
				if runErr != nil {
					if errors.Is(ctx.Err(), context.Canceled) {
						return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusRequestTimeout, "同步已取消")
					}
					return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("本机 git clone 失败：%s", firstNonEmptyLine(result.Output, runErr.Error())))
				}
			}
		} else {
			emitStage("正在远端 git clone…")
			proxySnippet := buildRemoteProxySnippet(target)
			script := buildRemoteGitCloneScript(gitURL, targetPath, proxySnippet)
			sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
			sshArgs = append(sshArgs, targetHost.SSHCommonArgs()...)
			sshArgs = append(sshArgs, targetHost.SSHTarget(), "sh", "-c", ShellQuote(script))
			cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
			out, runErr := runStreamingCommand(ctx, cmd, SyncMethodGit, onUpdate)
			trimmed := trimCommandOutput(out)
			if strings.Contains(trimmed, "__HRUN_ALREADY_GIT__") {
				result.AlreadyExisted = true
				result.Output = "检测到远端目录已存在 Git 仓库，已直接关联"
			} else {
				result.Output = trimmed
				if runErr != nil {
					if errors.Is(ctx.Err(), context.Canceled) {
						return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusRequestTimeout, "同步已取消")
					}
					return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("远端 git clone 失败（%s）：%s", targetHost.Name, firstNonEmptyLine(trimmed, runErr.Error())))
				}
			}
		}

	case SyncMethodRsync:
		srcHost := plan.srcHost
		srcLoc := plan.srcLoc

		// Omit -z on fast LAN/local transfers where openrsync single-core compression is slower than raw transfer;
		// emit -v --progress for real-time progress tracking (compatible with macOS openrsync & GNU rsync).
		args := []string{"-a", "-v", "--progress"}
		if req.ExcludeCaches {
			for _, ex := range defaultRsyncExcludes {
				args = append(args, "--exclude", ex)
			}
		} else {
			args = append(args, "--exclude", ".git/index.lock")
		}

		if srcHost.Kind == HostKindLocal && targetHost.Kind == HostKindLocal {
			srcPath := ExpandHomePath(srcLoc.Path)
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusInternalServerError, "创建目标目录失败："+err.Error())
			}
			args = append(args, strings.TrimRight(srcPath, "/")+"/", strings.TrimRight(targetPath, "/")+"/")
		} else if srcHost.Kind == HostKindLocal && targetHost.Kind == HostKindSSH {
			srcPath := ExpandHomePath(srcLoc.Path)
			emitStage("正在远端准备目录…")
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
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusInternalServerError, "创建本机目标目录失败："+err.Error())
			}
			rsyncSrc := strings.TrimRight(srcLoc.Path, "/") + "/"
			args = append(args, "-e", buildRsyncSSHCommand(srcHost), srcHost.SSHTarget()+":"+rsyncSrc, strings.TrimRight(targetPath, "/")+"/")
		}

		emitStage("正在 rsync 同步文件…")
		cmd := exec.CommandContext(ctx, "rsync", args...)
		out, runErr := runStreamingCommand(ctx, cmd, SyncMethodRsync, onUpdate)
		result.Output = trimCommandOutput(out)
		if runErr != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusRequestTimeout, "同步已取消")
			}
			return Project{}, ProjectSyncResult{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("rsync 同步失败：%s", firstNonEmptyLine(result.Output, runErr.Error())))
		}
	}

	emitStage("正在登记新端目录…")
	// Reload latest project before appending location so concurrent metadata edits are preserved.
	fresh, err := store.GetProject(project.ID)
	if err != nil {
		return Project{}, ProjectSyncResult{}, err
	}
	alreadyHas := false
	for _, loc := range fresh.Locations {
		if loc.HostID == targetHost.ID && sameHostPath(targetHost.Kind, loc.Path, targetPath) {
			alreadyHas = true
			break
		}
	}
	if !alreadyHas {
		fresh.Locations = append(fresh.Locations, ProjectLocation{
			HostID: targetHost.ID,
			Path:   targetPath,
		})
	}
	if req.SetDefault {
		tid := targetHost.ID
		fresh.DefaultHostID = &tid
	}
	updated, err := store.UpdateProject(fresh.ID, fresh)
	if err != nil {
		return Project{}, ProjectSyncResult{}, err
	}

	// If a parent workspace folder was synced via rsync (which copies all nested child directories),
	// automatically register matching target-host locations on any child projects whose source path
	// lives inside the synced parent directory so they immediately show SSH launch buttons too.
	if method == SyncMethodRsync && strings.TrimSpace(plan.srcLoc.Path) != "" {
		propagateSyncedChildLocations(store, fresh.ID, plan.srcHost, plan.srcLoc.Path, targetHost, targetPath, req.SetDefault)
	}

	result.DurationMs = time.Since(started).Milliseconds()
	return updated, result, nil
}

func propagateSyncedChildLocations(store *Store, parentID int64, srcHost Host, srcParentPath string, targetHost Host, targetParentPath string, setDefault bool) {
	allProjects, err := store.ListProjects()
	if err != nil {
		return
	}
	srcBase := cleanPathForCompare(ExpandHomePath(srcParentPath))
	if srcHost.Kind == HostKindSSH {
		srcBase = cleanPathForCompare(srcParentPath)
	}
	srcBaseTrim := strings.TrimRight(srcBase, "/")
	if srcBaseTrim == "" {
		return
	}
	targetBaseTrim := strings.TrimRight(targetParentPath, "/")

	parentByID := make(map[int64]*int64, len(allProjects))
	for _, p := range allProjects {
		parentByID[p.ID] = p.ParentID
	}
	isDescendant := func(candidateID, ancestorID int64) bool {
		seen := map[int64]bool{candidateID: true}
		cur := parentByID[candidateID]
		for cur != nil {
			if *cur == ancestorID {
				return true
			}
			if seen[*cur] {
				break
			}
			seen[*cur] = true
			cur = parentByID[*cur]
		}
		return false
	}

	for _, p := range allProjects {
		if !isDescendant(p.ID, parentID) {
			continue
		}
		// Find the child's source location under srcParentPath on srcHost.
		rel := ""
		for _, loc := range p.Locations {
			if loc.HostID != srcHost.ID {
				continue
			}
			cand := cleanPathForCompare(loc.Path)
			if srcHost.Kind == HostKindLocal {
				cand = cleanPathForCompare(ExpandHomePath(loc.Path))
			}
			candTrim := strings.TrimRight(cand, "/")
			prefix := srcBaseTrim + "/"
			if strings.HasPrefix(candTrim, prefix) {
				rel = strings.TrimPrefix(candTrim, prefix)
				break
			}
			if srcHost.Kind == HostKindLocal && strings.HasPrefix(strings.ToLower(candTrim), strings.ToLower(prefix)) {
				rel = candTrim[len(prefix):]
				break
			}
		}
		if rel == "" {
			continue
		}
		childTargetPath := targetBaseTrim + "/" + rel
		childFresh, err := store.GetProject(p.ID)
		if err != nil {
			continue
		}
		exists := false
		for _, loc := range childFresh.Locations {
			if loc.HostID == targetHost.ID && sameHostPath(targetHost.Kind, loc.Path, childTargetPath) {
				exists = true
				break
			}
		}
		if exists {
			continue
		}
		childFresh.Locations = append(childFresh.Locations, ProjectLocation{
			HostID: targetHost.ID,
			Path:   childTargetPath,
		})
		if setDefault {
			tid := targetHost.ID
			childFresh.DefaultHostID = &tid
		}
		_, _ = store.UpdateProject(childFresh.ID, childFresh)
	}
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

// Keep io imported for future stream helpers if needed.
var _ io.Writer = (*syncStreamCollector)(nil)
