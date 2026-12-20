package hrun

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type AnalyticsOverview struct {
	TotalProjects      int `json:"totalProjects"`
	TopProjects        int `json:"topProjects"`
	SubProjects        int `json:"subProjects"`
	TotalHosts         int `json:"totalHosts"`
	TotalGroups        int `json:"totalGroups"`
	TotalTags          int `json:"totalTags"`
	MultiHostProjects  int `json:"multiHostProjects"`
	SingleHostProjects int `json:"singleHostProjects"`
	WithGitCount       int `json:"withGitCount"`
	MissingGitCount    int `json:"missingGitCount"`
	WithDescCount      int `json:"withDescCount"`
	MissingDescCount   int `json:"missingDescCount"`
	TaggedCount        int `json:"taggedCount"`
	StarredCount       int `json:"starredCount"`
	HighPriorityCount  int `json:"highPriorityCount"`
	ActiveCount        int `json:"activeCount"`
	ArchivedCount      int `json:"archivedCount"`
	DeprecatedCount    int `json:"deprecatedCount"`
	UngroupedCount     int `json:"ungroupedCount"`
	TotalLaunches      int `json:"totalLaunches"`
	LaunchesLast7d     int `json:"launchesLast7d"`
}

type HostStat struct {
	HostID       int64  `json:"hostId"`
	HostName     string `json:"hostName"`
	Kind         string `json:"kind"`
	ProjectCount int    `json:"projectCount"`
	TopCount     int    `json:"topCount"`
	SubCount     int    `json:"subCount"`
	LaunchCount  int    `json:"launchCount"`
}

type GroupStat struct {
	GroupID          *int64 `json:"groupId"`
	GroupName        string `json:"groupName"`
	TopCount         int    `json:"topCount"`
	SubCount         int    `json:"subCount"`
	TotalCount       int    `json:"totalCount"`
	MultiHostCnt     int    `json:"multiHostCount"`
	WithGitCount     int    `json:"withGitCount"`
	GitEligibleCount int    `json:"gitEligibleCount"`
	WithDescCount    int    `json:"withDescCount"`
	StarredCount     int    `json:"starredCount"`
	DeprecatedCount  int    `json:"deprecatedCount"`
}

type HarnessStat struct {
	Harness      string `json:"harness"`
	ProjectCount int    `json:"projectCount"`
	LaunchCount  int    `json:"launchCount"`
}

type TagStat struct {
	TagID        int64  `json:"tagId"`
	TagName      string `json:"tagName"`
	Color        string `json:"color"`
	ProjectCount int    `json:"projectCount"`
}

type GitProviderStat struct {
	Provider     string `json:"provider"`
	ProjectCount int    `json:"projectCount"`
}

type PriorityStat struct {
	Priority     int `json:"priority"`
	ProjectCount int `json:"projectCount"`
}

type StatusStat struct {
	Status       string `json:"status"`
	ProjectCount int    `json:"projectCount"`
}

type ProjectAuditItem struct {
	ID         int64    `json:"id"`
	Slug       string   `json:"slug"`
	Name       string   `json:"name"`
	IsSub      bool     `json:"isSub"`
	Priority   int      `json:"priority"`
	Status     string   `json:"status"`
	HostNames  []string `json:"hostNames"`
	GitURL     string   `json:"gitUrl"`
	LaunchCnt  int      `json:"launchCount"`
	LastLaunch string   `json:"lastLaunch,omitempty"`
}

type DailyLaunchPoint struct {
	Date  string `json:"date"`
	Count int    `json:"count"`
}

type RecentLaunchEvent struct {
	ID          int64  `json:"id"`
	ProjectID   int64  `json:"projectId"`
	ProjectSlug string `json:"projectSlug"`
	ProjectName string `json:"projectName"`
	HostName    string `json:"hostName"`
	Harness     string `json:"harness"`
	Source      string `json:"source"`
	LaunchedAt  string `json:"launchedAt"`
}

type AdvisorHostCount struct {
	HostID   int64  `json:"hostId"`
	HostName string `json:"hostName"`
	Kind     string `json:"kind"`
	Count    int    `json:"count"`
}

type AdvisorHostCommand struct {
	HostID   int64  `json:"hostId"`
	HostName string `json:"hostName"`
	Kind     string `json:"kind"`
	Count    int    `json:"count"`
	Command  string `json:"command"`
}

type WorkspaceRecommendation struct {
	Code         string               `json:"code"`     // "icloud_protected" | "single_host_no_git" | "cross_host_path_drift" | "fragmented_roots" | "duplicate_host_paths" | "unorganized_assets" | "deprecated_cleanup"
	Severity     string               `json:"severity"` // "high" | "medium" | "low"
	Count        int                  `json:"count"`
	Summary      string               `json:"summary,omitempty"`
	Command      string               `json:"command,omitempty"`
	HostCounts   []AdvisorHostCount   `json:"hostCounts,omitempty"`
	HostCommands []AdvisorHostCommand `json:"hostCommands,omitempty"`
	Items        []ProjectAuditItem   `json:"items,omitempty"`
}

type AnalyticsReport struct {
	Overview        AnalyticsOverview         `json:"overview"`
	ByHost          []HostStat                `json:"byHost"`
	ByGroup         []GroupStat               `json:"byGroup"`
	ByHarness       []HarnessStat             `json:"byHarness"`
	ByTag           []TagStat                 `json:"byTag"`
	ByPriority      []PriorityStat            `json:"byPriority"`
	ByStatus        []StatusStat              `json:"byStatus"`
	ByGitProvider   []GitProviderStat         `json:"byGitProvider"`
	MultiHostList   []ProjectAuditItem        `json:"multiHostList"`
	StarredList     []ProjectAuditItem        `json:"starredList"`
	MissingGitList  []ProjectAuditItem        `json:"missingGitList"`
	MissingDescList []ProjectAuditItem        `json:"missingDescList"`
	ArchivedList    []ProjectAuditItem        `json:"archivedList"`
	DeprecatedList  []ProjectAuditItem        `json:"deprecatedList"`
	TopLaunched     []ProjectAuditItem        `json:"topLaunched"`
	DailyTrend      []DailyLaunchPoint        `json:"dailyTrend"`
	RecentLaunches  []RecentLaunchEvent       `json:"recentLaunches"`
	Recommendations []WorkspaceRecommendation `json:"recommendations"`
}

type ProjectLaunchRecency struct {
	LastLaunchedAt string
	LaunchCount    int
}

// LaunchRecencyMap returns last launch timestamp and count per project ID for CLI smart sorting.
func (s *Store) LaunchRecencyMap() map[int64]ProjectLaunchRecency {
	out := map[int64]ProjectLaunchRecency{}
	if s == nil || s.db == nil {
		return out
	}
	rows, err := s.db.Query(`
		SELECT project_id, MAX(launched_at), COUNT(*)
		FROM launch_logs
		WHERE project_id IS NOT NULL AND project_id > 0
		GROUP BY project_id
	`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var pid int64
		var lastAt string
		var cnt int
		if rows.Scan(&pid, &lastAt, &cnt) == nil {
			out[pid] = ProjectLaunchRecency{LastLaunchedAt: lastAt, LaunchCount: cnt}
		}
	}
	return out
}

func (s *Store) RecordLaunch(projectID, hostID int64, harness, source string) {
	if projectID <= 0 {
		return
	}
	if source == "" {
		source = "web"
	}
	var hostVal any
	if hostID > 0 {
		hostVal = hostID
	}
	_, _ = s.db.Exec(
		"INSERT INTO launch_logs (project_id, host_id, harness, source) VALUES (?, ?, ?, ?)",
		projectID, hostVal, harness, source,
	)
}

func (s *Store) ComputeAnalytics() (AnalyticsReport, error) {
	snap, err := s.Snapshot()
	if err != nil {
		return AnalyticsReport{}, err
	}

	hostByID := map[int64]Host{}
	hostStatMap := map[int64]*HostStat{}
	for _, h := range snap.Hosts {
		hostByID[h.ID] = h
		hostStatMap[h.ID] = &HostStat{HostID: h.ID, HostName: h.Name, Kind: h.Kind}
	}

	groupStatMap := map[int64]*GroupStat{}
	for _, g := range snap.Groups {
		gid := g.ID
		groupStatMap[g.ID] = &GroupStat{GroupID: &gid, GroupName: g.Name}
	}
	ungroupedStat := &GroupStat{GroupID: nil, GroupName: "未分组"}

	harnessStatMap := map[string]*HarnessStat{}
	harnessOrder := make([]string, 0, len(snap.Harnesses))
	for _, hid := range snap.Harnesses {
		harnessStatMap[hid] = &HarnessStat{Harness: hid}
		harnessOrder = append(harnessOrder, hid)
	}
	ensureHarnessStat := func(h string) *HarnessStat {
		if h == "" {
			return nil
		}
		if hs, ok := harnessStatMap[h]; ok {
			return hs
		}
		hs := &HarnessStat{Harness: h}
		harnessStatMap[h] = hs
		harnessOrder = append(harnessOrder, h)
		return hs
	}

	projectByID := map[int64]Project{}
	overview := AnalyticsOverview{
		TotalProjects: len(snap.Projects),
		TotalHosts:    len(snap.Hosts),
		TotalGroups:   len(snap.Groups),
		TotalTags:     len(snap.Tags),
	}

	tagStatMap := map[string]*TagStat{}
	for _, tg := range snap.Tags {
		tagStatMap[tg.Name] = &TagStat{TagID: tg.ID, TagName: tg.Name, Color: tg.Color}
	}

	multiHostList := []ProjectAuditItem{}
	starredList := []ProjectAuditItem{}
	missingGitList := []ProjectAuditItem{}
	missingDescList := []ProjectAuditItem{}
	archivedList := []ProjectAuditItem{}
	deprecatedList := []ProjectAuditItem{}
	priorityCounts := map[int]int{}
	gitProviderMap := map[string]int{}

	// Track which ancestor projects have descendants with Git URLs so composite workspace folders aren't falsely flagged as missing Git.
	parentHasChildGit := map[int64]bool{}
	parentHasChildren := map[int64]bool{}
	for _, p := range snap.Projects {
		projectByID[p.ID] = p
	}
	for _, p := range snap.Projects {
		if p.ParentID != nil {
			parentHasChildren[*p.ParentID] = true
			if p.GitURL != "" {
				seenAnc := map[int64]bool{p.ID: true}
				cur := p.ParentID
				for cur != nil && !seenAnc[*cur] {
					seenAnc[*cur] = true
					parentHasChildGit[*cur] = true
					if anc, ok := projectByID[*cur]; ok {
						cur = anc.ParentID
					} else {
						break
					}
				}
			}
		}
	}

	for _, p := range snap.Projects {
		isSub := p.ParentID != nil
		if isSub {
			overview.SubProjects++
		} else {
			overview.TopProjects++
			if p.GroupID == nil {
				overview.UngroupedCount++
			}
		}

		// Group stats pointer
		var gs *GroupStat
		if p.GroupID != nil {
			gs = groupStatMap[*p.GroupID]
		} else {
			gs = ungroupedStat
		}
		if gs != nil {
			gs.TotalCount++
			if isSub {
				gs.SubCount++
			} else {
				gs.TopCount++
			}
		}

		// Harness stats
		if hs := ensureHarnessStat(p.DefaultHarness); hs != nil {
			hs.ProjectCount++
		}

		// Tag stats
		if len(p.Tags) > 0 {
			overview.TaggedCount++
		}
		for _, tagName := range p.Tags {
			if ts, ok := tagStatMap[tagName]; ok {
				ts.ProjectCount++
			}
		}

		// Host coverage
		seenHost := map[int64]bool{}
		hostNames := []string{}
		for _, loc := range p.Locations {
			if seenHost[loc.HostID] {
				continue
			}
			seenHost[loc.HostID] = true
			if hs, ok := hostStatMap[loc.HostID]; ok {
				hs.ProjectCount++
				if isSub {
					hs.SubCount++
				} else {
					hs.TopCount++
				}
				hostNames = append(hostNames, hs.HostName)
			}
		}

		if len(seenHost) >= 2 {
			overview.MultiHostProjects++
			if gs != nil {
				gs.MultiHostCnt++
			}
			multiHostList = append(multiHostList, ProjectAuditItem{
				ID:        p.ID,
				Slug:      p.Slug,
				Name:      p.Name,
				IsSub:     isSub,
				Priority:  p.Priority,
				Status:    p.Status,
				HostNames: hostNames,
				GitURL:    p.GitURL,
			})
		} else {
			overview.SingleHostProjects++
		}

		if p.GitURL != "" {
			overview.WithGitCount++
			if gs != nil {
				gs.WithGitCount++
				gs.GitEligibleCount++
			}
			provider := "other"
			if p.GitKey != "" {
				if idx := strings.Index(p.GitKey, "/"); idx > 0 {
					provider = p.GitKey[:idx]
				} else {
					provider = p.GitKey
				}
			}
			gitProviderMap[provider]++
		} else if !parentHasChildGit[p.ID] {
			overview.MissingGitCount++
			if gs != nil {
				gs.GitEligibleCount++
			}
			if len(missingGitList) < 30 {
				missingGitList = append(missingGitList, ProjectAuditItem{
					ID:        p.ID,
					Slug:      p.Slug,
					Name:      p.Name,
					IsSub:     isSub,
					HostNames: hostNames,
				})
			}
		}

		priorityCounts[p.Priority]++
		if p.Priority > 0 {
			overview.StarredCount++
			if gs != nil {
				gs.StarredCount++
			}
			if p.Priority >= 4 {
				overview.HighPriorityCount++
			}
			starredList = append(starredList, ProjectAuditItem{
				ID:        p.ID,
				Slug:      p.Slug,
				Name:      p.Name,
				IsSub:     isSub,
				Priority:  p.Priority,
				Status:    p.Status,
				HostNames: hostNames,
				GitURL:    p.GitURL,
			})
		}
		switch p.Status {
		case ProjectStatusArchived:
			overview.ArchivedCount++
			archivedList = append(archivedList, ProjectAuditItem{
				ID:        p.ID,
				Slug:      p.Slug,
				Name:      p.Name,
				IsSub:     isSub,
				Priority:  p.Priority,
				Status:    p.Status,
				HostNames: hostNames,
			})
		case ProjectStatusDeprecated:
			overview.DeprecatedCount++
			if gs != nil {
				gs.DeprecatedCount++
			}
			deprecatedList = append(deprecatedList, ProjectAuditItem{
				ID:        p.ID,
				Slug:      p.Slug,
				Name:      p.Name,
				IsSub:     isSub,
				Priority:  p.Priority,
				Status:    p.Status,
				HostNames: hostNames,
			})
		default:
			overview.ActiveCount++
		}

		if strings.TrimSpace(p.Description) != "" {
			overview.WithDescCount++
			if gs != nil {
				gs.WithDescCount++
			}
		} else {
			overview.MissingDescCount++
			if len(missingDescList) < 30 {
				missingDescList = append(missingDescList, ProjectAuditItem{
					ID:        p.ID,
					Slug:      p.Slug,
					Name:      p.Name,
					IsSub:     isSub,
					HostNames: hostNames,
				})
			}
		}
	}

	// Launch log aggregations (parse SQLite UTC timestamps into local timezone for accurate daily bucketing)
	launchByProject := map[int64]int{}
	lastLaunchByProject := map[int64]string{}
	dailyMap := map[string]int{}
	recentLaunches := []RecentLaunchEvent{}

	nowLocal := time.Now()
	cutoff7dTime := nowLocal.AddDate(0, 0, -7)
	parseLaunchTime := func(raw string) (time.Time, bool) {
		for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339, "2006-01-02T15:04:05Z"} {
			if parsed, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
				return parsed.In(time.Local), true
			}
		}
		return time.Time{}, false
	}

	rows, err := s.db.Query(`
		SELECT id, COALESCE(project_id, 0), COALESCE(host_id, 0), harness, source, launched_at
		FROM launch_logs
		ORDER BY id DESC
	`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var id, pid, hid int64
			var harness, source, launchedAt string
			if err := rows.Scan(&id, &pid, &hid, &harness, &source, &launchedAt); err != nil {
				continue
			}
			overview.TotalLaunches++
			displayTime := launchedAt
			if ts, ok := parseLaunchTime(launchedAt); ok {
				if !ts.Before(cutoff7dTime) {
					overview.LaunchesLast7d++
				}
				dailyMap[ts.Format("2006-01-02")]++
				displayTime = ts.Format("2006-01-02 15:04:05")
			} else {
				if launchedAt >= cutoff7dTime.UTC().Format("2006-01-02 15:04:05") {
					overview.LaunchesLast7d++
				}
				if len(launchedAt) >= 10 {
					dailyMap[launchedAt[:10]]++
				}
			}
			if hs, ok := hostStatMap[hid]; ok {
				hs.LaunchCount++
			}
			if hst := ensureHarnessStat(harness); hst != nil {
				hst.LaunchCount++
			}
			if pid > 0 {
				launchByProject[pid]++
				if _, ok := lastLaunchByProject[pid]; !ok {
					lastLaunchByProject[pid] = displayTime
				}
			}
			if len(recentLaunches) < 15 {
				p := projectByID[pid]
				h := hostByID[hid]
				recentLaunches = append(recentLaunches, RecentLaunchEvent{
					ID:          id,
					ProjectID:   pid,
					ProjectSlug: p.Slug,
					ProjectName: p.Name,
					HostName:    h.Name,
					Harness:     harness,
					Source:      source,
					LaunchedAt:  displayTime,
				})
			}
		}
	}

	// Build 14-day trend in local timezone
	dailyTrend := make([]DailyLaunchPoint, 0, 14)
	for i := 13; i >= 0; i-- {
		d := nowLocal.AddDate(0, 0, -i).Format("2006-01-02")
		dailyTrend = append(dailyTrend, DailyLaunchPoint{Date: d, Count: dailyMap[d]})
	}

	// Top launched projects
	topLaunched := []ProjectAuditItem{}
	for pid, cnt := range launchByProject {
		p, ok := projectByID[pid]
		if !ok {
			continue
		}
		topLaunched = append(topLaunched, ProjectAuditItem{
			ID:         p.ID,
			Slug:       p.Slug,
			Name:       p.Name,
			IsSub:      p.ParentID != nil,
			GitURL:     p.GitURL,
			LaunchCnt:  cnt,
			LastLaunch: lastLaunchByProject[pid],
		})
	}
	sort.Slice(topLaunched, func(i, j int) bool {
		if topLaunched[i].LaunchCnt != topLaunched[j].LaunchCnt {
			return topLaunched[i].LaunchCnt > topLaunched[j].LaunchCnt
		}
		return topLaunched[i].LastLaunch > topLaunched[j].LastLaunch
	})
	if len(topLaunched) > 10 {
		topLaunched = topLaunched[:10]
	}

	// Ordered slices
	byHost := make([]HostStat, 0, len(snap.Hosts))
	for _, h := range snap.Hosts {
		byHost = append(byHost, *hostStatMap[h.ID])
	}
	byGroup := make([]GroupStat, 0, len(snap.Groups)+1)
	for _, g := range snap.Groups {
		byGroup = append(byGroup, *groupStatMap[g.ID])
	}
	if ungroupedStat.TotalCount > 0 {
		byGroup = append(byGroup, *ungroupedStat)
	}
	byHarness := make([]HarnessStat, 0, len(harnessOrder))
	for _, hid := range harnessOrder {
		byHarness = append(byHarness, *harnessStatMap[hid])
	}
	byTag := make([]TagStat, 0, len(snap.Tags))
	for _, tg := range snap.Tags {
		if ts, ok := tagStatMap[tg.Name]; ok {
			byTag = append(byTag, *ts)
		}
	}
	sort.Slice(byTag, func(i, j int) bool {
		if byTag[i].ProjectCount != byTag[j].ProjectCount {
			return byTag[i].ProjectCount > byTag[j].ProjectCount
		}
		return byTag[i].TagName < byTag[j].TagName
	})

	byGitProvider := make([]GitProviderStat, 0, len(gitProviderMap))
	for prov, cnt := range gitProviderMap {
		byGitProvider = append(byGitProvider, GitProviderStat{Provider: prov, ProjectCount: cnt})
	}
	sort.Slice(byGitProvider, func(i, j int) bool {
		if byGitProvider[i].ProjectCount != byGitProvider[j].ProjectCount {
			return byGitProvider[i].ProjectCount > byGitProvider[j].ProjectCount
		}
		return byGitProvider[i].Provider < byGitProvider[j].Provider
	})

	byPriority := make([]PriorityStat, 0, 6)
	for prio := 5; prio >= 0; prio-- {
		byPriority = append(byPriority, PriorityStat{Priority: prio, ProjectCount: priorityCounts[prio]})
	}
	byStatus := []StatusStat{
		{Status: ProjectStatusActive, ProjectCount: overview.ActiveCount},
		{Status: ProjectStatusArchived, ProjectCount: overview.ArchivedCount},
		{Status: ProjectStatusDeprecated, ProjectCount: overview.DeprecatedCount},
	}
	sort.Slice(starredList, func(i, j int) bool {
		if starredList[i].Priority != starredList[j].Priority {
			return starredList[i].Priority > starredList[j].Priority
		}
		return strings.ToLower(starredList[i].Name) < strings.ToLower(starredList[j].Name)
	})
	if len(starredList) > 12 {
		starredList = starredList[:12]
	}

	recommendations := computeWorkspaceRecommendations(snap, hostByID, parentHasChildGit, overview, deprecatedList)

	return AnalyticsReport{
		Overview:        overview,
		ByHost:          byHost,
		ByGroup:         byGroup,
		ByHarness:       byHarness,
		ByTag:           byTag,
		ByPriority:      byPriority,
		ByStatus:        byStatus,
		ByGitProvider:   byGitProvider,
		MultiHostList:   multiHostList,
		StarredList:     starredList,
		MissingGitList:  missingGitList,
		MissingDescList: missingDescList,
		ArchivedList:    archivedList,
		DeprecatedList:  deprecatedList,
		TopLaunched:     topLaunched,
		DailyTrend:      dailyTrend,
		RecentLaunches:  recentLaunches,
		Recommendations: recommendations,
	}, nil
}

func isProtectedOrICloudPath(p string) bool {
	if p == "" {
		return false
	}
	return strings.Contains(p, "/Documents/") ||
		strings.Contains(p, "/Desktop/") ||
		strings.Contains(p, "/Downloads/") ||
		strings.Contains(p, "/Library/Mobile Documents/")
}

func computeWorkspaceRecommendations(
	snap WorkspaceSnapshot,
	hostByID map[int64]Host,
	parentHasChildGit map[int64]bool,
	overview AnalyticsOverview,
	deprecatedList []ProjectAuditItem,
) []WorkspaceRecommendation {
	recs := []WorkspaceRecommendation{}

	// Helper to build sorted AdvisorHostCount slices (local first, then by count desc).
	buildHostCounts := func(counts map[int64]int) []AdvisorHostCount {
		out := make([]AdvisorHostCount, 0, len(counts))
		for hid, c := range counts {
			if c <= 0 {
				continue
			}
			h := hostByID[hid]
			out = append(out, AdvisorHostCount{
				HostID:   hid,
				HostName: h.Name,
				Kind:     h.Kind,
				Count:    c,
			})
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].Kind != out[j].Kind {
				return out[i].Kind == HostKindLocal
			}
			if out[i].Count != out[j].Count {
				return out[i].Count > out[j].Count
			}
			return out[i].HostName < out[j].HostName
		})
		return out
	}

	// Helper to sample up to `limit` items round-robin across host buckets so remote hosts aren't crowded out.
	sampleAcrossHosts := func(byHostItems map[int64][]ProjectAuditItem, hostOrder []AdvisorHostCount, limit int) []ProjectAuditItem {
		out := []ProjectAuditItem{}
		seenProj := map[int64]bool{}
		idx := map[int64]int{}
		for len(out) < limit {
			progressed := false
			for _, hc := range hostOrder {
				list := byHostItems[hc.HostID]
				for idx[hc.HostID] < len(list) {
					cand := list[idx[hc.HostID]]
					idx[hc.HostID]++
					if seenProj[cand.ID] {
						continue
					}
					seenProj[cand.ID] = true
					out = append(out, cand)
					progressed = true
					break
				}
				if len(out) >= limit {
					break
				}
			}
			if !progressed {
				break
			}
		}
		return out
	}

	// 1. High: Projects located inside iCloud / macOS TCC-protected folders (Documents/Desktop/Downloads/Mobile Documents)
	// Covers both Local Mac AND remote SSH hosts (e.g., MacStudio Desktop/Documents) with per-host move commands.
	icloudTotal := 0
	icloudCountByHost := map[int64]int{}
	icloudMovePathsByHost := map[int64][]string{}
	icloudItemsByHost := map[int64][]ProjectAuditItem{}
	for _, p := range snap.Projects {
		if p.ParentID != nil || p.Status == ProjectStatusDeprecated {
			continue
		}
		matchedHosts := []string{}
		matchedHostIDs := []int64{}
		seenHost := map[int64]bool{}
		for _, loc := range p.Locations {
			if isProtectedOrICloudPath(loc.Path) {
				if h, ok := hostByID[loc.HostID]; ok {
					if !seenHost[h.ID] {
						seenHost[h.ID] = true
						matchedHosts = append(matchedHosts, h.Name)
						matchedHostIDs = append(matchedHostIDs, h.ID)
						icloudCountByHost[h.ID]++
					}
					if len(icloudMovePathsByHost[h.ID]) < 5 {
						icloudMovePathsByHost[h.ID] = append(icloudMovePathsByHost[h.ID], ShellQuote(loc.Path))
					}
				}
			}
		}
		if len(matchedHosts) > 0 {
			icloudTotal++
			item := ProjectAuditItem{
				ID: p.ID, Slug: p.Slug, Name: p.Name, Priority: p.Priority, Status: p.Status, HostNames: matchedHosts,
			}
			for _, hid := range matchedHostIDs {
				icloudItemsByHost[hid] = append(icloudItemsByHost[hid], item)
			}
		}
	}
	if icloudTotal > 0 {
		hCounts := buildHostCounts(icloudCountByHost)
		hCmds := make([]AdvisorHostCommand, 0, len(hCounts))
		firstCmd := ""
		for _, hc := range hCounts {
			paths := icloudMovePathsByHost[hc.HostID]
			if len(paths) == 0 {
				continue
			}
			targetRoot := hostByID[hc.HostID].PreferredStandardRoot()
			mkdirArg := ShellQuote(targetRoot)
			mvDst := ShellQuote(targetRoot + "/")
			if strings.HasPrefix(targetRoot, "~/") && !strings.ContainsAny(targetRoot, " \t'\"$") {
				mkdirArg = targetRoot
				mvDst = targetRoot + "/"
			}
			cmd := fmt.Sprintf("mkdir -p %s && mv %s %s", mkdirArg, strings.Join(paths, " "), mvDst)
			if firstCmd == "" {
				firstCmd = cmd
			}
			hCmds = append(hCmds, AdvisorHostCommand{
				HostID:   hc.HostID,
				HostName: hc.HostName,
				Kind:     hc.Kind,
				Count:    hc.Count,
				Command:  cmd,
			})
		}
		recs = append(recs, WorkspaceRecommendation{
			Code:         "icloud_protected",
			Severity:     "high",
			Count:        icloudTotal,
			Command:      firstCmd,
			HostCounts:   hCounts,
			HostCommands: hCmds,
			Items:        sampleAcrossHosts(icloudItemsByHost, hCounts, 12),
		})
	}

	// 2. High: Active single-host projects with no Git remote (orphan backup risk across Local + SSH hosts)
	orphanTotal := 0
	orphanCountByHost := map[int64]int{}
	orphanItemsByHost := map[int64][]ProjectAuditItem{}
	for _, p := range snap.Projects {
		if p.Status != ProjectStatusActive || p.GitURL != "" || parentHasChildGit[p.ID] {
			continue
		}
		seenH := map[int64]bool{}
		var onlyHostID int64
		hNames := []string{}
		for _, loc := range p.Locations {
			if !seenH[loc.HostID] {
				seenH[loc.HostID] = true
				onlyHostID = loc.HostID
				if h, ok := hostByID[loc.HostID]; ok {
					hNames = append(hNames, h.Name)
				}
			}
		}
		if len(seenH) == 1 {
			orphanTotal++
			orphanCountByHost[onlyHostID]++
			orphanItemsByHost[onlyHostID] = append(orphanItemsByHost[onlyHostID], ProjectAuditItem{
				ID: p.ID, Slug: p.Slug, Name: p.Name, IsSub: p.ParentID != nil, Priority: p.Priority, HostNames: hNames,
			})
		}
	}
	if orphanTotal > 0 {
		hCounts := buildHostCounts(orphanCountByHost)
		recs = append(recs, WorkspaceRecommendation{
			Code:       "single_host_no_git",
			Severity:   "high",
			Count:      orphanTotal,
			HostCounts: hCounts,
			Items:      sampleAcrossHosts(orphanItemsByHost, hCounts, 12),
		})
	}

	// 2b. Medium: Cross-host directory structure drift (relative paths under each host's standardRoot diverge)
	if len(snap.Hosts) >= 2 {
		projectByID := make(map[int64]Project, len(snap.Projects))
		allLocs := make([]ProjectLocation, 0, len(snap.Projects)*2)
		for _, p := range snap.Projects {
			projectByID[p.ID] = p
			allLocs = append(allLocs, p.Locations...)
		}
		stdRootByHost := map[int64]string{}
		for _, h := range snap.Hosts {
			root, _ := resolveHostRootForAlign(h, "", allLocs)
			stdRootByHost[h.ID] = root
		}

		driftTotal := 0
		driftCountByHost := map[int64]int{}
		driftItems := []ProjectAuditItem{}
		for _, p := range snap.Projects {
			if p.Status == ProjectStatusDeprecated {
				continue
			}
			locsByHost := map[int64][]ProjectLocation{}
			for _, loc := range p.Locations {
				locsByHost[loc.HostID] = append(locsByHost[loc.HostID], loc)
			}
			if len(locsByHost) < 2 {
				continue
			}
			firstRel := ""
			hasFirst := false
			drifted := false
			hostNames := make([]string, 0, len(locsByHost))
			hostIDs := make([]int64, 0, len(locsByHost))
			for hid, locs := range locsByHost {
				h := hostByID[hid]
				hostNames = append(hostNames, h.Name)
				hostIDs = append(hostIDs, hid)
				rel, inStd := extractRelativeForHost(locs[0].Path, h, stdRootByHost[hid], p, projectByID)
				if !inStd {
					drifted = true
				}
				if !hasFirst {
					firstRel = rel
					hasFirst = true
				} else if rel != firstRel {
					drifted = true
				}
			}
			if drifted {
				driftTotal++
				for _, hid := range hostIDs {
					driftCountByHost[hid]++
				}
				sort.Strings(hostNames)
				driftItems = append(driftItems, ProjectAuditItem{
					ID:        p.ID,
					Slug:      p.Slug,
					Name:      p.Name,
					IsSub:     p.ParentID != nil,
					Priority:  p.Priority,
					Status:    p.Status,
					HostNames: hostNames,
					GitURL:    p.GitURL,
				})
			}
		}
		if driftTotal > 0 {
			sort.Slice(driftItems, func(i, j int) bool {
				if driftItems[i].IsSub != driftItems[j].IsSub {
					return !driftItems[i].IsSub
				}
				if driftItems[i].Priority != driftItems[j].Priority {
					return driftItems[i].Priority > driftItems[j].Priority
				}
				return strings.ToLower(driftItems[i].Name) < strings.ToLower(driftItems[j].Name)
			})
			if len(driftItems) > 12 {
				driftItems = driftItems[:12]
			}
			hCounts := buildHostCounts(driftCountByHost)
			rootParts := make([]string, 0, len(hCounts))
			for _, hc := range hCounts {
				h := hostByID[hc.HostID]
				rootParts = append(rootParts, fmt.Sprintf("%s: %s", h.Name, h.PreferredStandardRoot()))
			}
			recs = append(recs, WorkspaceRecommendation{
				Code:       "cross_host_path_drift",
				Severity:   "medium",
				Count:      driftTotal,
				Summary:    strings.Join(rootParts, "  ↔  "),
				HostCounts: hCounts,
				Items:      driftItems,
			})
		}
	}

	// 3. Medium: Fragmented top-level code roots on the same host (>= 3 distinct parent folders)
	rootsByHost := map[int64]map[string]int{}
	for _, p := range snap.Projects {
		if p.ParentID != nil {
			continue
		}
		for _, loc := range p.Locations {
			parentDir := filepath.Dir(loc.Path)
			if parentDir == "" || parentDir == "/" || parentDir == "." {
				continue
			}
			if rootsByHost[loc.HostID] == nil {
				rootsByHost[loc.HostID] = map[string]int{}
			}
			rootsByHost[loc.HostID][parentDir]++
		}
	}
	var fragParts []string
	fragCountByHost := map[int64]int{}
	maxRoots := 0
	for hid, rmap := range rootsByHost {
		if len(rmap) < 3 {
			continue
		}
		fragCountByHost[hid] = len(rmap)
		if len(rmap) > maxRoots {
			maxRoots = len(rmap)
		}
		type kv struct {
			dir string
			cnt int
		}
		var list []kv
		for d, c := range rmap {
			list = append(list, kv{dir: d, cnt: c})
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].cnt != list[j].cnt {
				return list[i].cnt > list[j].cnt
			}
			return list[i].dir < list[j].dir
		})
		var segs []string
		for i, kvItem := range list {
			if i >= 4 {
				segs = append(segs, fmt.Sprintf("+%d", len(list)-4))
				break
			}
			segs = append(segs, fmt.Sprintf("%s (%d)", kvItem.dir, kvItem.cnt))
		}
		hName := hostByID[hid].Name
		fragParts = append(fragParts, fmt.Sprintf("%s: %s", hName, strings.Join(segs, " · ")))
	}
	if maxRoots >= 3 {
		sort.Strings(fragParts)
		recs = append(recs, WorkspaceRecommendation{
			Code:       "fragmented_roots",
			Severity:   "medium",
			Count:      maxRoots,
			Summary:    strings.Join(fragParts, " | "),
			HostCounts: buildHostCounts(fragCountByHost),
		})
	}

	// 4. Medium: Duplicate paths on the same host for a single project
	dupItems := []ProjectAuditItem{}
	dupTotal := 0
	dupCountByHost := map[int64]int{}
	for _, p := range snap.Projects {
		cntByHost := map[int64]int{}
		dupHosts := []string{}
		for _, loc := range p.Locations {
			cntByHost[loc.HostID]++
		}
		for hid, c := range cntByHost {
			if c >= 2 {
				dupCountByHost[hid]++
				dupHosts = append(dupHosts, fmt.Sprintf("%s ×%d", hostByID[hid].Name, c))
			}
		}
		if len(dupHosts) > 0 {
			dupTotal++
			if len(dupItems) < 12 {
				dupItems = append(dupItems, ProjectAuditItem{
					ID: p.ID, Slug: p.Slug, Name: p.Name, IsSub: p.ParentID != nil, HostNames: dupHosts,
				})
			}
		}
	}
	if dupTotal > 0 {
		recs = append(recs, WorkspaceRecommendation{
			Code:       "duplicate_host_paths",
			Severity:   "medium",
			Count:      dupTotal,
			HostCounts: buildHostCounts(dupCountByHost),
			Items:      dupItems,
		})
	}

	// 5. Low: Unorganized projects (ungrouped, untagged, or missing description)
	unorgCount := 0
	for _, p := range snap.Projects {
		if p.Status != ProjectStatusActive {
			continue
		}
		if (p.ParentID == nil && p.GroupID == nil) || len(p.Tags) == 0 || strings.TrimSpace(p.Description) == "" {
			unorgCount++
		}
	}
	if unorgCount > 0 {
		recs = append(recs, WorkspaceRecommendation{
			Code:     "unorganized_assets",
			Severity: "low",
			Count:    unorgCount,
			Summary:  fmt.Sprintf("ungrouped=%d, untagged=%d, missingDesc=%d", overview.UngroupedCount, max(0, overview.TotalProjects-overview.TaggedCount), overview.MissingDescCount),
		})
	}

	// 6. Low: Deprecated projects awaiting cleanup
	if overview.DeprecatedCount > 0 {
		items := deprecatedList
		if len(items) > 12 {
			items = items[:12]
		}
		recs = append(recs, WorkspaceRecommendation{
			Code:     "deprecated_cleanup",
			Severity: "low",
			Count:    overview.DeprecatedCount,
			Items:    items,
		})
	}

	return recs
}
