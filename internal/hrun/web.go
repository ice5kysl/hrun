package hrun

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var indexHTML string

type WebApp struct {
	mu          sync.Mutex
	store       *Store
	hrunBin     string
	token       string
	runtimeFile string
	shutdown    func()
	syncJobs    *SyncJobManager
	mcpServer   *MCPServer
	notifier    *SessionNotifier
	watcher     *SessionEventWatcher
}

type runtimeState struct {
	PID    int    `json:"pid"`
	Port   int    `json:"port"`
	Token  string `json:"token"`
	DBFile string `json:"dbFile"`
}

func NewWebApp(store *Store, hrunBin string) (*WebApp, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	notifier := NewSessionNotifier(store)
	return &WebApp{
		store:       store,
		hrunBin:     hrunBin,
		token:       base64.RawURLEncoding.EncodeToString(secret),
		runtimeFile: store.File() + ".web.json",
		syncJobs:    NewSyncJobManager(),
		notifier:    notifier,
		watcher:     NewSessionEventWatcher(store, notifier),
	}, nil
}

func (a *WebApp) Token() string { return a.token }

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, err error) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		writeJSON(w, apiErr.Status, map[string]string{"error": apiErr.Message})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

func (a *WebApp) tokenMatches(provided string) bool {
	return len(provided) == len(a.token) && subtle.ConstantTimeCompare([]byte(provided), []byte(a.token)) == 1
}

func (a *WebApp) requireToken(w http.ResponseWriter, r *http.Request) bool {
	if !a.tokenMatches(r.Header.Get("X-HRun-Token")) {
		writeError(w, NewAPIError(http.StatusForbidden, "无效的管理页面令牌"))
		return false
	}
	return true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20) // 2MB for large scan imports
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return NewAPIError(http.StatusBadRequest, "请求内容不是有效的 JSON："+err.Error())
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return NewAPIError(http.StatusBadRequest, "请求内容只能包含一个 JSON 对象")
	}
	return nil
}

func (a *WebApp) writeRuntimeFile(port int) error {
	if err := os.MkdirAll(filepath.Dir(a.runtimeFile), 0o755); err != nil {
		return err
	}
	content, err := json.Marshal(runtimeState{
		PID: os.Getpid(), Port: port, Token: a.token, DBFile: a.store.File(),
	})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(a.runtimeFile), ".web-runtime.*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, a.runtimeFile)
}

func (a *WebApp) removeRuntimeFile() {
	content, err := os.ReadFile(a.runtimeFile)
	if err != nil {
		return
	}
	var state runtimeState
	if json.Unmarshal(content, &state) == nil && state.PID == os.Getpid() && state.Token == a.token {
		_ = os.Remove(a.runtimeFile)
	}
}

func (a *WebApp) stopPrevious() error {
	// Also clean up any legacy v1 runtime file next to legacy config if present.
	candidates := []string{a.runtimeFile}
	if lf := a.store.LegacyFile(); lf != "" {
		legacyRT := lf + ".web.json"
		if legacyRT != a.runtimeFile {
			candidates = append(candidates, legacyRT)
		}
	}
	for _, rtFile := range candidates {
		if err := a.stopPreviousFile(rtFile); err != nil {
			return err
		}
	}
	return nil
}

func (a *WebApp) stopPreviousFile(rtFile string) error {
	content, err := os.ReadFile(rtFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return nil
	}
	var state struct {
		PID        int    `json:"pid"`
		Port       int    `json:"port"`
		Token      string `json:"token"`
		DBFile     string `json:"dbFile"`
		ConfigFile string `json:"configFile"`
	}
	if json.Unmarshal(content, &state) != nil || state.PID <= 0 || state.Port <= 0 || state.Port > 65535 || state.Token == "" {
		_ = os.Remove(rtFile)
		return nil
	}
	if state.DBFile != "" && state.DBFile != a.store.File() {
		return nil
	}
	client := &http.Client{Timeout: time.Second}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", state.Port)

	// Verify either v2 (/api/workspace) or v1 (/api/projects) endpoint responds with matching token.
	verified := false
	for _, path := range []string{"/api/workspace", "/api/projects"} {
		req, _ := http.NewRequest(http.MethodGet, baseURL+path, nil)
		req.Header.Set("X-HRun-Token", state.Token)
		resp, err := client.Do(req)
		if err != nil {
			_ = os.Remove(rtFile)
			return nil
		}
		var payload struct {
			DatabaseFile string `json:"databaseFile"`
			ConfigFile   string `json:"configFile"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && (payload.DatabaseFile == a.store.File() || (payload.ConfigFile != "" && payload.ConfigFile == state.ConfigFile)) {
			verified = true
			break
		}
	}
	if !verified {
		return fmt.Errorf("端口 %d 上的已有服务无法确认为当前 HRun 实例，未将其关闭", state.Port)
	}

	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/shutdown", nil)
	req.Header.Set("X-HRun-Token", state.Token)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("关闭已有 HRun Web 服务失败：%w", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("已有 HRun Web 服务拒绝关闭请求（HTTP %d）", resp.StatusCode)
	}
	for range 50 {
		req, _ = http.NewRequest(http.MethodGet, baseURL+"/api/workspace", nil)
		req.Header.Set("X-HRun-Token", state.Token)
		resp, err = client.Do(req)
		if err != nil {
			_ = os.Remove(rtFile)
			return nil
		}
		resp.Body.Close()
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("等待已有 HRun Web 服务退出超时")
}

func isSPARoute(path string) bool {
	if path == "/" || path == "/index.html" || path == "/projects" || path == "/sessions" || path == "/groups" || path == "/tags" || path == "/hosts" || path == "/harnesses" || path == "/scan" || path == "/analytics" || path == "/settings" || path == "/guide" || path == "/changelog" || path == "/about" {
		return true
	}
	for _, prefix := range []string{"/projects/", "/groups/", "/hosts/"} {
		if strings.HasPrefix(path, prefix) {
			rest := strings.TrimPrefix(path, prefix)
			if rest != "" && !strings.Contains(rest, "/") {
				return true
			}
		}
	}
	return false
}

func (a *WebApp) handleIndex(w http.ResponseWriter, r *http.Request) {
	if !isSPARoute(r.URL.Path) {
		writeError(w, NewAPIError(http.StatusNotFound, "页面不存在"))
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	queryToken := r.URL.Query().Get("token")
	cookieToken := ""
	if cookie, err := r.Cookie("hrun_token"); err == nil {
		cookieToken = cookie.Value
	}
	if !a.tokenMatches(queryToken) && !a.tokenMatches(cookieToken) {
		writeError(w, NewAPIError(http.StatusForbidden, "请使用 hrun web 输出的地址打开管理页面"))
		return
	}
	if a.tokenMatches(queryToken) {
		http.SetCookie(w, &http.Cookie{
			Name:     "hrun_token",
			Value:    a.token,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
	}
	content := strings.Replace(indexHTML, "__HRUN_TOKEN__", a.token, 1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.WriteString(w, content)
}

func (a *WebApp) handleWorkspace(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	a.mu.Lock()
	snapshot, err := a.store.Snapshot()
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func (a *WebApp) handleHosts(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.mu.Lock()
		hosts, err := a.store.ListHosts()
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"hosts": hosts, "databaseFile": a.store.File()})
	case http.MethodPost:
		var req struct {
			Host
			SSHPassword string `json:"sshPassword,omitempty"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		host := req.Host
		var bootstrapRes *SSHBootstrapResult
		if req.SSHPassword != "" {
			validated, verr := ValidateHost(host)
			if verr != nil {
				writeError(w, verr)
				return
			}
			if validated.Kind == HostKindSSH {
				bres, berr := BootstrapSSHWithPassword(r.Context(), validated, req.SSHPassword, "")
				if berr != nil {
					writeError(w, berr)
					return
				}
				if validated.IdentityFile == "" && bres.KeyPath != "" {
					validated.IdentityFile = bres.KeyPath
				}
				host = validated
				bootstrapRes = &bres
			}
		}
		a.mu.Lock()
		created, err := a.store.CreateHost(host)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		resp := map[string]any{"host": created}
		if bootstrapRes != nil {
			resp["bootstrap"] = bootstrapRes
		}
		writeJSON(w, http.StatusCreated, resp)
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleHost(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/hosts/")
	parts := strings.Split(rest, "/")
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		writeError(w, NewAPIError(http.StatusBadRequest, "端 ID 不正确"))
		return
	}
	if len(parts) == 2 {
		switch parts[1] {
		case "test":
			if r.Method != http.MethodPost {
				writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
				return
			}
			a.mu.Lock()
			host, herr := a.store.GetHost(id)
			proxies, perr := a.store.ListProxyProfiles()
			a.mu.Unlock()
			if herr != nil {
				writeError(w, herr)
				return
			}
			if perr != nil {
				writeError(w, perr)
				return
			}
			res := TestHostHealth(r.Context(), host, proxies)
			writeJSON(w, http.StatusOK, res)
			return
		case "bootstrap":
			if r.Method != http.MethodPost {
				writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
				return
			}
			var req struct {
				PublicKeyPath string `json:"publicKeyPath"`
				Password      string `json:"password"`
			}
			if r.ContentLength != 0 {
				if err := decodeJSON(w, r, &req); err != nil {
					writeError(w, err)
					return
				}
			}
			a.mu.Lock()
			host, herr := a.store.GetHost(id)
			a.mu.Unlock()
			if herr != nil {
				writeError(w, herr)
				return
			}
			if req.Password != "" {
				bres, berr := BootstrapSSHWithPassword(r.Context(), host, req.Password, req.PublicKeyPath)
				if berr != nil {
					writeError(w, berr)
					return
				}
				if host.IdentityFile == "" && bres.KeyPath != "" {
					host.IdentityFile = bres.KeyPath
					a.mu.Lock()
					_, _ = a.store.UpdateHost(host.ID, host)
					a.mu.Unlock()
				}
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bootstrap": bres})
				return
			}
			a.mu.Lock()
			termPref := a.store.DefaultTerminal()
			a.mu.Unlock()
			cmd, usedTerminal, berr := LaunchSSHCopyIDInTerminal(termPref, host, req.PublicKeyPath)
			if berr != nil {
				writeError(w, berr)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "command": cmd, "terminal": usedTerminal})
			return
		case "shell":
			if r.Method != http.MethodPost {
				writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
				return
			}
			a.mu.Lock()
			host, herr := a.store.GetHost(id)
			termPref := a.store.DefaultTerminal()
			a.mu.Unlock()
			if herr != nil {
				writeError(w, herr)
				return
			}
			displayCmd, usedTerminal, serr := LaunchHostShellInTerminal(termPref, host)
			if serr != nil {
				writeError(w, serr)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":       true,
				"command":  displayCmd,
				"hostName": host.Name,
				"terminal": usedTerminal,
			})
			return
		default:
			writeError(w, NewAPIError(http.StatusNotFound, "接口不存在"))
			return
		}
	}
	if len(parts) != 1 {
		writeError(w, NewAPIError(http.StatusNotFound, "接口不存在"))
		return
	}
	switch r.Method {
	case http.MethodPut:
		var host Host
		if err := decodeJSON(w, r, &host); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		updated, err := a.store.UpdateHost(id, host)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]Host{"host": updated})
	case http.MethodDelete:
		a.mu.Lock()
		err := a.store.DeleteHost(id)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleGroups(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.mu.Lock()
		groups, err := a.store.ListGroups()
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"groups": groups})
	case http.MethodPost:
		var req struct {
			Name string `json:"name"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		created, err := a.store.CreateGroup(req.Name)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]ProjectGroup{"group": created})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleGroup(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/groups/"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, NewAPIError(http.StatusBadRequest, "分组 ID 不正确"))
		return
	}
	switch r.Method {
	case http.MethodPut:
		var req struct {
			Name string `json:"name"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		updated, err := a.store.UpdateGroup(id, req.Name)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]ProjectGroup{"group": updated})
	case http.MethodDelete:
		a.mu.Lock()
		err := a.store.DeleteGroup(id)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleTags(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.mu.Lock()
		tags, err := a.store.ListTags()
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tags": tags})
	case http.MethodPost:
		var req struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		created, err := a.store.CreateTag(req.Name, req.Color)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]Tag{"tag": created})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleTagsAuto(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req struct {
		Apply bool `json:"apply"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	a.mu.Lock()
	report, err := a.store.AutoTagProjects(req.Apply)
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (a *WebApp) handleTag(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/tags/"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, NewAPIError(http.StatusBadRequest, "标签 ID 不正确"))
		return
	}
	switch r.Method {
	case http.MethodPut:
		var req struct {
			Name  string `json:"name"`
			Color string `json:"color"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		updated, err := a.store.UpdateTag(id, req.Name, req.Color)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]Tag{"tag": updated})
	case http.MethodDelete:
		a.mu.Lock()
		err := a.store.DeleteTag(id)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleProjectsEnrich(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req struct {
		ProjectID int64 `json:"projectId"`
		Overwrite bool  `json:"overwrite"`
	}
	if r.ContentLength > 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
	}
	summary, err := EnrichProjectDescriptions(r.Context(), a.store, req.ProjectID, req.Overwrite)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (a *WebApp) handleProjects(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.mu.Lock()
		projects, err := a.store.ListProjects()
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"projects":     projects,
			"databaseFile": a.store.File(),
			"harnesses":    []string{"agy", "kimi", "claude"},
		})
	case http.MethodPost:
		var project Project
		if err := decodeJSON(w, r, &project); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		created, err := a.store.CreateProject(project)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]Project{"project": created})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleProject(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/projects/")
	if idx := strings.Index(rest, "/files"); idx > 0 {
		idStr := rest[:idx]
		sub := rest[idx+len("/files"):]
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, NewAPIError(http.StatusBadRequest, "项目 ID 不正确"))
			return
		}
		a.handleProjectFiles(w, r, id, sub)
		return
	}

	if strings.HasSuffix(rest, "/sync-context") {
		if r.Method != http.MethodPost {
			writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
			return
		}
		idStr := strings.TrimSuffix(rest, "/sync-context")
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, NewAPIError(http.StatusBadRequest, "项目 ID 不正确"))
			return
		}
		var req ContextSyncRequest
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		res, err := SyncProjectContext(a.store, id, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":   true,
			"sync": res,
		})
		return
	}

	if strings.HasSuffix(rest, "/sync") {
		if r.Method != http.MethodPost {
			writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
			return
		}
		idStr := strings.TrimSuffix(rest, "/sync")
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, NewAPIError(http.StatusBadRequest, "项目 ID 不正确"))
			return
		}
		var req ProjectSyncRequest
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		if req.Async || r.URL.Query().Get("async") == "1" {
			job, alreadyRunning, err := a.syncJobs.Start(a.store, id, req)
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusAccepted, map[string]any{
				"ok":             true,
				"async":          true,
				"alreadyRunning": alreadyRunning,
				"job":            job,
			})
			return
		}
		updated, syncRes, err := SyncProjectToHost(a.store, id, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"project": updated,
			"sync":    syncRes,
		})
		return
	}

	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		writeError(w, NewAPIError(http.StatusBadRequest, "项目 ID 不正确"))
		return
	}
	switch r.Method {
	case http.MethodPut:
		var project Project
		if err := decodeJSON(w, r, &project); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		updated, err := a.store.UpdateProject(id, project)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]Project{"project": updated})
	case http.MethodPatch:
		var req struct {
			Priority      *int    `json:"priority"`
			Status        *string `json:"status"`
			DefaultHostID *int64  `json:"defaultHostId"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		updated, err := a.store.PatchProjectMeta(id, req.Priority, req.Status, req.DefaultHostID)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]Project{"project": updated})
	case http.MethodDelete:
		var req struct {
			DeleteFileLocationIDs []int64 `json:"deleteFileLocationIds"`
		}
		if r.Body != nil {
			rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			if err != nil {
				writeError(w, NewAPIError(http.StatusBadRequest, "读取请求内容失败："+err.Error()))
				return
			}
			if strings.TrimSpace(string(rawBody)) != "" {
				dec := json.NewDecoder(strings.NewReader(string(rawBody)))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&req); err != nil {
					writeError(w, NewAPIError(http.StatusBadRequest, "请求内容不是有效的 JSON："+err.Error()))
					return
				}
				if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
					writeError(w, NewAPIError(http.StatusBadRequest, "请求内容只能包含一个 JSON 对象"))
					return
				}
			}
		}

		var deletedFiles []DeletedProjectFileResult
		if len(req.DeleteFileLocationIDs) > 0 {
			a.mu.Lock()
			snap, err := a.store.Snapshot()
			a.mu.Unlock()
			if err != nil {
				writeError(w, err)
				return
			}
			_, targets, err := PrepareProjectDiskDelete(snap, id, req.DeleteFileLocationIDs)
			if err != nil {
				writeError(w, err)
				return
			}
			deleted, err := ExecuteProjectDiskDelete(r.Context(), targets)
			if err != nil {
				if len(deleted) > 0 {
					a.mu.Lock()
					for _, d := range deleted {
						_ = a.store.DeleteProjectLocationByID(d.LocationID)
					}
					a.mu.Unlock()
				}
				writeError(w, err)
				return
			}
			deletedFiles = deleted
		}

		a.mu.Lock()
		err := a.store.DeleteProject(id)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		resp := map[string]any{"ok": true}
		if len(deletedFiles) > 0 {
			resp["deletedFiles"] = deletedFiles
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleProjectFiles(w http.ResponseWriter, r *http.Request, projectID int64, sub string) {
	switch sub {
	case "", "/":
		switch r.Method {
		case http.MethodGet:
			hostID, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("hostId")), 10, 64)
			relPath := r.URL.Query().Get("path")
			showHidden := r.URL.Query().Get("showHidden") == "1" || r.URL.Query().Get("showHidden") == "true"
			listing, err := ListProjectFiles(a.store, projectID, hostID, relPath, showHidden)
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, listing)
		case http.MethodDelete:
			var req struct {
				HostID     int64  `json:"hostId"`
				Path       string `json:"path"`
				ShowHidden bool   `json:"showHidden"`
			}
			if err := decodeJSON(w, r, &req); err != nil {
				writeError(w, err)
				return
			}
			listing, err := DeleteProjectFile(a.store, projectID, req.HostID, req.Path, req.ShowHidden)
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "listing": listing})
		default:
			writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		}
	case "/mkdir":
		if r.Method != http.MethodPost {
			writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
			return
		}
		var req struct {
			HostID     int64  `json:"hostId"`
			Path       string `json:"path"`
			Name       string `json:"name"`
			ShowHidden bool   `json:"showHidden"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		listing, err := CreateProjectDir(a.store, projectID, req.HostID, req.Path, req.Name, req.ShowHidden)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "listing": listing})
	case "/open-mum":
		if r.Method != http.MethodPost {
			writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
			return
		}
		var req struct {
			HostID int64  `json:"hostId"`
			Path   string `json:"path"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		openedPath, err := OpenProjectFileInMuM(a.store, projectID, req.HostID, req.Path)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": openedPath})
	case "/init-docs":
		if r.Method != http.MethodPost {
			writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
			return
		}
		var req struct {
			HostID     int64  `json:"hostId"`
			DirName    string `json:"dirName"`
			ShowHidden bool   `json:"showHidden"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		listing, err := InitProjectDocsDir(a.store, projectID, req.HostID, req.DirName, req.ShowHidden)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "listing": listing})
	case "/download":
		if r.Method != http.MethodGet {
			writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
			return
		}
		hostID, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("hostId")), 10, 64)
		relPath := r.URL.Query().Get("path")
		if err := StreamProjectFileDownload(w, r, a.store, projectID, hostID, relPath); err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) {
				writeError(w, err)
			}
		}
	case "/upload":
		if r.Method != http.MethodPost {
			writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, MaxProjectUploadSize)
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeError(w, NewAPIError(http.StatusBadRequest, "解析上传数据失败（单次最大 512MB）："+err.Error()))
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		hostID, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("hostId")), 10, 64)
		targetPath := r.FormValue("path")
		showHidden := r.FormValue("showHidden") == "1" || r.FormValue("showHidden") == "true"
		fileHeaders := r.MultipartForm.File["file"]
		relPaths := r.MultipartForm.Value["relPath"]
		if len(fileHeaders) == 0 {
			writeError(w, NewAPIError(http.StatusBadRequest, "请先选择要上传的文件或文件夹"))
			return
		}
		openFiles := make([]io.Closer, 0, len(fileHeaders))
		defer func() {
			for _, c := range openFiles {
				_ = c.Close()
			}
		}()
		items := make([]UploadedFileItem, 0, len(fileHeaders))
		for i, fh := range fileHeaders {
			f, err := fh.Open()
			if err != nil {
				writeError(w, NewAPIError(http.StatusBadRequest, "读取上传文件失败："+err.Error()))
				return
			}
			openFiles = append(openFiles, f)
			rp := fh.Filename
			if i < len(relPaths) && strings.TrimSpace(relPaths[i]) != "" {
				rp = relPaths[i]
			}
			items = append(items, UploadedFileItem{RelPath: rp, Reader: f})
		}
		res, err := UploadProjectFiles(a.store, projectID, hostID, targetPath, items, showHidden)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"uploaded":   res.Uploaded,
			"totalBytes": res.TotalBytes,
			"durationMs": res.DurationMs,
			"listing":    res.Listing,
		})
	default:
		writeError(w, NewAPIError(http.StatusNotFound, "文件接口不存在"))
	}
}

func (a *WebApp) handleProxies(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.mu.Lock()
		profiles, err := a.store.ListProxyProfiles()
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		var activeID int64
		if detected := DetectLocalProxy(profiles); detected != nil {
			activeID = detected.ID
		}
		writeJSON(w, http.StatusOK, map[string]any{"proxyProfiles": profiles, "activeLocalProxyId": activeID})
	case http.MethodPost:
		var profile ProxyProfile
		if err := decodeJSON(w, r, &profile); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		created, err := a.store.CreateProxyProfile(profile)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]ProxyProfile{"proxyProfile": created})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleProxy(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/api/proxies/"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, NewAPIError(http.StatusBadRequest, "代理方案 ID 不正确"))
		return
	}
	switch r.Method {
	case http.MethodPut:
		var profile ProxyProfile
		if err := decodeJSON(w, r, &profile); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		updated, err := a.store.UpdateProxyProfile(id, profile)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]ProxyProfile{"proxyProfile": updated})
	case http.MethodDelete:
		a.mu.Lock()
		err := a.store.DeleteProxyProfile(id)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleLaunch(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req struct {
		ProjectID  int64  `json:"projectId"`
		HostID     int64  `json:"hostId"`
		LocationID int64  `json:"locationId"`
		Harness    string `json:"harness"`
		Proxy      string `json:"proxy"`
		Background bool   `json:"background"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	a.mu.Lock()
	project, err := a.store.GetProject(req.ProjectID)
	var host Host
	var loc ProjectLocation
	var target LaunchTarget
	if err == nil {
		foundLoc := false
		if req.LocationID > 0 {
			for _, candidate := range project.Locations {
				if candidate.ID == req.LocationID {
					loc = candidate
					foundLoc = true
					break
				}
			}
		}
		if !foundLoc && req.HostID > 0 {
			for _, candidate := range project.Locations {
				if candidate.HostID == req.HostID {
					loc = candidate
					foundLoc = true
					break
				}
			}
		}
		if !foundLoc && project.DefaultHostID != nil {
			for _, candidate := range project.Locations {
				if candidate.HostID == *project.DefaultHostID {
					loc = candidate
					foundLoc = true
					break
				}
			}
		}
		if !foundLoc && len(project.Locations) > 0 {
			loc = project.Locations[0]
			foundLoc = true
		}
		if !foundLoc {
			err = NewAPIError(http.StatusBadRequest, "该项目没有可用的端目录")
		} else {
			host, err = a.store.GetHost(loc.HostID)
		}
	}
	if err == nil {
		harness := project.DefaultHarness
		if loc.HarnessOverride != "" {
			harness = loc.HarnessOverride
		}
		if strings.TrimSpace(req.Harness) != "" {
			if herr := a.store.ValidateHarness(strings.TrimSpace(req.Harness)); herr != nil {
				err = herr
			} else {
				harness = strings.ToLower(strings.TrimSpace(req.Harness))
			}
		}
		if err == nil {
			hcmd, herr := a.store.ResolveHarnessCommand(harness)
			if herr != nil {
				err = herr
			} else {
				target = LaunchTarget{
					ProjectName: project.Name,
					ProjectSlug: project.Slug,
					Host:        host,
					Path:        loc.Path,
					Harness:     harness,
					HarnessCmd:  hcmd,
					LocalMux:    a.store.LocalMux(),
					TmuxMouse:   a.store.TmuxMouse(),
				}
				err = PopulateTargetProxy(a.store, &target, req.Proxy)
			}
		}
	}
	termPref := a.store.DefaultTerminal()
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}

	var displayCmd, proxyLabel, usedTerminal string
	if req.Background {
		displayCmd, proxyLabel, err = LaunchInBackgroundTmux(r.Context(), target)
		usedTerminal = "tmux-headless"
	} else {
		displayCmd, proxyLabel, usedTerminal, err = LaunchInTerminal(a.hrunBin, termPref, target)
	}
	if err != nil {
		a.notifier.NotifyLaunchFailure(project, host, target.Harness, "web", err)
		writeError(w, err)
		return
	}
	a.mu.Lock()
	a.store.RecordLaunch(project.ID, host.ID, target.Harness, "web")
	a.mu.Unlock()
	launchMux := "direct"
	if req.Background || host.Kind != HostKindLocal || target.LocalMux == "tmux" {
		launchMux = "tmux"
	}
	if a.watcher != nil {
		a.watcher.Tracker().MarkStarted(host.ID, SessionName(project.Slug, target.Harness), time.Now())
	}
	a.notifier.NotifyLaunch(project, host, target.Harness, launchMux, "web")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"command":    displayCmd,
		"hostName":   host.Name,
		"proxyLabel": proxyLabel,
		"terminal":   usedTerminal,
	})
}

func (a *WebApp) handleSSHKeys(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		keys, err := ListLocalSSHKeys()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
	case http.MethodPost:
		var req struct {
			Name    string `json:"name"`
			Comment string `json:"comment"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		created, err := GenerateSSHKey(req.Name, req.Comment)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]SSHKeyInfo{"key": created})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleGroupSuggest(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req struct {
		Strategy      string `json:"strategy"`
		OnlyUngrouped bool   `json:"onlyUngrouped"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
	}
	a.mu.Lock()
	res, err := a.store.SuggestProjectGroups(req.Strategy, req.OnlyUngrouped)
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *WebApp) handleGroupApply(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req struct {
		Assignments []GroupAssignment `json:"assignments"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	a.mu.Lock()
	summary, err := a.store.ApplyProjectGroups(req.Assignments)
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (a *WebApp) handleHarnesses(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		probeRemote := r.URL.Query().Get("remote") == "1"
		items, err := InspectHarnessesWithRemote(r.Context(), a.store, probeRemote)
		if err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		defaultHarness := a.store.DefaultHarness()
		defaultTerminal := a.store.DefaultTerminal()
		a.mu.Unlock()
		terms, resolvedTerm := InspectTerminals(defaultTerminal)
		writeJSON(w, http.StatusOK, map[string]any{
			"harnesses":        items,
			"defaultHarness":   defaultHarness,
			"terminals":        terms,
			"defaultTerminal":  defaultTerminal,
			"resolvedTerminal": resolvedTerm,
		})
	case http.MethodPost:
		var cfg HarnessConfig
		if err := decodeJSON(w, r, &cfg); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		saved, err := a.store.UpsertCustomHarness(cfg)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"harness": saved})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleHarnessItem(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/harnesses/"), "/")
	if id == "" || id == "default" {
		a.handleDefaultHarness(w, r)
		return
	}
	switch r.Method {
	case http.MethodPut:
		var cfg HarnessConfig
		if err := decodeJSON(w, r, &cfg); err != nil {
			writeError(w, err)
			return
		}
		cfg.ID = id
		a.mu.Lock()
		saved, err := a.store.UpsertCustomHarness(cfg)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"harness": saved})
	case http.MethodDelete:
		a.mu.Lock()
		err := a.store.DeleteCustomHarness(id)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleTerminals(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	a.mu.Lock()
	pref := a.store.DefaultTerminal()
	a.mu.Unlock()
	terms, resolved := InspectTerminals(pref)
	writeJSON(w, http.StatusOK, map[string]any{
		"terminals":        terms,
		"defaultTerminal":  pref,
		"resolvedTerminal": resolved,
	})
}

func (a *WebApp) handleDefaultTerminal(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPut {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req struct {
		Terminal string `json:"terminal"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	a.mu.Lock()
	err := a.store.SetDefaultTerminal(req.Terminal)
	pref := a.store.DefaultTerminal()
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	terms, resolved := InspectTerminals(pref)
	writeJSON(w, http.StatusOK, map[string]any{
		"defaultTerminal":  pref,
		"resolvedTerminal": resolved,
		"terminals":        terms,
	})
}

func (a *WebApp) handleDefaultHarness(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPut {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req struct {
		Harness string `json:"harness"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	a.mu.Lock()
	err := a.store.SetDefaultHarness(req.Harness)
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"defaultHarness": a.store.DefaultHarness()})
}

func (a *WebApp) handleSessions(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	q := r.URL.Query()
	probeRemote := q.Get("remote") != "0"
	capture := q.Get("capture") == "1" || q.Get("capture") == "true"
	lines := 36
	if rawLines := strings.TrimSpace(q.Get("lines")); rawLines != "" {
		if n, err := strconv.Atoi(rawLines); err == nil && n > 0 {
			lines = n
		}
	}
	res, err := ProbeLiveSessionsWithOptions(r.Context(), a.store, SessionProbeOptions{
		ProbeRemote:  probeRemote,
		Capture:      capture,
		CaptureLines: lines,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if capture && a.watcher != nil {
		a.watcher.ObserveRadar(res)
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *WebApp) handleSessionsInput(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req SessionInputRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	if err := SendSessionInput(r.Context(), a.store, req); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *WebApp) handleSessionsKill(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req struct {
		HostID      int64  `json:"hostId"`
		SessionName string `json:"sessionName"`
		Mux         string `json:"mux"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	if err := KillLiveSession(r.Context(), a.store, req.HostID, req.SessionName, req.Mux); err != nil {
		writeError(w, err)
		return
	}
	a.mu.Lock()
	host, _ := a.store.GetHost(req.HostID)
	a.mu.Unlock()
	var cached *LiveSession
	if a.watcher != nil {
		cached, _ = a.watcher.Tracker().MarkKilled(req.HostID, req.SessionName, time.Now())
	}
	a.notifier.NotifyClosed(host, req.SessionName, req.Mux, cached, "web")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *WebApp) handleLocalMux(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPut {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req struct {
		LocalMux string `json:"localMux"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	a.mu.Lock()
	err := a.store.SetLocalMux(req.LocalMux)
	mode := a.store.LocalMux()
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"localMux":     mode,
		"hasLocalTmux": DetectLocalTmux(),
	})
}

func (a *WebApp) handleTmuxMouse(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPut {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req struct {
		TmuxMouse string `json:"tmuxMouse"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	a.mu.Lock()
	err := a.store.SetTmuxMouse(req.TmuxMouse)
	mode := a.store.TmuxMouse()
	hosts, _ := a.store.ListHosts()
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	ReloadLocalTmuxConfig(mode)
	ReloadRemoteTmuxConfigAsync(hosts, mode)
	writeJSON(w, http.StatusOK, map[string]any{
		"tmuxMouse": mode,
	})
}

func (a *WebApp) handleCallbackSettings(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		a.mu.Lock()
		resolved := ResolveSessionCallbackConfig(a.store)
		a.mu.Unlock()
		writeJSON(w, http.StatusOK, resolved.PublicView(a.notifier.Stats()))
	case http.MethodPut:
		var req struct {
			URL             string            `json:"url"`
			AuthHeader      string            `json:"authHeader"`
			AuthValue       string            `json:"authValue"`
			Token           string            `json:"token"`
			Headers         map[string]string `json:"headers"`
			TimeoutMs       int               `json:"timeoutMs"`
			Events          []string          `json:"events"`
			PollIntervalSec int               `json:"pollIntervalSec"`
			ProbeRemote     *bool             `json:"probeRemote"`
			Enabled         *bool             `json:"enabled"`
			KeepAuth        bool              `json:"keepAuth"`
			ClearAuth       bool              `json:"clearAuth"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		existing := a.store.SessionCallbackConfig()
		cfg := SessionCallbackConfig{
			URL:             req.URL,
			AuthHeader:      req.AuthHeader,
			AuthValue:       req.AuthValue,
			Token:           req.Token,
			Headers:         req.Headers,
			TimeoutMs:       req.TimeoutMs,
			Events:          req.Events,
			PollIntervalSec: req.PollIntervalSec,
			ProbeRemote:     req.ProbeRemote,
			Enabled:         req.Enabled,
		}
		if req.KeepAuth && !req.ClearAuth && strings.TrimSpace(cfg.AuthValue) == "" && strings.TrimSpace(cfg.Token) == "" {
			cfg.AuthValue = existing.AuthValue
			cfg.Token = existing.Token
			if strings.TrimSpace(cfg.AuthHeader) == "" {
				cfg.AuthHeader = existing.AuthHeader
			}
		}
		if req.ClearAuth {
			cfg.AuthValue = ""
			cfg.Token = ""
		}
		_, err := a.store.SetSessionCallbackConfig(cfg)
		var resolved ResolvedSessionCallbackConfig
		if err == nil {
			resolved = ResolveSessionCallbackConfig(a.store)
		}
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		if a.watcher != nil {
			a.watcher.Wake()
		}
		writeJSON(w, http.StatusOK, resolved.PublicView(a.notifier.Stats()))
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleCallbackTest(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req SessionCallbackConfig
	hasBody := false
	if r.Body != nil {
		rawBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
		if err != nil {
			writeError(w, NewAPIError(http.StatusBadRequest, "读取请求内容失败："+err.Error()))
			return
		}
		if strings.TrimSpace(string(rawBody)) != "" {
			hasBody = true
			dec := json.NewDecoder(strings.NewReader(string(rawBody)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				writeError(w, NewAPIError(http.StatusBadRequest, "请求内容不是有效的 JSON："+err.Error()))
				return
			}
		}
	}

	a.mu.Lock()
	resolved := ResolveSessionCallbackConfig(a.store)
	localHost, _ := a.store.GetLocalHost()
	a.mu.Unlock()

	if hasBody && strings.TrimSpace(req.URL) != "" {
		validated, err := ValidateSessionCallbackConfig(req)
		if err != nil {
			writeError(w, err)
			return
		}
		resolved = finalizeResolvedCallbackConfig(validated, "request", resolved.ConfigFile)
	}
	if strings.TrimSpace(resolved.URL) == "" {
		writeError(w, NewAPIError(http.StatusBadRequest, "请先配置回调 URL（可通过环境变量 HRUN_CALLBACK_URL、callback.json 或设置接口配置）"))
		return
	}

	hostName := localHost.Name
	if hostName == "" {
		hostName = "local"
	}
	payload := SessionEventPayload{
		Event:       SessionEventTest,
		SessionName: "hrun-callback-test",
		Project:     "hrun",
		ProjectName: "HRun",
		Host:        hostName,
		HostID:      localHost.ID,
		Status:      SessionCallbackStatusTest,
		Summary:     fmt.Sprintf("HRun 会话回调测试成功（来源：%s）", hostName),
		Source:      "test",
		Timestamp:   time.Now().Format(time.RFC3339),
		Version:     Version,
	}
	res := a.notifier.SendSync(r.Context(), resolved, payload)
	writeJSON(w, http.StatusOK, res)
}

func (a *WebApp) handleAnalytics(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	a.mu.Lock()
	report, err := a.store.ComputeAnalytics()
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (a *WebApp) handleAlignPlan(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req AlignPlanRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	plan, err := BuildAlignPlan(r.Context(), a.store, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (a *WebApp) handleAlignExecute(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req AlignExecuteRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	result, err := ExecuteAlignPlan(r.Context(), a.store, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *WebApp) handleScan(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req struct {
		HostIDs []int64 `json:"hostIds"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
	}
	result, err := ScanHosts(r.Context(), a.store, req.HostIDs)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *WebApp) handleScanImport(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	var req ImportRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, err)
		return
	}
	a.mu.Lock()
	summary, err := ApplyScanImport(a.store, req)
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (a *WebApp) handleSyncJobs(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jobs": a.syncJobs.List(),
	})
}

func (a *WebApp) handleSyncJob(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	id := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/api/sync-jobs/"))
	if id == "" {
		writeError(w, NewAPIError(http.StatusBadRequest, "无效的任务 ID"))
		return
	}
	switch r.Method {
	case http.MethodGet:
		job, ok := a.syncJobs.Get(id)
		if !ok {
			writeError(w, NewAPIError(http.StatusNotFound, "同步任务不存在"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"job": job})
	case http.MethodDelete:
		job, err := a.syncJobs.Cancel(id)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
	default:
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
	}
}

func (a *WebApp) handleLocation(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/locations/")
	if rest == "batch-delete" {
		if r.Method != http.MethodPost {
			writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
			return
		}
		var req struct {
			LocationIDs         []int64 `json:"locationIds"`
			DeleteEmptyProjects bool    `json:"deleteEmptyProjects"`
		}
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, err)
			return
		}
		a.mu.Lock()
		res, err := a.store.DeleteProjectLocationsBatch(req.LocationIDs, req.DeleteEmptyProjects)
		a.mu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"removedLocations": res.RemovedLocations,
			"deletedProjects":  res.DeletedProjects,
		})
		return
	}
	if r.Method != http.MethodDelete {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		writeError(w, NewAPIError(http.StatusBadRequest, "无效的路径 ID"))
		return
	}
	deleteEmpty := r.URL.Query().Get("deleteEmptyProject") == "1" || r.URL.Query().Get("deleteEmptyProject") == "true"
	a.mu.Lock()
	outcome, err := a.store.DeleteProjectLocationByIDWithOptions(id, deleteEmpty)
	a.mu.Unlock()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"projectId":          outcome.ProjectID,
		"remainingLocations": outcome.RemainingLocations,
		"projectDeleted":     outcome.ProjectDeleted,
	})
}

func (a *WebApp) ensureMCPServer() *MCPServer {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mcpServer == nil {
		if a.syncJobs == nil {
			a.syncJobs = NewSyncJobManager()
		}
		var tracker *SessionStateTracker
		if a.watcher != nil {
			tracker = a.watcher.Tracker()
		}
		a.mcpServer = NewMCPServer(MCPServerOptions{
			Store:    a.store,
			SyncJobs: a.syncJobs,
			HRunBin:  a.hrunBin,
			StoreMu:  &a.mu,
			Notifier: a.notifier,
			Tracker:  tracker,
		})
	}
	return a.mcpServer
}

func (a *WebApp) handleMCP(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.Header.Get("X-HRun-Token"))
	if token == "" {
		if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			token = strings.TrimSpace(auth[7:])
		}
	}
	if token == "" {
		token = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if !a.tokenMatches(token) {
		writeError(w, NewAPIError(http.StatusUnauthorized, "无效的 MCP 访问令牌（请通过 Authorization: Bearer <token> 或 X-HRun-Token 提供）"))
		return
	}
	a.ensureMCPServer().ServeHTTP(w, r)
}

func (a *WebApp) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if !a.requireToken(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}
	if a.shutdown == nil {
		writeError(w, NewAPIError(http.StatusServiceUnavailable, "当前服务不支持关闭操作"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	go a.shutdown()
}

func (a *WebApp) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handleIndex)
	mux.HandleFunc("/api/workspace", a.handleWorkspace)
	mux.HandleFunc("/api/hosts", a.handleHosts)
	mux.HandleFunc("/api/hosts/", a.handleHost)
	mux.HandleFunc("/api/groups", a.handleGroups)
	mux.HandleFunc("/api/groups/suggest", a.handleGroupSuggest)
	mux.HandleFunc("/api/groups/apply", a.handleGroupApply)
	mux.HandleFunc("/api/groups/", a.handleGroup)
	mux.HandleFunc("/api/tags", a.handleTags)
	mux.HandleFunc("/api/tags/auto", a.handleTagsAuto)
	mux.HandleFunc("/api/tags/", a.handleTag)
	mux.HandleFunc("/api/projects", a.handleProjects)
	mux.HandleFunc("/api/projects/enrich", a.handleProjectsEnrich)
	mux.HandleFunc("/api/projects/", a.handleProject)
	mux.HandleFunc("/api/proxies", a.handleProxies)
	mux.HandleFunc("/api/proxies/", a.handleProxy)
	mux.HandleFunc("/api/ssh-keys", a.handleSSHKeys)
	mux.HandleFunc("/api/harnesses", a.handleHarnesses)
	mux.HandleFunc("/api/harnesses/default", a.handleDefaultHarness)
	mux.HandleFunc("/api/harnesses/", a.handleHarnessItem)
	mux.HandleFunc("/api/terminals", a.handleTerminals)
	mux.HandleFunc("/api/terminals/default", a.handleDefaultTerminal)
	mux.HandleFunc("/api/settings/local-mux", a.handleLocalMux)
	mux.HandleFunc("/api/settings/tmux-mouse", a.handleTmuxMouse)
	mux.HandleFunc("/api/settings/callback", a.handleCallbackSettings)
	mux.HandleFunc("/api/settings/callback/test", a.handleCallbackTest)
	mux.HandleFunc("/api/sessions", a.handleSessions)
	mux.HandleFunc("/api/sessions/input", a.handleSessionsInput)
	mux.HandleFunc("/api/sessions/kill", a.handleSessionsKill)
	mux.HandleFunc("/api/analytics", a.handleAnalytics)
	mux.HandleFunc("/api/align/plan", a.handleAlignPlan)
	mux.HandleFunc("/api/align/execute", a.handleAlignExecute)
	mux.HandleFunc("/api/launch", a.handleLaunch)
	mux.HandleFunc("/api/scan", a.handleScan)
	mux.HandleFunc("/api/scan/import", a.handleScanImport)
	mux.HandleFunc("/api/sync-jobs", a.handleSyncJobs)
	mux.HandleFunc("/api/sync-jobs/", a.handleSyncJob)
	mux.HandleFunc("/api/locations/", a.handleLocation)
	mux.HandleFunc("/mcp", a.handleMCP)
	mux.HandleFunc("/api/shutdown", a.handleShutdown)
	return mux
}

func RunWeb(args []string) int {
	fs := flag.NewFlagSet("web", flag.ContinueOnError)
	port := fs.Int("port", 8765, "监听端口，0 表示自动选择")
	noBrowser := fs.Bool("no-browser", false, "启动后不自动打开浏览器")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *port < 0 || *port > 65535 {
		fmt.Fprintln(os.Stderr, "端口必须在 0 到 65535 之间")
		return 2
	}
	configDir := DefaultConfigDir()
	store, err := OpenStore(
		ResolveDBFile(configDir),
		ResolveLegacyProjectsFile(configDir),
		EnvPath("HRUN_HOST", "user@dev-server"),
		EnvPath("HRUN_HARNESS", "agy"),
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer store.Close()

	executable, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	app, err := NewWebApp(store, executable)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := app.stopPrevious(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	watcherCtx, watcherCancel := context.WithCancel(context.Background())
	defer func() {
		watcherCancel()
		app.notifier.Close()
	}()
	app.watcher.Start(watcherCtx)

	server := &http.Server{Handler: app.Routes(), ReadHeaderTimeout: 5 * time.Second}
	app.shutdown = func() {
		watcherCancel()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}
	actualPort := listener.Addr().(*net.TCPAddr).Port
	if err := app.writeRuntimeFile(actualPort); err != nil {
		fmt.Fprintln(os.Stderr, err)
		listener.Close()
		return 1
	}
	defer app.removeRuntimeFile()

	pageURL := fmt.Sprintf("http://127.0.0.1:%d/?token=%s", actualPort, app.Token())
	fmt.Println("HRun Web：" + pageURL)
	fmt.Println("SQLite 数据库：" + store.File())
	if !*noBrowser {
		if err := exec.Command("open", pageURL).Start(); err != nil {
			fmt.Fprintln(os.Stderr, "无法自动打开浏览器："+err.Error())
		}
	}
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
