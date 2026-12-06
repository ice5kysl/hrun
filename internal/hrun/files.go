package hrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	DefaultLocalDocsDir  = "_local-docs"
	MaxProjectUploadSize = 512 << 20 // 512 MiB per batch upload
)

type ProjectFileEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsDir     bool   `json:"isDir"`
	Size      int64  `json:"size"`
	ModTime   string `json:"modTime"`
	IsHidden  bool   `json:"isHidden"`
	GitStatus string `json:"gitStatus"` // "tracked" | "modified" | "untracked" | "ignored" | "none"
}

type ProjectFilesListing struct {
	ProjectID      int64              `json:"projectId"`
	HostID         int64              `json:"hostId"`
	HostName       string             `json:"hostName"`
	HostKind       string             `json:"hostKind"`
	RootPath       string             `json:"rootPath"`
	Path           string             `json:"path"`
	Parent         string             `json:"parent"`
	HasParent      bool               `json:"hasParent"`
	IsGitRepo      bool               `json:"isGitRepo"`
	DefaultDocsDir string             `json:"defaultDocsDir"`
	DocsDirExists  bool               `json:"docsDirExists"`
	Entries        []ProjectFileEntry `json:"entries"`
}

type UploadedFileItem struct {
	RelPath string
	Reader  io.Reader
}

type ProjectFileUploadResult struct {
	Uploaded   int                 `json:"uploaded"`
	TotalBytes int64               `json:"totalBytes"`
	DurationMs int64               `json:"durationMs"`
	Listing    ProjectFilesListing `json:"listing"`
}

// cleanProjectRelPath normalizes a POSIX relative path inside a project root,
// rejecting absolute paths, traversal segments (".."), and control characters.
func cleanProjectRelPath(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", NewAPIError(http.StatusBadRequest, "路径包含非法控制字符")
	}
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	s = strings.Trim(s, "/")
	if s == "" || s == "." {
		return "", nil
	}
	parts := strings.Split(s, "/")
	cleaned := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", NewAPIError(http.StatusBadRequest, "不允许越界访问项目根目录之外的路径")
		}
		cleaned = append(cleaned, seg)
	}
	return strings.Join(cleaned, "/"), nil
}

func validateEntryName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", NewAPIError(http.StatusBadRequest, "名称不能为空")
	}
	if name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00\r\n") {
		return "", NewAPIError(http.StatusBadRequest, "名称不能包含路径分隔符或特殊字符")
	}
	return name, nil
}

func isProtectedGitRel(rel string) bool {
	return rel == ".git" || strings.HasPrefix(rel, ".git/")
}

func resolveProjectEndpoint(store *Store, projectID, hostID int64) (Project, Host, ProjectLocation, error) {
	project, err := store.GetProject(projectID)
	if err != nil {
		return Project{}, Host{}, ProjectLocation{}, err
	}
	var chosen *ProjectLocation
	for i := range project.Locations {
		if hostID > 0 && project.Locations[i].HostID == hostID {
			chosen = &project.Locations[i]
			break
		}
	}
	if chosen == nil && hostID == 0 && len(project.Locations) > 0 {
		for i := range project.Locations {
			if project.DefaultHostID != nil && project.Locations[i].HostID == *project.DefaultHostID {
				chosen = &project.Locations[i]
				break
			}
		}
		if chosen == nil {
			chosen = &project.Locations[0]
		}
	}
	if chosen == nil {
		return Project{}, Host{}, ProjectLocation{}, NewAPIError(http.StatusNotFound, "该项目未挂载在指定机器上")
	}
	host, err := store.GetHost(chosen.HostID)
	if err != nil {
		return Project{}, Host{}, ProjectLocation{}, err
	}
	return project, host, *chosen, nil
}

func resolveLocalProjectPath(rootRaw, rel string) (string, string, error) {
	rootAbs, err := filepath.Abs(ExpandHomePath(rootRaw))
	if err != nil {
		return "", "", NewAPIError(http.StatusBadRequest, "项目本地路径无效："+err.Error())
	}
	rootClean := filepath.Clean(rootAbs)
	target := rootClean
	if rel != "" {
		target = filepath.Join(rootClean, filepath.FromSlash(rel))
	}
	checkRel, err := filepath.Rel(rootClean, target)
	if err != nil || checkRel == ".." || strings.HasPrefix(checkRel, ".."+string(filepath.Separator)) {
		return "", "", NewAPIError(http.StatusBadRequest, "不允许越界访问项目根目录之外的路径")
	}
	return rootClean, target, nil
}

func remoteJoinedPathExpr(rootRaw, rel string) string {
	base := remotePathExpr(rootRaw)
	if rel == "" {
		return base
	}
	return base + "/" + ShellQuote(rel)
}

func runHostSSHScript(ctx context.Context, host Host, script string, stdin io.Reader) ([]byte, error) {
	args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
	args = append(args, host.SSHControlArgs()...)
	args = append(args, host.SSHCommonArgs()...)
	args = append(args, host.SSHTarget(), "sh", "-c", ShellQuote(script))
	cmd := exec.CommandContext(ctx, "ssh", args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	return cmd.CombinedOutput()
}

func sortProjectFileEntries(entries []ProjectFileEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		// Keep default local docs folder prominently at the top of root directories
		if entries[i].Name == DefaultLocalDocsDir && entries[j].Name != DefaultLocalDocsDir {
			return true
		}
		if entries[j].Name == DefaultLocalDocsDir && entries[i].Name != DefaultLocalDocsDir {
			return false
		}
		li := strings.ToLower(entries[i].Name)
		lj := strings.ToLower(entries[j].Name)
		if li != lj {
			return li < lj
		}
		return entries[i].Name < entries[j].Name
	})
}

// computeLocalGitStatuses inspects git tracked / modified / untracked / ignored states
// for entries directly inside `relDir` under `rootAbs`.
func computeLocalGitStatuses(rootAbs, relDir string, entries []ProjectFileEntry) bool {
	if _, err := os.Stat(filepath.Join(rootAbs, ".git")); err != nil {
		return false
	}
	scope := "."
	if relDir != "" {
		scope = relDir
	}

	trackedFiles := make(map[string]bool)
	trackedDirs := make(map[string]bool)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	if out, err := exec.CommandContext(ctx, "git", "-C", rootAbs, "ls-files", "-z", "--", scope).Output(); err == nil {
		for _, raw := range bytes.Split(out, []byte{0}) {
			if len(raw) == 0 {
				continue
			}
			p := string(raw)
			trackedFiles[p] = true
			// Mark every ancestor folder as containing tracked files
			dir := path.Dir(p)
			for dir != "." && dir != "/" && dir != "" {
				trackedDirs[dir] = true
				dir = path.Dir(dir)
			}
		}
	}

	ignoredPaths := make(map[string]bool)
	untrackedPaths := make(map[string]bool)
	modifiedPaths := make(map[string]bool)
	modifiedDirs := make(map[string]bool)

	if out, err := exec.CommandContext(ctx, "git", "-C", rootAbs, "status", "--porcelain=v1", "--ignored=matching", "-uall", "-z", "--", scope).Output(); err == nil {
		parts := bytes.Split(out, []byte{0})
		for i := 0; i < len(parts); i++ {
			rec := parts[i]
			if len(rec) < 4 {
				continue
			}
			xy := string(rec[:2])
			p := strings.TrimSuffix(string(rec[3:]), "/")
			// Skip old path in rename/copy records
			if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
				i++
			}
			switch xy {
			case "!!":
				ignoredPaths[p] = true
			case "??":
				untrackedPaths[p] = true
			default:
				modifiedPaths[p] = true
				dir := path.Dir(p)
				for dir != "." && dir != "/" && dir != "" {
					modifiedDirs[dir] = true
					dir = path.Dir(dir)
				}
			}
		}
	}

	for i := range entries {
		e := &entries[i]
		if e.Path == ".git" || strings.HasPrefix(e.Path, ".git/") {
			e.GitStatus = "none"
			continue
		}
		if ignoredPaths[e.Path] || isPathUnderSet(e.Path, ignoredPaths) {
			e.GitStatus = "ignored"
			continue
		}
		if e.IsDir {
			if modifiedDirs[e.Path] {
				e.GitStatus = "modified"
			} else if trackedDirs[e.Path] {
				e.GitStatus = "tracked"
			} else {
				e.GitStatus = "untracked"
			}
			continue
		}
		if modifiedPaths[e.Path] {
			e.GitStatus = "modified"
		} else if untrackedPaths[e.Path] {
			e.GitStatus = "untracked"
		} else if trackedFiles[e.Path] {
			e.GitStatus = "tracked"
		} else {
			e.GitStatus = "untracked"
		}
	}
	return true
}

func isPathUnderSet(p string, set map[string]bool) bool {
	dir := path.Dir(p)
	for dir != "." && dir != "/" && dir != "" {
		if set[dir] {
			return true
		}
		dir = path.Dir(dir)
	}
	return false
}

// ListProjectFiles lists entries in a project's mounted directory on a local or SSH host,
// annotated with per-entry Git tracking status.
func ListProjectFiles(store *Store, projectID, hostID int64, relRaw string, showHidden bool) (ProjectFilesListing, error) {
	rel, err := cleanProjectRelPath(relRaw)
	if err != nil {
		return ProjectFilesListing{}, err
	}
	project, host, loc, err := resolveProjectEndpoint(store, projectID, hostID)
	if err != nil {
		return ProjectFilesListing{}, err
	}

	listing := ProjectFilesListing{
		ProjectID:      project.ID,
		HostID:         host.ID,
		HostName:       host.Name,
		HostKind:       host.Kind,
		RootPath:       loc.Path,
		Path:           rel,
		DefaultDocsDir: DefaultLocalDocsDir,
		Entries:        []ProjectFileEntry{},
	}
	if rel != "" {
		listing.HasParent = true
		p := path.Dir(rel)
		if p == "." {
			p = ""
		}
		listing.Parent = p
	}

	if host.Kind == HostKindLocal {
		rootAbs, targetAbs, err := resolveLocalProjectPath(loc.Path, rel)
		if err != nil {
			return ProjectFilesListing{}, err
		}
		info, err := os.Stat(targetAbs)
		if err != nil {
			if os.IsNotExist(err) {
				return ProjectFilesListing{}, NewAPIError(http.StatusNotFound, "目录不存在："+targetAbs)
			}
			return ProjectFilesListing{}, NewAPIError(http.StatusInternalServerError, "无法读取目录："+err.Error())
		}
		if !info.IsDir() {
			return ProjectFilesListing{}, NewAPIError(http.StatusBadRequest, "目标路径不是文件夹")
		}
		if st, err := os.Stat(filepath.Join(rootAbs, DefaultLocalDocsDir)); err == nil && st.IsDir() {
			listing.DocsDirExists = true
		}
		dirEntries, err := os.ReadDir(targetAbs)
		if err != nil {
			return ProjectFilesListing{}, NewAPIError(http.StatusInternalServerError, "读取目录失败："+err.Error())
		}
		items := make([]ProjectFileEntry, 0, len(dirEntries))
		for _, de := range dirEntries {
			name := de.Name()
			if name == ".git" {
				continue
			}
			isHidden := strings.HasPrefix(name, ".")
			if isHidden && !showHidden {
				continue
			}
			fi, err := de.Info()
			if err != nil {
				continue
			}
			isDir := fi.IsDir()
			if fi.Mode()&os.ModeSymlink != 0 {
				if resolved, err := os.Stat(filepath.Join(targetAbs, name)); err == nil {
					isDir = resolved.IsDir()
					if !isDir {
						fi = resolved
					}
				}
			}
			entryRel := name
			if rel != "" {
				entryRel = rel + "/" + name
			}
			size := fi.Size()
			if isDir {
				size = 0
			}
			items = append(items, ProjectFileEntry{
				Name:      name,
				Path:      entryRel,
				IsDir:     isDir,
				Size:      size,
				ModTime:   fi.ModTime().UTC().Format(time.RFC3339),
				IsHidden:  isHidden,
				GitStatus: "none",
			})
		}
		listing.IsGitRepo = computeLocalGitStatuses(rootAbs, rel, items)
		sortProjectFileEntries(items)
		listing.Entries = items
		return listing, nil
	}

	// Remote SSH host: single round-trip JSON listing + git status via python3 (with POSIX fallback)
	remoteRes, err := listRemoteProjectFiles(host, loc.Path, rel, showHidden)
	if err != nil {
		return ProjectFilesListing{}, err
	}
	listing.IsGitRepo = remoteRes.IsGitRepo
	listing.DocsDirExists = remoteRes.DocsDirExists
	sortProjectFileEntries(remoteRes.Entries)
	listing.Entries = remoteRes.Entries
	return listing, nil
}

type remoteListPayload struct {
	Error         string             `json:"error,omitempty"`
	IsGitRepo     bool               `json:"isGitRepo"`
	DocsDirExists bool               `json:"docsDirExists"`
	Entries       []ProjectFileEntry `json:"entries"`
}

const remoteListPyScript = `import json, os, subprocess, sys
from datetime import datetime, timezone

root = os.path.abspath(os.path.expanduser(sys.argv[1]))
rel = sys.argv[2].strip("/")
show_hidden = sys.argv[3] == "1"
docs_dir = sys.argv[4]
target = root if not rel else os.path.join(root, rel)

if not os.path.isdir(target):
    print(json.dumps({"error": "目录不存在：" + target}))
    sys.exit(0)

is_git = os.path.exists(os.path.join(root, ".git"))
docs_exists = os.path.isdir(os.path.join(root, docs_dir))

tracked_files, tracked_dirs = set(), set()
ignored_paths, untracked_paths, modified_paths, modified_dirs = set(), set(), set(), set()

if is_git:
    scope = "." if not rel else rel
    try:
        out = subprocess.check_output(["git", "-C", root, "ls-files", "-z", "--", scope], stderr=subprocess.DEVNULL)
        for raw in out.split(b"\x00"):
            if not raw:
                continue
            p = raw.decode("utf-8", "replace")
            tracked_files.add(p)
            d = os.path.dirname(p)
            while d and d not in (".", "/"):
                tracked_dirs.add(d)
                d = os.path.dirname(d)
    except Exception:
        pass
    try:
        out = subprocess.check_output(["git", "-C", root, "status", "--porcelain=v1", "--ignored=matching", "-uall", "-z", "--", scope], stderr=subprocess.DEVNULL)
        parts = out.split(b"\x00")
        i = 0
        while i < len(parts):
            rec = parts[i]
            i += 1
            if len(rec) < 4:
                continue
            xy = rec[:2].decode("ascii", "replace")
            p = rec[3:].decode("utf-8", "replace").rstrip("/")
            if "R" in xy or "C" in xy:
                i += 1
            if xy == "!!":
                ignored_paths.add(p)
            elif xy == "??":
                untracked_paths.add(p)
            else:
                modified_paths.add(p)
                d = os.path.dirname(p)
                while d and d not in (".", "/"):
                    modified_dirs.add(d)
                    d = os.path.dirname(d)
    except Exception:
        pass

def under_set(p, s):
    d = os.path.dirname(p)
    while d and d not in (".", "/"):
        if d in s:
            return True
        d = os.path.dirname(d)
    return False

entries = []
try:
    names = os.listdir(target)
except Exception as exc:
    print(json.dumps({"error": "读取目录失败：" + str(exc)}))
    sys.exit(0)

for name in names:
    if name == ".git":
        continue
    is_hidden = name.startswith(".")
    if is_hidden and not show_hidden:
        continue
    full = os.path.join(target, name)
    try:
        st = os.stat(full)
    except Exception:
        try:
            st = os.lstat(full)
        except Exception:
            continue
    is_dir = os.path.isdir(full)
    ep = name if not rel else rel + "/" + name
    gs = "none"
    if is_git:
        if ep in ignored_paths or under_set(ep, ignored_paths):
            gs = "ignored"
        elif is_dir:
            if ep in modified_dirs:
                gs = "modified"
            elif ep in tracked_dirs:
                gs = "tracked"
            else:
                gs = "untracked"
        else:
            if ep in modified_paths:
                gs = "modified"
            elif ep in untracked_paths:
                gs = "untracked"
            elif ep in tracked_files:
                gs = "tracked"
            else:
                gs = "untracked"
    entries.append({
        "name": name,
        "path": ep,
        "isDir": is_dir,
        "size": 0 if is_dir else int(st.st_size),
        "modTime": datetime.fromtimestamp(st.st_mtime, tz=timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "isHidden": is_hidden,
        "gitStatus": gs,
    })

print(json.dumps({"isGitRepo": is_git, "docsDirExists": docs_exists, "entries": entries}, ensure_ascii=False))
`

func listRemoteProjectFiles(host Host, rootRaw, rel string, showHidden bool) (remoteListPayload, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	showFlag := "0"
	if showHidden {
		showFlag = "1"
	}
	script := fmt.Sprintf(
		`PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"; `+
			`if command -v python3 >/dev/null 2>&1; then python3 - %s %s %s %s; `+
			`else echo '{"error":"远端机器缺少 python3，无法浏览文件"}'; fi`,
		remotePathExpr(rootRaw),
		ShellQuote(rel),
		ShellQuote(showFlag),
		ShellQuote(DefaultLocalDocsDir),
	)
	out, err := runHostSSHScript(ctx, host, script, strings.NewReader(remoteListPyScript))
	if err != nil {
		return remoteListPayload{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("连接 %s 浏览目录失败：%s", host.Name, trimCommandOutput(out)))
	}
	var payload remoteListPayload
	if err := json.Unmarshal(bytes.TrimSpace(out), &payload); err != nil {
		return remoteListPayload{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("解析远端目录列表失败：%s", trimCommandOutput(out)))
	}
	if payload.Error != "" {
		return remoteListPayload{}, NewAPIError(http.StatusNotFound, payload.Error)
	}
	if payload.Entries == nil {
		payload.Entries = []ProjectFileEntry{}
	}
	return payload, nil
}

// CreateProjectDir creates a new directory inside the project root on a local or SSH host.
func CreateProjectDir(store *Store, projectID, hostID int64, relParentRaw, nameRaw string, showHidden bool) (ProjectFilesListing, error) {
	relParent, err := cleanProjectRelPath(relParentRaw)
	if err != nil {
		return ProjectFilesListing{}, err
	}
	name, err := validateEntryName(nameRaw)
	if err != nil {
		return ProjectFilesListing{}, err
	}
	targetRel := name
	if relParent != "" {
		targetRel = relParent + "/" + name
	}
	if isProtectedGitRel(targetRel) {
		return ProjectFilesListing{}, NewAPIError(http.StatusBadRequest, "不能操作 .git 目录")
	}

	_, host, loc, err := resolveProjectEndpoint(store, projectID, hostID)
	if err != nil {
		return ProjectFilesListing{}, err
	}
	if host.Kind == HostKindLocal {
		_, targetAbs, err := resolveLocalProjectPath(loc.Path, targetRel)
		if err != nil {
			return ProjectFilesListing{}, err
		}
		if err := os.MkdirAll(targetAbs, 0o755); err != nil {
			return ProjectFilesListing{}, NewAPIError(http.StatusInternalServerError, "创建文件夹失败："+err.Error())
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		script := fmt.Sprintf("mkdir -p -- %s", remoteJoinedPathExpr(loc.Path, targetRel))
		if out, err := runHostSSHScript(ctx, host, script, nil); err != nil {
			return ProjectFilesListing{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("在 %s 创建文件夹失败：%s", host.Name, trimCommandOutput(out)))
		}
	}
	return ListProjectFiles(store, projectID, host.ID, relParent, showHidden)
}

// InitProjectDocsDir ensures the default non-Git reference folder (_local-docs) exists
// and appends it to .git/info/exclude (so Git ignores it locally without dirtying .gitignore).
func InitProjectDocsDir(store *Store, projectID, hostID int64, dirNameRaw string, showHidden bool) (ProjectFilesListing, error) {
	dirName := strings.TrimSpace(dirNameRaw)
	if dirName == "" {
		dirName = DefaultLocalDocsDir
	}
	dirName, err := validateEntryName(dirName)
	if err != nil {
		return ProjectFilesListing{}, err
	}
	if isProtectedGitRel(dirName) {
		return ProjectFilesListing{}, NewAPIError(http.StatusBadRequest, "目录名不能为 .git")
	}

	_, host, loc, err := resolveProjectEndpoint(store, projectID, hostID)
	if err != nil {
		return ProjectFilesListing{}, err
	}

	if host.Kind == HostKindLocal {
		rootAbs, targetAbs, err := resolveLocalProjectPath(loc.Path, dirName)
		if err != nil {
			return ProjectFilesListing{}, err
		}
		if err := os.MkdirAll(targetAbs, 0o755); err != nil {
			return ProjectFilesListing{}, NewAPIError(http.StatusInternalServerError, "创建资料目录失败："+err.Error())
		}
		ensureLocalGitInfoExclude(rootAbs, dirName+"/")
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		entry := dirName + "/"
		script := fmt.Sprintf(
			`set -e; ROOT=%s; mkdir -p -- "$ROOT/"%s; `+
				`if [ -d "$ROOT/.git" ]; then mkdir -p "$ROOT/.git/info"; EXCL="$ROOT/.git/info/exclude"; `+
				`touch "$EXCL"; grep -Fxq -- %s "$EXCL" || printf '\n# HRun local reference docs (not tracked by Git)\n%%s\n' %s >> "$EXCL"; fi`,
			remotePathExpr(loc.Path),
			ShellQuote(dirName),
			ShellQuote(entry),
			ShellQuote(entry),
		)
		if out, err := runHostSSHScript(ctx, host, script, nil); err != nil {
			return ProjectFilesListing{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("在 %s 初始化资料目录失败：%s", host.Name, trimCommandOutput(out)))
		}
	}
	return ListProjectFiles(store, projectID, host.ID, dirName, showHidden)
}

func ensureLocalGitInfoExclude(rootAbs, pattern string) {
	gitDir := filepath.Join(rootAbs, ".git")
	st, err := os.Stat(gitDir)
	if err != nil || !st.IsDir() {
		return
	}
	infoDir := filepath.Join(gitDir, "info")
	_ = os.MkdirAll(infoDir, 0o755)
	exclPath := filepath.Join(infoDir, "exclude")
	raw, _ := os.ReadFile(exclPath)
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == pattern {
			return
		}
	}
	f, err := os.OpenFile(exclPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	prefix := ""
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		prefix = "\n"
	}
	_, _ = f.WriteString(prefix + "# HRun local reference docs (not tracked by Git)\n" + pattern + "\n")
}

// DeleteProjectFile deletes a single file/symlink or an EMPTY directory inside the project root.
// Non-empty directories are intentionally refused to prevent accidental data loss.
func DeleteProjectFile(store *Store, projectID, hostID int64, relRaw string, showHidden bool) (ProjectFilesListing, error) {
	rel, err := cleanProjectRelPath(relRaw)
	if err != nil {
		return ProjectFilesListing{}, err
	}
	if rel == "" {
		return ProjectFilesListing{}, NewAPIError(http.StatusBadRequest, "不能删除项目根目录")
	}
	if isProtectedGitRel(rel) {
		return ProjectFilesListing{}, NewAPIError(http.StatusBadRequest, "不能删除 .git 内部文件")
	}

	parent := path.Dir(rel)
	if parent == "." {
		parent = ""
	}
	_, host, loc, err := resolveProjectEndpoint(store, projectID, hostID)
	if err != nil {
		return ProjectFilesListing{}, err
	}

	if host.Kind == HostKindLocal {
		_, targetAbs, err := resolveLocalProjectPath(loc.Path, rel)
		if err != nil {
			return ProjectFilesListing{}, err
		}
		fi, err := os.Lstat(targetAbs)
		if err != nil {
			if os.IsNotExist(err) {
				return ProjectFilesListing{}, NewAPIError(http.StatusNotFound, "文件或目录不存在")
			}
			return ProjectFilesListing{}, NewAPIError(http.StatusInternalServerError, "无法访问目标："+err.Error())
		}
		if fi.IsDir() {
			children, err := os.ReadDir(targetAbs)
			if err != nil {
				return ProjectFilesListing{}, NewAPIError(http.StatusInternalServerError, "无法检查目录内容："+err.Error())
			}
			if len(children) > 0 {
				return ProjectFilesListing{}, NewAPIError(http.StatusConflict, "目录非空，为防止误删仅支持删除文件或空目录")
			}
		}
		if err := os.Remove(targetAbs); err != nil {
			return ProjectFilesListing{}, NewAPIError(http.StatusInternalServerError, "删除失败："+err.Error())
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		script := fmt.Sprintf(
			`T=%s; `+
				`if [ ! -e "$T" ] && [ ! -L "$T" ]; then echo "__HRUN_NOT_FOUND__"; exit 3; fi; `+
				`if [ -d "$T" ] && [ ! -L "$T" ]; then `+
				`  if rmdir -- "$T" 2>/dev/null; then exit 0; else echo "__HRUN_DIR_NOT_EMPTY__"; exit 4; fi; `+
				`else rm -f -- "$T"; fi`,
			remoteJoinedPathExpr(loc.Path, rel),
		)
		out, err := runHostSSHScript(ctx, host, script, nil)
		if err != nil {
			msg := string(out)
			if strings.Contains(msg, "__HRUN_NOT_FOUND__") {
				return ProjectFilesListing{}, NewAPIError(http.StatusNotFound, "远端文件或目录不存在")
			}
			if strings.Contains(msg, "__HRUN_DIR_NOT_EMPTY__") {
				return ProjectFilesListing{}, NewAPIError(http.StatusConflict, "目录非空，为防止误删仅支持删除文件或空目录")
			}
			return ProjectFilesListing{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("删除远端文件失败：%s", trimCommandOutput(out)))
		}
	}
	return ListProjectFiles(store, projectID, host.ID, parent, showHidden)
}

// UploadProjectFiles uploads one or more files (preserving optional subdirectory relPaths)
// into targetRel inside the project root. Remote hosts receive the entire batch over a single tar|ssh stream.
func UploadProjectFiles(store *Store, projectID, hostID int64, targetRelRaw string, items []UploadedFileItem, showHidden bool) (ProjectFileUploadResult, error) {
	started := time.Now()
	if len(items) == 0 {
		return ProjectFileUploadResult{}, NewAPIError(http.StatusBadRequest, "请先选择要上传的文件或文件夹")
	}
	targetRel, err := cleanProjectRelPath(targetRelRaw)
	if err != nil {
		return ProjectFileUploadResult{}, err
	}
	if isProtectedGitRel(targetRel) {
		return ProjectFileUploadResult{}, NewAPIError(http.StatusBadRequest, "不能上传文件到 .git 目录")
	}

	_, host, loc, err := resolveProjectEndpoint(store, projectID, hostID)
	if err != nil {
		return ProjectFileUploadResult{}, err
	}

	// Stage locally or write directly for local host
	var stageDir string
	if host.Kind == HostKindLocal {
		_, destAbs, err := resolveLocalProjectPath(loc.Path, targetRel)
		if err != nil {
			return ProjectFileUploadResult{}, err
		}
		if err := os.MkdirAll(destAbs, 0o755); err != nil {
			return ProjectFileUploadResult{}, NewAPIError(http.StatusInternalServerError, "无法创建目标目录："+err.Error())
		}
		stageDir = destAbs
	} else {
		tmp, err := os.MkdirTemp("", "hrun-upload-*")
		if err != nil {
			return ProjectFileUploadResult{}, NewAPIError(http.StatusInternalServerError, "无法创建临时上传目录："+err.Error())
		}
		stageDir = tmp
		defer os.RemoveAll(tmp)
	}

	var totalBytes int64
	uploaded := 0
	for _, it := range items {
		itemRel, err := cleanProjectRelPath(it.RelPath)
		if err != nil || itemRel == "" {
			return ProjectFileUploadResult{}, NewAPIError(http.StatusBadRequest, "包含无效的文件路径："+it.RelPath)
		}
		fullRel := itemRel
		if targetRel != "" {
			fullRel = targetRel + "/" + itemRel
		}
		if isProtectedGitRel(fullRel) {
			return ProjectFileUploadResult{}, NewAPIError(http.StatusBadRequest, "不允许覆盖 .git 目录下的文件")
		}

		dstPath := filepath.Join(stageDir, filepath.FromSlash(itemRel))
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return ProjectFileUploadResult{}, NewAPIError(http.StatusInternalServerError, "创建子目录失败："+err.Error())
		}
		f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return ProjectFileUploadResult{}, NewAPIError(http.StatusInternalServerError, "写入文件失败："+err.Error())
		}
		n, copyErr := io.Copy(f, it.Reader)
		closeErr := f.Close()
		if copyErr != nil {
			return ProjectFileUploadResult{}, NewAPIError(http.StatusInternalServerError, "保存上传文件失败："+copyErr.Error())
		}
		if closeErr != nil {
			return ProjectFileUploadResult{}, NewAPIError(http.StatusInternalServerError, "保存上传文件失败："+closeErr.Error())
		}
		totalBytes += n
		uploaded++
	}

	if host.Kind != HostKindLocal {
		if err := streamDirToRemoteSSH(host, stageDir, loc.Path, targetRel); err != nil {
			return ProjectFileUploadResult{}, err
		}
	}

	listing, err := ListProjectFiles(store, projectID, host.ID, targetRel, showHidden)
	if err != nil {
		return ProjectFileUploadResult{}, err
	}
	return ProjectFileUploadResult{
		Uploaded:   uploaded,
		TotalBytes: totalBytes,
		DurationMs: time.Since(started).Milliseconds(),
		Listing:    listing,
	}, nil
}

func streamDirToRemoteSSH(host Host, localDir, remoteRoot, targetRel string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Create tar archive in a pipe directly into ssh remote tar extract (single SSH connection)
	tarCmd := exec.CommandContext(ctx, "tar", "-cf", "-", "-C", localDir, ".")
	// Disable macOS AppleDouble ._ metadata files inside tar stream
	tarCmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1")
	tarOut, err := tarCmd.StdoutPipe()
	if err != nil {
		return NewAPIError(http.StatusInternalServerError, "无法建立传输管道："+err.Error())
	}
	var tarErr bytes.Buffer
	tarCmd.Stderr = &tarErr

	remoteDest := remoteJoinedPathExpr(remoteRoot, targetRel)
	remoteScript := fmt.Sprintf("set -e; DEST=%s; mkdir -p -- \"$DEST\"; tar -xf - -C \"$DEST\"", remoteDest)
	sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
	sshArgs = append(sshArgs, host.SSHControlArgs()...)
	sshArgs = append(sshArgs, host.SSHCommonArgs()...)
	sshArgs = append(sshArgs, host.SSHTarget(), "sh", "-c", ShellQuote(remoteScript))

	sshCmd := exec.CommandContext(ctx, "ssh", sshArgs...)
	sshCmd.Stdin = tarOut
	var sshOut bytes.Buffer
	sshCmd.Stdout = &sshOut
	sshCmd.Stderr = &sshOut

	if err := tarCmd.Start(); err != nil {
		return NewAPIError(http.StatusInternalServerError, "打包上传文件失败："+err.Error())
	}
	if err := sshCmd.Start(); err != nil {
		_ = tarCmd.Process.Kill()
		_ = tarCmd.Wait()
		return NewAPIError(http.StatusBadGateway, "启动 SSH 传输失败："+err.Error())
	}

	sshWaitErr := sshCmd.Wait()
	tarWaitErr := tarCmd.Wait()
	if sshWaitErr != nil {
		return NewAPIError(http.StatusBadGateway, fmt.Sprintf("上传到 %s 失败：%s", host.Name, trimCommandOutput(sshOut.Bytes())))
	}
	if tarWaitErr != nil {
		return NewAPIError(http.StatusInternalServerError, fmt.Sprintf("本地打包失败：%s", trimCommandOutput(tarErr.Bytes())))
	}
	return nil
}

// StreamProjectFileDownload streams a file from local or remote SSH host directly to w.
func StreamProjectFileDownload(w http.ResponseWriter, r *http.Request, store *Store, projectID, hostID int64, relRaw string) error {
	rel, err := cleanProjectRelPath(relRaw)
	if err != nil {
		return err
	}
	if rel == "" || isProtectedGitRel(rel) {
		return NewAPIError(http.StatusBadRequest, "无效的下载文件路径")
	}
	_, host, loc, err := resolveProjectEndpoint(store, projectID, hostID)
	if err != nil {
		return err
	}
	filename := path.Base(rel)
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filename})
	if disposition == "" {
		disposition = fmt.Sprintf(`attachment; filename="%s"`, strings.ReplaceAll(filename, `"`, "_"))
	}

	if host.Kind == HostKindLocal {
		_, targetAbs, err := resolveLocalProjectPath(loc.Path, rel)
		if err != nil {
			return err
		}
		fi, err := os.Stat(targetAbs)
		if err != nil {
			if os.IsNotExist(err) {
				return NewAPIError(http.StatusNotFound, "文件不存在")
			}
			return NewAPIError(http.StatusInternalServerError, "无法读取文件："+err.Error())
		}
		if fi.IsDir() {
			return NewAPIError(http.StatusBadRequest, "不支持直接下载文件夹")
		}
		f, err := os.Open(targetAbs)
		if err != nil {
			return NewAPIError(http.StatusInternalServerError, "打开文件失败："+err.Error())
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", disposition)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, f)
		return nil
	}

	// Remote SSH download: verify it's a readable regular file first, then stream via cat
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()

	remoteExpr := remoteJoinedPathExpr(loc.Path, rel)
	checkScript := fmt.Sprintf(`T=%s; if [ ! -f "$T" ]; then echo "__HRUN_NOT_FILE__"; exit 2; fi`, remoteExpr)
	if out, err := runHostSSHScript(ctx, host, checkScript, nil); err != nil {
		if strings.Contains(string(out), "__HRUN_NOT_FILE__") {
			return NewAPIError(http.StatusNotFound, "远端文件不存在或为文件夹")
		}
		return NewAPIError(http.StatusBadGateway, fmt.Sprintf("读取远端文件失败：%s", trimCommandOutput(out)))
	}

	sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
	sshArgs = append(sshArgs, host.SSHControlArgs()...)
	sshArgs = append(sshArgs, host.SSHCommonArgs()...)
	sshArgs = append(sshArgs, host.SSHTarget(), "sh", "-c", ShellQuote(fmt.Sprintf("cat -- %s", remoteExpr)))
	cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return NewAPIError(http.StatusInternalServerError, "无法建立下载通道："+err.Error())
	}
	if err := cmd.Start(); err != nil {
		return NewAPIError(http.StatusBadGateway, "启动 SSH 下载失败："+err.Error())
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, copyErr := io.Copy(w, stdout)
	waitErr := cmd.Wait()
	if copyErr != nil || waitErr != nil {
		// Headers already sent; nothing else to write.
		return errors.New("stream interrupted")
	}
	return nil
}

// ContextSyncRequest pushes selected non-Git files/folders (e.g. .env, _local-docs/) from one host location to another.
type ContextSyncRequest struct {
	SourceHostID int64    `json:"sourceHostId"`
	TargetHostID int64    `json:"targetHostId"`
	Paths        []string `json:"paths"`
}

type ContextSyncResult struct {
	SyncedPaths    []string `json:"syncedPaths"`
	SourceHostName string   `json:"sourceHostName"`
	TargetHostName string   `json:"targetHostName"`
}

// SyncProjectContext streams selected relative files/directories between two endpoints of the same project using tar (and ssh).
func SyncProjectContext(store *Store, projectID int64, req ContextSyncRequest) (ContextSyncResult, error) {
	if req.SourceHostID <= 0 || req.TargetHostID <= 0 {
		return ContextSyncResult{}, NewAPIError(http.StatusBadRequest, "必须指定源端与目标端")
	}
	if req.SourceHostID == req.TargetHostID {
		return ContextSyncResult{}, NewAPIError(http.StatusBadRequest, "源端与目标端不能相同")
	}
	if len(req.Paths) == 0 {
		return ContextSyncResult{}, NewAPIError(http.StatusBadRequest, "请选择至少一个要同步的文件或目录")
	}

	cleanPaths := make([]string, 0, len(req.Paths))
	seen := map[string]bool{}
	for _, raw := range req.Paths {
		rel, err := cleanProjectRelPath(raw)
		if err != nil || rel == "" {
			return ContextSyncResult{}, NewAPIError(http.StatusBadRequest, "无效的相对路径："+raw)
		}
		if isProtectedGitRel(rel) {
			return ContextSyncResult{}, NewAPIError(http.StatusBadRequest, "不允许同步 .git 目录")
		}
		if !seen[rel] {
			seen[rel] = true
			cleanPaths = append(cleanPaths, rel)
		}
	}

	_, srcHost, srcLoc, err := resolveProjectEndpoint(store, projectID, req.SourceHostID)
	if err != nil {
		return ContextSyncResult{}, err
	}
	_, dstHost, dstLoc, err := resolveProjectEndpoint(store, projectID, req.TargetHostID)
	if err != nil {
		return ContextSyncResult{}, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Build tar archive bytes from source host.
	var tarBuf bytes.Buffer
	var srcErr bytes.Buffer
	if srcHost.Kind == HostKindLocal {
		srcRoot, _, err := resolveLocalProjectPath(srcLoc.Path, "")
		if err != nil {
			return ContextSyncResult{}, err
		}
		for _, rel := range cleanPaths {
			if _, statErr := os.Stat(filepath.Join(srcRoot, filepath.FromSlash(rel))); statErr != nil {
				return ContextSyncResult{}, NewAPIError(http.StatusNotFound, "源端路径不存在："+rel)
			}
		}
		tarArgs := append([]string{"-C", srcRoot, "-cf", "-"}, cleanPaths...)
		cmd := exec.CommandContext(ctx, "tar", tarArgs...)
		cmd.Stdout = &tarBuf
		cmd.Stderr = &srcErr
		if err := cmd.Run(); err != nil {
			return ContextSyncResult{}, NewAPIError(http.StatusInternalServerError, fmt.Sprintf("打包源端文件失败：%s", trimCommandOutput(srcErr.Bytes())))
		}
	} else {
		quotedRels := make([]string, len(cleanPaths))
		for i, rel := range cleanPaths {
			quotedRels[i] = ShellQuote(rel)
		}
		remoteScript := fmt.Sprintf("tar -C %s -cf - %s", remotePathExpr(srcLoc.Path), strings.Join(quotedRels, " "))
		sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
		sshArgs = append(sshArgs, srcHost.SSHControlArgs()...)
		sshArgs = append(sshArgs, srcHost.SSHCommonArgs()...)
		sshArgs = append(sshArgs, srcHost.SSHTarget(), "sh", "-c", ShellQuote(remoteScript))
		cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
		cmd.Stdout = &tarBuf
		cmd.Stderr = &srcErr
		if err := cmd.Run(); err != nil {
			return ContextSyncResult{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("从 %s 读取上下文失败：%s", srcHost.Name, trimCommandOutput(srcErr.Bytes())))
		}
	}

	// Extract tar archive onto target host.
	if dstHost.Kind == HostKindLocal {
		dstRoot, _, err := resolveLocalProjectPath(dstLoc.Path, "")
		if err != nil {
			return ContextSyncResult{}, err
		}
		if err := os.MkdirAll(dstRoot, 0o755); err != nil {
			return ContextSyncResult{}, NewAPIError(http.StatusInternalServerError, "无法创建目标目录："+err.Error())
		}
		cmd := exec.CommandContext(ctx, "tar", "-C", dstRoot, "-xf", "-")
		cmd.Stdin = bytes.NewReader(tarBuf.Bytes())
		if out, err := cmd.CombinedOutput(); err != nil {
			return ContextSyncResult{}, NewAPIError(http.StatusInternalServerError, fmt.Sprintf("写入本机目录失败：%s", trimCommandOutput(out)))
		}
	} else {
		remoteScript := fmt.Sprintf("mkdir -p %s && tar -C %s -xf -", remotePathExpr(dstLoc.Path), remotePathExpr(dstLoc.Path))
		if out, err := runHostSSHScript(ctx, dstHost, remoteScript, bytes.NewReader(tarBuf.Bytes())); err != nil {
			return ContextSyncResult{}, NewAPIError(http.StatusBadGateway, fmt.Sprintf("推送至 %s 失败：%s", dstHost.Name, trimCommandOutput(out)))
		}
	}

	return ContextSyncResult{
		SyncedPaths:    cleanPaths,
		SourceHostName: srcHost.Name,
		TargetHostName: dstHost.Name,
	}, nil
}

// DetectMuM checks whether the native macOS Markdown reader MuM is installed locally.
func DetectMuM() bool {
	if isMacAppInstalled([]string{"MuM.app"}) {
		return true
	}
	return resolveHarnessBinary("mum") != ""
}

// OpenProjectFileInMuM opens a local or remote SSH Markdown file in MuM (fetching remote files into a temp preview file).
func OpenProjectFileInMuM(store *Store, projectID, hostID int64, relRaw string) (string, error) {
	if !DetectMuM() {
		return "", NewAPIError(http.StatusBadRequest, "本机未检测到 MuM（Markdown 阅读器）")
	}
	rel, err := cleanProjectRelPath(relRaw)
	if err != nil || rel == "" {
		return "", NewAPIError(http.StatusBadRequest, "请指定要打开的 Markdown 文件")
	}
	low := strings.ToLower(rel)
	if !strings.HasSuffix(low, ".md") && !strings.HasSuffix(low, ".markdown") && !strings.HasSuffix(low, ".mdx") {
		return "", NewAPIError(http.StatusBadRequest, "仅支持使用 MuM 打开 Markdown 文件")
	}

	proj, host, loc, err := resolveProjectEndpoint(store, projectID, hostID)
	if err != nil {
		return "", err
	}

	var openPath string
	if host.Kind == HostKindLocal {
		_, targetAbs, err := resolveLocalProjectPath(loc.Path, rel)
		if err != nil {
			return "", err
		}
		fi, err := os.Stat(targetAbs)
		if err != nil || fi.IsDir() {
			return "", NewAPIError(http.StatusNotFound, "本地文件不存在")
		}
		openPath = targetAbs
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		remoteExpr := remoteJoinedPathExpr(loc.Path, rel)
		sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "-o", "StrictHostKeyChecking=accept-new"}
		sshArgs = append(sshArgs, host.SSHControlArgs()...)
		sshArgs = append(sshArgs, host.SSHCommonArgs()...)
		sshArgs = append(sshArgs, host.SSHTarget(), "sh", "-c", ShellQuote(fmt.Sprintf("cat -- %s", remoteExpr)))
		var outBuf bytes.Buffer
		cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
		cmd.Stdout = &outBuf
		if err := cmd.Run(); err != nil {
			return "", NewAPIError(http.StatusBadGateway, "读取远端 Markdown 文件失败："+err.Error())
		}
		safeSlug := SanitizeSlugSegment(proj.Slug)
		tmpDir := filepath.Join(os.TempDir(), "hrun-mum-preview", safeSlug)
		if err := os.MkdirAll(tmpDir, 0o700); err != nil {
			return "", err
		}
		openPath = filepath.Join(tmpDir, filepath.Base(rel))
		if err := os.WriteFile(openPath, outBuf.Bytes(), 0o600); err != nil {
			return "", err
		}
	}

	if isMacAppInstalled([]string{"MuM.app"}) {
		if out, err := exec.Command("open", "-a", "MuM", openPath).CombinedOutput(); err != nil {
			return "", NewAPIError(http.StatusInternalServerError, "启动 MuM 失败："+trimCommandOutput(out))
		}
	} else if mumBin := resolveHarnessBinary("mum"); mumBin != "" {
		if err := exec.Command(mumBin, openPath).Start(); err != nil {
			return "", NewAPIError(http.StatusInternalServerError, "启动 MuM 失败："+err.Error())
		}
	}
	return openPath, nil
}

// DeletedProjectFileResult summarizes the outcome of deleting a single project directory on disk.
type DeletedProjectFileResult struct {
	LocationID int64  `json:"locationId"`
	HostID     int64  `json:"hostId"`
	HostName   string `json:"hostName"`
	Path       string `json:"path"`
	Status     string `json:"status"` // "deleted" | "not_found"
}

type projectDiskDeleteTarget struct {
	Host     Host
	Location ProjectLocation
}

func pathHasParentTraversal(raw string) bool {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isDangerousDeletePath(kind, normalized string) bool {
	p := strings.TrimSpace(normalized)
	if p == "" || p == "/" || p == "~" || p == "~/" || p == "." {
		return true
	}
	p = strings.TrimRight(p, "/")
	if p == "" || p == "~" {
		return true
	}

	// Reject common home-relative protected folders (e.g. ~/Desktop)
	if strings.HasPrefix(p, "~/") {
		rest := strings.TrimPrefix(p, "~/")
		parts := strings.Split(rest, "/")
		if len(parts) == 1 {
			switch strings.ToLower(parts[0]) {
			case "", "desktop", "documents", "downloads", "library", "pictures", "movies", "music", "applications", ".ssh", ".config":
				return true
			}
		}
		return false
	}

	if !strings.HasPrefix(p, "/") {
		return true
	}

	if kind == HostKindLocal {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cleanHome := strings.TrimRight(filepath.Clean(home), "/")
			if p == cleanHome {
				return true
			}
			for _, sub := range []string{"Desktop", "Documents", "Downloads", "Library", "Pictures", "Movies", "Music", "Applications", ".ssh", ".config"} {
				if p == cleanHome+"/"+sub {
					return true
				}
			}
		}
	}

	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	if len(segs) <= 1 {
		// Any top-level system path like /Users, /home, /tmp, /etc, /var, /opt, /Volumes, /Applications
		return true
	}
	if len(segs) == 2 {
		switch segs[0] {
		case "Users", "home", "Volumes", "System", "Library", "Applications", "etc", "var", "usr", "opt", "private":
			return true
		}
	}
	if len(segs) == 3 && (segs[0] == "Users" || segs[0] == "home") {
		switch strings.ToLower(segs[2]) {
		case "desktop", "documents", "downloads", "library", "pictures", "movies", "music", "applications", ".ssh", ".config":
			return true
		}
	}
	return false
}

func normalizeComparableHostPath(kind, raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if kind == HostKindLocal {
		expanded := ExpandHomePath(p)
		if abs, err := filepath.Abs(expanded); err == nil {
			p = abs
		} else {
			p = filepath.Clean(expanded)
		}
		return strings.TrimRight(filepath.Clean(p), "/")
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if p == "~" || p == "~/" {
		return "~"
	}
	if strings.HasPrefix(p, "~/") {
		return "~/" + strings.Trim(path.Clean(strings.TrimPrefix(p, "~/")), "/")
	}
	cleaned := path.Clean(p)
	if cleaned == "/" {
		return "/"
	}
	return strings.TrimRight(cleaned, "/")
}

func validateProjectLocationForDiskDelete(project Project, host Host, loc ProjectLocation, allProjects []Project) error {
	raw := strings.TrimSpace(loc.Path)
	if raw == "" || strings.ContainsAny(raw, "\x00\r\n") || pathHasParentTraversal(raw) {
		return NewAPIError(http.StatusBadRequest, fmt.Sprintf("拒绝删除非法路径：%s", loc.Path))
	}
	normTarget := normalizeComparableHostPath(host.Kind, raw)
	if isDangerousDeletePath(host.Kind, normTarget) {
		return NewAPIError(http.StatusBadRequest, fmt.Sprintf("为防止误删重要目录，拒绝删除路径：%s（%s）", loc.Path, host.Name))
	}

	// Never delete a host's configured scan root or standard root itself.
	for _, root := range append(append([]string{}, host.ScanRoots...), host.StandardRoot) {
		nr := normalizeComparableHostPath(host.Kind, root)
		if nr != "" && nr == normTarget {
			return NewAPIError(http.StatusBadRequest, fmt.Sprintf("为防止误删代码根目录，拒绝删除：%s（%s）", loc.Path, host.Name))
		}
	}

	// Build parent lookup so any descendant project (child, grandchild, etc.) is recognized as cascade-deleted with project.ID.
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

	// Never delete a directory that is shared with or contains another unrelated project on the same host.
	for _, other := range allProjects {
		if other.ID == project.ID {
			continue
		}
		// Descendant subprojects are cascade-deleted with their ancestor project.
		if isDescendant(other.ID, project.ID) {
			continue
		}
		for _, oLoc := range other.Locations {
			if oLoc.HostID != host.ID {
				continue
			}
			normOther := normalizeComparableHostPath(host.Kind, oLoc.Path)
			if normOther == "" {
				continue
			}
			if normOther == normTarget || isPathUnderRoot(normOther, normTarget) {
				return NewAPIError(
					http.StatusConflict,
					fmt.Sprintf("无法删除目录 %s（%s）：该目录仍关联或包含其他项目「%s」，为防误删已取消", loc.Path, host.Name, other.Name),
				)
			}
		}
	}
	return nil
}

// PrepareProjectDiskDelete validates requested locationIds for a project and returns the deletion targets.
func PrepareProjectDiskDelete(snap WorkspaceSnapshot, projectID int64, locationIDs []int64) (Project, []projectDiskDeleteTarget, error) {
	var project *Project
	for i := range snap.Projects {
		if snap.Projects[i].ID == projectID {
			project = &snap.Projects[i]
			break
		}
	}
	if project == nil {
		return Project{}, nil, NewAPIError(http.StatusNotFound, "项目不存在")
	}
	if len(locationIDs) == 0 {
		return *project, nil, nil
	}

	hostByID := make(map[int64]Host, len(snap.Hosts))
	for _, h := range snap.Hosts {
		hostByID[h.ID] = h
	}
	locByID := make(map[int64]ProjectLocation, len(project.Locations))
	for _, l := range project.Locations {
		locByID[l.ID] = l
	}

	seen := make(map[int64]bool, len(locationIDs))
	targets := make([]projectDiskDeleteTarget, 0, len(locationIDs))
	for _, locID := range locationIDs {
		if locID <= 0 {
			return Project{}, nil, NewAPIError(http.StatusBadRequest, "包含无效的目录路径 ID")
		}
		if seen[locID] {
			continue
		}
		seen[locID] = true
		loc, ok := locByID[locID]
		if !ok {
			return Project{}, nil, NewAPIError(http.StatusBadRequest, fmt.Sprintf("路径记录 #%d 不属于当前项目", locID))
		}
		host, ok := hostByID[loc.HostID]
		if !ok {
			return Project{}, nil, NewAPIError(http.StatusNotFound, fmt.Sprintf("路径 %s 对应的主机不存在", loc.Path))
		}
		if err := validateProjectLocationForDiskDelete(*project, host, loc, snap.Projects); err != nil {
			return Project{}, nil, err
		}
		targets = append(targets, projectDiskDeleteTarget{Host: host, Location: loc})
	}
	return *project, targets, nil
}

// ExecuteProjectDiskDelete removes each validated project directory on its target host (local or SSH).
// It returns partial results along with an error if any target fails.
func ExecuteProjectDiskDelete(ctx context.Context, targets []projectDiskDeleteTarget) ([]DeletedProjectFileResult, error) {
	results := make([]DeletedProjectFileResult, 0, len(targets))
	for _, target := range targets {
		status, err := deleteProjectLocationOnDisk(ctx, target.Host, target.Location)
		if err != nil {
			return results, err
		}
		results = append(results, DeletedProjectFileResult{
			LocationID: target.Location.ID,
			HostID:     target.Host.ID,
			HostName:   target.Host.Name,
			Path:       target.Location.Path,
			Status:     status,
		})
	}
	return results, nil
}

func deleteProjectLocationOnDisk(ctx context.Context, host Host, loc ProjectLocation) (string, error) {
	if host.Kind == HostKindLocal {
		targetAbs, err := filepath.Abs(ExpandHomePath(loc.Path))
		if err != nil {
			return "", NewAPIError(http.StatusBadRequest, "本地路径无效："+err.Error())
		}
		targetAbs = filepath.Clean(targetAbs)
		fi, err := os.Lstat(targetAbs)
		if err != nil {
			if os.IsNotExist(err) {
				return "not_found", nil
			}
			return "", NewAPIError(http.StatusInternalServerError, fmt.Sprintf("无法访问本地目录 %s：%v", loc.Path, err))
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(targetAbs); err != nil {
				return "", NewAPIError(http.StatusInternalServerError, fmt.Sprintf("删除本地软链接 %s 失败：%v", loc.Path, err))
			}
			return "deleted", nil
		}
		if err := os.RemoveAll(targetAbs); err != nil {
			return "", NewAPIError(http.StatusInternalServerError, fmt.Sprintf("删除本地目录 %s 失败：%v", loc.Path, err))
		}
		return "deleted", nil
	}

	sshCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	script := fmt.Sprintf(
		`T=%s; `+
			`case "$T" in ""|"/"|"$HOME"|"$HOME/Desktop"|"$HOME/Documents"|"$HOME/Downloads"|"$HOME/Library") echo "__HRUN_REFUSED__"; exit 5 ;; esac; `+
			`if [ ! -e "$T" ] && [ ! -L "$T" ]; then echo "__HRUN_NOT_FOUND__"; exit 0; fi; `+
			`if [ -L "$T" ]; then rm -f -- "$T"; else rm -rf -- "$T"; fi; `+
			`echo "__HRUN_DELETED__"`,
		remotePathExpr(loc.Path),
	)
	out, err := runHostSSHScript(sshCtx, host, script, nil)
	msg := string(out)
	if strings.Contains(msg, "__HRUN_REFUSED__") {
		return "", NewAPIError(http.StatusBadRequest, fmt.Sprintf("远端主机「%s」拒绝删除受保护目录：%s", host.Name, loc.Path))
	}
	if err != nil {
		return "", NewAPIError(http.StatusBadGateway, fmt.Sprintf("删除远端主机「%s」目录 %s 失败：%s", host.Name, loc.Path, trimCommandOutput(out)))
	}
	if strings.Contains(msg, "__HRUN_NOT_FOUND__") {
		return "not_found", nil
	}
	return "deleted", nil
}
