package hrun

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type DiscoveredDir struct {
	HostID     int64
	HostName   string
	Path       string
	Name       string
	ParentPath string
	ParentName string
	IsGit       bool
	GitURL      string
	GitKey      string
	Description string
}

type ScanLocationProposal struct {
	HostID   int64  `json:"hostId"`
	HostName string `json:"hostName"`
	Path     string `json:"path"`
	IsNew    bool   `json:"isNew"`
}

type ScanItem struct {
	Key               string                 `json:"key"`
	Slug              string                 `json:"slug"`
	Name              string                 `json:"name"`
	ParentKey         string                 `json:"parentKey"`
	ParentSlug        string                 `json:"parentSlug"`
	ParentName        string                 `json:"parentName"`
	GitURL            string                 `json:"gitUrl"`
	GitKey            string                 `json:"gitKey"`
	Description       string                 `json:"description"`
	Action            string                 `json:"action"` // "create" | "merge" | "exists"
	ExistingProjectID int64                  `json:"existingProjectId"`
	Locations         []ScanLocationProposal `json:"locations"`
	HasChildren       bool                   `json:"hasChildren"`
}

type ScanHostStatus struct {
	HostID     int64    `json:"hostId"`
	HostName   string   `json:"hostName"`
	Kind       string   `json:"kind"`
	ScanRoots  []string `json:"scanRoots"`
	FoundCount int      `json:"foundCount"`
	Error      string   `json:"error,omitempty"`
}

type ScanResult struct {
	Hosts []ScanHostStatus `json:"hosts"`
	Items []ScanItem       `json:"items"`
}

var ignoredDirNames = map[string]bool{
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	"target":       true,
	"__pycache__":  true,
	"tmp":          true,
}

func shouldSkipDirName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") {
		return true
	}
	return ignoredDirNames[strings.ToLower(name)]
}

func readLocalGitOrigin(dir string) (bool, string) {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return false, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin").Output(); err == nil {
		if u := strings.TrimSpace(string(out)); u != "" {
			return true, u
		}
	}
	// Fallback: pick first configured git remote if 'origin' doesn't exist.
	if remOut, err := exec.CommandContext(ctx, "git", "-C", dir, "remote").Output(); err == nil {
		for _, line := range strings.Split(string(remOut), "\n") {
			rem := strings.TrimSpace(line)
			if rem == "" {
				continue
			}
			if uOut, uerr := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", rem).Output(); uerr == nil {
				if u := strings.TrimSpace(string(uOut)); u != "" {
					return true, u
				}
			}
		}
	}
	return true, ""
}

func scanLocalRoot(host Host, root string) ([]DiscoveredDir, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	results := []DiscoveredDir{}
	for _, entry := range entries {
		if !entry.IsDir() || shouldSkipDirName(entry.Name()) {
			continue
		}
		dirPath := filepath.Join(root, entry.Name())
		isGit, gitURL := readLocalGitOrigin(dirPath)
		results = append(results, DiscoveredDir{
			HostID:      host.ID,
			HostName:    host.Name,
			Path:        dirPath,
			Name:        entry.Name(),
			IsGit:       isGit,
			GitURL:      gitURL,
			GitKey:      NormalizeGitURL(gitURL),
			Description: ExtractLocalDescription(dirPath, entry.Name()),
		})
		// Only inspect depth-2 sub-repositories inside composite/workspace parent folders (or even monorepos with nested git repos).
		subEntries, subErr := os.ReadDir(dirPath)
		if subErr != nil {
			continue
		}
		for _, sub := range subEntries {
			if !sub.IsDir() || shouldSkipDirName(sub.Name()) {
				continue
			}
			subPath := filepath.Join(dirPath, sub.Name())
			subGit, subURL := readLocalGitOrigin(subPath)
			if !subGit {
				continue
			}
			results = append(results, DiscoveredDir{
				HostID:      host.ID,
				HostName:    host.Name,
				Path:        subPath,
				Name:        sub.Name(),
				ParentPath:  dirPath,
				ParentName:  entry.Name(),
				IsGit:       true,
				GitURL:      subURL,
				GitKey:      NormalizeGitURL(subURL),
				Description: ExtractLocalDescription(subPath, sub.Name()),
			})
		}
	}
	return results, nil
}

func scanRemoteRoot(ctx context.Context, host Host, root string) ([]DiscoveredDir, error) {
	script := fmt.Sprintf(`
root=%s
[ -d "$root" ] || { echo "ERR:目录不存在：$root" >&2; exit 2; }
get_git_url() {
  u=$(git -C "$1" remote get-url origin 2>/dev/null || true)
  if [ -z "$u" ]; then
    r=$(git -C "$1" remote 2>/dev/null | head -n 1 || true)
    [ -n "$r" ] && u=$(git -C "$1" remote get-url "$r" 2>/dev/null || true)
  fi
  printf '%%s' "$u"
}
for d in "$root"/*; do
  [ -d "$d" ] || continue
  base=$(basename "$d")
  case "$base" in .*|node_modules|vendor|dist|build|target|__pycache__|tmp) continue ;; esac
  isgit=0
  url=""
  if [ -e "$d/.git" ]; then
    isgit=1
    url=$(get_git_url "$d")
  fi
  printf 'TOP\t%%s\t%%s\t%%s\t%%s\n' "$d" "$base" "$isgit" "$url"
  for s in "$d"/*; do
    [ -d "$s" ] || continue
    sbase=$(basename "$s")
    case "$sbase" in .*|node_modules|vendor|dist|build|target|__pycache__|tmp) continue ;; esac
    if [ -e "$s/.git" ]; then
      surl=$(get_git_url "$s")
      printf 'SUB\t%%s\t%%s\t%%s\t%%s\t%%s\n' "$s" "$sbase" "$d" "$base" "$surl"
    fi
  done
done
`, ShellQuote(root))

	sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=8"}
	sshArgs = append(sshArgs, host.SSHCommonArgs()...)
	sshArgs = append(sshArgs, host.SSHTarget(), "/bin/sh -c "+ShellQuote(script))
	cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s", msg)
	}
	results := []DiscoveredDir{}
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		switch parts[0] {
		case "TOP":
			if len(parts) < 5 {
				continue
			}
			results = append(results, DiscoveredDir{
				HostID:   host.ID,
				HostName: host.Name,
				Path:     parts[1],
				Name:     parts[2],
				IsGit:    parts[3] == "1",
				GitURL:   strings.TrimSpace(parts[4]),
				GitKey:   NormalizeGitURL(parts[4]),
			})
		case "SUB":
			if len(parts) < 6 {
				continue
			}
			results = append(results, DiscoveredDir{
				HostID:     host.ID,
				HostName:   host.Name,
				Path:       parts[1],
				Name:       parts[2],
				ParentPath: parts[3],
				ParentName: parts[4],
				IsGit:      true,
				GitURL:     strings.TrimSpace(parts[5]),
				GitKey:     NormalizeGitURL(parts[5]),
			})
		}
	}
	return results, nil
}

// ScanHosts discovers folders and git repos across selected hosts (all hosts if hostIDs is empty).
func ScanHosts(ctx context.Context, store *Store, hostIDs []int64) (ScanResult, error) {
	snapshot, err := store.Snapshot()
	if err != nil {
		return ScanResult{}, err
	}
	filter := map[int64]bool{}
	for _, id := range hostIDs {
		filter[id] = true
	}
	var allDiscovered []DiscoveredDir
	hostStatuses := []ScanHostStatus{}

	for _, host := range snapshot.Hosts {
		if len(filter) > 0 && !filter[host.ID] {
			continue
		}
		status := ScanHostStatus{
			HostID:    host.ID,
			HostName:  host.Name,
			Kind:      host.Kind,
			ScanRoots: host.ScanRoots,
		}
		if len(host.ScanRoots) == 0 {
			hostStatuses = append(hostStatuses, status)
			continue
		}
		var errs []string
		for _, root := range host.ScanRoots {
			var found []DiscoveredDir
			var scanErr error
			if host.Kind == HostKindLocal {
				found, scanErr = scanLocalRoot(host, root)
			} else {
				scanCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				found, scanErr = scanRemoteRoot(scanCtx, host, root)
				cancel()
				if scanErr == nil && len(found) > 0 {
					pmap := map[string]string{}
					for _, d := range found {
						pmap[d.Path] = d.Name
					}
					dctx, dcancel := context.WithTimeout(ctx, 20*time.Second)
					descs := ExtractRemoteDescriptions(dctx, host, pmap)
					dcancel()
					for i := range found {
						if desc := descs[found[i].Path]; desc != "" {
							found[i].Description = desc
						}
					}
				}
			}
			if scanErr != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", root, scanErr))
				continue
			}
			allDiscovered = append(allDiscovered, found...)
			status.FoundCount += len(found)
		}
		if len(errs) > 0 {
			status.Error = strings.Join(errs, "; ")
		}
		hostStatuses = append(hostStatuses, status)
	}

	items := BuildScanPlan(snapshot.Projects, allDiscovered)
	return ScanResult{Hosts: hostStatuses, Items: items}, nil
}

// BuildScanPlan merges cross-machine discoveries and compares them against existing projects.
func BuildScanPlan(existingProjects []Project, discovered []DiscoveredDir) []ScanItem {
	type cluster struct {
		key         string
		name        string
		slug        string
		parentKey   string
		parentSlug  string
		parentName  string
		gitURL      string
		gitKey      string
		description string
		locs        []DiscoveredDir
	}

	// Build lookup maps for existing projects.
	existingByID := map[int64]Project{}
	existingByLoc := map[string]Project{}
	existingByGit := map[string]Project{}
	existingTopBySlug := map[string]Project{}
	existingTopByName := map[string]Project{}
	existingChildByParentAndName := map[string]Project{}
	for _, p := range existingProjects {
		existingByID[p.ID] = p
		for _, loc := range p.Locations {
			existingByLoc[fmt.Sprintf("%d|%s", loc.HostID, loc.Path)] = p
		}
		if p.GitKey != "" {
			if _, exists := existingByGit[p.GitKey]; !exists {
				existingByGit[p.GitKey] = p
			}
		}
		if p.ParentID == nil {
			existingTopBySlug[strings.ToLower(p.Slug)] = p
			existingTopByName[strings.ToLower(p.Name)] = p
		} else {
			existingChildByParentAndName[fmt.Sprintf("%d|%s", *p.ParentID, strings.ToLower(p.Name))] = p
		}
	}

	// 1. Cluster TOP directories across machines (by gitKey first, then lowercase name).
	topClusters := []*cluster{}
	topByKey := map[string]*cluster{}
	topByPath := map[string]*cluster{} // hostID|path -> cluster

	for _, d := range discovered {
		if d.ParentPath != "" {
			continue
		}
		key := "top:name:" + strings.ToLower(d.Name)
		if d.GitKey != "" {
			key = "top:git:" + d.GitKey
		}
		c, ok := topByKey[key]
		if !ok {
			// Also check if an existing cluster already has the same name (in case one copy is git and one isn't).
			nameKey := "top:name:" + strings.ToLower(d.Name)
			if existingC, found := topByKey[nameKey]; found {
				c = existingC
				ok = true
			}
		}
		if !ok {
			c = &cluster{
				key:  key,
				name: d.Name,
				slug: SanitizeSlugSegment(d.Name),
			}
			topClusters = append(topClusters, c)
			topByKey[key] = c
			topByKey["top:name:"+strings.ToLower(d.Name)] = c
		}
		if c.gitURL == "" && d.GitURL != "" {
			c.gitURL = d.GitURL
			c.gitKey = d.GitKey
		}
		if c.description == "" && d.Description != "" {
			c.description = d.Description
		}
		c.locs = append(c.locs, d)
		topByPath[fmt.Sprintf("%d|%s", d.HostID, d.Path)] = c
	}

	// 2. Cluster SUB directories under their parent cluster (by parent+gitKey first, then parent+lowercase name).
	subClusters := []*cluster{}
	subByKey := map[string]*cluster{}
	hasChildrenByParentKey := map[string]bool{}

	for _, d := range discovered {
		if d.ParentPath == "" {
			continue
		}
		parentCluster := topByPath[fmt.Sprintf("%d|%s", d.HostID, d.ParentPath)]
		if parentCluster == nil {
			continue
		}
		hasChildrenByParentKey[parentCluster.key] = true
		subKey := parentCluster.key + "|name:" + strings.ToLower(d.Name)
		if d.GitKey != "" {
			subKey = parentCluster.key + "|git:" + d.GitKey
		}
		c, ok := subByKey[subKey]
		if !ok {
			nameKey := parentCluster.key + "|name:" + strings.ToLower(d.Name)
			if existingC, found := subByKey[nameKey]; found {
				c = existingC
				ok = true
			}
		}
		if !ok {
			displayName := d.Name
			if d.GitKey != "" {
				// Prefer the repo name from Git URL when cross-machine folder names differ (e.g., acme vs acme_api).
				parts := strings.Split(d.GitKey, "/")
				if repoName := parts[len(parts)-1]; repoName != "" {
					displayName = repoName
				}
			}
			c = &cluster{
				key:        subKey,
				name:       displayName,
				slug:       parentCluster.slug + "/" + SanitizeSlugSegment(displayName),
				parentKey:  parentCluster.key,
				parentSlug: parentCluster.slug,
				parentName: parentCluster.name,
			}
			subClusters = append(subClusters, c)
			subByKey[subKey] = c
			subByKey[parentCluster.key+"|name:"+strings.ToLower(d.Name)] = c
		}
		if c.gitURL == "" && d.GitURL != "" {
			c.gitURL = d.GitURL
			c.gitKey = d.GitKey
		}
		if c.description == "" && d.Description != "" {
			c.description = d.Description
		}
		c.locs = append(c.locs, d)
	}

	// Match parent clusters to existing projects first so child clusters know existing parent IDs.
	matchedParentID := map[string]int64{}
	matchedParentSlug := map[string]string{}

	buildItem := func(c *cluster) ScanItem {
		var matched *Project
		for _, loc := range c.locs {
			if p, ok := existingByLoc[fmt.Sprintf("%d|%s", loc.HostID, loc.Path)]; ok {
				cp := p
				matched = &cp
				break
			}
		}
		if matched == nil && c.gitKey != "" {
			if p, ok := existingByGit[c.gitKey]; ok {
				// Only reuse git match if parent relationship is compatible.
				if c.parentKey == "" && p.ParentID == nil {
					cp := p
					matched = &cp
				} else if c.parentKey != "" && p.ParentID != nil && matchedParentID[c.parentKey] == *p.ParentID {
					cp := p
					matched = &cp
				}
			}
		}
		if matched == nil && c.parentKey == "" {
			if p, ok := existingTopBySlug[strings.ToLower(c.slug)]; ok {
				cp := p
				matched = &cp
			} else if p, ok := existingTopByName[strings.ToLower(c.name)]; ok {
				cp := p
				matched = &cp
			}
		}
		if matched == nil && c.parentKey != "" {
			if pid := matchedParentID[c.parentKey]; pid > 0 {
				if p, ok := existingChildByParentAndName[fmt.Sprintf("%d|%s", pid, strings.ToLower(c.name))]; ok {
					cp := p
					matched = &cp
				}
			}
		}

		item := ScanItem{
			Key:         c.key,
			Slug:        c.slug,
			Name:        c.name,
			ParentKey:   c.parentKey,
			ParentSlug:  c.parentSlug,
			ParentName:  c.parentName,
			GitURL:      c.gitURL,
			GitKey:      c.gitKey,
			Description: c.description,
			HasChildren: hasChildrenByParentKey[c.key],
		}
		if c.parentKey != "" && matchedParentSlug[c.parentKey] != "" {
			item.ParentSlug = matchedParentSlug[c.parentKey]
			if matched == nil {
				item.Slug = item.ParentSlug + "/" + SanitizeSlugSegment(c.name)
			}
		}

		// Deduplicate locations in cluster.
		existingLocSet := map[string]bool{}
		if matched != nil {
			item.ExistingProjectID = matched.ID
			item.Slug = matched.Slug
			item.Name = matched.Name
			if c.parentKey == "" {
				matchedParentID[c.key] = matched.ID
				matchedParentSlug[c.key] = matched.Slug
			}
			for _, loc := range matched.Locations {
				existingLocSet[fmt.Sprintf("%d|%s", loc.HostID, loc.Path)] = true
			}
		}

		seenLoc := map[string]bool{}
		newLocCount := 0
		for _, loc := range c.locs {
			lk := fmt.Sprintf("%d|%s", loc.HostID, loc.Path)
			if seenLoc[lk] {
				continue
			}
			seenLoc[lk] = true
			isNew := !existingLocSet[lk]
			if isNew {
				newLocCount++
			}
			item.Locations = append(item.Locations, ScanLocationProposal{
				HostID:   loc.HostID,
				HostName: loc.HostName,
				Path:     loc.Path,
				IsNew:    isNew,
			})
		}

		needsGitBackfill := matched != nil && matched.GitURL == "" && c.gitURL != ""
		needsDescBackfill := matched != nil && matched.Description == "" && c.description != ""
		if matched == nil {
			item.Action = "create"
		} else if newLocCount > 0 || needsGitBackfill || needsDescBackfill {
			item.Action = "merge"
		} else {
			item.Action = "exists"
		}
		return item
	}

	// Sort top clusters alphabetically, then emit each parent followed immediately by its children!
	sort.Slice(topClusters, func(i, j int) bool {
		return strings.ToLower(topClusters[i].name) < strings.ToLower(topClusters[j].name)
	})
	childrenByParent := map[string][]*cluster{}
	for _, sc := range subClusters {
		childrenByParent[sc.parentKey] = append(childrenByParent[sc.parentKey], sc)
	}
	for pk := range childrenByParent {
		sort.Slice(childrenByParent[pk], func(i, j int) bool {
			return strings.ToLower(childrenByParent[pk][i].name) < strings.ToLower(childrenByParent[pk][j].name)
		})
	}

	items := make([]ScanItem, 0, len(topClusters)+len(subClusters))
	for _, tc := range topClusters {
		items = append(items, buildItem(tc))
		for _, sc := range childrenByParent[tc.key] {
			items = append(items, buildItem(sc))
		}
	}
	return items
}

type ImportRequest struct {
	GroupID        *int64     `json:"groupId"`
	DefaultHarness string     `json:"defaultHarness"`
	Items          []ScanItem `json:"items"`
}

type ImportSummary struct {
	CreatedProjects int `json:"createdProjects"`
	MergedProjects  int `json:"mergedProjects"`
	AddedLocations  int `json:"addedLocations"`
	UpdatedGitURLs  int `json:"updatedGitUrls"`
}

func ApplyScanImport(store *Store, req ImportRequest) (ImportSummary, error) {
	harness := strings.TrimSpace(req.DefaultHarness)
	if harness == "" {
		harness = store.defaultHarness
	}
	if err := ValidateHarness(harness); err != nil {
		return ImportSummary{}, err
	}
	var summary ImportSummary
	parentIDByKey := map[string]int64{}

	// Pass 1: top-level items first, then child items.
	ordered := make([]ScanItem, 0, len(req.Items))
	for _, item := range req.Items {
		if item.ParentKey == "" {
			ordered = append(ordered, item)
		}
	}
	for _, item := range req.Items {
		if item.ParentKey != "" {
			ordered = append(ordered, item)
		}
	}

	for _, item := range ordered {
		if item.Action == "exists" {
			if item.ParentKey == "" && item.ExistingProjectID > 0 {
				parentIDByKey[item.Key] = item.ExistingProjectID
			}
			continue
		}
		if item.ExistingProjectID > 0 {
			existing, err := store.GetProject(item.ExistingProjectID)
			if err == nil {
				merged := false
				for _, loc := range item.Locations {
					if !loc.IsNew {
						continue
					}
					if err := store.AddProjectLocation(existing.ID, loc.HostID, loc.Path, ""); err == nil {
						summary.AddedLocations++
						merged = true
					}
				}
				if existing.GitURL == "" && item.GitURL != "" {
					if err := store.UpdateProjectGitURL(existing.ID, item.GitURL); err == nil {
						summary.UpdatedGitURLs++
						merged = true
					}
				}
				if existing.Description == "" && item.Description != "" {
					if err := store.UpdateProjectDescription(existing.ID, item.Description, false); err == nil {
						merged = true
					}
				}
				if merged {
					summary.MergedProjects++
				}
				if item.ParentKey == "" {
					parentIDByKey[item.Key] = existing.ID
				}
				continue
			}
		}

		// Create new project or subproject.
		var parentID *int64
		if item.ParentKey != "" {
			if pid, ok := parentIDByKey[item.ParentKey]; ok && pid > 0 {
				v := pid
				parentID = &v
			} else if item.ParentSlug != "" {
				if p, err := store.FindProjectBySlug(item.ParentSlug); err == nil && p.ParentID == nil {
					v := p.ID
					parentID = &v
					parentIDByKey[item.ParentKey] = p.ID
				}
			}
		}

		locs := make([]ProjectLocation, 0, len(item.Locations))
		for _, loc := range item.Locations {
			locs = append(locs, ProjectLocation{HostID: loc.HostID, Path: loc.Path})
		}
		if len(locs) == 0 {
			continue
		}

		slug := item.Slug
		// Ensure unique slug if colliding.
		candidate := slug
		for suffix := 2; ; suffix++ {
			if _, err := store.FindProjectBySlug(candidate); err != nil {
				slug = candidate
				break
			}
			candidate = fmt.Sprintf("%s-%d", slug, suffix)
		}

		created, err := store.CreateProject(Project{
			Slug:           slug,
			Name:           item.Name,
			GroupID:        req.GroupID,
			ParentID:       parentID,
			GitURL:         item.GitURL,
			Description:    item.Description,
			DefaultHarness: harness,
			Locations:      locs,
		})
		if err != nil {
			return summary, fmt.Errorf("导入「%s」失败：%w", item.Name, err)
		}
		summary.CreatedProjects++
		summary.AddedLocations += len(created.Locations)
		if item.ParentKey == "" {
			parentIDByKey[item.Key] = created.ID
		}
	}
	return summary, nil
}
