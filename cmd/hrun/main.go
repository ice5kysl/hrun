package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ice5kysl/hrun/internal/hrun"
)

func usage() {
	fmt.Print(`用法：
  hrun                                             交互选择项目与端并启动
  hrun [-H 端] [-a Harness] <项目别名>             连接项目（可用 别名@端 指定机器）
  hrun [-H 端] [-a Harness] <绝对路径>             直接连接指定目录（-H local 本机直启）
  hrun web [--port 端口] [--no-browser]            打开本机 Web 管理工作台
  hrun mcp [--read-only]                           启动 MCP Server（stdio，供 vme.bot / AI 客户端接入）
  hrun scan [--import] [--host 端名]               扫描本机与远端目录并可选导入
  hrun align [--from 基准端] [--to 目标端] [--apply] 对比并安全对齐跨机目录结构
  hrun group [--strategy smart|root|git] [--apply] 智能建议并一键应用项目分组
  hrun tag [--auto] [--apply] | <slug> <t1,t2>     查看、管理或自动识别项目标签
  hrun enrich [--all]                              从本机/远端 README 自动提取项目简介
  hrun -l [--tag 标签]                             列出全部项目与多端位置
  hrun -v | --version                              显示版本号
  hrun -h | --help                                 显示帮助

选项：
  -H, --host <端名或SSH地址>                       指定端（如 local / 本机 / dev-server / user@host）
  -a, --harness <Harness>                          覆盖 Harness（agy / kimi / claude）
  -p, --proxy <auto|none|方案名>                   覆盖代理策略（如 auto / none / Clash / V2Ray）
  -t, --tag <标签名>                               按标签筛选项目（配合 -l 使用）
  --path <绝对路径>                                指定同一端下的特定路径

示例：
  hrun myapp                                       使用默认端连接 myapp
  hrun myapp@local                                 在本机 Mac 直接启动 myapp（不套 screen）
  hrun myapp/client@dev-server                     在远端开发机连接子项目
  hrun -a claude myapp                             临时改用 Claude Code
  hrun -H local /path/to/your/project              本机直启指定目录
  hrun scan --import                               扫描各端根目录并自动归并导入
`)
}

func openDefaultStore() (*hrun.Store, error) {
	configDir := hrun.DefaultConfigDir()
	return hrun.OpenStore(
		hrun.ResolveDBFile(configDir),
		hrun.ResolveLegacyProjectsFile(configDir),
		hrun.EnvPath("HRUN_HOST", "user@dev-server"),
		hrun.EnvPath("HRUN_HARNESS", "agy"),
	)
}

func printProjects(snap hrun.WorkspaceSnapshot, tagFilter ...string) {
	wantTag := ""
	if len(tagFilter) > 0 {
		wantTag = strings.ToLower(hrun.NormalizeTagName(tagFilter[0]))
	}
	hasTag := func(p hrun.Project) bool {
		if wantTag == "" {
			return true
		}
		for _, tg := range p.Tags {
			if strings.ToLower(tg) == wantTag {
				return true
			}
		}
		return false
	}
	hostByID := map[int64]hrun.Host{}
	for _, h := range snap.Hosts {
		hostByID[h.ID] = h
	}
	groupByID := map[int64]string{}
	for _, g := range snap.Groups {
		groupByID[g.ID] = g.Name
	}
	childrenByParent := map[int64][]hrun.Project{}
	topProjects := []hrun.Project{}
	for _, p := range snap.Projects {
		if p.ParentID != nil {
			childrenByParent[*p.ParentID] = append(childrenByParent[*p.ParentID], p)
		} else {
			topProjects = append(topProjects, p)
		}
	}
	if len(topProjects) == 0 {
		fmt.Println("暂无项目。可运行 `hrun web` 或 `hrun scan --import` 添加项目。")
		return
	}
	idx := 1
	printRow := func(p hrun.Project, indent string) {
		locLabels := make([]string, 0, len(p.Locations))
		for _, loc := range p.Locations {
			h := hostByID[loc.HostID]
			mark := ""
			if p.DefaultHostID != nil && *p.DefaultHostID == loc.HostID {
				mark = "*"
			}
			locLabels = append(locLabels, fmt.Sprintf("%s%s:%s", h.Name, mark, loc.Path))
		}
		groupTag := ""
		if p.ParentID == nil && p.GroupID != nil && groupByID[*p.GroupID] != "" {
			groupTag = "[" + groupByID[*p.GroupID] + "] "
		}
		tagSuffix := ""
		if len(p.Tags) > 0 {
			prefixed := make([]string, len(p.Tags))
			for i, tg := range p.Tags {
				prefixed[i] = "#" + tg
			}
			tagSuffix = "  " + strings.Join(prefixed, " ")
		}
		metaBadge := ""
		if p.Priority > 0 {
			metaBadge += strings.Repeat("★", p.Priority) + " "
		}
		if p.Status == hrun.ProjectStatusDeprecated {
			metaBadge += "[deprecated] "
		} else if p.Status == hrun.ProjectStatusArchived {
			metaBadge += "[archived] "
		}
		fmt.Printf("%2d) %s%s%s%-26s %-7s %s%s\n", idx, indent, groupTag, metaBadge, p.Slug, p.DefaultHarness, strings.Join(locLabels, " | "), tagSuffix)
		idx++
	}
	var subtreeMatchesTag func(p hrun.Project) bool
	subtreeMatchesTag = func(p hrun.Project) bool {
		if hasTag(p) {
			return true
		}
		for _, k := range childrenByParent[p.ID] {
			if subtreeMatchesTag(k) {
				return true
			}
		}
		return false
	}
	var printTree func(p hrun.Project, depth int)
	printTree = func(p hrun.Project, depth int) {
		if wantTag != "" && !subtreeMatchesTag(p) {
			return
		}
		indent := ""
		if depth > 0 {
			indent = strings.Repeat("  ", depth) + "└ "
		}
		printRow(p, indent)
		for _, child := range childrenByParent[p.ID] {
			printTree(child, depth+1)
		}
	}
	for _, p := range topProjects {
		printTree(p, 0)
	}
}

func runScanCLI(args []string) int {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	doImport := fs.Bool("import", false, "自动导入所有新发现及可归并的项目")
	hostFilter := fs.String("host", "", "只扫描指定端（名称或 SSH 地址）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	store, err := openDefaultStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer store.Close()

	var hostIDs []int64
	if strings.TrimSpace(*hostFilter) != "" {
		h, err := store.FindHostByQuery(*hostFilter)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		hostIDs = []int64{h.ID}
	}
	result, err := hrun.ScanHosts(context.Background(), store, hostIDs)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for _, hs := range result.Hosts {
		if hs.Error != "" {
			fmt.Printf("[!] %s (%s): %s\n", hs.HostName, hs.Kind, hs.Error)
		} else {
			fmt.Printf("[*] %s (%s): 根目录 %v -> 发现 %d 项\n", hs.HostName, hs.Kind, hs.ScanRoots, hs.FoundCount)
		}
	}
	fmt.Println()
	actionable := []hrun.ScanItem{}
	for _, item := range result.Items {
		indent := ""
		depth := item.Depth
		if depth == 0 && item.ParentKey != "" {
			depth = 1
		}
		if depth > 0 {
			indent = strings.Repeat("  ", depth) + "└ "
		}
		locs := make([]string, 0, len(item.Locations))
		for _, loc := range item.Locations {
			if loc.RelocateFrom != "" {
				locs = append(locs, fmt.Sprintf("⇄%s:%s -> %s", loc.HostName, loc.RelocateFrom, loc.Path))
				continue
			}
			tag := ""
			if loc.IsNew {
				tag = "+"
			}
			locs = append(locs, fmt.Sprintf("%s%s:%s", tag, loc.HostName, loc.Path))
		}
		gitInfo := ""
		if item.GitURL != "" {
			gitInfo = "  <" + item.GitURL + ">"
		}
		fmt.Printf("  %-8s %s%-28s %s%s\n", strings.ToUpper(item.Action), indent, item.Slug, strings.Join(locs, " | "), gitInfo)
		if item.Action == "create" || item.Action == "merge" || item.Action == "relocate" {
			actionable = append(actionable, item)
		}
	}
	if len(result.StaleLocations) > 0 {
		fmt.Printf("\n[!] 发现 %d 条失效路径（磁盘目录已不存在，不会自动删除，请在 `hrun web` 扫描面板或项目编辑中处理）：\n", len(result.StaleLocations))
		for _, st := range result.StaleLocations {
			fmt.Printf("  STALE    %-28s %s:%s\n", st.ProjectSlug, st.HostName, st.Path)
		}
	}
	if !*doImport {
		fmt.Printf("\n共 %d 项可新增/迁移/归并。执行 `hrun scan --import` 或在 `hrun web` 中勾选导入。\n", len(actionable))
		return 0
	}
	if len(actionable) == 0 {
		fmt.Println("\n所有发现的项目均已收录，无需导入。")
		return 0
	}
	summary, err := hrun.ApplyScanImport(store, hrun.ImportRequest{Items: actionable})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("\n导入完成：新增项目 %d，迁移路径 %d，归并更新 %d，新增端目录 %d，补充 Git 地址 %d。\n",
		summary.CreatedProjects, summary.RelocatedLocations, summary.MergedProjects, summary.AddedLocations, summary.UpdatedGitURLs)
	return 0
}

func chooseInteractively(store *hrun.Store, snap hrun.WorkspaceSnapshot) (hrun.Project, hrun.ProjectLocation, hrun.Host, bool) {
	hostByID := map[int64]hrun.Host{}
	for _, h := range snap.Hosts {
		hostByID[h.ID] = h
	}
	recency := store.LaunchRecencyMap()
	ordered := make([]hrun.Project, 0, len(snap.Projects))
	for _, p := range snap.Projects {
		if p.Status == hrun.ProjectStatusDeprecated {
			continue
		}
		ordered = append(ordered, p)
	}
	if len(ordered) == 0 {
		ordered = append(ordered, snap.Projects...)
	}
	// Smart sort: most recently launched first -> higher star priority -> alphabetical slug.
	sort.SliceStable(ordered, func(i, j int) bool {
		ri, rj := recency[ordered[i].ID], recency[ordered[j].ID]
		if ri.LastLaunchedAt != rj.LastLaunchedAt {
			return ri.LastLaunchedAt > rj.LastLaunchedAt
		}
		if ordered[i].Priority != ordered[j].Priority {
			return ordered[i].Priority > ordered[j].Priority
		}
		return strings.ToLower(ordered[i].Slug) < strings.ToLower(ordered[j].Slug)
	})
	if len(ordered) == 0 {
		fmt.Fprintln(os.Stderr, "暂无项目，请先运行 `hrun web` 或 `hrun scan --import`。")
		return hrun.Project{}, hrun.ProjectLocation{}, hrun.Host{}, false
	}
	fmt.Println("请选择要进入的项目（按最近启动与星级智能排序）：")
	for idx, p := range ordered {
		hosts := make([]string, 0, len(p.Locations))
		for _, loc := range p.Locations {
			if h, ok := hostByID[loc.HostID]; ok {
				hosts = append(hosts, h.Name)
			}
		}
		meta := ""
		if r := recency[p.ID]; r.LaunchCount > 0 {
			meta += fmt.Sprintf(" [最近×%d]", r.LaunchCount)
		}
		if p.Priority > 0 {
			meta += " " + strings.Repeat("★", p.Priority)
		}
		fmt.Printf("  %2d) %-28s %-8s [%s]%s\n", idx+1, p.Slug, p.DefaultHarness, strings.Join(hosts, ", "), meta)
	}
	reader := bufio.NewReader(os.Stdin)
	var chosen hrun.Project
	for {
		fmt.Print("请输入项目别名或编号 [默认 1 / q 退出]：")
		line, err := reader.ReadString('\n')
		if err != nil && len(line) == 0 {
			return hrun.Project{}, hrun.ProjectLocation{}, hrun.Host{}, false
		}
		input := strings.TrimSpace(line)
		if input == "" {
			chosen = ordered[0]
			break
		}
		if strings.EqualFold(input, "q") {
			fmt.Println("已取消。")
			return hrun.Project{}, hrun.ProjectLocation{}, hrun.Host{}, false
		}
		if n, err := strconv.Atoi(input); err == nil && n >= 1 && n <= len(ordered) {
			chosen = ordered[n-1]
			break
		}
		found := false
		for _, p := range ordered {
			if strings.EqualFold(p.Slug, input) {
				chosen = p
				found = true
				break
			}
		}
		if found {
			break
		}
		fmt.Println("输入无效，请重新输入。")
	}

	if len(chosen.Locations) == 1 {
		loc := chosen.Locations[0]
		return chosen, loc, hostByID[loc.HostID], true
	}
	fmt.Printf("项目「%s」在多个端均有目录，请选择运行端：\n", chosen.Name)
	for i, loc := range chosen.Locations {
		h := hostByID[loc.HostID]
		def := ""
		if chosen.DefaultHostID != nil && *chosen.DefaultHostID == loc.HostID {
			def = " (默认)"
		}
		fmt.Printf("  %d) %-16s %s%s\n", i+1, h.Name, loc.Path, def)
	}
	for {
		fmt.Print("请输入端编号 [回车选默认 / q 退出]：")
		line, err := reader.ReadString('\n')
		if err != nil && len(line) == 0 {
			return hrun.Project{}, hrun.ProjectLocation{}, hrun.Host{}, false
		}
		input := strings.TrimSpace(line)
		if strings.EqualFold(input, "q") {
			fmt.Println("已取消。")
			return hrun.Project{}, hrun.ProjectLocation{}, hrun.Host{}, false
		}
		if input == "" {
			for _, loc := range chosen.Locations {
				if chosen.DefaultHostID != nil && *chosen.DefaultHostID == loc.HostID {
					return chosen, loc, hostByID[loc.HostID], true
				}
			}
			loc := chosen.Locations[0]
			return chosen, loc, hostByID[loc.HostID], true
		}
		if n, err := strconv.Atoi(input); err == nil && n >= 1 && n <= len(chosen.Locations) {
			loc := chosen.Locations[n-1]
			return chosen, loc, hostByID[loc.HostID], true
		}
		fmt.Println("输入无效，请重新输入。")
	}
}

func runGroupCLI(args []string) int {
	fs := flag.NewFlagSet("group", flag.ContinueOnError)
	strategy := fs.String("strategy", hrun.GroupStrategySmart, "分组策略：smart（智能语义）、root（代码根目录）、git（Git 组织）")
	all := fs.Bool("all", false, "包含已分组项目（默认仅处理未分组项目）")
	apply := fs.Bool("apply", false, "直接应用智能分组结果")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	store, err := openDefaultStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer store.Close()

	res, err := store.SuggestProjectGroups(*strategy, !*all)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(res.Suggestions) == 0 {
		fmt.Println("没有需要分组的项目（可加 --all 重新规划全部项目）。")
		return 0
	}
	fmt.Printf("智能分组预览（策略：%s，共 %d 个主项目 → %d 个分组）：\n\n", res.Strategy, len(res.Suggestions), len(res.Groups))
	for _, b := range res.Groups {
		fmt.Printf("  [%s] (%d)\n", b.Name, b.Count)
		for _, s := range res.Suggestions {
			if s.SuggestedGroup == b.Name {
				fmt.Printf("    - %-26s %s\n", s.ProjectSlug, s.Reason)
			}
		}
	}
	if !*apply {
		fmt.Println("\n确认无误后执行 `hrun group --apply` 或在 `hrun web` 中点击「智能分组」微调并应用。")
		return 0
	}
	assignments := make([]hrun.GroupAssignment, 0, len(res.Suggestions))
	for _, s := range res.Suggestions {
		assignments = append(assignments, hrun.GroupAssignment{
			ProjectID: s.ProjectID,
			GroupName: s.SuggestedGroup,
		})
	}
	summary, err := store.ApplyProjectGroups(assignments)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("\n已应用智能分组：新建分组 %d 个，归类主项目 %d 个（子项目已同步继承）。\n", summary.CreatedGroups, summary.UpdatedProjects)
	return 0
}

func runTagCLI(args []string) int {
	fs := flag.NewFlagSet("tag", flag.ContinueOnError)
	autoDetect := fs.Bool("auto", false, "根据本机项目文件自动识别技术栈与多端标签")
	apply := fs.Bool("apply", false, "配合 --auto 直接写入识别出的标签")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	store, err := openDefaultStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer store.Close()

	if *autoDetect {
		report, err := store.AutoTagProjects(*apply)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if len(report.Items) == 0 {
			fmt.Println("没有新的标签可自动补充。")
			return 0
		}
		for _, item := range report.Items {
			fmt.Printf("  %-30s +%s\n", item.ProjectSlug, strings.Join(item.AddedTags, ", "))
		}
		if *apply {
			fmt.Printf("\n已自动打标：%d 个项目新增 %d 条标签关联。\n", report.UpdatedProjects, report.AddedLinks)
		} else {
			fmt.Printf("\n以上为预览（%d 个项目可补充 %d 条标签）。加 --apply 立即写入：\n  hrun tag --auto --apply\n", report.UpdatedProjects, report.AddedLinks)
		}
		return 0
	}

	rest := fs.Args()
	if len(rest) == 0 {
		snap, err := store.Snapshot()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if len(snap.Tags) == 0 {
			fmt.Println("暂无标签。可运行 `hrun tag --auto --apply` 自动识别技术栈标签，或在 Web 工作台添加。")
			return 0
		}
		counts := map[string]int{}
		for _, p := range snap.Projects {
			for _, tg := range p.Tags {
				counts[tg]++
			}
		}
		for _, tg := range snap.Tags {
			fmt.Printf("  #%-20s (%d)\n", tg.Name, counts[tg.Name])
		}
		return 0
	}

	if len(rest) == 2 {
		proj, err := store.FindProjectBySlug(rest[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		rawTags := strings.Split(rest[1], ",")
		finalTags, err := store.AddProjectTags(proj.ID, rawTags)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("已为 %s 更新标签：%s\n", proj.Slug, strings.Join(finalTags, ", "))
		return 0
	}

	fmt.Fprintln(os.Stderr, "用法：hrun tag | hrun tag --auto [--apply] | hrun tag <项目别名> <标签1,标签2>")
	return 2
}

func runEnrichCLI(args []string) int {
	fs := flag.NewFlagSet("enrich", flag.ContinueOnError)
	overwrite := fs.Bool("all", false, "重新提取所有项目简介（默认仅补充空白项）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	store, err := openDefaultStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer store.Close()

	summary, err := hrun.EnrichProjectDescriptions(context.Background(), store, 0, *overwrite)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("简介提取完成：检查 %d 个项目，更新 %d 条项目简介。\n", summary.Scanned, summary.Updated)
	return 0
}

func runStarCLI(args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "用法：hrun star <项目别名> <0-5>")
		return 2
	}
	stars, err := strconv.Atoi(args[1])
	if err != nil || stars < 0 || stars > 5 {
		fmt.Fprintln(os.Stderr, "星级必须是 0 到 5 之间的整数")
		return 2
	}
	store, err := openDefaultStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer store.Close()
	proj, err := store.FindProjectBySlug(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	updated, err := store.PatchProjectMeta(proj.ID, &stars, nil, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if updated.Priority == 0 {
		fmt.Printf("已清除 %s 的重要度星级。\n", updated.Slug)
	} else {
		fmt.Printf("已将 %s 设为 %s（%d 星）。\n", updated.Slug, strings.Repeat("★", updated.Priority), updated.Priority)
	}
	return 0
}

func runStatusCLI(args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "用法：hrun status <项目别名> <active|archived|deprecated>")
		return 2
	}
	st := hrun.NormalizeProjectStatus(args[1])
	if st == "" {
		fmt.Fprintln(os.Stderr, "状态必须是 active、archived 或 deprecated")
		return 2
	}
	store, err := openDefaultStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer store.Close()
	proj, err := store.FindProjectBySlug(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	updated, err := store.PatchProjectMeta(proj.ID, nil, &st, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("已将 %s 状态设为 %s。\n", updated.Slug, updated.Status)
	return 0
}

func main() {
	if filepath.Base(os.Args[0]) == "hrun-web" {
		os.Exit(hrun.RunWeb(os.Args[1:]))
	}
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "web":
			os.Exit(hrun.RunWeb(args[1:]))
		case "mcp":
			os.Exit(runMCPCLI(args[1:]))
		case "scan":
			os.Exit(runScanCLI(args[1:]))
		case "align":
			os.Exit(runAlignCLI(args[1:]))
		case "group":
			os.Exit(runGroupCLI(args[1:]))
		case "tag":
			os.Exit(runTagCLI(args[1:]))
		case "enrich":
			os.Exit(runEnrichCLI(args[1:]))
		case "star":
			os.Exit(runStarCLI(args[1:]))
		case "status":
			os.Exit(runStatusCLI(args[1:]))
		case "version", "-v", "--version":
			fmt.Println("hrun " + hrun.Version)
			return
		}
	}

	hostOverride := os.Getenv("HRUN_HOST")
	harnessOverride := os.Getenv("HRUN_HARNESS")
	proxyOverride := os.Getenv("HRUN_PROXY")
	tagFilter := ""
	pathOverride := ""
	listOnly := false

	positional := []string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help":
			usage()
			return
		case arg == "-l" || arg == "--list":
			listOnly = true
		case arg == "-H" || arg == "--host":
			if i+1 >= len(args) || args[i+1] == "" {
				fmt.Fprintf(os.Stderr, "%s 需要指定端或 SSH 主机。\n", arg)
				os.Exit(1)
			}
			i++
			hostOverride = args[i]
		case strings.HasPrefix(arg, "--host="):
			hostOverride = strings.TrimPrefix(arg, "--host=")
		case arg == "-a" || arg == "--harness":
			if i+1 >= len(args) || args[i+1] == "" {
				fmt.Fprintf(os.Stderr, "%s 需要指定 Harness。\n", arg)
				os.Exit(1)
			}
			i++
			harnessOverride = args[i]
		case strings.HasPrefix(arg, "--harness="):
			harnessOverride = strings.TrimPrefix(arg, "--harness=")
		case arg == "-p" || arg == "--proxy":
			if i+1 >= len(args) || args[i+1] == "" {
				fmt.Fprintf(os.Stderr, "%s 需要指定代理策略或方案名。\n", arg)
				os.Exit(1)
			}
			i++
			proxyOverride = args[i]
		case strings.HasPrefix(arg, "--proxy="):
			proxyOverride = strings.TrimPrefix(arg, "--proxy=")
		case arg == "-t" || arg == "--tag":
			if i+1 >= len(args) || args[i+1] == "" {
				fmt.Fprintf(os.Stderr, "%s 需要指定标签名。\n", arg)
				os.Exit(1)
			}
			i++
			tagFilter = args[i]
			listOnly = true
		case strings.HasPrefix(arg, "--tag="):
			tagFilter = strings.TrimPrefix(arg, "--tag=")
			listOnly = true
		case arg == "--path":
			if i+1 >= len(args) || args[i+1] == "" {
				fmt.Fprintln(os.Stderr, "--path 需要指定绝对路径。")
				os.Exit(1)
			}
			i++
			pathOverride = args[i]
		case strings.HasPrefix(arg, "--path="):
			pathOverride = strings.TrimPrefix(arg, "--path=")
		case arg == "--":
			positional = append(positional, args[i+1:]...)
			i = len(args)
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(os.Stderr, "未知选项：%s\n", arg)
			usage()
			os.Exit(1)
		default:
			positional = append(positional, arg)
		}
	}

	if len(positional) > 1 {
		fmt.Fprintln(os.Stderr, "只能指定一个项目别名或绝对路径。")
		usage()
		os.Exit(1)
	}

	store, err := openDefaultStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer store.Close()

	snap, err := store.Snapshot()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	if listOnly {
		printProjects(snap, tagFilter)
		return
	}

	var target hrun.LaunchTarget
	var launchedProjectID int64
	if len(positional) == 1 && strings.HasPrefix(positional[0], "/") {
		// Direct path launch
		dirPath := positional[0]
		var host hrun.Host
		if hostOverride != "" {
			if found, err := store.FindHostByQuery(hostOverride); err == nil {
				host = found
			} else if strings.EqualFold(hostOverride, "local") {
				host = hrun.Host{Name: "本机 Mac", Kind: hrun.HostKindLocal, Destination: hrun.HostKindLocal}
			} else {
				host = hrun.Host{Name: hostOverride, Kind: hrun.HostKindSSH, Destination: hostOverride}
			}
		} else {
			if localHost, err := store.GetLocalHost(); err == nil {
				host = localHost
			} else {
				host = hrun.Host{Name: "本机 Mac", Kind: hrun.HostKindLocal, Destination: hrun.HostKindLocal}
			}
		}
		harness := snap.DefaultHarness
		if harnessOverride != "" {
			harness, err = store.NormalizeHarnessAlias(harnessOverride)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		base := filepath.Base(strings.TrimRight(dirPath, "/"))
		target = hrun.LaunchTarget{
			ProjectName: base,
			ProjectSlug: base,
			Host:        host,
			Path:        dirPath,
			Harness:     harness,
		}
	} else if len(positional) == 1 {
		// Resolve project slug (optionally slug@host)
		rawArg := positional[0]
		slug := rawArg
		inlineHost := ""
		if at := strings.LastIndex(rawArg, "@"); at > 0 {
			slug = rawArg[:at]
			inlineHost = rawArg[at+1:]
		}
		if inlineHost != "" {
			hostOverride = inlineHost
		}
		project, err := store.FindProjectBySlug(slug)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			fmt.Fprintln(os.Stderr, "可用项目：")
			printProjects(snap)
			os.Exit(1)
		}
		hostByID := map[int64]hrun.Host{}
		for _, h := range snap.Hosts {
			hostByID[h.ID] = h
		}
		var chosenLoc hrun.ProjectLocation
		var chosenHost hrun.Host
		matched := false
		if hostOverride != "" {
			if targetHost, herr := store.FindHostByQuery(hostOverride); herr == nil {
				for _, loc := range project.Locations {
					if loc.HostID == targetHost.ID && (pathOverride == "" || loc.Path == pathOverride) {
						chosenLoc = loc
						chosenHost = targetHost
						matched = true
						break
					}
				}
				if !matched {
					// Allow ad-hoc override to another configured host using default project path.
					chosenLoc = project.Locations[0]
					if pathOverride != "" {
						chosenLoc.Path = pathOverride
					}
					chosenHost = targetHost
					matched = true
				}
			} else {
				chosenLoc = project.Locations[0]
				if pathOverride != "" {
					chosenLoc.Path = pathOverride
				}
				chosenHost = hrun.Host{Name: hostOverride, Kind: hrun.HostKindSSH, Destination: hostOverride}
				matched = true
			}
		}
		if !matched {
			if pathOverride != "" {
				for _, loc := range project.Locations {
					if loc.Path == pathOverride {
						chosenLoc = loc
						chosenHost = hostByID[loc.HostID]
						matched = true
						break
					}
				}
			}
		}
		if !matched && project.DefaultHostID != nil {
			for _, loc := range project.Locations {
				if loc.HostID == *project.DefaultHostID {
					chosenLoc = loc
					chosenHost = hostByID[loc.HostID]
					matched = true
					break
				}
			}
		}
		if !matched {
			chosenLoc = project.Locations[0]
			chosenHost = hostByID[chosenLoc.HostID]
		}
		harness := project.DefaultHarness
		if chosenLoc.HarnessOverride != "" {
			harness = chosenLoc.HarnessOverride
		}
		if harnessOverride != "" {
			harness, err = store.NormalizeHarnessAlias(harnessOverride)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		launchedProjectID = project.ID
		target = hrun.LaunchTarget{
			ProjectName: project.Name,
			ProjectSlug: project.Slug,
			Host:        chosenHost,
			Path:        chosenLoc.Path,
			Harness:     harness,
		}
	} else {
		project, loc, host, ok := chooseInteractively(store, snap)
		if !ok {
			return
		}
		launchedProjectID = project.ID
		harness := project.DefaultHarness
		if loc.HarnessOverride != "" {
			harness = loc.HarnessOverride
		}
		if harnessOverride != "" {
			harness, err = store.NormalizeHarnessAlias(harnessOverride)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		target = hrun.LaunchTarget{
			ProjectName: project.Name,
			ProjectSlug: project.Slug,
			Host:        host,
			Path:        loc.Path,
			Harness:     harness,
		}
	}

	if hcmd, err := store.ResolveHarnessCommand(target.Harness); err == nil {
		target.HarnessCmd = hcmd
	}
	target.LocalMux = store.LocalMux()
	target.TmuxMouse = store.TmuxMouse()
	if err := hrun.PopulateTargetProxy(store, &target, proxyOverride); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if launchedProjectID > 0 && os.Getenv("HRUN_NO_LOG") != "1" {
		store.RecordLaunch(launchedProjectID, target.Host.ID, target.Harness, "cli")
	}
	if err := hrun.RunSession(target); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runAlignCLI(args []string) int {
	fs := flag.NewFlagSet("align", flag.ContinueOnError)
	fromQuery := fs.String("from", "", "基准主机名或 SSH 地址（默认：本机）")
	toQuery := fs.String("to", "", "目标主机名或 SSH 地址（默认：首个远端 SSH 主机）")
	refRoot := fs.String("ref-root", "", "临时覆盖基准主机标准代码根目录")
	targetRoot := fs.String("target-root", "", "临时覆盖目标主机标准代码根目录")
	apply := fs.Bool("apply", false, "实际执行可对齐项的目录移动并更新数据库")
	noLive := fs.Bool("no-live", false, "跳过远端磁盘与活跃会话预检（仅静态比对）")
	forceActive := fs.Bool("force-active", false, "允许移动含活跃会话的目录（需配合 --apply）")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	store, err := openDefaultStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer store.Close()

	hosts, err := store.ListHosts()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(hosts) < 2 {
		fmt.Fprintln(os.Stderr, "至少需要配置 2 台主机才能进行跨机目录对齐。")
		return 1
	}

	var refHost, targetHost hrun.Host
	if strings.TrimSpace(*fromQuery) != "" {
		refHost, err = store.FindHostByQuery(*fromQuery)
		if err != nil {
			fmt.Fprintf(os.Stderr, "未找到基准主机 %q: %v\n", *fromQuery, err)
			return 1
		}
	} else {
		refHost = hosts[0]
		for _, h := range hosts {
			if h.Kind == hrun.HostKindLocal {
				refHost = h
				break
			}
		}
	}

	if strings.TrimSpace(*toQuery) != "" {
		targetHost, err = store.FindHostByQuery(*toQuery)
		if err != nil {
			fmt.Fprintf(os.Stderr, "未找到目标主机 %q: %v\n", *toQuery, err)
			return 1
		}
	} else {
		for _, h := range hosts {
			if h.ID != refHost.ID {
				targetHost = h
				break
			}
		}
	}

	plan, err := hrun.BuildAlignPlan(context.Background(), store, hrun.AlignPlanRequest{
		RefHostID:          refHost.ID,
		TargetHostID:       targetHost.ID,
		RefRootOverride:    strings.TrimSpace(*refRoot),
		TargetRootOverride: strings.TrimSpace(*targetRoot),
		CheckLive:          !*noLive,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	fmt.Printf("跨机目录对齐计划\n")
	fmt.Printf("  基准主机: %s (%s)\n", plan.RefHost.HostName, plan.RefHost.StandardRoot)
	fmt.Printf("  目标主机: %s (%s)\n", plan.TargetHost.HostName, plan.TargetHost.StandardRoot)
	if plan.DiskCheckError != "" {
		fmt.Printf("  预检警告: %s\n", plan.DiskCheckError)
	}
	fmt.Printf("  统计: 可对齐 %d · 活跃会话警告 %d · 冲突/跳过 %d · 已一致 %d · 仅%s %d · 仅%s %d\n\n",
		plan.ReadyCount, plan.WarningCount, plan.BlockedCount, plan.AlignedCount,
		plan.RefHost.HostName, plan.RefOnlyCount, plan.TargetHost.HostName, plan.TargetOnlyCount)

	if len(plan.Items) == 0 {
		if plan.AlignedCount > 0 {
			fmt.Printf("✓ 两台主机的 %d 个共同项目目录结构已完全一致。\n", plan.AlignedCount)
		} else {
			fmt.Println("两台主机之间暂无共同项目。")
		}
		return 0
	}

	var execItems []hrun.AlignExecuteItemRequest
	for i, it := range plan.Items {
		fmt.Printf("[%d] %-24s  状态: %s", i+1, it.ProjectName, it.Status)
		if it.CaseOnlyRename {
			fmt.Print(" (仅大小写重命名)")
		}
		fmt.Println()
		fmt.Printf("    基准: %s  (相对: %s)\n", it.RefPath, it.RefRelPath)
		fmt.Printf("    迁移: %s -> %s\n", it.FromPath, it.ToPath)
		if len(it.CoveredChildren) > 0 {
			names := make([]string, 0, len(it.CoveredChildren))
			for _, ch := range it.CoveredChildren {
				names = append(names, ch.ProjectName)
			}
			fmt.Printf("    同步子项目 (%d): %s\n", len(names), strings.Join(names, ", "))
		}
		if it.StatusReason != "" {
			fmt.Printf("    说明: %s\n", it.StatusReason)
		}
		if it.Status == hrun.AlignStatusReady || (*forceActive && it.Status == hrun.AlignStatusActiveSession) {
			execItems = append(execItems, hrun.AlignExecuteItemRequest{
				ProjectID:      it.ProjectID,
				LocationID:     it.LocationID,
				FromPath:       it.FromPath,
				ToPath:         it.ToPath,
				CaseOnlyRename: it.CaseOnlyRename,
			})
		}
	}

	if !*apply {
		fmt.Printf("\n当前为预览模式（未修改磁盘）。如需执行上述 %d 项可对齐移动，请追加 --apply。\n", len(execItems))
		return 0
	}
	if len(execItems) == 0 {
		fmt.Println("\n没有可自动执行的对齐项。")
		return 0
	}

	res, err := hrun.ExecuteAlignPlan(context.Background(), store, hrun.AlignExecuteRequest{
		RefHostID:    refHost.ID,
		TargetHostID: targetHost.ID,
		ForceActive:  *forceActive,
		Items:        execItems,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("\n执行完成：成功 %d · 失败 %d · 更新数据库路径 %d 条\n", res.Succeeded, res.Failed, res.UpdatedLocations)
	for _, r := range res.Results {
		if r.OK {
			fmt.Printf("  ✓ %s -> %s (更新 %d 条路径)\n", r.ProjectName, r.ToPath, r.UpdatedLocations)
		} else {
			fmt.Printf("  ✕ %s: %s\n", r.ProjectName, r.Error)
		}
	}
	if res.Failed > 0 {
		return 1
	}
	return 0
}

func runMCPCLI(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	readOnly := fs.Bool("read-only", false, "仅暴露只读查询类 MCP 工具，禁止修改文件、目录或会话")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	store, err := openDefaultStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer store.Close()

	exe, _ := os.Executable()
	srv := hrun.NewMCPServer(hrun.MCPServerOptions{
		Store:    store,
		HRunBin:  exe,
		ReadOnly: *readOnly,
	})
	defer srv.Close()
	if err := srv.ServeStdio(context.Background(), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
