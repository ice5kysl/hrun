package hrun

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func init() {
	// Never overwrite or reload the developer's live local/remote tmux -L hrun server during unit tests.
	skipLiveTmuxReload = true
}

func newTestStore(t *testing.T, legacyContent string) *Store {
	t.Helper()
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "hrun.db")
	legacyFile := filepath.Join(dir, "projects.conf")
	if legacyContent != "" {
		if err := os.WriteFile(legacyFile, []byte(legacyContent), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := OpenStore(dbFile, legacyFile, "default@example.com", "agy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

func performAPI(t *testing.T, app *WebApp, method, target, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-HRun-Token", token)
	}
	rec := httptest.NewRecorder()
	app.Routes().ServeHTTP(rec, req)
	return rec
}

func TestNormalizeAndWebGitURL(t *testing.T) {
	cases := []struct {
		raw    string
		key    string
		webURL string
	}{
		{
			raw:    "git@git.example.com:acme/acme_api.git",
			key:    "git.example.com/acme/acme_api",
			webURL: "https://git.example.com/acme/acme_api",
		},
		{
			raw:    "https://git.example.com/acme/acme_api",
			key:    "git.example.com/acme/acme_api",
			webURL: "https://git.example.com/acme/acme_api",
		},
		{
			raw:    "https://github.com/ice5kysl/hrun.git",
			key:    "github.com/ice5kysl/hrun",
			webURL: "https://github.com/ice5kysl/hrun",
		},
	}
	for _, tc := range cases {
		if got := NormalizeGitURL(tc.raw); got != tc.key {
			t.Fatalf("NormalizeGitURL(%q) = %q, want %q", tc.raw, got, tc.key)
		}
		if got := GitWebURL(tc.raw); got != tc.webURL {
			t.Fatalf("GitWebURL(%q) = %q, want %q", tc.raw, got, tc.webURL)
		}
	}
}

func TestLegacyMigrationAndLocalHostSeed(t *testing.T) {
	store := newTestStore(t, "# 注释\nacme|dev@build-box|/srv/codes/Acme|agy\nnotify|dev@build-box|/srv/codes/Notify|kimi\n")
	snap, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Hosts) != 2 {
		t.Fatalf("应包含本机端 + 迁移的 SSH 端，得到 %+v", snap.Hosts)
	}
	if snap.Hosts[0].Kind != HostKindLocal {
		t.Fatalf("第一个端应为本机端，得到 %+v", snap.Hosts[0])
	}
	if len(snap.Projects) != 2 {
		t.Fatalf("应迁移 2 个项目，得到 %+v", snap.Projects)
	}
	if len(snap.Hosts[1].ScanRoots) != 1 || snap.Hosts[1].ScanRoots[0] != "/srv/codes" {
		t.Fatalf("应从迁移路径自动推导远端扫描根目录，得到 %+v", snap.Hosts[1].ScanRoots)
	}
}

func TestGroupsSubprojectsAndMultiLocationsAPI(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "/opt/hrun/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}
	localHost, err := store.GetLocalHost()
	if err != nil {
		t.Fatal(err)
	}

	// Create SSH host
	resp := performAPI(t, app, http.MethodPost, "/api/hosts", app.Token(),
		`{"name":"Dev Server","kind":"ssh","destination":"dev@build-box","scanRoots":["/srv/codes"]}`)
	if resp.Code != http.StatusCreated {
		t.Fatalf("创建 SSH 端失败：%d %s", resp.Code, resp.Body.String())
	}
	var hostResp struct{ Host Host }
	_ = json.Unmarshal(resp.Body.Bytes(), &hostResp)

	// Create Group
	resp = performAPI(t, app, http.MethodPost, "/api/groups", app.Token(), `{"name":"核心产品"}`)
	if resp.Code != http.StatusCreated {
		t.Fatalf("创建分组失败：%d %s", resp.Code, resp.Body.String())
	}
	var groupResp struct{ Group ProjectGroup }
	_ = json.Unmarshal(resp.Body.Bytes(), &groupResp)

	// Create parent project with TWO endpoints (Local + SSH)
	body := fmt.Sprintf(`{
		"name":"Acme",
		"slug":"acme",
		"groupId":%d,
		"gitUrl":"",
		"defaultHarness":"agy",
		"defaultHostId":%d,
		"locations":[
			{"hostId":%d,"path":"/Users/dev/Codes/Acme"},
			{"hostId":%d,"path":"/srv/codes/Acme"}
		]
	}`, groupResp.Group.ID, localHost.ID, localHost.ID, hostResp.Host.ID)
	resp = performAPI(t, app, http.MethodPost, "/api/projects", app.Token(), body)
	if resp.Code != http.StatusCreated {
		t.Fatalf("创建父项目失败：%d %s", resp.Code, resp.Body.String())
	}
	var parentResp struct{ Project Project }
	_ = json.Unmarshal(resp.Body.Bytes(), &parentResp)
	if len(parentResp.Project.Locations) != 2 {
		t.Fatalf("父项目应有 2 个端位置，得到 %+v", parentResp.Project.Locations)
	}

	// Create child subproject under parent
	childBody := fmt.Sprintf(`{
		"name":"acme_client",
		"slug":"acme/acme_client",
		"parentId":%d,
		"gitUrl":"git@git.example.com:acme/acme_client.git",
		"defaultHarness":"claude",
		"locations":[
			{"hostId":%d,"path":"/Users/dev/Codes/Acme/acme_client"}
		]
	}`, parentResp.Project.ID, localHost.ID)
	resp = performAPI(t, app, http.MethodPost, "/api/projects", app.Token(), childBody)
	if resp.Code != http.StatusCreated {
		t.Fatalf("创建子项目失败：%d %s", resp.Code, resp.Body.String())
	}
	var childResp struct{ Project Project }
	_ = json.Unmarshal(resp.Body.Bytes(), &childResp)
	if childResp.Project.GroupID == nil || *childResp.Project.GroupID != groupResp.Group.ID {
		t.Fatalf("子项目应继承父项目分组，得到 %+v", childResp.Project.GroupID)
	}
	if childResp.Project.GitKey != "git.example.com/acme/acme_client" {
		t.Fatalf("GitKey 未规范化：%q", childResp.Project.GitKey)
	}

	// Deleting local host must fail
	resp = performAPI(t, app, http.MethodDelete, fmt.Sprintf("/api/hosts/%d", localHost.ID), app.Token(), "")
	if resp.Code != http.StatusConflict {
		t.Fatalf("删除本机端应被拒绝，得到 %d", resp.Code)
	}
}

func TestScanPlanMergesCrossMachineGitReposAndSubprojects(t *testing.T) {
	store := newTestStore(t, "acme|dev@build-box|/srv/codes/Acme|agy\n")
	snap, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	localHost := snap.Hosts[0]
	remoteHost := snap.Hosts[1]

	discovered := []DiscoveredDir{
		// Local Acme workspace + 2 sub-repos (note folder name 'acme' vs remote 'acme_api')
		{HostID: localHost.ID, HostName: localHost.Name, Path: "/Users/dev/Codes/Acme", Name: "Acme"},
		{HostID: localHost.ID, HostName: localHost.Name, Path: "/Users/dev/Codes/Acme/acme", Name: "acme", ParentPath: "/Users/dev/Codes/Acme", ParentName: "Acme", IsGit: true, GitURL: "git@git.example.com:acme/acme_api.git", GitKey: "git.example.com/acme/acme_api"},
		{HostID: localHost.ID, HostName: localHost.Name, Path: "/Users/dev/Codes/Acme/acme_client", Name: "acme_client", ParentPath: "/Users/dev/Codes/Acme", ParentName: "Acme", IsGit: true, GitURL: "git@git.example.com:acme/acme_client.git", GitKey: "git.example.com/acme/acme_client"},
		// Remote Acme workspace + 2 sub-repos
		{HostID: remoteHost.ID, HostName: remoteHost.Name, Path: "/srv/codes/Acme", Name: "Acme"},
		{HostID: remoteHost.ID, HostName: remoteHost.Name, Path: "/srv/codes/Acme/acme_api", Name: "acme_api", ParentPath: "/srv/codes/Acme", ParentName: "Acme", IsGit: true, GitURL: "git@git.example.com:acme/acme_api.git", GitKey: "git.example.com/acme/acme_api"},
		{HostID: remoteHost.ID, HostName: remoteHost.Name, Path: "/srv/codes/Acme/acme_client", Name: "acme_client", ParentPath: "/srv/codes/Acme", ParentName: "Acme", IsGit: true, GitURL: "git@git.example.com:acme/acme_client.git", GitKey: "git.example.com/acme/acme_client"},
	}

	items := BuildScanPlan(snap.Projects, discovered)
	if len(items) != 3 {
		t.Fatalf("应归并为 1 父项目 + 2 子项目（共 3 项），实际得到 %d: %+v", len(items), items)
	}
	if items[0].Action != "merge" || len(items[0].Locations) != 2 {
		t.Fatalf("父项目 Acme 应识别为 merge 且含 2 个端，得到 %+v", items[0])
	}
	// Verify acme_api merged across local 'acme' and remote 'acme_api'
	var ioItem *ScanItem
	for i := range items {
		if items[i].GitKey == "git.example.com/acme/acme_api" {
			ioItem = &items[i]
		}
	}
	if ioItem == nil || len(ioItem.Locations) != 2 || ioItem.ParentKey == "" {
		t.Fatalf("acme_api 应按 GitKey 跨机归并为同一子项目（2 端），得到 %+v", ioItem)
	}

	summary, err := ApplyScanImport(store, ImportRequest{Items: items})
	if err != nil {
		t.Fatal(err)
	}
	if summary.MergedProjects != 1 || summary.CreatedProjects != 2 {
		t.Fatalf("导入统计不符：%+v", summary)
	}

	after, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Projects) != 3 {
		t.Fatalf("导入后应有 3 个项目，得到 %d", len(after.Projects))
	}
	for _, p := range after.Projects {
		if len(p.Locations) != 2 {
			t.Fatalf("项目 %s 应同时关联本机与远端 2 个端，得到 %+v", p.Slug, p.Locations)
		}
	}
}

func TestLaunchInGhosttyLocalAndRemote(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "/opt/hrun/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}
	localHost, _ := store.GetLocalHost()
	sshHost, err := store.CreateHost(Host{Name: "Dev Server", Kind: HostKindSSH, Destination: "dev@build-box"})
	if err != nil {
		t.Fatal(err)
	}
	proj, err := store.CreateProject(Project{
		Name:           "HRun",
		Slug:           "hrun",
		DefaultHarness: "agy",
		DefaultHostID:  &localHost.ID,
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: "/Users/test/Codes/HRun"},
			{HostID: sshHost.ID, Path: "/srv/HRun"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	tmpDir := t.TempDir()
	captureDir := filepath.Join(tmpDir, "cap")
	_ = os.Mkdir(captureDir, 0o755)
	fakeOSA := filepath.Join(tmpDir, "osascript")
	_ = os.WriteFile(fakeOSA, []byte("#!/bin/bash\nprintf '%s\\n' \"$@\" > \"$CAPTURE_DIR/args\"\ncat > \"$CAPTURE_DIR/stdin\"\n"), 0o755)
	t.Setenv("PATH", tmpDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CAPTURE_DIR", captureDir)
	t.Setenv("HOME", "/Users/test")

	// Explicitly pin Ghostty so CI runners without Ghostty.app installed still test Ghostty's AppleScript path.
	if err := store.SetDefaultTerminal(TerminalGhostty); err != nil {
		t.Fatal(err)
	}
	// 1. Local launch: should delegate via clean hrun CLI command + Ghostty surface command (no giant inline echo)
	resp := performAPI(t, app, http.MethodPost, "/api/launch", app.Token(),
		fmt.Sprintf(`{"projectId":%d,"hostId":%d}`, proj.ID, localHost.ID))
	if resp.Code != http.StatusOK {
		t.Fatalf("本机启动失败：%d %s", resp.Code, resp.Body.String())
	}
	argsBytes, _ := os.ReadFile(filepath.Join(captureDir, "args"))
	argsStr := string(argsBytes)
	stdinBytes, _ := os.ReadFile(filepath.Join(captureDir, "stdin"))
	stdinStr := string(stdinBytes)
	if !strings.Contains(argsStr, "HRUN_NO_LOG=1") || !strings.Contains(argsStr, "/opt/hrun/bin/hrun") || !strings.Contains(argsStr, "/Users/test/Codes/HRun") {
		t.Fatalf("本机启动参数不符合预期：%q", argsStr)
	}
	if !strings.Contains(stdinStr, "set command of cfg") || strings.Contains(stdinStr, "input text") {
		t.Fatalf("Ghostty 应使用 surface configuration command 而非 input text 回显：%s", stdinStr)
	}

	// 2. Remote launch with claude override
	resp = performAPI(t, app, http.MethodPost, "/api/launch", app.Token(),
		fmt.Sprintf(`{"projectId":%d,"hostId":%d,"harness":"claude"}`, proj.ID, sshHost.ID))
	if resp.Code != http.StatusOK {
		t.Fatalf("远端启动失败：%d %s", resp.Code, resp.Body.String())
	}
	argsBytes, _ = os.ReadFile(filepath.Join(captureDir, "args"))
	argsStr = string(argsBytes)
	if !strings.Contains(argsStr, "/opt/hrun/bin/hrun") || !strings.Contains(argsStr, "dev@build-box") || !strings.Contains(argsStr, "claude") || !strings.Contains(argsStr, "/srv/HRun") {
		t.Fatalf("远端启动参数不符：%q", argsStr)
	}
}

func TestProxyProfilesAutoDetectAndRemoteCommand(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "/opt/hrun/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}

	profiles, err := store.ListProxyProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(profiles) != 2 || profiles[0].Name != "Clash" || profiles[1].Name != "V2Ray" {
		t.Fatalf("默认应预置 Clash 与 V2Ray 两个代理方案，得到 %+v", profiles)
	}

	// Create custom profile via API
	resp := performAPI(t, app, http.MethodPost, "/api/proxies", app.Token(),
		`{"name":"Surge","httpProxy":"http://127.0.0.1:6152","httpsProxy":"http://127.0.0.1:6152","allProxy":"socks5://127.0.0.1:6153","sortOrder":30}`)
	if resp.Code != http.StatusCreated {
		t.Fatalf("创建代理方案失败：%d %s", resp.Code, resp.Body.String())
	}
	var created struct {
		ProxyProfile ProxyProfile `json:"proxyProfile"`
	}
	_ = json.Unmarshal(resp.Body.Bytes(), &created)

	// Bind local host to Surge and verify deletion is rejected with 409
	localHost, _ := store.GetLocalHost()
	bindBody := fmt.Sprintf(`{"name":"本机 Mac","kind":"local","destination":"local","proxyMode":"profile","proxyProfileId":%d}`, created.ProxyProfile.ID)
	resp = performAPI(t, app, http.MethodPut, fmt.Sprintf("/api/hosts/%d", localHost.ID), app.Token(), bindBody)
	if resp.Code != http.StatusOK {
		t.Fatalf("绑定端代理失败：%d %s", resp.Code, resp.Body.String())
	}
	resp = performAPI(t, app, http.MethodDelete, fmt.Sprintf("/api/proxies/%d", created.ProxyProfile.ID), app.Token(), "")
	if resp.Code != http.StatusConflict {
		t.Fatalf("删除已被绑定的代理方案应返回 409，得到 %d", resp.Code)
	}

	// Verify BuildRemoteCommand for auto / profile / none
	remoteTarget := LaunchTarget{
		ProjectSlug:       "demo",
		Host:              Host{Kind: HostKindSSH, Destination: "user@remote", ProxyMode: ProxyModeAuto},
		Path:              "/srv/demo",
		Harness:           "agy",
		ProxyMode:         ProxyModeAuto,
		AutoProxyProfiles: profiles,
	}
	cmdAuto, err := BuildRemoteCommand(remoteTarget)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmdAuto, "nc -z -w 1") || !strings.Contains(cmdAuto, "7890") || !strings.Contains(cmdAuto, "10809") {
		t.Fatalf("远端 auto 探测命令不符合预期：%s", cmdAuto)
	}

	remoteTarget.ProxyMode = ProxyModeProfile
	remoteTarget.ProxyProfile = &profiles[1] // V2Ray
	cmdFixed, err := BuildRemoteCommand(remoteTarget)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmdFixed, "10809") || strings.Contains(cmdFixed, "nc -z") ||
		!strings.Contains(cmdFixed, "HTTPS_PROXY=") || !strings.Contains(cmdFixed, "HTTP_PROXY=") ||
		!strings.Contains(cmdFixed, "NO_PROXY=") {
		t.Fatalf("远端固定代理命令缺少大小写/NO_PROXY 导出：%s", cmdFixed)
	}

	// Local terminal launch spec with hrunBin delegates cleanly to the hrun CLI (no giant inline command).
	localTarget := LaunchTarget{
		Host:         Host{Kind: HostKindLocal, Name: "本机 Mac"},
		ProjectSlug:  "demo",
		Path:         "/tmp/demo",
		Harness:      "agy",
		LocalMux:     "tmux",
		ProxyMode:    ProxyModeProfile,
		ProxyProfile: &profiles[1],
	}
	_, _, localViaCLI, _, _, err := buildTerminalLaunchSpec("hrun", localTarget)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(localViaCLI, "HRUN_NO_LOG=1 ") || !strings.Contains(localViaCLI, "'-H' 'local'") || strings.Contains(localViaCLI, "https_proxy=") {
		t.Fatalf("有 hrunBin 时本机启动应走简洁 CLI 命令：%s", localViaCLI)
	}
	if gc := ghosttyCommandArg(localViaCLI); !strings.Contains(gc, "-lic") || !strings.Contains(gc, "HRUN_NO_LOG=1") {
		t.Fatalf("ghosttyCommandArg 输出不符合预期：%s", gc)
	}

	// Fallback inline local launch spec (hrunBin == "") must export uppercase + lowercase proxy vars + NO_PROXY,
	// and inject them into tmux pane command so an existing tmux server cannot mask proxy env.
	_, _, localCmd, _, _, err := buildTerminalLaunchSpec("", localTarget)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"https_proxy=", "HTTPS_PROXY=", "http_proxy=", "HTTP_PROXY=", "NO_PROXY=", "no_proxy="} {
		if !strings.Contains(localCmd, want) {
			t.Fatalf("本机兜底启动命令缺少 %s：%s", want, localCmd)
		}
	}
	if resolveLocalTmuxBin() != "" && !strings.Contains(localCmd, "new-session") {
		t.Fatalf("本机 tmux 模式应使用 new-session：%s", localCmd)
	}
	if resolveLocalTmuxBin() != "" && !strings.Contains(localCmd, "'env' 'https_proxy=") {
		t.Fatalf("本机 tmux 模式应通过 env 将代理直接注入 pane 进程：%s", localCmd)
	}

	remoteTarget.ProxyMode = ProxyModeNone
	cmdNone, err := BuildRemoteCommand(remoteTarget)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cmdNone, "http_proxy=") {
		t.Fatalf("直连模式不应导出代理：%s", cmdNone)
	}
	if !strings.Contains(cmdNone, "xterm-256color") ||
		!strings.Contains(cmdNone, "mouse off") ||
		!strings.Contains(cmdNone, "smcup@:rmcup@") ||
		!strings.Contains(cmdNone, "wezterm*:Tc") ||
		!strings.Contains(cmdNone, "alacritty*:Tc") ||
		!strings.Contains(cmdNone, "clipboard") ||
		!strings.Contains(cmdNone, "hyperlinks") ||
		!strings.Contains(cmdNone, ":sync:") ||
		!strings.Contains(cmdNone, "allow-passthrough on") ||
		!strings.Contains(cmdNone, "source-file") ||
		!strings.Contains(cmdNone, "ti@:te@") {
		t.Fatalf("远端命令默认应启用原生拖选/Cmd+Click模式（mouse off + smcup@:rmcup@）：%s", cmdNone)
	}
	if args := shellLoginExecArgs("/bin/zsh", ""); len(args) != 2 || args[0] != "/bin/zsh" || args[1] != "-l" {
		t.Fatalf("空 shellCmd 不应拼接分号语法：%v", args)
	}
	if args := shellLoginExecArgs("/bin/zsh", "ssh box"); len(args) != 3 || !strings.HasPrefix(args[2], "ssh box; exec ") {
		t.Fatalf("非空 shellCmd 启动参数不符：%v", args)
	}
	remoteTarget.TmuxMouse = "on"
	cmdMouseOnPref, err := BuildRemoteCommand(remoteTarget)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmdMouseOnPref, "mouse on") || !strings.Contains(cmdMouseOnPref, "WheelUpPane") || strings.Contains(cmdMouseOnPref, "smcup@:rmcup@") {
		t.Fatalf("TmuxMouse=on 未切换到 tmux 鼠标滚屏模式：%s", cmdMouseOnPref)
	}
	remoteTarget.TmuxMouse = ""
	t.Setenv("HRUN_TMUX_MOUSE", "1")
	cmdMouseOnEnv, err := BuildRemoteCommand(remoteTarget)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmdMouseOnEnv, "mouse on") || !strings.Contains(cmdMouseOnEnv, "WheelUpPane") {
		t.Fatalf("HRUN_TMUX_MOUSE=1 未切换到 tmux 鼠标滚屏模式：%s", cmdMouseOnEnv)
	}
	t.Setenv("HRUN_TMUX_MOUSE", "")
	remoteTarget.ProxyMode = ProxyModeAuto
	innerAuto, err := buildRemoteInnerCommand(remoteTarget)
	if err != nil {
		t.Fatal(err)
	}
	// Verify both outer and inner generated remote shell commands parse cleanly in sh, zsh, and bash
	for _, shBin := range []string{"/bin/sh", "/bin/zsh", "/bin/bash"} {
		if _, err := os.Stat(shBin); err != nil {
			continue
		}
		for label, script := range map[string]string{"outer": cmdAuto, "inner": innerAuto} {
			chk := exec.Command(shBin, "-n", "-c", script)
			if out, err := chk.CombinedOutput(); err != nil {
				t.Fatalf("%s (%s) 语法校验失败: %v\n%s", shBin, label, err, string(out))
			}
		}
	}

	t.Setenv("HRUN_REMOTE_MUX", "direct")
	innerDirect, err := buildRemoteInnerCommand(remoteTarget)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(innerDirect, "MUX='direct'") {
		t.Fatalf("HRUN_REMOTE_MUX=direct 未注入远端命令：%s", innerDirect)
	}

	// Verify DetectLocalProxy picks an active listening TCP port
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err == nil {
		defer ln.Close()
		addr := ln.Addr().String()
		detected := DetectLocalProxy([]ProxyProfile{
			{ID: 101, Name: "Dead", HTTPSProxy: "http://127.0.0.1:1"},
			{ID: 102, Name: "Live", HTTPSProxy: "http://" + addr},
		})
		if detected == nil || detected.ID != 102 {
			t.Fatalf("应探测到活跃代理 102，实际得到 %+v", detected)
		}
	}
}

func TestStructuredSSHFieldsKeysAndAnalytics(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	store := newTestStore(t, "")
	app, err := NewWebApp(store, "/opt/hrun/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}

	// Generate SSH Key via API into temp HOME/.ssh
	resp := performAPI(t, app, http.MethodPost, "/api/ssh-keys", app.Token(), `{"name":"id_ed25519_test","comment":"test@hrun"}`)
	if resp.Code != http.StatusCreated {
		t.Fatalf("生成 SSH Key 失败：%d %s", resp.Code, resp.Body.String())
	}
	keys, err := ListLocalSSHKeys()
	if err != nil || len(keys) != 1 || keys[0].Name != "id_ed25519_test" {
		t.Fatalf("读取 SSH Key 失败：%v %+v", err, keys)
	}

	// Create SSH host with IP, non-22 port, user, and identityFile
	resp = performAPI(t, app, http.MethodPost, "/api/hosts", app.Token(),
		`{"name":"GPU Box","kind":"ssh","sshUser":"ubuntu","sshHost":"192.0.2.50","sshPort":2222,"identityFile":"~/.ssh/id_ed25519_test"}`)
	if resp.Code != http.StatusCreated {
		t.Fatalf("创建结构化 SSH 端失败：%d %s", resp.Code, resp.Body.String())
	}
	var hostResp struct{ Host Host }
	_ = json.Unmarshal(resp.Body.Bytes(), &hostResp)
	if hostResp.Host.SSHTarget() != "ubuntu@192.0.2.50" {
		t.Fatalf("SSHTarget 不符：%q", hostResp.Host.SSHTarget())
	}
	args := strings.Join(hostResp.Host.SSHCommonArgs(), " ")
	if !strings.Contains(args, "-p 2222") || !strings.Contains(args, "id_ed25519_test") {
		t.Fatalf("SSHCommonArgs 不符：%q", args)
	}

	// Create project + record launches + verify analytics API
	localHost, _ := store.GetLocalHost()
	p, err := store.CreateProject(Project{
		Name:           "Alpha",
		Slug:           "alpha",
		GitURL:         "git@github.com:org/alpha.git",
		DefaultHarness: "claude",
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: "/tmp/alpha"},
			{HostID: hostResp.Host.ID, Path: "/srv/alpha"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	store.RecordLaunch(p.ID, localHost.ID, "claude", "web")
	store.RecordLaunch(p.ID, hostResp.Host.ID, "agy", "cli")

	resp = performAPI(t, app, http.MethodGet, "/api/analytics", app.Token(), "")
	if resp.Code != http.StatusOK {
		t.Fatalf("获取数据分析失败：%d %s", resp.Code, resp.Body.String())
	}
	var report AnalyticsReport
	if err := json.Unmarshal(resp.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Overview.TotalProjects != 1 || report.Overview.MultiHostProjects != 1 || report.Overview.WithGitCount != 1 || report.Overview.TotalLaunches != 2 {
		t.Fatalf("数据分析指标不符：%+v", report.Overview)
	}
	if len(report.DailyTrend) != 14 || len(report.TopLaunched) != 1 || report.TopLaunched[0].LaunchCnt != 2 {
		t.Fatalf("启动趋势或排行不符：trend=%d top=%+v", len(report.DailyTrend), report.TopLaunched)
	}
}

func TestSmartGroupingSuggestAndApply(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "/opt/hrun/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}
	localHost, _ := store.GetLocalHost()

	p1, err := store.CreateProject(Project{
		Name: "AgentHub", Slug: "agenthub", DefaultHarness: "agy",
		Locations: []ProjectLocation{{HostID: localHost.ID, Path: "/Users/dev/Codes/AgentHub"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateProject(Project{
		Name: "agenthub_client", Slug: "agenthub/client", ParentID: &p1.ID, DefaultHarness: "agy",
		Locations: []ProjectLocation{{HostID: localHost.ID, Path: "/Users/dev/Codes/AgentHub/client"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := store.CreateProject(Project{
		Name: "SideTool", Slug: "sidetool", DefaultHarness: "agy",
		Locations: []ProjectLocation{{HostID: localHost.ID, Path: "/Users/dev/Codes/personal/SideTool"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	resp := performAPI(t, app, http.MethodPost, "/api/groups/suggest", app.Token(), `{"strategy":"smart","onlyUngrouped":true}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("智能分组建议失败：%d %s", resp.Code, resp.Body.String())
	}
	var suggested GroupSuggestResult
	_ = json.Unmarshal(resp.Body.Bytes(), &suggested)
	if len(suggested.Suggestions) != 2 {
		t.Fatalf("应返回 2 个顶层项目建议，得到 %+v", suggested.Suggestions)
	}

	// Apply suggestions via API
	assignments := make([]GroupAssignment, 0, len(suggested.Suggestions))
	for _, s := range suggested.Suggestions {
		assignments = append(assignments, GroupAssignment{ProjectID: s.ProjectID, GroupName: s.SuggestedGroup})
	}
	payloadBytes, _ := json.Marshal(map[string]any{"assignments": assignments})
	resp = performAPI(t, app, http.MethodPost, "/api/groups/apply", app.Token(), string(payloadBytes))
	if resp.Code != http.StatusOK {
		t.Fatalf("应用智能分组失败：%d %s", resp.Code, resp.Body.String())
	}

	// Verify both parent & child inherited the group
	afterParent, _ := store.GetProject(p1.ID)
	afterChild, _ := store.FindProjectBySlug("agenthub/client")
	afterSide, _ := store.GetProject(p2.ID)
	if afterParent.GroupID == nil || afterChild.GroupID == nil || *afterParent.GroupID != *afterChild.GroupID {
		t.Fatalf("子项目未继承父项目智能分组：parent=%v child=%v", afterParent.GroupID, afterChild.GroupID)
	}
	if afterSide.GroupID == nil {
		t.Fatalf("个人项目未写入分组")
	}
}

func TestSPARoutesReturnIndexWithAuth(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "/opt/hrun/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}
	// First authenticate via query token to obtain cookie
	initResp := performAPI(t, app, http.MethodGet, "/?token="+app.Token(), "", "")
	if initResp.Code != http.StatusOK {
		t.Fatalf("首页鉴权失败：%d", initResp.Code)
	}
	cookies := initResp.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("未设置 hrun_token Cookie")
	}

	for _, path := range []string{"/projects", "/projects/1", "/groups", "/groups/2", "/groups/ungrouped", "/tags", "/hosts", "/hosts/1", "/harnesses", "/scan", "/analytics", "/settings", "/guide", "/changelog", "/about"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookies[0])
		rec := httptest.NewRecorder()
		app.Routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "HRun · 项目管理") {
			t.Fatalf("SPA 路由 %s 应返回管理页面，得到 %d", path, rec.Code)
		}
	}

	// Unknown route should still 404
	req := httptest.NewRequest(http.MethodGet, "/unknown/deep/path", nil)
	req.AddCookie(cookies[0])
	rec := httptest.NewRecorder()
	app.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未知路径应返回 404，得到 %d", rec.Code)
	}
}

func TestDefaultConfigDirUsesDotHrun(t *testing.T) {
	t.Setenv("HRUN_HOME", "")
	t.Setenv("HRUN_DB_FILE", "")
	t.Setenv("HRUN_PROJECTS_FILE", "")
	t.Setenv("HOME", "/tmp/fakehome")

	dir := DefaultConfigDir()
	if dir != "/tmp/fakehome/.hrun" {
		t.Fatalf("DefaultConfigDir 应为 /tmp/fakehome/.hrun，实际得到 %s", dir)
	}
	if db := ResolveDBFile(dir); db != "/tmp/fakehome/.hrun/hrun.db" {
		t.Fatalf("ResolveDBFile 应为 /tmp/fakehome/.hrun/hrun.db，实际得到 %s", db)
	}

	t.Setenv("HRUN_HOME", "/tmp/custom-hrun")
	if got := DefaultConfigDir(); got != "/tmp/custom-hrun" {
		t.Fatalf("HRUN_HOME 应生效，实际得到 %s", got)
	}
}

func TestManyToManyTagsCRUDAndAutoTag(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "/opt/hrun/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}
	hosts, _ := store.ListHosts()
	localID := hosts[0].ID

	// Create temp local dirs with go.mod + Dockerfile and pyproject.toml
	goDir := filepath.Join(t.TempDir(), "svc-go")
	pyDir := filepath.Join(t.TempDir(), "svc-py")
	if err := os.MkdirAll(goDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(goDir, "go.mod"), []byte("module test\n"), 0o644)
	_ = os.WriteFile(filepath.Join(goDir, "Dockerfile"), []byte("FROM scratch\n"), 0o644)
	_ = os.WriteFile(filepath.Join(pyDir, "pyproject.toml"), []byte("[project]\nname='x'\n"), 0o644)

	// Create 2 projects with overlapping M:N tags
	resp := performAPI(t, app, http.MethodPost, "/api/projects", app.Token(), fmt.Sprintf(
		`{"name":"GoSvc","slug":"gosvc","locations":[{"hostId":%d,"path":%q}],"tags":["active","backend"]}`, localID, goDir))
	if resp.Code != http.StatusCreated {
		t.Fatalf("创建带标签项目失败：%d %s", resp.Code, resp.Body.String())
	}
	resp = performAPI(t, app, http.MethodPost, "/api/projects", app.Token(), fmt.Sprintf(
		`{"name":"PySvc","slug":"pysvc","locations":[{"hostId":%d,"path":%q}],"tags":["active","ai"]}`, localID, pyDir))
	if resp.Code != http.StatusCreated {
		t.Fatalf("创建第二个带标签项目失败：%d %s", resp.Code, resp.Body.String())
	}

	// Run auto-tag
	autoResp := performAPI(t, app, http.MethodPost, "/api/tags/auto", app.Token(), `{"apply":true}`)
	if autoResp.Code != http.StatusOK {
		t.Fatalf("自动打标失败：%d %s", autoResp.Code, autoResp.Body.String())
	}
	var report AutoTagReport
	if err := json.Unmarshal(autoResp.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.UpdatedProjects != 2 || report.AddedLinks < 3 {
		t.Fatalf("自动打标结果不符预期：%+v", report)
	}

	// Verify analytics includes tag counts
	an, err := store.ComputeAnalytics()
	if err != nil {
		t.Fatal(err)
	}
	tagMap := map[string]int{}
	for _, ts := range an.ByTag {
		tagMap[ts.TagName] = ts.ProjectCount
	}
	if tagMap["active"] != 2 || tagMap["go"] != 1 || tagMap["docker"] != 1 || tagMap["python"] != 1 {
		t.Fatalf("标签统计异常：%+v", tagMap)
	}

	// Rename & delete tag via API (projects remain untouched)
	tags, _ := store.ListTags()
	var activeTag Tag
	for _, tg := range tags {
		if tg.Name == "active" {
			activeTag = tg
			break
		}
	}
	updResp := performAPI(t, app, http.MethodPut, fmt.Sprintf("/api/tags/%d", activeTag.ID), app.Token(), `{"name":"core-active","color":"#10b981"}`)
	if updResp.Code != http.StatusOK {
		t.Fatalf("更新标签失败：%d %s", updResp.Code, updResp.Body.String())
	}
	delResp := performAPI(t, app, http.MethodDelete, fmt.Sprintf("/api/tags/%d", activeTag.ID), app.Token(), "")
	if delResp.Code != http.StatusOK {
		t.Fatalf("删除标签失败：%d %s", delResp.Code, delResp.Body.String())
	}
	projs, _ := store.ListProjects()
	if len(projs) != 2 {
		t.Fatalf("删除标签不应删除项目，当前项目数=%d", len(projs))
	}
}

func TestDescriptionExtractionAndEnrich(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "/opt/hrun/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}
	hosts, _ := store.ListHosts()
	localID := hosts[0].ID

	readmeDir := filepath.Join(t.TempDir(), "notify")
	pkgDir := filepath.Join(t.TempDir(), "webtool")
	_ = os.MkdirAll(readmeDir, 0o755)
	_ = os.MkdirAll(pkgDir, 0o755)
	_ = os.WriteFile(filepath.Join(readmeDir, "README.md"), []byte("---\ntitle: Notify\n---\n# Notify\n\n[![CI](https://example.com/ci.svg)](https://example.com)\n\n> 多渠道消息聚合与通知网关服务，支持 Webhook 与邮件推送。\n"), 0o644)
	_ = os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"name":"webtool","description":"Lightweight CLI dashboard for managing workspaces"}`), 0o644)

	if got := ExtractLocalDescription(readmeDir, "notify"); !strings.Contains(got, "多渠道消息聚合") {
		t.Fatalf("README 简介提取异常：%q", got)
	}
	if got := ExtractLocalDescription(pkgDir, "webtool"); !strings.Contains(got, "Lightweight CLI dashboard") {
		t.Fatalf("package.json 简介提取异常：%q", got)
	}

	p1, err := store.CreateProject(Project{
		Slug: "notify", Name: "Notify",
		Locations: []ProjectLocation{{HostID: localID, Path: readmeDir}},
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := store.CreateProject(Project{
		Slug: "webtool", Name: "WebTool", Description: "Manual custom summary",
		Locations: []ProjectLocation{{HostID: localID, Path: pkgDir}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Enrich missing descriptions only (should update p1, keep p2 manual description)
	resp := performAPI(t, app, http.MethodPost, "/api/projects/enrich", app.Token(), `{"overwrite":false}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("enrich API 失败：%d %s", resp.Code, resp.Body.String())
	}
	after1, _ := store.GetProject(p1.ID)
	after2, _ := store.GetProject(p2.ID)
	if !strings.Contains(after1.Description, "多渠道消息聚合") {
		t.Fatalf("p1 简介未自动回填：%q", after1.Description)
	}
	if after2.Description != "Manual custom summary" {
		t.Fatalf("p2 手动简介不应被覆盖：%q", after2.Description)
	}
}

func TestHarnessesAPIAndSSHBootstrapHelpers(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "/opt/hrun/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}

	resp := performAPI(t, app, http.MethodGet, "/api/harnesses", app.Token(), "")
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /api/harnesses 失败：%d %s", resp.Code, resp.Body.String())
	}
	var payload struct {
		Harnesses      []HarnessInfo `json:"harnesses"`
		DefaultHarness string        `json:"defaultHarness"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Harnesses) != len(BuiltinHarnessPresets()) {
		t.Fatalf("应返回 %d 个内置 Harness，得到 %d", len(BuiltinHarnessPresets()), len(payload.Harnesses))
	}

	upd := performAPI(t, app, http.MethodPut, "/api/harnesses/default", app.Token(), `{"harness":"claude"}`)
	if upd.Code != http.StatusOK {
		t.Fatalf("设置默认 Harness 失败：%d %s", upd.Code, upd.Body.String())
	}
	if store.DefaultHarness() != "claude" {
		t.Fatalf("默认 Harness 应更新为 claude，得到 %q", store.DefaultHarness())
	}

	// Verify SSH remote key install command is idempotent and cross-platform (GNU/BSD base64)
	cmd := buildRemoteInstallKeyCommand("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@hrun")
	if !strings.Contains(cmd, "authorized_keys") || !strings.Contains(cmd, "base64 -d") || !strings.Contains(cmd, "base64 -D") || !strings.Contains(cmd, "__HRUN_KEY_INSTALLED__") {
		t.Fatalf("远端写入公钥脚本异常：%s", cmd)
	}

	// Verify resolveOrCreateBootstrapKey auto-generates id_ed25519 in an empty HOME/.ssh
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	priv, pub, content, generated, err := resolveOrCreateBootstrapKey(Host{Kind: HostKindSSH}, "")
	if err != nil {
		t.Fatalf("自动生成 bootstrap SSH key 失败：%v", err)
	}
	if !generated || priv != "~/.ssh/id_ed25519" || pub != "~/.ssh/id_ed25519.pub" || !strings.HasPrefix(content, "ssh-ed25519 ") {
		t.Fatalf("自动生成的 Key 信息异常：priv=%q pub=%q generated=%v", priv, pub, generated)
	}
}

func TestProjectPrioritySortingAndStatusPatch(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "/opt/hrun/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}
	hosts, _ := store.ListHosts()
	localID := hosts[0].ID

	// Create 3 projects: 0-star active ("alpha"), 5-star deprecated ("beta"), 5-star active ("gamma")
	pAlpha, err := store.CreateProject(Project{
		Slug: "alpha", Name: "Alpha", Priority: 0, Status: ProjectStatusActive,
		Locations: []ProjectLocation{{HostID: localID, Path: "/tmp/alpha"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pBeta, err := store.CreateProject(Project{
		Slug: "beta", Name: "Beta", Priority: 5, Status: ProjectStatusDeprecated,
		Locations: []ProjectLocation{{HostID: localID, Path: "/tmp/beta"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pGamma, err := store.CreateProject(Project{
		Slug: "gamma", Name: "Gamma", Priority: 5, Status: ProjectStatusActive,
		Locations: []ProjectLocation{{HostID: localID, Path: "/tmp/gamma"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify ordering: active 5-star ("gamma") -> active 0-star ("alpha") -> deprecated 5-star ("beta")
	list, err := store.ListProjects()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 || list[0].ID != pGamma.ID || list[1].ID != pAlpha.ID || list[2].ID != pBeta.ID {
		t.Fatalf("项目按状态与星级排序不符预期：got [%s(%d,%s), %s(%d,%s), %s(%d,%s)]",
			list[0].Slug, list[0].Priority, list[0].Status,
			list[1].Slug, list[1].Priority, list[1].Status,
			list[2].Slug, list[2].Priority, list[2].Status)
	}

	// PATCH /api/projects/:id to set Alpha to 4 stars and archived
	resp := performAPI(t, app, http.MethodPatch, fmt.Sprintf("/api/projects/%d", pAlpha.ID), app.Token(), `{"priority":4,"status":"archived"}`)
	if resp.Code != http.StatusOK {
		t.Fatalf("PATCH 项目星级与状态失败：%d %s", resp.Code, resp.Body.String())
	}
	afterAlpha, err := store.GetProject(pAlpha.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterAlpha.Priority != 4 || afterAlpha.Status != ProjectStatusArchived {
		t.Fatalf("PATCH 更新后字段异常：priority=%d status=%q", afterAlpha.Priority, afterAlpha.Status)
	}

	// Verify /api/analytics reports starredCount, archivedCount, deprecatedCount, deprecatedList
	anResp := performAPI(t, app, http.MethodGet, "/api/analytics", app.Token(), "")
	if anResp.Code != http.StatusOK {
		t.Fatalf("GET /api/analytics 失败：%d %s", anResp.Code, anResp.Body.String())
	}
	var report AnalyticsReport
	if err := json.Unmarshal(anResp.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Overview.StarredCount != 3 || report.Overview.HighPriorityCount != 3 || report.Overview.ActiveCount != 1 || report.Overview.ArchivedCount != 1 || report.Overview.DeprecatedCount != 1 {
		t.Fatalf("Analytics 概览统计异常：%+v", report.Overview)
	}
	if len(report.ByPriority) != 6 || len(report.ByStatus) != 3 || len(report.StarredList) != 3 || len(report.ArchivedList) != 1 || len(report.DeprecatedList) != 1 || report.DeprecatedList[0].ID != pBeta.ID {
		t.Fatalf("Analytics 星级/状态分布异常：prio=%+v status=%+v starred=%d archived=%d deprecated=%d",
			report.ByPriority, report.ByStatus, len(report.StarredList), len(report.ArchivedList), len(report.DeprecatedList))
	}
}

func TestProjectSyncGitAndRsync(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "/opt/hrun/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}

	// Verify remote helper builders
	script := buildRemoteGitCloneScript("git@github.com:org/repo.git", "~/Codes/repo", "export https_proxy='http://127.0.0.1:7890'")
	if !strings.Contains(script, `"$HOME/"'Codes/repo'`) || !strings.Contains(script, "git clone --") || !strings.Contains(script, "__HRUN_ALREADY_GIT__") {
		t.Fatalf("远端 git clone 脚本异常：%s", script)
	}
	rsyncSSH := buildRsyncSSHCommand(Host{SSHPort: 2222, IdentityFile: "~/.ssh/id_test"})
	if !strings.Contains(rsyncSSH, "-p") || !strings.Contains(rsyncSSH, "2222") || !strings.Contains(rsyncSSH, "BatchMode=yes") {
		t.Fatalf("rsync SSH 命令异常：%s", rsyncSSH)
	}

	hosts, _ := store.ListHosts()
	localID := hosts[0].ID

	// Create a second local host (representing another endpoint) directly in DB for end-to-end local sync verification
	tmpDir := t.TempDir()
	res, err := store.db.Exec(`INSERT INTO hosts (name, kind, destination, ssh_port, scan_roots, proxy_mode) VALUES ('TargetLocal', 'local', 'local-target', 22, '[]', 'none')`)
	if err != nil {
		t.Fatal(err)
	}
	targetHostID, _ := res.LastInsertId()

	// 1. Test git clone sync from a local bare git repo + setDefault=true
	bareRepo := filepath.Join(tmpDir, "origin.git")
	workRepo := filepath.Join(tmpDir, "work")
	if out, err := exec.Command("git", "init", "--bare", bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare failed: %v %s", err, string(out))
	}
	if out, err := exec.Command("git", "clone", bareRepo, workRepo).CombinedOutput(); err != nil {
		t.Fatalf("git clone failed: %v %s", err, string(out))
	}
	_ = os.WriteFile(filepath.Join(workRepo, "README.md"), []byte("# SyncTest\n"), 0o644)
	for _, args := range [][]string{
		{"-C", workRepo, "config", "user.email", "test@example.com"},
		{"-C", workRepo, "config", "user.name", "Test"},
		{"-C", workRepo, "add", "."},
		{"-C", workRepo, "commit", "-m", "init"},
		{"-C", workRepo, "push", "origin", "HEAD"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v %s", args, err, string(out))
		}
	}

	pGit, err := store.CreateProject(Project{
		Slug: "synctest", Name: "SyncTest", GitURL: bareRepo,
		Locations: []ProjectLocation{{HostID: localID, Path: workRepo}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cloneDest := filepath.Join(tmpDir, "cloned-repo")
	syncResp := performAPI(t, app, http.MethodPost, fmt.Sprintf("/api/projects/%d/sync", pGit.ID), app.Token(), fmt.Sprintf(
		`{"targetHostId":%d,"targetPath":%q,"method":"git","setDefault":true}`, targetHostID, cloneDest))
	if syncResp.Code != http.StatusOK {
		t.Fatalf("Git 同步 API 失败：%d %s", syncResp.Code, syncResp.Body.String())
	}
	if _, err := os.Stat(filepath.Join(cloneDest, "README.md")); err != nil {
		t.Fatalf("Git 克隆后的目标文件缺失：%v", err)
	}
	afterGit, _ := store.GetProject(pGit.ID)
	if len(afterGit.Locations) != 2 || afterGit.DefaultHostID == nil || *afterGit.DefaultHostID != targetHostID {
		t.Fatalf("Git 同步后数据库位置或默认端未更新：locs=%d def=%v", len(afterGit.Locations), afterGit.DefaultHostID)
	}

	// Test PATCH defaultHostId back to localID
	patchResp := performAPI(t, app, http.MethodPatch, fmt.Sprintf("/api/projects/%d", pGit.ID), app.Token(), fmt.Sprintf(`{"defaultHostId":%d}`, localID))
	if patchResp.Code != http.StatusOK {
		t.Fatalf("PATCH defaultHostId 失败：%d %s", patchResp.Code, patchResp.Body.String())
	}
	afterPatch, _ := store.GetProject(pGit.ID)
	if afterPatch.DefaultHostID == nil || *afterPatch.DefaultHostID != localID {
		t.Fatalf("PATCH 后默认端未切回 localID：%v", afterPatch.DefaultHostID)
	}

	// 2. Test rsync sync with excludeCaches=true (copies main.go, skips node_modules)
	if _, err := exec.LookPath("rsync"); err == nil {
		srcDir := filepath.Join(tmpDir, "rsync-src")
		_ = os.MkdirAll(filepath.Join(srcDir, "node_modules", "pkg"), 0o755)
		_ = os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main\n"), 0o644)
		_ = os.WriteFile(filepath.Join(srcDir, "node_modules", "pkg", "index.js"), []byte("module.exports={}\n"), 0o644)

		pRsync, err := store.CreateProject(Project{
			Slug: "rsynctest", Name: "RsyncTest",
			Locations: []ProjectLocation{{HostID: localID, Path: srcDir}},
		})
		if err != nil {
			t.Fatal(err)
		}
		rsyncDest := filepath.Join(tmpDir, "rsync-dest")
		rResp := performAPI(t, app, http.MethodPost, fmt.Sprintf("/api/projects/%d/sync", pRsync.ID), app.Token(), fmt.Sprintf(
			`{"targetHostId":%d,"targetPath":%q,"method":"rsync","excludeCaches":true}`, targetHostID, rsyncDest))
		if rResp.Code != http.StatusOK {
			t.Fatalf("Rsync 同步 API 失败：%d %s", rResp.Code, rResp.Body.String())
		}
		if _, err := os.Stat(filepath.Join(rsyncDest, "main.go")); err != nil {
			t.Fatalf("rsync 目标缺少 main.go：%v", err)
		}
		if _, err := os.Stat(filepath.Join(rsyncDest, "node_modules")); !os.IsNotExist(err) {
			t.Fatalf("excludeCaches=true 时不应复制 node_modules")
		}
	}
}

func TestScanNestedWorkspaceRepos(t *testing.T) {
	root := t.TempDir()
	mkGit := func(rel, remote string) {
		t.Helper()
		dir := filepath.Join(root, rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "init", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v %s", dir, err, string(out))
		}
		if remote != "" {
			if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", remote).CombinedOutput(); err != nil {
				t.Fatalf("git remote add %s: %v %s", dir, err, string(out))
			}
		}
	}

	// Non-git workspace folder (Yao.energy) with depth-2, depth-3, depth-4 repos + hidden .tmp
	mkGit("Yao.energy/docs", "git@example.com:yao/docs.git")
	mkGit("Yao.energy/apps/portal", "git@example.com:yao/portal.git")
	mkGit("Yao.energy/hub/portal", "git@example.com:yao/hub-portal.git")
	mkGit("Yao.energy/pipelines/era5-pipeline", "git@example.com:yao/era5-pipeline.git")
	mkGit("Yao.energy/org/team/deep-svc", "git@example.com:yao/deep-svc.git")
	mkGit("Yao.energy/.tmp/scratch-repo", "git@example.com:yao/scratch.git")

	// Normal Git repo with a deep nested .git inside src/ — should NOT dig 3 levels deep
	mkGit("NormalApp", "git@example.com:me/normal-app.git")
	mkGit("NormalApp/src/nested/ignored-deep", "git@example.com:me/ignored-deep.git")

	host := Host{ID: 1, Name: "Local", Kind: HostKindLocal}
	found, err := scanLocalRoot(host, root)
	if err != nil {
		t.Fatal(err)
	}

	plan := BuildScanPlan(nil, found)
	slugs := map[string]ScanItem{}
	for _, it := range plan {
		slugs[it.Slug] = it
	}

	wantSlugs := []string{
		"yao.energy",
		"yao.energy/docs",
		"yao.energy/apps",
		"yao.energy/apps/portal",
		"yao.energy/hub",
		"yao.energy/hub/hub-portal",
		"yao.energy/pipelines",
		"yao.energy/pipelines/era5-pipeline",
		"yao.energy/org",
		"yao.energy/org/team",
		"yao.energy/org/team/deep-svc",
		"normalapp",
	}
	for _, want := range wantSlugs {
		if _, ok := slugs[want]; !ok {
			t.Fatalf("缺少期望扫描到的项目 %q，实际得到：%+v", want, slugs)
		}
	}
	if slugs["yao.energy/apps"].Depth != 1 || slugs["yao.energy/apps"].ParentSlug != "yao.energy" {
		t.Fatalf("期望 yao.energy/apps 为第 1 级且父级为 yao.energy，实际：%+v", slugs["yao.energy/apps"])
	}
	if slugs["yao.energy/apps/portal"].Depth != 2 || slugs["yao.energy/apps/portal"].ParentSlug != "yao.energy/apps" {
		t.Fatalf("期望 yao.energy/apps/portal 为第 2 级且父级为 yao.energy/apps，实际：%+v", slugs["yao.energy/apps/portal"])
	}
	if slugs["yao.energy/org/team/deep-svc"].Depth != 3 || slugs["yao.energy/org/team/deep-svc"].ParentSlug != "yao.energy/org/team" {
		t.Fatalf("期望 yao.energy/org/team/deep-svc 为第 3 级且父级为 yao.energy/org/team，实际：%+v", slugs["yao.energy/org/team/deep-svc"])
	}
	for _, unexpected := range []string{"yao.energy/scratch", "yao.energy/.tmp", "yao.energy/.tmp/scratch-repo", "normalapp/src", "normalapp/src/nested/ignored-deep"} {
		if _, exists := slugs[unexpected]; exists {
			t.Fatalf("不应扫描到隐藏或普通 Git 仓深层目录：%s", unexpected)
		}
	}
	if len(slugs) != len(wantSlugs) {
		var got []string
		for k := range slugs {
			got = append(got, k)
		}
		t.Fatalf("期望扫描出 %d 个项目，实际得到 %d: %v", len(wantSlugs), len(slugs), got)
	}
}

func TestMultiLevelHierarchyStoreScanUpgradeAndCycles(t *testing.T) {
	store := newTestStore(t, "")
	localHost, err := store.FindHostByQuery("local")
	if err != nil {
		t.Fatal(err)
	}
	g1, err := store.CreateGroup("AI")
	if err != nil {
		t.Fatal(err)
	}
	g2, err := store.CreateGroup("Infra")
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	mkGit := func(rel, remote string) string {
		t.Helper()
		dir := filepath.Join(root, rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "init", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v %s", dir, err, string(out))
		}
		if remote != "" {
			if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", remote).CombinedOutput(); err != nil {
				t.Fatalf("git remote add %s: %v %s", dir, err, string(out))
			}
		}
		return dir
	}

	llmDir := filepath.Join(root, "LLM")
	llmpoolDir := filepath.Join(llmDir, "LLMPool")
	clientDir := mkGit("LLM/LLMPool/llmpool_client", "git@example.com:llmpool/llmpool_client.git")
	ioDir := mkGit("LLM/LLMPool/llmpool_io", "git@example.com:llmpool/llmpool_io.git")

	// Seed a legacy 2-level DB: LLM -> llmpool_client (direct child, skipping LLMPool)
	llmProj, err := store.CreateProject(Project{
		Slug:           "llm",
		Name:           "LLM",
		GroupID:        &g1.ID,
		DefaultHarness: "agy",
		Locations:      []ProjectLocation{{HostID: localHost.ID, Path: llmDir}},
	})
	if err != nil {
		t.Fatal(err)
	}
	clientLegacy, err := store.CreateProject(Project{
		Slug:           "llmpool/llmpool_client",
		Name:           "llmpool_client",
		ParentID:       &llmProj.ID,
		GitURL:         "git@example.com:llmpool/llmpool_client.git",
		Priority:       5,
		DefaultHarness: "agy",
		Locations:      []ProjectLocation{{HostID: localHost.ID, Path: clientDir}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Update local host scan root and run full scan + import (only actionable items, matching CLI).
	localHost.ScanRoots = []string{root}
	if _, err := store.UpdateHost(localHost.ID, localHost); err != nil {
		t.Fatal(err)
	}
	scanRes, err := ScanHosts(context.Background(), store, []int64{localHost.ID})
	if err != nil {
		t.Fatal(err)
	}
	actionable := []ScanItem{}
	for _, it := range scanRes.Items {
		if it.Action != "exists" {
			actionable = append(actionable, it)
		}
	}
	if _, err := ApplyScanImport(store, ImportRequest{Items: actionable}); err != nil {
		t.Fatal(err)
	}

	// Verify intermediate LLMPool was created under LLM and inherits group g1.
	llmpoolProj, err := store.FindProjectBySlug("llm/llmpool")
	if err != nil {
		t.Fatalf("期望自动创建中间层 llm/llmpool：%v", err)
	}
	if llmpoolProj.ParentID == nil || *llmpoolProj.ParentID != llmProj.ID {
		t.Fatalf("期望 llm/llmpool 父级为 llm(%d)，实际 %v", llmProj.ID, llmpoolProj.ParentID)
	}
	if llmpoolProj.GroupID == nil || *llmpoolProj.GroupID != g1.ID {
		t.Fatalf("期望 llm/llmpool 继承分组 %d，实际 %v", g1.ID, llmpoolProj.GroupID)
	}
	if len(llmpoolProj.Locations) != 1 || llmpoolProj.Locations[0].Path != llmpoolDir {
		t.Fatalf("期望 llm/llmpool 路径为 %s，实际 %+v", llmpoolDir, llmpoolProj.Locations)
	}

	// Verify existing llmpool_client kept its ID & Priority and was reparented under llm/llmpool!
	clientAfter, err := store.GetProject(clientLegacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if clientAfter.Priority != 5 || clientAfter.ParentID == nil || *clientAfter.ParentID != llmpoolProj.ID {
		t.Fatalf("期望 llmpool_client 保留星级并挂到 llm/llmpool(%d) 下，实际 prio=%d parent=%v", llmpoolProj.ID, clientAfter.Priority, clientAfter.ParentID)
	}

	// Verify newly discovered llmpool_io is created at depth 2 under llm/llmpool.
	ioProj, err := store.FindProjectBySlug("llm/llmpool/llmpool_io")
	if err != nil {
		t.Fatalf("期望自动创建 llm/llmpool/llmpool_io：%v", err)
	}
	if ioProj.ParentID == nil || *ioProj.ParentID != llmpoolProj.ID || len(ioProj.Locations) != 1 || ioProj.Locations[0].Path != ioDir {
		t.Fatalf("llm/llmpool/llmpool_io 属性异常：%+v", ioProj)
	}

	// Second scan should be completely clean (0 actionable items).
	scanRes2, err := ScanHosts(context.Background(), store, []int64{localHost.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range scanRes2.Items {
		if it.Action != "exists" {
			t.Fatalf("第二次扫描期望全部为 exists，实际 %s action=%s relocateParent=%v", it.Slug, it.Action, it.RelocateParent)
		}
	}

	// Changing top-level LLM's group to g2 should propagate recursively to LLMPool AND grandchildren.
	llmProj.GroupID = &g2.ID
	if _, err := store.UpdateProject(llmProj.ID, llmProj); err != nil {
		t.Fatal(err)
	}
	for _, pid := range []int64{llmpoolProj.ID, clientAfter.ID, ioProj.ID} {
		p, err := store.GetProject(pid)
		if err != nil {
			t.Fatal(err)
		}
		if p.GroupID == nil || *p.GroupID != g2.ID {
			t.Fatalf("期望后代 %s 递归同步到分组 %d，实际 %v", p.Slug, g2.ID, p.GroupID)
		}
	}

	// Cycle detection: LLM cannot become a child of its grandchild llmpool_client!
	llmCycle := llmProj
	llmCycle.ParentID = &clientAfter.ID
	if _, err := store.UpdateProject(llmProj.ID, llmCycle); err == nil {
		t.Fatalf("期望拒绝循环父子关系，但更新成功了")
	}

	// Moving a subtree (LLMPool with children) to top-level and back under LLM must succeed.
	llmpoolTop := llmpoolProj
	llmpoolTop.ParentID = nil
	if _, err := store.UpdateProject(llmpoolProj.ID, llmpoolTop); err != nil {
		t.Fatalf("带子项目的节点升为顶级应成功：%v", err)
	}
	llmpoolBack := llmpoolTop
	llmpoolBack.ParentID = &llmProj.ID
	if _, err := store.UpdateProject(llmpoolProj.ID, llmpoolBack); err != nil {
		t.Fatalf("带子项目的子树挂回父项目下应成功：%v", err)
	}
}

func TestScanNonGitSubProjects(t *testing.T) {
	root := t.TempDir()
	mkFile := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Pure container folder (no .git, no project manifest at top level) containing a non-Git monorepo sub-project + plain notes dir
	mkFile("Looploop/LoopLoop.one/package.json", `{"name":"looploop"}`)
	mkFile("Looploop/LoopLoop.one/apps/web/package.json", `{"name":"web"}`)
	mkFile("Looploop/LoopLoop.one/packages/kernel/package.json", `{"name":"kernel"}`)
	mkFile("Looploop/notes/README.md", "# Notes")

	// 2. Top-level standalone non-Git project (has package.json itself) — should NOT scan internal apps/web as sub-project
	mkFile("StandaloneApp/package.json", `{"name":"standalone"}`)
	mkFile("StandaloneApp/apps/web/package.json", `{"name":"standalone-web"}`)

	// 3. Top-level Git repo with a direct non-Git child containing package.json — should NOT scan examples as sub-project
	gitDir := filepath.Join(root, "NormalGit")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", gitDir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, string(out))
	}
	mkFile("NormalGit/examples/package.json", `{"name":"examples"}`)

	host := Host{ID: 1, Name: "Local", Kind: HostKindLocal}
	found, err := scanLocalRoot(host, root)
	if err != nil {
		t.Fatal(err)
	}

	plan := BuildScanPlan(nil, found)
	slugs := map[string]ScanItem{}
	for _, it := range plan {
		slugs[it.Slug] = it
	}

	wantSlugs := []string{
		"looploop",
		"looploop/looploop.one",
		"standaloneapp",
		"normalgit",
	}
	for _, want := range wantSlugs {
		if _, ok := slugs[want]; !ok {
			t.Fatalf("缺少期望扫描到的项目 %q，实际得到：%+v", want, slugs)
		}
	}
	for _, unexpected := range []string{
		"looploop/notes",
		"looploop/looploop.one-apps-web",
		"looploop/apps-web",
		"standaloneapp/apps-web",
		"normalgit/examples",
	} {
		if _, exists := slugs[unexpected]; exists {
			t.Fatalf("不应扫描到普通目录或项目内部子包：%s", unexpected)
		}
	}
	if len(slugs) != len(wantSlugs) {
		var got []string
		for k := range slugs {
			got = append(got, k)
		}
		t.Fatalf("期望扫描出 %d 个项目，实际得到 %d: %v", len(wantSlugs), len(slugs), got)
	}
}

func TestScanPathRelocationAndStaleLocations(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "hrun")
	if err != nil {
		t.Fatal(err)
	}

	snap, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	localHost := snap.Hosts[0]

	rootA := t.TempDir()
	rootB := t.TempDir()
	if _, err := store.UpdateHost(localHost.ID, Host{
		ID: localHost.ID, Name: localHost.Name, Kind: HostKindLocal,
		ScanRoots: []string{rootA, rootB}, ProxyMode: ProxyModeNone,
	}); err != nil {
		t.Fatal(err)
	}

	mkGit := func(base, rel, remote string) string {
		t.Helper()
		dir := filepath.Join(base, rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "init", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, string(out))
		}
		if remote != "" {
			if out, err := exec.Command("git", "-C", dir, "remote", "add", "origin", remote).CombinedOutput(); err != nil {
				t.Fatalf("git remote add: %v %s", err, string(out))
			}
		}
		return dir
	}

	// 1. Initial scan & import: repo "alpha" in rootA, repo "gone" in rootA
	alphaOld := mkGit(rootA, "alpha", "git@github.com:demo/alpha.git")
	goneDir := mkGit(rootA, "gone", "git@github.com:demo/gone.git")

	res1, err := ScanHosts(context.Background(), store, []int64{localHost.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyScanImport(store, ImportRequest{Items: res1.Items}); err != nil {
		t.Fatal(err)
	}

	// Star "alpha" to verify metadata survives relocation
	snap, _ = store.Snapshot()
	var alphaID int64
	for _, p := range snap.Projects {
		if p.Slug == "alpha" {
			alphaID = p.ID
		}
	}
	if alphaID == 0 {
		t.Fatalf("未找到导入的 alpha 项目")
	}
	patchPrio := performAPI(t, app, http.MethodPatch, fmt.Sprintf("/api/projects/%d", alphaID), app.Token(), `{"priority":5}`)
	if patchPrio.Code != http.StatusOK {
		t.Fatalf("设置星级失败：%d %s", patchPrio.Code, patchPrio.Body.String())
	}

	// 2. Move "alpha" from rootA -> rootB/Workspace/alpha (cross-root + cross-hierarchy!), and delete "gone"
	alphaNew := filepath.Join(rootB, "Workspace", "alpha")
	if err := os.MkdirAll(filepath.Dir(alphaNew), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(alphaOld, alphaNew); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(goneDir); err != nil {
		t.Fatal(err)
	}

	// 3. Rescan: expect "alpha" as Action="relocate" with RelocateFrom=alphaOld & RelocateParent=true, and "gone" in StaleLocations!
	res2, err := ScanHosts(context.Background(), store, []int64{localHost.ID})
	if err != nil {
		t.Fatal(err)
	}
	var relocatedAlpha *ScanItem
	for i := range res2.Items {
		if res2.Items[i].ExistingProjectID == alphaID {
			relocatedAlpha = &res2.Items[i]
		}
	}
	if relocatedAlpha == nil {
		t.Fatalf("迁移后的 alpha 未匹配回原项目 ID=%d，items=%+v", alphaID, res2.Items)
	}
	if relocatedAlpha.Action != "relocate" || !relocatedAlpha.RelocateParent {
		t.Fatalf("期望 alpha 为 relocate + relocateParent=true，实际 action=%s parent=%v", relocatedAlpha.Action, relocatedAlpha.RelocateParent)
	}
	if len(relocatedAlpha.Locations) != 1 || relocatedAlpha.Locations[0].RelocateFrom != alphaOld || relocatedAlpha.Locations[0].Path != alphaNew {
		t.Fatalf("alpha 迁移路径映射错误：%+v", relocatedAlpha.Locations)
	}
	if len(res2.StaleLocations) != 1 || res2.StaleLocations[0].ProjectSlug != "gone" {
		t.Fatalf("期望 StaleLocations 包含 gone，实际：%+v", res2.StaleLocations)
	}

	// 4. Apply import: alpha updates in place (1 location = alphaNew, priority still 5, parent set to Workspace)
	summary, err := ApplyScanImport(store, ImportRequest{Items: res2.Items})
	if err != nil {
		t.Fatal(err)
	}
	if summary.RelocatedLocations != 1 {
		t.Fatalf("期望 RelocatedLocations=1，实际 %+v", summary)
	}
	alphaAfter, err := store.GetProject(alphaID)
	if err != nil {
		t.Fatal(err)
	}
	if alphaAfter.Priority != 5 || alphaAfter.ParentID == nil || len(alphaAfter.Locations) != 1 || alphaAfter.Locations[0].Path != alphaNew {
		t.Fatalf("迁移后 alpha 状态异常：prio=%d parent=%v locs=%+v", alphaAfter.Priority, alphaAfter.ParentID, alphaAfter.Locations)
	}

	// 5. Test DELETE /api/locations/{id} for the stale "gone" location
	delResp := performAPI(t, app, http.MethodDelete, fmt.Sprintf("/api/locations/%d", res2.StaleLocations[0].LocationID), app.Token(), "")
	if delResp.Code != http.StatusOK {
		t.Fatalf("DELETE /api/locations 失败：%d %s", delResp.Code, delResp.Body.String())
	}
}

func TestScanPartialRootErrorStillProbesCleanRoots(t *testing.T) {
	store := newTestStore(t, "")
	snap, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	localHost := snap.Hosts[0]

	cleanRoot := t.TempDir()
	brokenRoot := filepath.Join(t.TempDir(), "unreadable-root")

	if _, err := store.UpdateHost(localHost.ID, Host{
		ID: localHost.ID, Name: localHost.Name, Kind: HostKindLocal,
		ScanRoots: []string{cleanRoot, brokenRoot}, ProxyMode: ProxyModeNone,
	}); err != nil {
		t.Fatal(err)
	}

	// Create a git repo inside cleanRoot, move it to a nested subfolder after registering its old path
	oldMoved := filepath.Join(cleanRoot, "old-name")
	newMoved := filepath.Join(cleanRoot, "Group", "new-name")
	if err := os.MkdirAll(newMoved, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", newMoved).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, string(out))
	}
	if out, err := exec.Command("git", "-C", newMoved, "remote", "add", "origin", "git@example.com:team/moved.git").CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v %s", err, string(out))
	}

	movedProj, err := store.CreateProject(Project{
		Slug: "moved-repo", Name: "MovedRepo", GitURL: "git@example.com:team/moved.git",
		Locations: []ProjectLocation{{HostID: localHost.ID, Path: oldMoved}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProject(Project{
		Slug: "deleted-proj", Name: "DeletedProj",
		Locations: []ProjectLocation{{HostID: localHost.ID, Path: filepath.Join(cleanRoot, "deleted-proj")}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProject(Project{
		Slug: "protected-proj", Name: "ProtectedProj",
		Locations: []ProjectLocation{{HostID: localHost.ID, Path: filepath.Join(brokenRoot, "protected-proj")}},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := ScanHosts(context.Background(), store, []int64{localHost.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hosts) != 1 || res.Hosts[0].Error == "" {
		t.Fatalf("期望上报 brokenRoot 的扫描错误，实际 hosts=%+v", res.Hosts)
	}

	var relocated *ScanItem
	for i := range res.Items {
		if res.Items[i].ExistingProjectID == movedProj.ID {
			relocated = &res.Items[i]
			break
		}
	}
	if relocated == nil || relocated.Action != "relocate" || len(relocated.Locations) != 1 || relocated.Locations[0].RelocateFrom != oldMoved {
		t.Fatalf("即使另一扫描根失败，cleanRoot 下已移动仓库仍应识别为 relocate，实际=%+v", relocated)
	}

	staleBySlug := map[string]StaleLocation{}
	for _, st := range res.StaleLocations {
		staleBySlug[st.ProjectSlug] = st
	}
	if _, ok := staleBySlug["deleted-proj"]; !ok {
		t.Fatalf("期望 cleanRoot 下已删除项目进入 StaleLocations，实际=%+v", res.StaleLocations)
	}
	if _, bad := staleBySlug["protected-proj"]; bad {
		t.Fatalf("失败扫描根 brokenRoot 下的项目不应误报为 StaleLocation，实际=%+v", res.StaleLocations)
	}
}

func TestCustomHarnessesAndTerminalSettings(t *testing.T) {
	store := newTestStore(t, "")
	app, err := NewWebApp(store, "hrun")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Verify all 7 built-in presets exist in workspace snapshot
	snap, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.HarnessConfigs) < 7 {
		t.Fatalf("期望至少 7 个内置 Harness 预设，实际 %d", len(snap.HarnessConfigs))
	}
	for _, want := range []string{"agy", "claude", "codex", "gemini", "opencode", "kimi", "aider"} {
		if err := store.ValidateHarness(want); err != nil {
			t.Fatalf("内置 Harness %s 校验失败：%v", want, err)
		}
	}

	// 2. Create custom harness via POST /api/harnesses
	createResp := performAPI(t, app, http.MethodPost, "/api/harnesses", app.Token(),
		`{"id":"amp","name":"Amp CLI","vendor":"Sourcegraph","command":"amp","args":["--auto","--fast"],"color":"#10b981"}`)
	if createResp.Code != http.StatusCreated {
		t.Fatalf("创建自定义 Harness 失败：%d %s", createResp.Code, createResp.Body.String())
	}
	cmdParts, err := store.ResolveHarnessCommand("amp")
	if err != nil || len(cmdParts) != 3 || cmdParts[0] != "amp" || cmdParts[1] != "--auto" || cmdParts[2] != "--fast" {
		t.Fatalf("自定义 Harness 命令解析异常：%v %v", cmdParts, err)
	}

	// 3. Verify remote command uses custom harness command + args
	rcmd, err := BuildRemoteCommand(LaunchTarget{
		ProjectSlug: "demo",
		Host:        Host{Kind: HostKindSSH, Destination: "u@box"},
		Path:        "/srv/demo",
		Harness:     "amp",
		HarnessCmd:  cmdParts,
		ProxyMode:   ProxyModeNone,
	})
	if err != nil || !strings.Contains(rcmd, "amp") || !strings.Contains(rcmd, "--fast") {
		t.Fatalf("自定义 Harness 远端命令异常：%v %s", err, rcmd)
	}

	// 4. Create project referencing custom harness "amp"
	localHost := snap.Hosts[0]
	p, err := store.CreateProject(Project{
		Slug: "amp-proj", Name: "AmpProj", DefaultHarness: "amp",
		Locations: []ProjectLocation{{HostID: localHost.ID, Path: "/tmp/amp-proj"}},
	})
	if err != nil {
		t.Fatalf("创建使用自定义 Harness 的项目失败：%v", err)
	}

	// 5. Override preset args via PUT /api/harnesses/codex, then reset via DELETE
	ovResp := performAPI(t, app, http.MethodPut, "/api/harnesses/codex", app.Token(),
		`{"name":"Codex CLI","vendor":"OpenAI","command":"codex","args":["--sandbox","workspace-write"]}`)
	if ovResp.Code != http.StatusOK {
		t.Fatalf("覆盖内置 Harness 失败：%d %s", ovResp.Code, ovResp.Body.String())
	}
	codexCmd, _ := store.ResolveHarnessCommand("codex")
	if len(codexCmd) != 3 || codexCmd[1] != "--sandbox" {
		t.Fatalf("覆盖后 codex 命令不符：%v", codexCmd)
	}
	resetResp := performAPI(t, app, http.MethodDelete, "/api/harnesses/codex", app.Token(), "")
	if resetResp.Code != http.StatusOK {
		t.Fatalf("重置内置 Harness 失败：%d %s", resetResp.Code, resetResp.Body.String())
	}
	codexReset, _ := store.ResolveHarnessCommand("codex")
	if len(codexReset) != 2 || codexReset[1] != "--full-auto" {
		t.Fatalf("重置后 codex 命令应恢复 --full-auto，实际：%v", codexReset)
	}

	// 6. Delete custom harness "amp" and verify project falls back to defaultHarness
	delResp := performAPI(t, app, http.MethodDelete, "/api/harnesses/amp", app.Token(), "")
	if delResp.Code != http.StatusOK {
		t.Fatalf("删除自定义 Harness 失败：%d %s", delResp.Code, delResp.Body.String())
	}
	pAfter, _ := store.GetProject(p.ID)
	if pAfter.DefaultHarness != store.DefaultHarness() {
		t.Fatalf("删除自定义 Harness 后项目未回退默认 Harness：%s", pAfter.DefaultHarness)
	}

	// 7. Terminal runtime settings API (GET /api/terminals + PUT /api/terminals/default)
	termResp := performAPI(t, app, http.MethodPut, "/api/terminals/default", app.Token(), `{"terminal":"iterm2"}`)
	if termResp.Code != http.StatusOK {
		t.Fatalf("设置默认终端失败：%d %s", termResp.Code, termResp.Body.String())
	}
	if store.DefaultTerminal() != TerminalITerm2 {
		t.Fatalf("默认终端未持久化：%s", store.DefaultTerminal())
	}
	badTerm := performAPI(t, app, http.MethodPut, "/api/terminals/default", app.Token(), `{"terminal":"unknown-term"}`)
	if badTerm.Code != http.StatusBadRequest {
		t.Fatalf("非法终端类型应返回 400，实际 %d", badTerm.Code)
	}
}

func TestV230LiveSessionsContextSyncAndAdvisor(t *testing.T) {
	// 1. Test parseMuxSessionOutput (both tmux & screen formats, ignores non-hrun sessions)
	rawMux := "tmux\thrun-alpha-claude\ntmux\tother-session\nscreen\thrun-beta-agy\nscreen\thrun-beta-agy\n"
	parsed := parseMuxSessionOutput(rawMux)
	if len(parsed) != 2 || parsed[0].name != "hrun-alpha-claude" || parsed[0].mux != "tmux" || parsed[1].name != "hrun-beta-agy" || parsed[1].mux != "screen" {
		t.Fatalf("parseMuxSessionOutput 解析结果异常：%+v", parsed)
	}

	store := newTestStore(t, "")
	app, err := NewWebApp(store, "hrun")
	if err != nil {
		t.Fatal(err)
	}

	// 2. Test GET /api/sessions?remote=0
	sessResp := performAPI(t, app, http.MethodGet, "/api/sessions?remote=0", app.Token(), "")
	if sessResp.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions 失败：%d %s", sessResp.Code, sessResp.Body.String())
	}

	// 3. Test Cross-Host Context Sync (local host A -> local host B simulating two endpoints)
	snap, _ := store.Snapshot()
	hostA := snap.Hosts[0]
	hostB, err := store.CreateHost(Host{Name: "StudioBox", Kind: HostKindLocal, Destination: "local-b", ProxyMode: ProxyModeNone})
	if err != nil {
		// Unique constraint on 'local' destination; insert second local host cleanly via SQL for local-to-local tar test
		res, execErr := store.db.Exec(`INSERT INTO hosts (name, destination, kind, proxy_mode) VALUES ('StudioBox', 'local-b', 'local', 'none')`)
		if execErr != nil {
			t.Fatal(execErr)
		}
		id, _ := res.LastInsertId()
		hostB = Host{ID: id, Name: "StudioBox", Kind: HostKindLocal}
	}

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, ".env.local"), []byte("API_KEY=secret123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, "_local-docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "_local-docs", "spec.md"), []byte("# Spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pCtx, err := store.CreateProject(Project{
		Slug: "ctx-demo", Name: "CtxDemo", DefaultHarness: "claude",
		Locations: []ProjectLocation{
			{HostID: hostA.ID, Path: srcDir},
			{HostID: hostB.ID, Path: dstDir},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	syncResp := performAPI(t, app, http.MethodPost, fmt.Sprintf("/api/projects/%d/sync-context", pCtx.ID), app.Token(),
		fmt.Sprintf(`{"sourceHostId":%d,"targetHostId":%d,"paths":[".env.local","_local-docs"]}`, hostA.ID, hostB.ID))
	if syncResp.Code != http.StatusOK {
		t.Fatalf("POST /sync-context 失败：%d %s", syncResp.Code, syncResp.Body.String())
	}
	gotEnv, err := os.ReadFile(filepath.Join(dstDir, ".env.local"))
	if err != nil || string(gotEnv) != "API_KEY=secret123\n" {
		t.Fatalf("目标端未收到 .env.local：%v %q", err, string(gotEnv))
	}
	if _, err := os.Stat(filepath.Join(dstDir, "_local-docs", "spec.md")); err != nil {
		t.Fatalf("目标端未收到 _local-docs/spec.md：%v", err)
	}
	// Reject .git path sync
	badSync := performAPI(t, app, http.MethodPost, fmt.Sprintf("/api/projects/%d/sync-context", pCtx.ID), app.Token(),
		fmt.Sprintf(`{"sourceHostId":%d,"targetHostId":%d,"paths":[".git"]}`, hostA.ID, hostB.ID))
	if badSync.Code != http.StatusBadRequest {
		t.Fatalf("同步 .git 应被拒绝（400），实际 %d", badSync.Code)
	}

	// 4. Test Workspace Advisor recommendations (iCloud/Documents, single_host_no_git, duplicate_host_paths, custom StandardRoot)
	hostA.StandardRoot = "/Users/alice/Ice/Codes"
	hostA, err = store.UpdateHost(hostA.ID, hostA)
	if err != nil {
		t.Fatal(err)
	}
	if hostA.StandardRoot != "/Users/alice/Ice/Codes" || len(hostA.ScanRoots) == 0 || hostA.ScanRoots[0] != "/Users/alice/Ice/Codes" {
		t.Fatalf("StandardRoot 未持久保存或未自动加入 ScanRoots：%+v", hostA)
	}
	_, err = store.CreateProject(Project{
		Slug: "icloud-app", Name: "ICloudApp", DefaultHarness: "agy",
		Locations: []ProjectLocation{
			{HostID: hostA.ID, Path: "/Users/alice/Documents/Code/icloud-app"},
			{HostID: hostA.ID, Path: "/Users/alice/Codes/icloud-app"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	report, err := store.ComputeAnalytics()
	if err != nil {
		t.Fatal(err)
	}
	recCodes := map[string]WorkspaceRecommendation{}
	for _, r := range report.Recommendations {
		recCodes[r.Code] = r
	}
	if r, ok := recCodes["icloud_protected"]; !ok || r.Count != 1 || !strings.Contains(r.Command, "/Users/alice/Ice/Codes") {
		t.Fatalf("应检出 icloud_protected 并使用主机 StandardRoot，实际：%+v", report.Recommendations)
	}
	if r, ok := recCodes["single_host_no_git"]; !ok || r.Count < 1 {
		t.Fatalf("应检出 single_host_no_git 建议，实际：%+v", report.Recommendations)
	}
	if r, ok := recCodes["duplicate_host_paths"]; !ok || r.Count != 1 {
		t.Fatalf("应检出 duplicate_host_paths 建议，实际：%+v", report.Recommendations)
	}

	// 5. Verify LaunchRecencyMap returns recency for CLI smart sort
	store.RecordLaunch(pCtx.ID, hostA.ID, "claude", "cli")
	recMap := store.LaunchRecencyMap()
	if recMap[pCtx.ID].LaunchCount != 1 || recMap[pCtx.ID].LastLaunchedAt == "" {
		t.Fatalf("LaunchRecencyMap 异常：%+v", recMap)
	}
}

func TestV240SessionCockpitAndSSHMultiplex(t *testing.T) {
	// 1. SSH ControlMaster args (enabled vs disabled via env, and skipped for local hosts)
	remoteHost := Host{ID: 9, Name: "MacStudio", Kind: HostKindSSH, Destination: "dev@10.0.0.2", SSHPort: 2222}
	localHostObj := Host{ID: 1, Name: "Local", Kind: HostKindLocal}
	if len(localHostObj.SSHControlArgs()) != 0 {
		t.Fatalf("local host 不应生成 ControlArgs")
	}
	t.Setenv("HRUN_SSH_MULTIPLEX", "1")
	ctrlArgs := strings.Join(remoteHost.SSHControlArgs(), " ")
	if !strings.Contains(ctrlArgs, "ControlMaster=auto") || !strings.Contains(ctrlArgs, "ControlPersist=300") || !strings.Contains(ctrlArgs, "ControlPath=") {
		t.Fatalf("SSHControlArgs 缺少关键复用参数：%q", ctrlArgs)
	}
	batchArgs := strings.Join(remoteHost.SSHBatchArgs(4), " ")
	if !strings.Contains(batchArgs, "BatchMode=yes") || !strings.Contains(batchArgs, "ControlMaster=auto") || !strings.Contains(batchArgs, "-p 2222") {
		t.Fatalf("SSHBatchArgs 构造不完整：%q", batchArgs)
	}
	t.Setenv("HRUN_SSH_MULTIPLEX", "0")
	if len(remoteHost.SSHControlArgs()) != 0 {
		t.Fatalf("HRUN_SSH_MULTIPLEX=0 时应关闭 ControlMaster")
	}
	t.Setenv("HRUN_SSH_MULTIPLEX", "1")

	// 2. Parse captured host meta + tmux + screen combined output
	rawCap := strings.Join([]string{
		captureHostMetaMarker + "\tLinux\t0",
		captureTmuxBeginMarker + "\thrun-demo-claude\t1\t1764680000",
		"\x1b[32m● Bash(git status)\x1b[0m",
		"Do you want to proceed?",
		"❯ 1. Yes",
		"  2. No",
		"Esc to cancel",
		captureTmuxEndMarker,
		captureScreenBeginMarker + "\thrun-legacy-agy\t1",
		"Running build...",
		"Allow once? [y/n]",
		captureScreenEndMarker,
	}, "\n")
	parsed, hostMeta := parseCapturedMuxOutputWithMeta(rawCap)
	if hostMeta.hostOS != "linux" || hostMeta.hasTmux {
		t.Fatalf("HostMeta 解析错误：%+v", hostMeta)
	}
	if len(parsed) != 2 {
		t.Fatalf("期望解析出 2 个会话，实际 %d：%+v", len(parsed), parsed)
	}
	if parsed[0].name != "hrun-demo-claude" || !parsed[0].attached || parsed[0].createdUnix != 1764680000 {
		t.Fatalf("tmux 元数据解析错误：%+v", parsed[0])
	}
	if parsed[1].mux != "screen" || parsed[1].name != "hrun-legacy-agy" || !parsed[1].attached || !strings.Contains(parsed[1].rawPane, "Allow once?") {
		t.Fatalf("screen 抓屏条目解析错误：%+v", parsed[1])
	}

	// 3. ANSI cleaning & state classification (waiting / running / idle)
	cleaned := CleanTerminalPane(parsed[0].rawPane, 36)
	if len(cleaned) != 5 || strings.Contains(cleaned[0], "\x1b") {
		t.Fatalf("ANSI 清洗失败：%#v", cleaned)
	}
	now := time.Now()
	st, reason, _ := AnalyzeSessionPane(99, "hrun-demo-claude", cleaned, now)
	if st != SessionStatusWaiting || !strings.Contains(reason, "Do you want to proceed?") {
		t.Fatalf("期望识别为 waiting 且提取问题行，实际 status=%q reason=%q", st, reason)
	}
	stRun, _, _ := AnalyzeSessionPane(99, "hrun-run-codex", []string{"Reading internal/hrun/sessions.go", "⠋ Thinking... (Esc to interrupt)"}, now)
	if stRun != SessionStatusRunning {
		t.Fatalf("期望识别为 running，实际 %q", stRun)
	}
	// Real-world agy captures: "Do you trust..." is waiting; "Running command..." + "esc to cancel" is running.
	stTrust, reasonTrust, _ := AnalyzeSessionPane(99, "hrun-dsh-agy", []string{
		"Do you trust the contents of this project?",
		"Antigravity CLI requires permission to read, edit, and execute files here.",
		"> Yes, I trust this folder",
		"  No, exit",
		"  Navigate enter Confirm",
	}, now)
	if stTrust != SessionStatusWaiting || !strings.Contains(reasonTrust, "Do you trust") {
		t.Fatalf("期望 agy trust 弹窗识别为 waiting，实际 status=%q reason=%q", stTrust, reasonTrust)
	}
	stAgyRun, _, _ := AnalyzeSessionPane(99, "hrun-llmpool-agy", []string{
		"Running command...",
		"esc to cancel   auto Gemini 4 Neon high",
	}, now)
	if stAgyRun != SessionStatusRunning {
		t.Fatalf("期望 agy Running command + esc to cancel 识别为 running，实际 %q", stAgyRun)
	}
	cleanLines, hadBad := cleanTerminalPaneWithMeta("esc to cancel                    auto \xb7 Gemini\xff\xfe\n  \xeb b \x80 6 * D : \x90 c M ( 6 * M w , n matou_trigger_patrol * x \x91 J s", 10)
	if !hadBad || len(cleanLines) != 2 || strings.ContainsRune(cleanLines[0], '\ufffd') || strings.Contains(cleanLines[0], "          ") {
		t.Fatalf("乱码清洗与宽空白压缩未生效：hadBad=%v lines=%#v", hadBad, cleanLines)
	}
	if !strings.Contains(cleanLines[1], "matou_trigger_patrol") || strings.Contains(cleanLines[1], "6 * M w") {
		t.Fatalf("screen 残渣碎片未折叠：%q", cleanLines[1])
	}
	ruleLines := CleanTerminalPane("  有什么需要我帮忙的。\n  "+strings.Repeat("─", 160)+"\n  >\n  "+strings.Repeat("─", 160), 10)
	if len(ruleLines) != 4 || len([]rune(ruleLines[1])) != 68 || strings.HasPrefix(ruleLines[0], " ") {
		t.Fatalf("超长横分割线未折叠为 68 字符或未 dedent 公共缩进：%#v", ruleLines)
	}
	stIdle, _, _ := AnalyzeSessionPane(99, "hrun-idle-agy", []string{"All tests passed.", "❯"}, now)
	if stIdle != SessionStatusIdle {
		t.Fatalf("期望识别为 idle，实际 %q", stIdle)
	}

	// 4. Input script validation & injection resistance
	if _, err := buildSessionInputScript("other-session", "yes", "", true); err == nil {
		t.Fatalf("非 hrun-* 会话应被拒绝")
	}
	if _, err := buildSessionInputScript("hrun-bad;rm -rf /", "yes", "", true); err == nil {
		t.Fatalf("包含非法字符的会话名应被拒绝")
	}
	script, err := buildSessionInputScript("hrun-demo-claude", "", "continue with `tests`", true)
	if err != nil {
		t.Fatalf("合法输入构造失败：%v", err)
	}
	if !strings.Contains(script, "send-keys -t 'hrun-demo-claude' -l -- 'continue with `tests`'") || !strings.Contains(script, "send-keys -t 'hrun-demo-claude' Enter") {
		t.Fatalf("输入脚本不符合安全预期：%s", script)
	}
	scScript, err := buildSessionInputScriptForMux("screen", "hrun-legacy-agy", "yes", "", true)
	if err != nil || !strings.Contains(scScript, `screen -S "$SC_TARGET" -p 0 -X stuff`) {
		t.Fatalf("screen 快捷输入脚本异常：%v %s", err, scScript)
	}

	// 5. Web API tests: /sessions SPA, /api/sessions?capture=1, /api/sessions/input validation, /api/settings/local-mux
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "hrun.db"), filepath.Join(dir, "legacy.tsv"), "dev@192.0.2.9", "claude")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	app, err := NewWebApp(store, "/usr/local/bin/hrun")
	if err != nil {
		t.Fatal(err)
	}

	pageResp := performAPI(t, app, http.MethodGet, "/sessions?token="+app.Token(), "", "")
	if pageResp.Code != http.StatusOK || !strings.Contains(pageResp.Body.String(), "sessions-view") {
		t.Fatalf("GET /sessions 页面失败：%d", pageResp.Code)
	}
	capResp := performAPI(t, app, http.MethodGet, "/api/sessions?capture=1&remote=0", app.Token(), "")
	if capResp.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions?capture=1 失败：%d %s", capResp.Code, capResp.Body.String())
	}
	var radar SessionRadarResult
	if err := json.Unmarshal(capResp.Body.Bytes(), &radar); err != nil || !radar.Captured {
		t.Fatalf("返回结果应标记 captured=true：%+v err=%v", radar, err)
	}

	localHost, _ := store.GetLocalHost()
	badIn := performAPI(t, app, http.MethodPost, "/api/sessions/input", app.Token(),
		fmt.Sprintf(`{"hostId":%d,"sessionName":"not-hrun","action":"yes"}`, localHost.ID))
	if badIn.Code != http.StatusBadRequest {
		t.Fatalf("非法 sessionName 应返回 400，实际 %d", badIn.Code)
	}

	muxResp := performAPI(t, app, http.MethodPut, "/api/settings/local-mux", app.Token(), `{"localMux":"tmux"}`)
	if muxResp.Code != http.StatusOK || store.LocalMux() != "tmux" {
		t.Fatalf("PUT /api/settings/local-mux 失败：%d mode=%s body=%s", muxResp.Code, store.LocalMux(), muxResp.Body.String())
	}
	badMux := performAPI(t, app, http.MethodPut, "/api/settings/local-mux", app.Token(), `{"localMux":"screen"}`)
	if badMux.Code != http.StatusBadRequest {
		t.Fatalf("无效 localMux 应返回 400，实际 %d", badMux.Code)
	}
	_ = store.SetLocalMux("direct")

	if store.TmuxMouse() != "off" {
		t.Fatalf("默认 tmuxMouse 应为 off，实际 %s", store.TmuxMouse())
	}
	mouseResp := performAPI(t, app, http.MethodPut, "/api/settings/tmux-mouse", app.Token(), `{"tmuxMouse":"on"}`)
	if mouseResp.Code != http.StatusOK || store.TmuxMouse() != "on" {
		t.Fatalf("PUT /api/settings/tmux-mouse 失败：%d mode=%s body=%s", mouseResp.Code, store.TmuxMouse(), mouseResp.Body.String())
	}
	badMouse := performAPI(t, app, http.MethodPut, "/api/settings/tmux-mouse", app.Token(), `{"tmuxMouse":"maybe"}`)
	if badMouse.Code != http.StatusBadRequest {
		t.Fatalf("无效 tmuxMouse 应返回 400，实际 %d", badMouse.Code)
	}
	_ = store.SetTmuxMouse("off")
}

func TestDeleteLocationAutoReconcilesDefaultHostAndEmptyProject(t *testing.T) {
	store := newTestStore(t, "")
	localHost, err := store.GetLocalHost()
	if err != nil {
		t.Fatal(err)
	}
	sshHost, err := store.CreateHost(Host{Name: "RemoteBox", Kind: HostKindSSH, Destination: "dev@remote.test"})
	if err != nil {
		t.Fatal(err)
	}

	// Project with 2 hosts, default is localHost; deleting localHost location must switch default to sshHost.
	p1, err := store.CreateProject(Project{
		Name:          "MultiHostProj",
		DefaultHostID: &localHost.ID,
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: "/tmp/mh-local"},
			{HostID: sshHost.ID, Path: "/srv/mh-remote"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var localLocID int64
	for _, l := range p1.Locations {
		if l.HostID == localHost.ID {
			localLocID = l.ID
		}
	}

	app, err := NewWebApp(store, "hrun")
	if err != nil {
		t.Fatal(err)
	}

	delResp := performAPI(t, app, http.MethodDelete, fmt.Sprintf("/api/locations/%d?deleteEmptyProject=1", localLocID), app.Token(), "")
	if delResp.Code != http.StatusOK {
		t.Fatalf("删除单条路径失败：%d %s", delResp.Code, delResp.Body.String())
	}
	p1After, err := store.GetProject(p1.ID)
	if err != nil {
		t.Fatalf("仍有剩余路径的项目不应被删除：%v", err)
	}
	if p1After.DefaultHostID == nil || *p1After.DefaultHostID != sshHost.ID {
		t.Fatalf("删除默认主机路径后应自动切换默认主机至 %d，实际 %v", sshHost.ID, p1After.DefaultHostID)
	}

	// Project with 1 location; batch-delete with deleteEmptyProjects=true removes both location and empty project.
	p2, err := store.CreateProject(Project{
		Name:      "SingleLocProj",
		Locations: []ProjectLocation{{HostID: localHost.ID, Path: "/tmp/single-loc"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	batchResp := performAPI(t, app, http.MethodPost, "/api/locations/batch-delete", app.Token(),
		fmt.Sprintf(`{"locationIds":[%d],"deleteEmptyProjects":true}`, p2.Locations[0].ID))
	if batchResp.Code != http.StatusOK {
		t.Fatalf("批量移除失效路径失败：%d %s", batchResp.Code, batchResp.Body.String())
	}
	var batchData struct {
		OK               bool `json:"ok"`
		RemovedLocations int  `json:"removedLocations"`
		DeletedProjects  int  `json:"deletedProjects"`
	}
	if err := json.Unmarshal(batchResp.Body.Bytes(), &batchData); err != nil || !batchData.OK || batchData.RemovedLocations != 1 || batchData.DeletedProjects != 1 {
		t.Fatalf("批量移除结果异常：%s", batchResp.Body.String())
	}
	if _, err := store.GetProject(p2.ID); err == nil {
		t.Fatalf("最后一条路径被清理且开启 deleteEmptyProjects 后应删除空项目")
	}
}

func TestMacOSCaseInsensitiveLocationDedup(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("case-insensitive APFS path dedup applies on darwin")
	}
	store := newTestStore(t, "")
	localHost, err := store.GetLocalHost()
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.CreateProject(Project{
		Name: "Diansuan",
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: "/Users/demo/Code/diansuan"},
			{HostID: localHost.ID, Path: "/Users/demo/Code/Diansuan"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Locations) != 1 {
		t.Fatalf("macOS 同机大小写不同路径应在创建时自动去重，实际 %+v", p.Locations)
	}
	if err := store.AddProjectLocation(p.ID, localHost.ID, "/Users/demo/Code/Diansuan", ""); err != nil {
		t.Fatal(err)
	}
	reloaded, err := store.GetProject(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Locations) != 1 || reloaded.Locations[0].Path != "/Users/demo/Code/Diansuan" {
		t.Fatalf("AddProjectLocation 应原地更新大小写而非新增重复记录，实际 %+v", reloaded.Locations)
	}
}

func TestSyncJobManagerAsyncGitCloneAndProgress(t *testing.T) {
	store := newTestStore(t, "")
	localHost, err := store.GetLocalHost()
	if err != nil {
		t.Fatal(err)
	}
	sshHost, err := store.CreateHost(Host{Name: "RemoteSrc", Kind: HostKindSSH, Destination: "dev@remote.test"})
	if err != nil {
		t.Fatal(err)
	}

	// Create a local bare git repo to serve as a fast deterministic clone origin.
	tmp := t.TempDir()
	originDir := filepath.Join(tmp, "origin.git")
	workDir := filepath.Join(tmp, "work")
	runCmd := func(dir string, name string, args ...string) {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, string(out))
		}
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runCmd(tmp, "git", "init", "--bare", originDir)
	runCmd(originDir, "git", "symbolic-ref", "HEAD", "refs/heads/main")
	runCmd(workDir, "git", "init")
	runCmd(workDir, "git", "config", "user.email", "test@example.com")
	runCmd(workDir, "git", "config", "user.name", "Tester")
	if err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("# Hello Sync\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(workDir, "git", "add", "README.md")
	runCmd(workDir, "git", "commit", "-m", "init")
	runCmd(workDir, "git", "remote", "add", "origin", originDir)
	runCmd(workDir, "git", "push", "origin", "HEAD:refs/heads/main")

	proj, err := store.CreateProject(Project{
		Name:      "SyncAsyncDemo",
		GitURL:    originDir,
		Locations: []ProjectLocation{{HostID: sshHost.ID, Path: "/srv/sync-async-demo"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	app, err := NewWebApp(store, "hrun")
	if err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(tmp, "cloned-demo")
	startResp := performAPI(t, app, http.MethodPost, fmt.Sprintf("/api/projects/%d/sync?async=1", proj.ID), app.Token(),
		fmt.Sprintf(`{"targetHostId":%d,"targetPath":%q,"method":"git","async":true}`, localHost.ID, destDir))
	if startResp.Code != http.StatusAccepted {
		t.Fatalf("异步 sync 应返回 202，实际 %d: %s", startResp.Code, startResp.Body.String())
	}
	var startData struct {
		OK    bool    `json:"ok"`
		Async bool    `json:"async"`
		Job   SyncJob `json:"job"`
	}
	if err := json.Unmarshal(startResp.Body.Bytes(), &startData); err != nil || !startData.OK || !startData.Async || startData.Job.ID == "" {
		t.Fatalf("异步 sync 响应异常：%s", startResp.Body.String())
	}

	// Poll GET /api/sync-jobs/{id} until done
	deadline := time.Now().Add(10 * time.Second)
	var finalJob SyncJob
	for time.Now().Before(deadline) {
		pollResp := performAPI(t, app, http.MethodGet, "/api/sync-jobs/"+startData.Job.ID, app.Token(), "")
		if pollResp.Code != http.StatusOK {
			t.Fatalf("GET /api/sync-jobs/%s 失败：%d %s", startData.Job.ID, pollResp.Code, pollResp.Body.String())
		}
		var pollData struct {
			Job SyncJob `json:"job"`
		}
		if err := json.Unmarshal(pollResp.Body.Bytes(), &pollData); err != nil {
			t.Fatal(err)
		}
		finalJob = pollData.Job
		if finalJob.Status != SyncJobStatusRunning {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if finalJob.Status != SyncJobStatusDone {
		t.Fatalf("异步 git clone 应成功完成，实际 status=%s err=%s", finalJob.Status, finalJob.Error)
	}
	if _, err := os.Stat(filepath.Join(destDir, "README.md")); err != nil {
		t.Fatalf("目标目录缺少克隆文件：%v", err)
	}
	updated, err := store.GetProject(proj.ID)
	if err != nil || len(updated.Locations) != 2 {
		t.Fatalf("克隆完成后应自动登记新端目录，实际 %+v err=%v", updated.Locations, err)
	}
}
