package hrun

import (
	"net/http"
	"path/filepath"
	"sort"
	"strings"
)

const (
	GroupStrategySmart = "smart"
	GroupStrategyRoot  = "root"
	GroupStrategyGit   = "git"
)

type GroupSuggestion struct {
	ProjectID        int64  `json:"projectId"`
	ProjectSlug      string `json:"projectSlug"`
	ProjectName      string `json:"projectName"`
	CurrentGroupID   *int64 `json:"currentGroupId"`
	CurrentGroupName string `json:"currentGroupName"`
	SuggestedGroup   string `json:"suggestedGroup"`
	Reason           string `json:"reason"`
}

type GroupBucketSummary struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type GroupSuggestResult struct {
	Strategy    string               `json:"strategy"`
	Groups      []GroupBucketSummary `json:"groups"`
	Suggestions []GroupSuggestion    `json:"suggestions"`
}

type GroupAssignment struct {
	ProjectID int64  `json:"projectId"`
	GroupName string `json:"groupName"`
}

type GroupApplySummary struct {
	CreatedGroups   int `json:"createdGroups"`
	UpdatedProjects int `json:"updatedProjects"`
}

func containsAnyToken(text string, tokens []string) (string, bool) {
	lower := strings.ToLower(text)
	for _, tok := range tokens {
		if strings.Contains(lower, tok) {
			return tok, true
		}
	}
	return "", false
}

func classifyProjectSmart(p Project, children []Project, hosts map[int64]Host) (string, string) {
	// Collect paths, git keys, and names across parent + children.
	allPaths := make([]string, 0, len(p.Locations))
	for _, loc := range p.Locations {
		allPaths = append(allPaths, loc.Path)
	}
	allGitKeys := []string{}
	if p.GitKey != "" {
		allGitKeys = append(allGitKeys, p.GitKey)
	}
	childNames := make([]string, 0, len(children))
	for _, c := range children {
		childNames = append(childNames, c.Name, c.Slug)
		if c.GitKey != "" {
			allGitKeys = append(allGitKeys, c.GitKey)
		}
	}

	nameSlug := strings.ToLower(p.Slug + " " + p.Name)
	combinedText := strings.ToLower(p.Slug + " " + p.Name + " " + strings.Join(childNames, " "))
	pathsJoined := strings.ToLower(strings.Join(allPaths, " "))
	gitJoined := strings.ToLower(strings.Join(allGitKeys, " "))

	// 1. Personal / side-project workspace folder
	if strings.Contains(pathsJoined, "/personal/") || strings.Contains(pathsJoined, "/side-projects/") || strings.Contains(pathsJoined, "/playground/") {
		return "个人与实验项目", "位于个人/实验项目目录"
	}

	// 2. AI & Agent projects
	if tok, ok := containsAnyToken(nameSlug, []string{
		"agent", "ai.", "ai-", "llm", "claude", "kimi", "mcp", "skill", "openai", "copilot", "rag", "prompt", "eval",
	}); ok {
		return "AI 与 Agent", "匹配 AI / Agent 关键词（" + tok + "）"
	}

	// 3. Developer Tools & Infrastructure
	if _, ok := containsAnyToken(nameSlug, []string{
		"hrun", "tool", "infra", "deploy", "ops", "shell", "ssh", "docker", "k8s", "helm", "terraform", "util", "cli", "sdk",
	}); ok {
		return "工具与基建", "匹配工具 / 运维基建特征"
	}

	// 4. Private / Corporate Git & Business Systems
	hasPrivateGit := false
	privateHost := ""
	for _, gk := range allGitKeys {
		hostPart := strings.SplitN(gk, "/", 2)[0]
		if hostPart != "" && hostPart != "github.com" && hostPart != "gitlab.com" && hostPart != "gitee.com" && hostPart != "bitbucket.org" {
			hasPrivateGit = true
			privateHost = hostPart
			break
		}
	}
	if hasPrivateGit {
		return "企业与业务", "关联私有 Git 仓（" + privateHost + "）"
	}
	if tok, ok := containsAnyToken(nameSlug, []string{
		"erp", "crm", "pms", "admin", "console", "portal", "billing", "auth", "gateway",
	}); ok {
		return "企业与业务", "匹配业务系统标识（" + tok + "）"
	}

	// 5. Open Source, Languages & Learning / Experiments
	if tok, ok := containsAnyToken(combinedText, []string{
		"opensource", "github", "golang", "nodejs", "python", "rust", "labs", "best-practice", "course", "demo", "example", "starter", "template",
	}); ok {
		return "开源与技术研究", "匹配语言 / 开源实验（" + tok + "）"
	}
	if strings.Contains(gitJoined, "github.com/") {
		return "开源与技术研究", "关联 GitHub 公开仓库"
	}

	// 6. Multi-host active fallback vs Archive/Misc
	hostSet := map[int64]bool{}
	for _, loc := range p.Locations {
		hostSet[loc.HostID] = true
	}
	if len(hostSet) >= 2 {
		return "核心产品线", "同时在多台机器同步活跃"
	}
	// Check if hosted on remote server only -> likely active remote workspace
	for _, loc := range p.Locations {
		if h, ok := hosts[loc.HostID]; ok && h.Kind == HostKindSSH {
			return "远端工作区", "位于远端开发主机（" + h.Name + "）"
		}
	}
	return "实验与归档", "未命中特定业务特征，归入实验与归档"
}

func classifyProjectByRoot(p Project, hosts map[int64]Host) (string, string) {
	if len(p.Locations) == 0 {
		return "未分类", "无端路径"
	}
	// Prefer remote or first location parent folder name.
	loc := p.Locations[0]
	h := hosts[loc.HostID]
	parentDir := filepath.Dir(loc.Path)
	parentBase := filepath.Base(parentDir)
	grandBase := filepath.Base(filepath.Dir(parentDir))
	label := parentBase
	if strings.EqualFold(grandBase, "Documents") && (strings.EqualFold(parentBase, "Code") || strings.EqualFold(parentBase, "Codes") || strings.EqualFold(parentBase, "Projects")) {
		label = "Documents/" + parentBase
	}
	if h.Name != "" {
		return h.Name + " · " + label, "按父目录 " + parentDir
	}
	return label, "按父目录 " + parentDir
}

func classifyProjectByGit(p Project, children []Project) (string, string) {
	keys := []string{}
	if p.GitKey != "" {
		keys = append(keys, p.GitKey)
	}
	for _, c := range children {
		if c.GitKey != "" {
			keys = append(keys, c.GitKey)
		}
	}
	if len(keys) > 0 {
		parts := strings.Split(keys[0], "/")
		if len(parts) >= 2 {
			org := parts[0] + "/" + parts[1]
			return org, "按 Git 组织 " + org
		}
		return parts[0], "按 Git 域名 " + parts[0]
	}
	hostSet := map[int64]bool{}
	for _, loc := range p.Locations {
		hostSet[loc.HostID] = true
	}
	if len(hostSet) >= 2 {
		return "跨机本地目录", "多端存在但尚未绑定 Git 远端"
	}
	return "本地未绑定 Git", "暂无 Git 远端地址"
}

func (s *Store) SuggestProjectGroups(strategy string, onlyUngrouped bool) (GroupSuggestResult, error) {
	switch strings.ToLower(strings.TrimSpace(strategy)) {
	case "", GroupStrategySmart:
		strategy = GroupStrategySmart
	case GroupStrategyRoot:
		strategy = GroupStrategyRoot
	case GroupStrategyGit:
		strategy = GroupStrategyGit
	default:
		return GroupSuggestResult{}, NewAPIError(http.StatusBadRequest, "分组策略必须是 smart、root 或 git")
	}

	snap, err := s.Snapshot()
	if err != nil {
		return GroupSuggestResult{}, err
	}
	hostByID := map[int64]Host{}
	for _, h := range snap.Hosts {
		hostByID[h.ID] = h
	}
	groupNameByID := map[int64]string{}
	for _, g := range snap.Groups {
		groupNameByID[g.ID] = g.Name
	}
	childrenByParent := map[int64][]Project{}
	topProjects := []Project{}
	for _, p := range snap.Projects {
		if p.ParentID != nil {
			childrenByParent[*p.ParentID] = append(childrenByParent[*p.ParentID], p)
		} else {
			topProjects = append(topProjects, p)
		}
	}
	var collectDescendants func(pid int64) []Project
	collectDescendants = func(pid int64) []Project {
		direct := childrenByParent[pid]
		if len(direct) == 0 {
			return nil
		}
		out := make([]Project, 0, len(direct))
		for _, c := range direct {
			out = append(out, c)
			out = append(out, collectDescendants(c.ID)...)
		}
		return out
	}

	bucketCounts := map[string]int{}
	suggestions := []GroupSuggestion{}

	for _, p := range topProjects {
		if onlyUngrouped && p.GroupID != nil {
			continue
		}
		descendants := collectDescendants(p.ID)
		var groupName, reason string
		switch strategy {
		case GroupStrategyRoot:
			groupName, reason = classifyProjectByRoot(p, hostByID)
		case GroupStrategyGit:
			groupName, reason = classifyProjectByGit(p, descendants)
		default:
			groupName, reason = classifyProjectSmart(p, descendants, hostByID)
		}
		curName := ""
		if p.GroupID != nil {
			curName = groupNameByID[*p.GroupID]
		}
		bucketCounts[groupName]++
		suggestions = append(suggestions, GroupSuggestion{
			ProjectID:        p.ID,
			ProjectSlug:      p.Slug,
			ProjectName:      p.Name,
			CurrentGroupID:   p.GroupID,
			CurrentGroupName: curName,
			SuggestedGroup:   groupName,
			Reason:           reason,
		})
	}

	buckets := make([]GroupBucketSummary, 0, len(bucketCounts))
	for name, cnt := range bucketCounts {
		buckets = append(buckets, GroupBucketSummary{Name: name, Count: cnt})
	}
	sort.Slice(buckets, func(i, j int) bool {
		if buckets[i].Count != buckets[j].Count {
			return buckets[i].Count > buckets[j].Count
		}
		return buckets[i].Name < buckets[j].Name
	})

	sort.Slice(suggestions, func(i, j int) bool {
		if suggestions[i].SuggestedGroup != suggestions[j].SuggestedGroup {
			return suggestions[i].SuggestedGroup < suggestions[j].SuggestedGroup
		}
		return strings.ToLower(suggestions[i].ProjectSlug) < strings.ToLower(suggestions[j].ProjectSlug)
	})

	return GroupSuggestResult{
		Strategy:    strategy,
		Groups:      buckets,
		Suggestions: suggestions,
	}, nil
}

func (s *Store) ApplyProjectGroups(assignments []GroupAssignment) (GroupApplySummary, error) {
	if len(assignments) == 0 {
		return GroupApplySummary{}, nil
	}
	existingGroups, err := s.ListGroups()
	if err != nil {
		return GroupApplySummary{}, err
	}
	groupIDByLower := map[string]int64{}
	for _, g := range existingGroups {
		groupIDByLower[strings.ToLower(g.Name)] = g.ID
	}

	tx, err := s.db.Begin()
	if err != nil {
		return GroupApplySummary{}, err
	}
	defer tx.Rollback()

	var summary GroupApplySummary
	for _, a := range assignments {
		if a.ProjectID <= 0 {
			continue
		}
		gName := strings.TrimSpace(a.GroupName)
		var targetGroupID any
		if gName != "" {
			key := strings.ToLower(gName)
			gid, ok := groupIDByLower[key]
			if !ok {
				res, err := tx.Exec("INSERT INTO project_groups (name) VALUES (?)", gName)
				if err != nil {
					return summary, err
				}
				gid, err = res.LastInsertId()
				if err != nil {
					return summary, err
				}
				groupIDByLower[key] = gid
				summary.CreatedGroups++
			}
			targetGroupID = gid
		}
		res, err := tx.Exec(
			"UPDATE projects SET group_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND parent_id IS NULL",
			targetGroupID, a.ProjectID,
		)
		if err != nil {
			return summary, err
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			summary.UpdatedProjects++
			// Keep all descendants in sync with parent group.
			if _, err := tx.Exec(`
				WITH RECURSIVE desc_ids(id) AS (
					SELECT id FROM projects WHERE parent_id = ?
					UNION ALL
					SELECT p.id FROM projects p JOIN desc_ids d ON p.parent_id = d.id
				)
				UPDATE projects SET group_id = ?, updated_at = CURRENT_TIMESTAMP
				WHERE id IN (SELECT id FROM desc_ids)
			`, a.ProjectID, targetGroupID); err != nil {
				return summary, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return summary, err
	}
	return summary, nil
}
