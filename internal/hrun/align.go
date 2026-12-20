package hrun

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	AlignStatusReady                = "ready"
	AlignStatusAligned              = "aligned"
	AlignStatusConflictTargetExists = "conflict_target_exists"
	AlignStatusSourceMissing        = "source_missing"
	AlignStatusActiveSession        = "active_session"
	AlignStatusDuplicatePaths       = "duplicate_paths"
	AlignStatusNestedConflict       = "nested_conflict"
)

type AlignPlanRequest struct {
	RefHostID          int64  `json:"refHostId"`
	TargetHostID       int64  `json:"targetHostId"`
	RefRootOverride    string `json:"refRootOverride,omitempty"`
	TargetRootOverride string `json:"targetRootOverride,omitempty"`
	CheckLive          bool   `json:"checkLive"`
}

type AlignCoveredChild struct {
	ProjectID   int64  `json:"projectId"`
	ProjectSlug string `json:"projectSlug"`
	ProjectName string `json:"projectName"`
	LocationID  int64  `json:"locationId"`
	FromPath    string `json:"fromPath"`
	ToPath      string `json:"toPath"`
}

type AlignPlanItem struct {
	ProjectID            int64               `json:"projectId"`
	ProjectSlug          string              `json:"projectSlug"`
	ProjectName          string              `json:"projectName"`
	IsSub                bool                `json:"isSub"`
	LocationID           int64               `json:"locationId"`
	RefPath              string              `json:"refPath"`
	RefRelPath           string              `json:"refRelPath"`
	RefInStandardRoot    bool                `json:"refInStandardRoot"`
	TargetRelPath        string              `json:"targetRelPath"`
	TargetInStandardRoot bool                `json:"targetInStandardRoot"`
	FromPath             string              `json:"fromPath"`
	ToPath               string              `json:"toPath"`
	Status               string              `json:"status"`
	StatusReason         string              `json:"statusReason,omitempty"`
	CaseOnlyRename       bool                `json:"caseOnlyRename,omitempty"`
	ActiveSessions       []string            `json:"activeSessions,omitempty"`
	CoveredChildren      []AlignCoveredChild `json:"coveredChildren,omitempty"`
	ShellCommand         string              `json:"shellCommand,omitempty"`
}

type AlignHostSummary struct {
	HostID         int64  `json:"hostId"`
	HostName       string `json:"hostName"`
	Kind           string `json:"kind"`
	StandardRoot   string `json:"standardRoot"`
	ConfiguredRoot bool   `json:"configuredRoot"`
}

type AlignSingleHostItem struct {
	ProjectID       int64  `json:"projectId"`
	ProjectSlug     string `json:"projectSlug"`
	ProjectName     string `json:"projectName"`
	IsSub           bool   `json:"isSub"`
	HasGit          bool   `json:"hasGit"`
	GitURL          string `json:"gitUrl,omitempty"`
	SourceHostID    int64  `json:"sourceHostId"`
	SourceHostName  string `json:"sourceHostName"`
	SourcePath      string `json:"sourcePath"`
	SourceRelPath   string `json:"sourceRelPath"`
	SourceInStdRoot bool   `json:"sourceInStdRoot"`
	SuggestedTarget string `json:"suggestedTarget"`
	OtherHostID     int64  `json:"otherHostId"`
	OtherHostName   string `json:"otherHostName"`
}

type AlignPlanResult struct {
	RefHost         AlignHostSummary      `json:"refHost"`
	TargetHost      AlignHostSummary      `json:"targetHost"`
	CheckedLive     bool                  `json:"checkedLive"`
	DiskCheckError  string                `json:"diskCheckError,omitempty"`
	AlignedCount    int                   `json:"alignedCount"`
	DriftedCount    int                   `json:"driftedCount"`
	ReadyCount      int                   `json:"readyCount"`
	BlockedCount    int                   `json:"blockedCount"`
	WarningCount    int                   `json:"warningCount"`
	RefOnlyCount    int                   `json:"refOnlyCount"`
	TargetOnlyCount int                   `json:"targetOnlyCount"`
	Items           []AlignPlanItem       `json:"items"`
	AlignedItems    []AlignPlanItem       `json:"alignedItems"`
	RefOnlyItems    []AlignSingleHostItem `json:"refOnlyItems"`
	TargetOnlyItems []AlignSingleHostItem `json:"targetOnlyItems"`
	BatchCommand    string                `json:"batchCommand"`
}

type AlignExecuteItemRequest struct {
	ProjectID      int64  `json:"projectId"`
	LocationID     int64  `json:"locationId"`
	FromPath       string `json:"fromPath"`
	ToPath         string `json:"toPath"`
	CaseOnlyRename bool   `json:"caseOnlyRename,omitempty"`
}

type AlignExecuteRequest struct {
	RefHostID    int64                     `json:"refHostId"`
	TargetHostID int64                     `json:"targetHostId"`
	ForceActive  bool                      `json:"forceActive,omitempty"`
	Items        []AlignExecuteItemRequest `json:"items"`
}

type AlignExecuteItemResult struct {
	ProjectID         int64  `json:"projectId"`
	ProjectName       string `json:"projectName"`
	FromPath          string `json:"fromPath"`
	ToPath            string `json:"toPath"`
	OK                bool   `json:"ok"`
	UpdatedLocations  int    `json:"updatedLocations"`
	AttachedAncestors int    `json:"attachedAncestors,omitempty"`
	Error             string `json:"error,omitempty"`
}

type AlignExecuteResult struct {
	RefHostID        int64                    `json:"refHostId"`
	TargetHostID     int64                    `json:"targetHostId"`
	TargetHostName   string                   `json:"targetHostName"`
	Succeeded        int                      `json:"succeeded"`
	Failed           int                      `json:"failed"`
	UpdatedLocations int                      `json:"updatedLocations"`
	Results          []AlignExecuteItemResult `json:"results"`
}

var homePrefixRegex = regexp.MustCompile(`^/(?:Users|home)/[^/]+`)

// normalizeHomeComparablePath normalizes /Users/<user>/..., /home/<user>/..., and local $HOME/... to ~/...
// so roots configured as ~/Codes match scanned paths like /Users/ice/Codes/... reliably.
func normalizeHomeComparablePath(p string) string {
	s := strings.TrimSpace(p)
	if s == "" {
		return ""
	}
	if s != "/" {
		s = strings.TrimRight(s, "/")
	}
	if s == "~" || strings.HasPrefix(s, "~/") {
		return s
	}
	if localHome := strings.TrimRight(strings.TrimSpace(os.Getenv("HOME")), "/"); localHome != "" {
		if s == localHome {
			return "~"
		}
		if strings.HasPrefix(s, localHome+"/") {
			return "~" + s[len(localHome):]
		}
	}
	if loc := homePrefixRegex.FindStringIndex(s); loc != nil && loc[0] == 0 {
		rest := s[loc[1]:]
		if rest == "" || strings.HasPrefix(rest, "/") {
			return "~" + rest
		}
	}
	return s
}

func cleanTrimPath(p string) string {
	s := strings.TrimSpace(p)
	if s == "" {
		return ""
	}
	if s != "/" {
		s = strings.TrimRight(s, "/")
	}
	return s
}

func extractRelativeSubpathGo(fullPath, basePath string) (string, bool) {
	f := cleanTrimPath(fullPath)
	b := cleanTrimPath(basePath)
	if f == "" || b == "" {
		return "", false
	}
	tryMatch := func(candFull, candBase string) (string, bool) {
		if candFull == candBase {
			return "", false
		}
		prefix := candBase + "/"
		if candBase == "/" {
			prefix = "/"
		}
		if !strings.HasPrefix(candFull, prefix) {
			return "", false
		}
		rel := strings.Trim(candFull[len(prefix):], "/")
		if rel == "" {
			return "", false
		}
		segs := strings.Split(rel, "/")
		if len(segs) == 0 || len(segs) > 8 {
			return "", false
		}
		for _, seg := range segs {
			if seg == "" || seg == "." || seg == ".." {
				return "", false
			}
		}
		return strings.Join(segs, "/"), true
	}
	if rel, ok := tryMatch(f, b); ok {
		return rel, true
	}
	return tryMatch(normalizeHomeComparablePath(f), normalizeHomeComparablePath(b))
}

func inferHostHomePrefix(host Host, allLocations []ProjectLocation) string {
	if host.Kind == HostKindLocal {
		return strings.TrimRight(strings.TrimSpace(os.Getenv("HOME")), "/")
	}
	counts := map[string]int{}
	record := func(p string) {
		p = cleanTrimPath(p)
		if m := homePrefixRegex.FindString(p); m != "" {
			counts[m]++
		}
	}
	record(host.StandardRoot)
	for _, r := range host.ScanRoots {
		record(r)
	}
	for _, loc := range allLocations {
		if loc.HostID == host.ID {
			record(loc.Path)
		}
	}
	bestPrefix := ""
	bestCount := 0
	for pref, cnt := range counts {
		if cnt > bestCount || (cnt == bestCount && pref < bestPrefix) {
			bestPrefix = pref
			bestCount = cnt
		}
	}
	return bestPrefix
}

func resolveHostRootForAlign(host Host, override string, allLocations []ProjectLocation) (root string, configured bool) {
	raw := cleanTrimPath(override)
	if raw != "" {
		configured = true
	} else {
		configured = cleanTrimPath(host.StandardRoot) != ""
		raw = cleanTrimPath(host.PreferredStandardRoot())
	}
	if host.Kind == HostKindLocal {
		return cleanTrimPath(ExpandHomePath(raw)), configured
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		if homePref := inferHostHomePrefix(host, allLocations); homePref != "" {
			if raw == "~" {
				return homePref, configured
			}
			return homePref + raw[1:], configured
		}
	}
	return raw, configured
}

func joinHostPath(root, rel string) string {
	root = cleanTrimPath(root)
	rel = strings.Trim(strings.TrimSpace(rel), "/")
	if root == "" {
		return rel
	}
	if rel == "" {
		return root
	}
	if root == "/" {
		return "/" + rel
	}
	return root + "/" + rel
}

// extractRelativeForHost computes a project's canonical relative path on host.
// inStandardRoot is true only when locPath lives directly inside stdRoot.
func extractRelativeForHost(locPath string, host Host, stdRoot string, project Project, projectByID map[int64]Project) (rel string, inStandardRoot bool) {
	if stdRoot != "" {
		if r, ok := extractRelativeSubpathGo(locPath, stdRoot); ok {
			return r, true
		}
	}
	// Fallback 1: check host.ScanRoots (longest normalized root first).
	roots := make([]string, 0, len(host.ScanRoots))
	seen := map[string]bool{}
	for _, sr := range host.ScanRoots {
		sr = cleanTrimPath(sr)
		if sr == "" || seen[sr] {
			continue
		}
		seen[sr] = true
		roots = append(roots, sr)
	}
	sort.Slice(roots, func(i, j int) bool {
		li := len(normalizeHomeComparablePath(roots[i]))
		lj := len(normalizeHomeComparablePath(roots[j]))
		if li != lj {
			return li > lj
		}
		return roots[i] < roots[j]
	})
	for _, sr := range roots {
		if r, ok := extractRelativeSubpathGo(locPath, sr); ok {
			return r, false
		}
	}

	// Fallback 2: reconstruct relative path via ancestor chain on the same host.
	if project.ParentID != nil {
		var topAnc Project
		var topLoc ProjectLocation
		foundAnc := false
		seenAnc := map[int64]bool{project.ID: true}
		cur := project.ParentID
		for cur != nil && !seenAnc[*cur] {
			seenAnc[*cur] = true
			anc, ok := projectByID[*cur]
			if !ok {
				break
			}
			for _, al := range anc.Locations {
				if al.HostID == host.ID && cleanTrimPath(al.Path) != "" {
					if _, ok := extractRelativeSubpathGo(locPath, al.Path); ok {
						topAnc = anc
						topLoc = al
						foundAnc = true
					}
					break
				}
			}
			cur = anc.ParentID
		}
		if foundAnc {
			if subRel, ok := extractRelativeSubpathGo(locPath, topLoc.Path); ok {
				topBase := path.Base(cleanTrimPath(topLoc.Path))
				if topBase != "" && topBase != "/" && topBase != "." {
					return topBase + "/" + subRel, false
				}
			}
			_ = topAnc
		}
	}

	// Fallback 3: leaf directory name.
	base := path.Base(cleanTrimPath(locPath))
	if base == "/" || base == "." {
		base = ""
	}
	return base, false
}

func pathDepth(p string) int {
	p = strings.Trim(normalizeHomeComparablePath(p), "/")
	if p == "" {
		return 0
	}
	return len(strings.Split(p, "/"))
}

func formatAlignShellPath(host Host, p string) string {
	if host.Kind == HostKindSSH {
		return remotePathExpr(p)
	}
	return ShellQuote(ExpandHomePath(p))
}

func buildAlignShellCommand(host Host, fromPath, toPath string, caseOnly bool) string {
	srcExpr := formatAlignShellPath(host, fromPath)
	dstExpr := formatAlignShellPath(host, toPath)
	if caseOnly {
		tmpExpr := formatAlignShellPath(host, fromPath+".hrun-case-tmp")
		return fmt.Sprintf("mv %s %s && mv %s %s", srcExpr, tmpExpr, tmpExpr, dstExpr)
	}
	parentPath := path.Dir(cleanTrimPath(toPath))
	parentExpr := formatAlignShellPath(host, parentPath)
	return fmt.Sprintf("mkdir -p %s && [ -e %s ] && [ ! -e %s ] && mv %s %s", parentExpr, srcExpr, dstExpr, srcExpr, dstExpr)
}

type diskCheckStatus struct {
	SrcExists bool
	DstExists bool
	SameInode bool
}

func probeAlignDiskStatus(ctx context.Context, host Host, items []AlignPlanItem) (map[int]diskCheckStatus, error) {
	out := make(map[int]diskCheckStatus, len(items))
	if len(items) == 0 {
		return out, nil
	}
	if host.Kind == HostKindLocal {
		for i, it := range items {
			srcAbs := ExpandHomePath(it.FromPath)
			dstAbs := ExpandHomePath(it.ToPath)
			srcInfo, srcErr := os.Lstat(srcAbs)
			dstInfo, dstErr := os.Lstat(dstAbs)
			st := diskCheckStatus{
				SrcExists: srcErr == nil,
				DstExists: dstErr == nil,
			}
			if srcErr == nil && dstErr == nil {
				st.SameInode = os.SameFile(srcInfo, dstInfo)
			}
			out[i] = st
		}
		return out, nil
	}

	// Single batched SSH probe using ControlMaster.
	var sb strings.Builder
	for i, it := range items {
		srcExpr := remotePathExpr(it.FromPath)
		dstExpr := remotePathExpr(it.ToPath)
		sb.WriteString(fmt.Sprintf(
			"s=0; d=0; e=0; [ -e %s ] && s=1; [ -e %s ] && d=1; [ \"$s\" = 1 ] && [ \"$d\" = 1 ] && [ %s -ef %s ] && e=1; printf '%d\\t%%s\\t%%s\\t%%s\\n' \"$s\" \"$d\" \"$e\";\n",
			srcExpr, dstExpr, srcExpr, dstExpr, i,
		))
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := runHostSSHScript(probeCtx, host, sb.String(), nil)
	if err != nil {
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = err.Error()
		}
		return out, fmt.Errorf("SSH 磁盘预检失败: %s", msg)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) != 4 {
			continue
		}
		idx, err := strconv.Atoi(parts[0])
		if err != nil {
			continue
		}
		out[idx] = diskCheckStatus{
			SrcExists: parts[1] == "1",
			DstExists: parts[2] == "1",
			SameInode: parts[3] == "1",
		}
	}
	return out, nil
}

// BuildAlignPlan computes a cross-host directory structure alignment plan where targetHost
// is aligned to match refHost's relative layout under each host's respective standardRoot.
func BuildAlignPlan(ctx context.Context, store *Store, req AlignPlanRequest) (AlignPlanResult, error) {
	snap, err := store.Snapshot()
	if err != nil {
		return AlignPlanResult{}, err
	}
	if len(snap.Hosts) < 2 {
		return AlignPlanResult{}, NewAPIError(http.StatusBadRequest, "至少需要配置 2 台主机才能进行跨机目录对齐")
	}

	hostByID := map[int64]Host{}
	for _, h := range snap.Hosts {
		hostByID[h.ID] = h
	}

	refHost, ok := hostByID[req.RefHostID]
	if !ok {
		return AlignPlanResult{}, NewAPIError(http.StatusBadRequest, "基准主机不存在")
	}
	targetHost, ok := hostByID[req.TargetHostID]
	if !ok {
		return AlignPlanResult{}, NewAPIError(http.StatusBadRequest, "目标主机不存在")
	}
	if refHost.ID == targetHost.ID {
		return AlignPlanResult{}, NewAPIError(http.StatusBadRequest, "基准主机与目标主机不能相同")
	}

	allLocations := make([]ProjectLocation, 0, len(snap.Projects)*2)
	projectByID := make(map[int64]Project, len(snap.Projects))
	for _, p := range snap.Projects {
		projectByID[p.ID] = p
		allLocations = append(allLocations, p.Locations...)
	}

	refRoot, refConfigured := resolveHostRootForAlign(refHost, req.RefRootOverride, allLocations)
	targetRoot, targetConfigured := resolveHostRootForAlign(targetHost, req.TargetRootOverride, allLocations)

	res := AlignPlanResult{
		RefHost: AlignHostSummary{
			HostID:         refHost.ID,
			HostName:       refHost.Name,
			Kind:           refHost.Kind,
			StandardRoot:   refRoot,
			ConfiguredRoot: refConfigured,
		},
		TargetHost: AlignHostSummary{
			HostID:         targetHost.ID,
			HostName:       targetHost.Name,
			Kind:           targetHost.Kind,
			StandardRoot:   targetRoot,
			ConfiguredRoot: targetConfigured,
		},
		CheckedLive:     req.CheckLive,
		Items:           []AlignPlanItem{},
		AlignedItems:    []AlignPlanItem{},
		RefOnlyItems:    []AlignSingleHostItem{},
		TargetOnlyItems: []AlignSingleHostItem{},
	}

	type rawCandidate struct {
		item AlignPlanItem
	}
	var driftedCandidates []rawCandidate

	for _, p := range snap.Projects {
		if p.Status == ProjectStatusDeprecated {
			continue
		}
		var refLocs, tgtLocs []ProjectLocation
		for _, loc := range p.Locations {
			if loc.HostID == refHost.ID {
				refLocs = append(refLocs, loc)
			} else if loc.HostID == targetHost.ID {
				tgtLocs = append(tgtLocs, loc)
			}
		}
		if len(refLocs) > 0 && len(tgtLocs) == 0 {
			srcPath := cleanTrimPath(refLocs[0].Path)
			rel, inStd := extractRelativeForHost(srcPath, refHost, refRoot, p, projectByID)
			if rel != "" {
				res.RefOnlyItems = append(res.RefOnlyItems, AlignSingleHostItem{
					ProjectID:       p.ID,
					ProjectSlug:     p.Slug,
					ProjectName:     p.Name,
					IsSub:           p.ParentID != nil,
					HasGit:          strings.TrimSpace(p.GitURL) != "",
					GitURL:          p.GitURL,
					SourceHostID:    refHost.ID,
					SourceHostName:  refHost.Name,
					SourcePath:      srcPath,
					SourceRelPath:   rel,
					SourceInStdRoot: inStd,
					SuggestedTarget: joinHostPath(targetRoot, rel),
					OtherHostID:     targetHost.ID,
					OtherHostName:   targetHost.Name,
				})
			}
			continue
		}
		if len(tgtLocs) > 0 && len(refLocs) == 0 {
			srcPath := cleanTrimPath(tgtLocs[0].Path)
			rel, inStd := extractRelativeForHost(srcPath, targetHost, targetRoot, p, projectByID)
			if rel != "" {
				res.TargetOnlyItems = append(res.TargetOnlyItems, AlignSingleHostItem{
					ProjectID:       p.ID,
					ProjectSlug:     p.Slug,
					ProjectName:     p.Name,
					IsSub:           p.ParentID != nil,
					HasGit:          strings.TrimSpace(p.GitURL) != "",
					GitURL:          p.GitURL,
					SourceHostID:    targetHost.ID,
					SourceHostName:  targetHost.Name,
					SourcePath:      srcPath,
					SourceRelPath:   rel,
					SourceInStdRoot: inStd,
					SuggestedTarget: joinHostPath(refRoot, rel),
					OtherHostID:     refHost.ID,
					OtherHostName:   refHost.Name,
				})
			}
			continue
		}
		if len(refLocs) == 0 || len(tgtLocs) == 0 {
			continue
		}

		// Ambiguous duplicate locations on either host.
		if len(refLocs) > 1 || len(tgtLocs) > 1 {
			refRel, refInStd := extractRelativeForHost(refLocs[0].Path, refHost, refRoot, p, projectByID)
			tgtRel, tgtInStd := extractRelativeForHost(tgtLocs[0].Path, targetHost, targetRoot, p, projectByID)
			toPath := joinHostPath(targetRoot, refRel)
			reason := fmt.Sprintf("同一项目在单台主机存在多条路径（%s ×%d，%s ×%d），请先清理重复路径", refHost.Name, len(refLocs), targetHost.Name, len(tgtLocs))
			driftedCandidates = append(driftedCandidates, rawCandidate{
				item: AlignPlanItem{
					ProjectID:            p.ID,
					ProjectSlug:          p.Slug,
					ProjectName:          p.Name,
					IsSub:                p.ParentID != nil,
					LocationID:           tgtLocs[0].ID,
					RefPath:              cleanTrimPath(refLocs[0].Path),
					RefRelPath:           refRel,
					RefInStandardRoot:    refInStd,
					TargetRelPath:        tgtRel,
					TargetInStandardRoot: tgtInStd,
					FromPath:             cleanTrimPath(tgtLocs[0].Path),
					ToPath:               toPath,
					Status:               AlignStatusDuplicatePaths,
					StatusReason:         reason,
				},
			})
			continue
		}

		refLoc := refLocs[0]
		tgtLoc := tgtLocs[0]
		refPath := cleanTrimPath(refLoc.Path)
		fromPath := cleanTrimPath(tgtLoc.Path)
		refRel, refInStd := extractRelativeForHost(refPath, refHost, refRoot, p, projectByID)
		tgtRel, tgtInStd := extractRelativeForHost(fromPath, targetHost, targetRoot, p, projectByID)
		if refRel == "" {
			continue
		}
		toPath := joinHostPath(targetRoot, refRel)

		normFrom := normalizeHomeComparablePath(fromPath)
		normTo := normalizeHomeComparablePath(toPath)

		item := AlignPlanItem{
			ProjectID:            p.ID,
			ProjectSlug:          p.Slug,
			ProjectName:          p.Name,
			IsSub:                p.ParentID != nil,
			LocationID:           tgtLoc.ID,
			RefPath:              refPath,
			RefRelPath:           refRel,
			RefInStandardRoot:    refInStd,
			TargetRelPath:        tgtRel,
			TargetInStandardRoot: tgtInStd,
			FromPath:             fromPath,
			ToPath:               toPath,
		}

		if normFrom == normTo {
			item.Status = AlignStatusAligned
			res.AlignedItems = append(res.AlignedItems, item)
			continue
		}

		item.Status = AlignStatusReady
		if strings.EqualFold(normFrom, normTo) && normFrom != normTo {
			item.CaseOnlyRename = true
		}
		// Check self-nesting (cannot move a directory inside itself or onto its own ancestor).
		if _, insideFrom := extractRelativeSubpathGo(toPath, fromPath); insideFrom {
			item.Status = AlignStatusNestedConflict
			item.StatusReason = "目标路径位于当前目录内部，无法直接移动"
		} else if _, insideTo := extractRelativeSubpathGo(fromPath, toPath); insideTo {
			item.Status = AlignStatusNestedConflict
			item.StatusReason = "当前目录位于目标路径内部，无法直接移动"
		}
		driftedCandidates = append(driftedCandidates, rawCandidate{item: item})
	}

	// Sort shallowest source paths first so parent containers are processed before children.
	sort.Slice(driftedCandidates, func(i, j int) bool {
		di := pathDepth(driftedCandidates[i].item.FromPath)
		dj := pathDepth(driftedCandidates[j].item.FromPath)
		if di != dj {
			return di < dj
		}
		return strings.ToLower(driftedCandidates[i].item.ProjectSlug) < strings.ToLower(driftedCandidates[j].item.ProjectSlug)
	})

	// Collapse children that sit strictly inside a moving ancestor's FromPath.
	topItems := make([]AlignPlanItem, 0, len(driftedCandidates))
	for _, cand := range driftedCandidates {
		it := cand.item
		bundled := false
		for idx := range topItems {
			anc := &topItems[idx]
			if anc.Status == AlignStatusDuplicatePaths || anc.Status == AlignStatusNestedConflict {
				continue
			}
			if relInsideAnc, ok := extractRelativeSubpathGo(it.FromPath, anc.FromPath); ok {
				projected := joinHostPath(anc.ToPath, relInsideAnc)
				if normalizeHomeComparablePath(projected) == normalizeHomeComparablePath(it.ToPath) {
					anc.CoveredChildren = append(anc.CoveredChildren, AlignCoveredChild{
						ProjectID:   it.ProjectID,
						ProjectSlug: it.ProjectSlug,
						ProjectName: it.ProjectName,
						LocationID:  it.LocationID,
						FromPath:    it.FromPath,
						ToPath:      it.ToPath,
					})
					bundled = true
					break
				}
				// Child lives inside a moving parent, but its internal subpath also differs.
				it.Status = AlignStatusNestedConflict
				it.StatusReason = fmt.Sprintf("位于待移动目录 %s 内，请先移动父目录后再刷新对齐方案", anc.ProjectName)
				break
			}
		}
		if !bundled {
			topItems = append(topItems, it)
		}
	}

	// Detect target path collisions among independent top-level moves (case-insensitive to be safe on macOS).
	toPathOwners := map[string][]int{}
	for idx, it := range topItems {
		if it.Status == AlignStatusDuplicatePaths {
			continue
		}
		key := strings.ToLower(normalizeHomeComparablePath(it.ToPath))
		toPathOwners[key] = append(toPathOwners[key], idx)
	}
	for _, idxs := range toPathOwners {
		if len(idxs) > 1 {
			for _, idx := range idxs {
				topItems[idx].Status = AlignStatusNestedConflict
				topItems[idx].StatusReason = "与另一待对齐项目的目标路径冲突"
			}
		}
	}

	// Optional live pre-flight checks: disk status + active agent sessions on targetHost.
	if req.CheckLive && len(topItems) > 0 {
		diskMap, diskErr := probeAlignDiskStatus(ctx, targetHost, topItems)
		if diskErr != nil {
			res.DiskCheckError = diskErr.Error()
		} else {
			for i := range topItems {
				if topItems[i].Status != AlignStatusReady {
					continue
				}
				st, ok := diskMap[i]
				if !ok {
					continue
				}
				if !st.SrcExists {
					topItems[i].Status = AlignStatusSourceMissing
					topItems[i].StatusReason = "目标主机上未找到源目录（可能已手动挪走，建议先扫描对账）"
					continue
				}
				if st.DstExists && !(topItems[i].CaseOnlyRename && st.SameInode) {
					topItems[i].Status = AlignStatusConflictTargetExists
					topItems[i].StatusReason = "目标路径已存在文件或目录，为防覆盖已跳过"
					continue
				}
			}
		}

		radar, _ := ProbeLiveSessionsWithOptions(ctx, store, SessionProbeOptions{
			ProbeRemote: targetHost.Kind == HostKindSSH,
			Capture:     false,
		})
		sessionsByProj := map[int64][]string{}
		for _, sess := range radar.Sessions {
			if sess.HostID == targetHost.ID && sess.ProjectID > 0 {
				sessionsByProj[sess.ProjectID] = append(sessionsByProj[sess.ProjectID], sess.SessionName)
			}
		}
		for i := range topItems {
			found := append([]string{}, sessionsByProj[topItems[i].ProjectID]...)
			for _, ch := range topItems[i].CoveredChildren {
				found = append(found, sessionsByProj[ch.ProjectID]...)
			}
			if len(found) > 0 {
				sort.Strings(found)
				topItems[i].ActiveSessions = found
				if topItems[i].Status == AlignStatusReady {
					topItems[i].Status = AlignStatusActiveSession
					topItems[i].StatusReason = fmt.Sprintf("该目录存在活跃会话（%s），建议先结束会话再移动", strings.Join(found, ", "))
				}
			}
		}
	}

	// Sort items: ready first, then active_session warnings, then blocked conflicts; alphabetically within each tier.
	statusRank := func(st string) int {
		switch st {
		case AlignStatusReady:
			return 0
		case AlignStatusActiveSession:
			return 1
		default:
			return 2
		}
	}
	sort.Slice(topItems, func(i, j int) bool {
		ri, rj := statusRank(topItems[i].Status), statusRank(topItems[j].Status)
		if ri != rj {
			return ri < rj
		}
		return strings.ToLower(topItems[i].ProjectName) < strings.ToLower(topItems[j].ProjectName)
	})
	sort.Slice(res.AlignedItems, func(i, j int) bool {
		return strings.ToLower(res.AlignedItems[i].ProjectName) < strings.ToLower(res.AlignedItems[j].ProjectName)
	})

	// Build copyable shell commands & summary counters.
	var batchLines []string
	for i := range topItems {
		it := &topItems[i]
		if it.Status == AlignStatusReady || it.Status == AlignStatusActiveSession {
			it.ShellCommand = buildAlignShellCommand(targetHost, it.FromPath, it.ToPath, it.CaseOnlyRename)
		}
		switch it.Status {
		case AlignStatusReady:
			res.ReadyCount++
			batchLines = append(batchLines, fmt.Sprintf("# %s (%s)\n%s", it.ProjectName, it.RefRelPath, it.ShellCommand))
		case AlignStatusActiveSession:
			res.WarningCount++
		default:
			res.BlockedCount++
		}
	}

	sort.Slice(res.RefOnlyItems, func(i, j int) bool {
		return strings.ToLower(res.RefOnlyItems[i].SourceRelPath) < strings.ToLower(res.RefOnlyItems[j].SourceRelPath)
	})
	sort.Slice(res.TargetOnlyItems, func(i, j int) bool {
		return strings.ToLower(res.TargetOnlyItems[i].SourceRelPath) < strings.ToLower(res.TargetOnlyItems[j].SourceRelPath)
	})

	res.Items = topItems
	res.AlignedCount = len(res.AlignedItems)
	res.DriftedCount = len(topItems)
	res.RefOnlyCount = len(res.RefOnlyItems)
	res.TargetOnlyCount = len(res.TargetOnlyItems)
	res.BatchCommand = strings.Join(batchLines, "\n\n")
	return res, nil
}

func isUnsafeMovePath(p string) bool {
	c := cleanTrimPath(p)
	if c == "" || c == "/" || c == "~" || c == "." || c == ".." {
		return true
	}
	if home := strings.TrimRight(strings.TrimSpace(os.Getenv("HOME")), "/"); home != "" && c == home {
		return true
	}
	// Refuse bare /Users/<user> or /home/<user>.
	if m := homePrefixRegex.FindString(c); m != "" && m == c {
		return true
	}
	return false
}

func executeLocalDirectoryMove(fromPath, toPath string, caseOnly bool) (string, error) {
	srcAbs, err := filepath.Abs(ExpandHomePath(fromPath))
	if err != nil {
		return "", fmt.Errorf("解析源路径失败: %w", err)
	}
	dstAbs, err := filepath.Abs(ExpandHomePath(toPath))
	if err != nil {
		return "", fmt.Errorf("解析目标路径失败: %w", err)
	}
	if isUnsafeMovePath(srcAbs) || isUnsafeMovePath(dstAbs) {
		return "", errors.New("拒绝移动系统或用户主目录")
	}
	if srcAbs == dstAbs {
		return dstAbs, nil
	}
	srcInfo, err := os.Lstat(srcAbs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", errors.New("源目录不存在，可能已被移动")
		}
		return "", fmt.Errorf("检查源目录失败: %w", err)
	}

	dstInfo, dstErr := os.Lstat(dstAbs)
	if dstErr == nil {
		if caseOnly && os.SameFile(srcInfo, dstInfo) {
			tmpPath := fmt.Sprintf("%s.hrun-case-tmp-%d", srcAbs, time.Now().UnixNano())
			if err := os.Rename(srcAbs, tmpPath); err != nil {
				return "", fmt.Errorf("大小写重命名第一步失败: %w", err)
			}
			if err := os.Rename(tmpPath, dstAbs); err != nil {
				_ = os.Rename(tmpPath, srcAbs)
				return "", fmt.Errorf("大小写重命名第二步失败: %w", err)
			}
			return dstAbs, nil
		}
		return "", errors.New("目标路径已存在，为防覆盖已中止移动")
	} else if !os.IsNotExist(dstErr) {
		return "", fmt.Errorf("检查目标路径失败: %w", dstErr)
	}

	if err := os.MkdirAll(filepath.Dir(dstAbs), 0o755); err != nil {
		return "", fmt.Errorf("创建目标父目录失败: %w", err)
	}
	if err := os.Rename(srcAbs, dstAbs); err != nil {
		// Cross-device fallback (e.g. moving across mounted volumes).
		var linkErr *os.LinkError
		if errors.As(err, &linkErr) && errors.Is(linkErr.Err, syscall.EXDEV) {
			out, mvErr := exec.Command("mv", srcAbs, dstAbs).CombinedOutput()
			if mvErr != nil {
				return "", fmt.Errorf("跨卷移动失败: %s", strings.TrimSpace(string(out)))
			}
			return dstAbs, nil
		}
		return "", fmt.Errorf("移动目录失败: %w", err)
	}
	return dstAbs, nil
}

func executeRemoteDirectoryMove(ctx context.Context, host Host, fromPath, toPath string, caseOnly bool) (string, error) {
	if isUnsafeMovePath(fromPath) || isUnsafeMovePath(toPath) {
		return "", errors.New("拒绝移动系统或用户主目录")
	}
	srcExpr := remotePathExpr(fromPath)
	dstExpr := remotePathExpr(toPath)

	var script string
	if caseOnly {
		script = fmt.Sprintf(`
set -e
SRC=%s
DST=%s
if [ ! -e "$SRC" ]; then echo "ERR:SOURCE_MISSING" >&2; exit 3; fi
if [ -e "$DST" ] && [ ! "$SRC" -ef "$DST" ]; then echo "ERR:TARGET_EXISTS" >&2; exit 2; fi
TMP="${SRC}.hrun-case-tmp.$$"
mv "$SRC" "$TMP"
if ! mv "$TMP" "$DST"; then
  mv "$TMP" "$SRC" 2>/dev/null || true
  echo "ERR:MOVE_FAILED" >&2
  exit 4
fi
printf 'OK:%%s\n' "$DST"
`, srcExpr, dstExpr)
	} else {
		script = fmt.Sprintf(`
set -e
SRC=%s
DST=%s
if [ ! -e "$SRC" ]; then echo "ERR:SOURCE_MISSING" >&2; exit 3; fi
if [ -e "$DST" ]; then echo "ERR:TARGET_EXISTS" >&2; exit 2; fi
mkdir -p "$(dirname "$DST")"
mv "$SRC" "$DST"
printf 'OK:%%s\n' "$DST"
`, srcExpr, dstExpr)
	}

	moveCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := runHostSSHScript(moveCtx, host, script, nil)
	outStr := strings.TrimSpace(string(out))
	if err != nil {
		switch {
		case strings.Contains(outStr, "ERR:SOURCE_MISSING"):
			return "", errors.New("远端源目录不存在，可能已被移动")
		case strings.Contains(outStr, "ERR:TARGET_EXISTS"):
			return "", errors.New("远端目标路径已存在，为防覆盖已中止移动")
		default:
			if outStr == "" {
				outStr = err.Error()
			}
			return "", fmt.Errorf("远端移动失败: %s", outStr)
		}
	}
	for _, line := range strings.Split(outStr, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "OK:") {
			resolved := cleanTrimPath(strings.TrimPrefix(line, "OK:"))
			if resolved != "" {
				return resolved, nil
			}
		}
	}
	return cleanTrimPath(toPath), nil
}

// ExecuteAlignPlan executes the selected directory moves on targetHost and atomically updates
// HRun's SQLite project_locations (including nested descendant projects and missing container ancestors).
func ExecuteAlignPlan(ctx context.Context, store *Store, req AlignExecuteRequest) (AlignExecuteResult, error) {
	if len(req.Items) == 0 {
		return AlignExecuteResult{}, NewAPIError(http.StatusBadRequest, "请至少勾选 1 个需要对齐的项目")
	}
	targetHost, err := store.GetHost(req.TargetHostID)
	if err != nil {
		return AlignExecuteResult{}, NewAPIError(http.StatusBadRequest, "目标主机不存在")
	}
	var refHost Host
	hasRefHost := false
	if req.RefHostID > 0 && req.RefHostID != req.TargetHostID {
		if h, err := store.GetHost(req.RefHostID); err == nil {
			refHost = h
			hasRefHost = true
		}
	}

	snap, err := store.Snapshot()
	if err != nil {
		return AlignExecuteResult{}, err
	}
	projectByID := make(map[int64]Project, len(snap.Projects))
	allLocations := make([]ProjectLocation, 0, len(snap.Projects)*2)
	for _, p := range snap.Projects {
		projectByID[p.ID] = p
		allLocations = append(allLocations, p.Locations...)
	}

	// Probe live sessions on targetHost unless ForceActive is explicitly requested.
	activeSessionsByProj := map[int64][]string{}
	if !req.ForceActive {
		radar, _ := ProbeLiveSessionsWithOptions(ctx, store, SessionProbeOptions{
			ProbeRemote: targetHost.Kind == HostKindSSH,
			Capture:     false,
		})
		for _, sess := range radar.Sessions {
			if sess.HostID == targetHost.ID && sess.ProjectID > 0 {
				activeSessionsByProj[sess.ProjectID] = append(activeSessionsByProj[sess.ProjectID], sess.SessionName)
			}
		}
	}

	// Sort shallowest first so parent moves always run cleanly before anything deeper.
	items := append([]AlignExecuteItemRequest(nil), req.Items...)
	sort.Slice(items, func(i, j int) bool {
		return pathDepth(items[i].FromPath) < pathDepth(items[j].FromPath)
	})

	refRoot := ""
	targetRoot := ""
	if hasRefHost {
		refRoot, _ = resolveHostRootForAlign(refHost, "", allLocations)
		targetRoot, _ = resolveHostRootForAlign(targetHost, "", allLocations)
	}

	res := AlignExecuteResult{
		RefHostID:      req.RefHostID,
		TargetHostID:   targetHost.ID,
		TargetHostName: targetHost.Name,
		Results:        make([]AlignExecuteItemResult, 0, len(items)),
	}

	for _, it := range items {
		proj := projectByID[it.ProjectID]
		projName := proj.Name
		if projName == "" {
			projName = path.Base(cleanTrimPath(it.FromPath))
		}
		itemRes := AlignExecuteItemResult{
			ProjectID:   it.ProjectID,
			ProjectName: projName,
			FromPath:    cleanTrimPath(it.FromPath),
			ToPath:      cleanTrimPath(it.ToPath),
		}

		// Basic path safety checks.
		if isUnsafeMovePath(itemRes.FromPath) || isUnsafeMovePath(itemRes.ToPath) {
			itemRes.Error = "源路径或目标路径不安全，已拒绝移动"
			res.Failed++
			res.Results = append(res.Results, itemRes)
			continue
		}
		if _, inside := extractRelativeSubpathGo(itemRes.ToPath, itemRes.FromPath); inside {
			itemRes.Error = "目标路径位于当前目录内部，无法移动"
			res.Failed++
			res.Results = append(res.Results, itemRes)
			continue
		}
		if _, inside := extractRelativeSubpathGo(itemRes.FromPath, itemRes.ToPath); inside {
			itemRes.Error = "当前目录位于目标路径内部，无法移动"
			res.Failed++
			res.Results = append(res.Results, itemRes)
			continue
		}

		// Guard against active sessions on this project or any nested child under FromPath.
		if !req.ForceActive {
			var busy []string
			busy = append(busy, activeSessionsByProj[it.ProjectID]...)
			for _, other := range snap.Projects {
				if other.ID == it.ProjectID {
					continue
				}
				if len(activeSessionsByProj[other.ID]) == 0 {
					continue
				}
				for _, loc := range other.Locations {
					if loc.HostID == targetHost.ID {
						if _, ok := extractRelativeSubpathGo(loc.Path, itemRes.FromPath); ok {
							busy = append(busy, activeSessionsByProj[other.ID]...)
						}
					}
				}
			}
			if len(busy) > 0 {
				sort.Strings(busy)
				itemRes.Error = fmt.Sprintf("目录内有活跃会话运行中（%s），请先结束会话或勾选强制移动", strings.Join(busy, ", "))
				res.Failed++
				res.Results = append(res.Results, itemRes)
				continue
			}
		}

		var resolvedDst string
		var moveErr error
		if targetHost.Kind == HostKindLocal {
			resolvedDst, moveErr = executeLocalDirectoryMove(itemRes.FromPath, itemRes.ToPath, it.CaseOnlyRename)
		} else {
			resolvedDst, moveErr = executeRemoteDirectoryMove(ctx, targetHost, itemRes.FromPath, itemRes.ToPath, it.CaseOnlyRename)
		}
		if moveErr != nil {
			itemRes.Error = moveErr.Error()
			res.Failed++
			res.Results = append(res.Results, itemRes)
			continue
		}

		itemRes.ToPath = resolvedDst
		updatedCnt, dbErr := store.RelocateDirectoryTree(targetHost.ID, itemRes.FromPath, resolvedDst)
		if dbErr != nil {
			itemRes.Error = fmt.Sprintf("目录已移动至 %s，但更新数据库失败: %v（请运行扫描对账）", resolvedDst, dbErr)
			res.Failed++
			res.Results = append(res.Results, itemRes)
			continue
		}

		// If the moved project has container ancestors on refHost that don't yet have a location
		// on targetHost, and their expected path is now a parent of resolvedDst, attach them automatically.
		attachedAnc := 0
		if hasRefHost && proj.ID > 0 && proj.ParentID != nil {
			seenAnc := map[int64]bool{proj.ID: true}
			cur := proj.ParentID
			for cur != nil && !seenAnc[*cur] {
				seenAnc[*cur] = true
				anc, ok := projectByID[*cur]
				if !ok {
					break
				}
				hasOnTarget := false
				var ancRefPath string
				for _, l := range anc.Locations {
					if l.HostID == targetHost.ID {
						hasOnTarget = true
					}
					if l.HostID == refHost.ID && ancRefPath == "" {
						ancRefPath = cleanTrimPath(l.Path)
					}
				}
				if !hasOnTarget && ancRefPath != "" {
					ancRel, _ := extractRelativeForHost(ancRefPath, refHost, refRoot, anc, projectByID)
					if ancRel != "" {
						// Compute exact ancestor dir under resolvedDst's prefix.
						expectedAnc := joinHostPath(targetRoot, ancRel)
						if relUnderAnc, ok := extractRelativeSubpathGo(resolvedDst, expectedAnc); ok && relUnderAnc != "" {
							// Derive exact absolute ancestor path by stripping "/<relUnderAnc>" from resolvedDst.
							suffix := "/" + relUnderAnc
							if strings.HasSuffix(resolvedDst, suffix) {
								exactAncPath := strings.TrimSuffix(resolvedDst, suffix)
								if exactAncPath != "" && store.AddProjectLocation(anc.ID, targetHost.ID, exactAncPath, "") == nil {
									attachedAnc++
								}
							}
						}
					}
				}
				cur = anc.ParentID
			}
		}

		itemRes.OK = true
		itemRes.UpdatedLocations = updatedCnt
		itemRes.AttachedAncestors = attachedAnc
		res.Succeeded++
		res.UpdatedLocations += updatedCnt
		res.Results = append(res.Results, itemRes)
	}

	return res, nil
}
