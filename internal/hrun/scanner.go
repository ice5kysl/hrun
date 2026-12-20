package hrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

type DiscoveredDir struct {
	HostID      int64
	HostName    string
	HostKind    string
	Path        string
	Name        string
	ParentPath  string
	ParentName  string
	IsGit       bool
	GitURL      string
	GitKey      string
	Description string
}

type ScanLocationProposal struct {
	HostID       int64  `json:"hostId"`
	HostName     string `json:"hostName"`
	Path         string `json:"path"`
	IsNew        bool   `json:"isNew"`
	RelocateFrom string `json:"relocateFrom,omitempty"`
}

type ScanItem struct {
	Key               string                 `json:"key"`
	Slug              string                 `json:"slug"`
	Name              string                 `json:"name"`
	Depth             int                    `json:"depth"`
	ParentKey         string                 `json:"parentKey"`
	ParentSlug        string                 `json:"parentSlug"`
	ParentName        string                 `json:"parentName"`
	GitURL            string                 `json:"gitUrl"`
	GitKey            string                 `json:"gitKey"`
	Description       string                 `json:"description"`
	Action            string                 `json:"action"` // "create" | "merge" | "relocate" | "exists"
	ExistingProjectID int64                  `json:"existingProjectId"`
	RelocateParent    bool                   `json:"relocateParent,omitempty"`
	Locations         []ScanLocationProposal `json:"locations"`
	HasChildren       bool                   `json:"hasChildren"`
}

type StaleLocation struct {
	LocationID     int64  `json:"locationId"`
	ProjectID      int64  `json:"projectId"`
	ProjectSlug    string `json:"projectSlug"`
	ProjectName    string `json:"projectName"`
	HostID         int64  `json:"hostId"`
	HostName       string `json:"hostName"`
	Path           string `json:"path"`
	IsLastLocation bool   `json:"isLastLocation"`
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
	Hosts          []ScanHostStatus `json:"hosts"`
	Items          []ScanItem       `json:"items"`
	StaleLocations []StaleLocation  `json:"staleLocations,omitempty"`
}

var ignoredDirNames = map[string]bool{
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	"target":       true,
	"__pycache__":  true,
	"tmp":          true,
	"venv":         true,
	"env":          true,
	"out":          true,
	"coverage":     true,
}

var projectMarkerFiles = []string{
	"package.json",
	"go.mod",
	"Cargo.toml",
	"pyproject.toml",
	"pom.xml",
	"build.gradle",
	"build.gradle.kts",
	"Package.swift",
	"Gemfile",
	"composer.json",
	"CMakeLists.txt",
	"Dockerfile",
	"docker-compose.yml",
	"docker-compose.yaml",
}

func hasLocalProjectMarker(dir string) bool {
	for _, marker := range projectMarkerFiles {
		if fi, err := os.Stat(filepath.Join(dir, marker)); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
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

func scanLocalSubRepos(host Host, parentPath, parentName string, remainingDepth int, allowNonGitDirect bool, out *[]DiscoveredDir) bool {
	if remainingDepth <= 0 {
		return false
	}
	entries, err := os.ReadDir(parentPath)
	if err != nil {
		return false
	}
	foundAny := false
	for _, entry := range entries {
		if !entry.IsDir() || shouldSkipDirName(entry.Name()) {
			continue
		}
		subPath := filepath.Join(parentPath, entry.Name())
		subName := entry.Name()
		subGit, subURL := readLocalGitOrigin(subPath)
		if subGit {
			*out = append(*out, DiscoveredDir{
				HostID:      host.ID,
				HostName:    host.Name,
				HostKind:    host.Kind,
				Path:        subPath,
				Name:        subName,
				ParentPath:  parentPath,
				ParentName:  parentName,
				IsGit:       true,
				GitURL:      subURL,
				GitKey:      NormalizeGitURL(subURL),
				Description: ExtractLocalDescription(subPath, subName),
			})
			foundAny = true
			// Also descend inside a Git repo (e.g. monorepo/umbrella workspace like Cordis/qforge
			// containing nested sub-repos platform/, mcp/mcp-knowledge/, or Vme/Vme.world/wechat-bridge).
			if remainingDepth > 1 {
				scanLocalSubRepos(host, subPath, subName, remainingDepth-1, false, out)
			}
			continue
		}
		if allowNonGitDirect && hasLocalProjectMarker(subPath) {
			*out = append(*out, DiscoveredDir{
				HostID:      host.ID,
				HostName:    host.Name,
				HostKind:    host.Kind,
				Path:        subPath,
				Name:        subName,
				ParentPath:  parentPath,
				ParentName:  parentName,
				IsGit:       false,
				Description: ExtractLocalDescription(subPath, subName),
			})
			foundAny = true
			if remainingDepth > 1 {
				scanLocalSubRepos(host, subPath, subName, remainingDepth-1, false, out)
			}
			continue
		}
		if remainingDepth > 1 {
			nested := []DiscoveredDir{}
			if scanLocalSubRepos(host, subPath, subName, remainingDepth-1, false, &nested) {
				*out = append(*out, DiscoveredDir{
					HostID:      host.ID,
					HostName:    host.Name,
					HostKind:    host.Kind,
					Path:        subPath,
					Name:        subName,
					ParentPath:  parentPath,
					ParentName:  parentName,
					IsGit:       false,
					Description: ExtractLocalDescription(subPath, subName),
				})
				*out = append(*out, nested...)
				foundAny = true
			}
		}
	}
	return foundAny
}

func scanLocalRoot(host Host, root string) ([]DiscoveredDir, error) {
	root = ExpandHomePath(strings.TrimSpace(root))
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrPermission) || strings.Contains(strings.ToLower(err.Error()), "operation not permitted") {
			return nil, fmt.Errorf("权限受限（macOS 保护目录）：请在「系统设置 → 隐私与安全性 → 文件与文件夹」为当前终端授权访问后重启终端")
		}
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
			HostKind:    host.Kind,
			Path:        dirPath,
			Name:        entry.Name(),
			IsGit:       isGit,
			GitURL:      gitURL,
			GitKey:      NormalizeGitURL(gitURL),
			Description: ExtractLocalDescription(dirPath, entry.Name()),
		})
		// For workspace/container folders without .git (e.g. LLM/LLMPool/* or Yao.energy/{apps,pipelines,hub}/*),
		// descend up to 3 levels to discover nested Git repos and emit intermediate container folders along the path.
		// For top-level Git repos, descend up to 2 levels to catch nested sub-repos / submodules.
		maxSubDepth := 3
		allowNonGitDirect := false
		if isGit {
			maxSubDepth = 2
		} else {
			allowNonGitDirect = !hasLocalProjectMarker(dirPath)
		}
		scanLocalSubRepos(host, dirPath, entry.Name(), maxSubDepth, allowNonGitDirect, &results)
	}
	return results, nil
}

func scanRemoteRoot(ctx context.Context, host Host, root string) ([]DiscoveredDir, error) {
	script := fmt.Sprintf(`
root=%s
case "$root" in
  "~") root="$HOME" ;;
  "~/"*) root="$HOME/${root#~/}" ;;
esac
[ -d "$root" ] || { echo "ERR:目录不存在：$root" >&2; exit 2; }
get_git_url() {
  u=$(git -C "$1" remote get-url origin 2>/dev/null || true)
  if [ -z "$u" ]; then
    r=$(git -C "$1" remote 2>/dev/null | head -n 1 || true)
    [ -n "$r" ] && u=$(git -C "$1" remote get-url "$r" 2>/dev/null || true)
  fi
  printf '%%s' "$u"
}
is_skip_dir() {
  case "$1" in
    .*|node_modules|vendor|dist|build|target|__pycache__|tmp|venv|env|out|coverage) return 0 ;;
    *) return 1 ;;
  esac
}
has_project_marker() {
  for mf in package.json go.mod Cargo.toml pyproject.toml pom.xml build.gradle build.gradle.kts Package.swift Gemfile composer.json CMakeLists.txt Dockerfile docker-compose.yml docker-compose.yaml; do
    [ -f "$1/$mf" ] && return 0
  done
  return 1
}
for d in "$root"/*; do
  [ -d "$d" ] || continue
  base=$(basename "$d")
  is_skip_dir "$base" && continue
  isgit=0
  url=""
  allow_nongit_sub=0
  if [ -e "$d/.git" ]; then
    isgit=1
    url=$(get_git_url "$d")
  elif ! has_project_marker "$d"; then
    allow_nongit_sub=1
  fi
  printf 'TOP\t%%s\t%%s\t%%s\t%%s\n' "$d" "$base" "$isgit" "$url"
  for s in "$d"/*; do
    [ -d "$s" ] || continue
    sbase=$(basename "$s")
    is_skip_dir "$sbase" && continue
    s_emitted=0
    if [ -e "$s/.git" ]; then
      surl=$(get_git_url "$s")
      printf 'SUB\t%%s\t%%s\t%%s\t%%s\t%%s\t1\n' "$s" "$sbase" "$d" "$base" "$surl"
      s_emitted=1
    elif [ "$allow_nongit_sub" -eq 1 ] && has_project_marker "$s"; then
      printf 'SUB\t%%s\t%%s\t%%s\t%%s\t\t0\n' "$s" "$sbase" "$d" "$base"
      s_emitted=1
    fi
    # Descend inside both container dirs and Git repos (to catch nested sub-repos at depth 3–4).
    for s2 in "$s"/*; do
      [ -d "$s2" ] || continue
      s2base=$(basename "$s2")
      is_skip_dir "$s2base" && continue
      s2_emitted=0
      if [ -e "$s2/.git" ]; then
        if [ "$s_emitted" -eq 0 ]; then
          printf 'SUB\t%%s\t%%s\t%%s\t%%s\t\t0\n' "$s" "$sbase" "$d" "$base"
          s_emitted=1
        fi
        s2url=$(get_git_url "$s2")
        printf 'SUB\t%%s\t%%s\t%%s\t%%s\t%%s\t1\n' "$s2" "$s2base" "$s" "$sbase" "$s2url"
        s2_emitted=1
      fi
      if [ "$isgit" -eq 0 ]; then
        for s3 in "$s2"/*; do
          [ -d "$s3" ] || continue
          s3base=$(basename "$s3")
          is_skip_dir "$s3base" && continue
          if [ -e "$s3/.git" ]; then
            if [ "$s_emitted" -eq 0 ]; then
              printf 'SUB\t%%s\t%%s\t%%s\t%%s\t\t0\n' "$s" "$sbase" "$d" "$base"
              s_emitted=1
            fi
            if [ "$s2_emitted" -eq 0 ]; then
              printf 'SUB\t%%s\t%%s\t%%s\t%%s\t\t0\n' "$s2" "$s2base" "$s" "$sbase"
              s2_emitted=1
            fi
            s3url=$(get_git_url "$s3")
            printf 'SUB\t%%s\t%%s\t%%s\t%%s\t%%s\t1\n' "$s3" "$s3base" "$s2" "$s2base" "$s3url"
          fi
        done
      fi
    done
  done
done
`, ShellQuote(root))

	sshArgs := host.SSHBatchArgs(8)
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
			subIsGit := true
			if len(parts) >= 7 {
				subIsGit = parts[6] == "1"
			}
			results = append(results, DiscoveredDir{
				HostID:     host.ID,
				HostName:   host.Name,
				Path:       parts[1],
				Name:       parts[2],
				ParentPath: parts[3],
				ParentName: parts[4],
				IsGit:      subIsGit,
				GitURL:     strings.TrimSpace(parts[5]),
				GitKey:     NormalizeGitURL(parts[5]),
			})
		}
	}
	return results, nil
}

// checkRemotePathsExist verifies which existing project paths on an SSH host are genuinely missing
// (FileNotFoundError / NotADirectoryError). Permission errors or SSH failures are conservatively treated
// as "exists/unknown" so HRun never flags protected or unreachable folders as stale.
func checkRemotePathsExist(ctx context.Context, host Host, paths []string) map[string]bool {
	missing := map[string]bool{}
	if len(paths) == 0 || host.Kind == HostKindLocal {
		return missing
	}
	payload, err := json.Marshal(paths)
	if err != nil {
		return missing
	}
	pyScript := `import errno, json, os, stat, sys
for p in json.load(sys.stdin):
    try:
        st = os.stat(p)
        print(("1\t" if stat.S_ISDIR(st.st_mode) else "0\t") + p)
    except OSError as e:
        if e.errno in (errno.ENOENT, errno.ENOTDIR):
            print("0\t" + p)
        else:
            print("1\t" + p)
`
	sshArgs := host.SSHBatchArgs(8)
	sshArgs = append(sshArgs, host.SSHTarget(), "python3 -c "+ShellQuote(pyScript))
	cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return missing
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "0\t") {
			missing[line[2:]] = true
		}
	}
	return missing
}

func normalizeProbeRoot(kind, raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if kind == HostKindLocal {
		p = ExpandHomePath(p)
		p = filepath.Clean(p)
	} else {
		p = strings.TrimRight(p, "/")
		if p == "" {
			p = "/"
		}
	}
	return p
}

func isPathUnderRoot(target, root string) bool {
	if root == "" {
		return false
	}
	if root == "/" {
		return strings.HasPrefix(target, "/")
	}
	r := strings.TrimRight(root, "/")
	t := strings.TrimRight(target, "/")
	return t == r || strings.HasPrefix(t, r+"/")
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
	type probeHostSpec struct {
		host        Host
		allClean    bool
		cleanRoots  []string
		failedRoots []string
	}
	var allDiscovered []DiscoveredDir
	hostStatuses := []ScanHostStatus{}
	probeSpecs := []probeHostSpec{}
	hostNameByID := map[int64]string{}
	for _, h := range snapshot.Hosts {
		hostNameByID[h.ID] = h.Name
	}

	for _, host := range snapshot.Hosts {
		if len(filter) > 0 && !filter[host.ID] {
			continue
		}
		effectiveRoots := host.ScanRoots
		if std := strings.TrimRight(strings.TrimSpace(host.StandardRoot), "/"); std != "" {
			effectiveRoots = normalizeScanRoots(append([]string{std}, effectiveRoots...))
		}
		status := ScanHostStatus{
			HostID:    host.ID,
			HostName:  host.Name,
			Kind:      host.Kind,
			ScanRoots: effectiveRoots,
		}
		if len(effectiveRoots) == 0 {
			hostStatuses = append(hostStatuses, status)
			continue
		}
		var errs []string
		var cleanRoots []string
		var failedRoots []string
		seenCleanRoot := map[string]bool{}
		addCleanRoot := func(r string) {
			nr := normalizeProbeRoot(host.Kind, r)
			if nr != "" && !seenCleanRoot[nr] {
				seenCleanRoot[nr] = true
				cleanRoots = append(cleanRoots, nr)
			}
		}
		for _, root := range effectiveRoots {
			var found []DiscoveredDir
			var scanErr error
			if host.Kind == HostKindLocal {
				found, scanErr = scanLocalRoot(host, root)
			} else {
				scanCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
				found, scanErr = scanRemoteRoot(scanCtx, host, root)
				cancel()
				if scanErr == nil && len(found) > 0 {
					pmap := map[string]string{}
					for _, d := range found {
						pmap[d.Path] = d.Name
					}
					dctx, dcancel := context.WithTimeout(ctx, 30*time.Second)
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
				if nr := normalizeProbeRoot(host.Kind, root); nr != "" {
					failedRoots = append(failedRoots, nr)
				}
				continue
			}
			addCleanRoot(root)
			if host.Kind != HostKindLocal {
				for _, d := range found {
					if d.ParentPath == "" && strings.HasPrefix(d.Path, "/") {
						if idx := strings.LastIndex(strings.TrimRight(d.Path, "/"), "/"); idx > 0 {
							addCleanRoot(d.Path[:idx])
						}
						break
					}
				}
			}
			for i := range found {
				if found[i].HostKind == "" {
					found[i].HostKind = host.Kind
				}
			}
			allDiscovered = append(allDiscovered, found...)
			status.FoundCount += len(found)
		}
		if len(errs) > 0 {
			status.Error = strings.Join(errs, "; ")
		}
		if len(cleanRoots) > 0 {
			probeSpecs = append(probeSpecs, probeHostSpec{
				host:        host,
				allClean:    len(errs) == 0,
				cleanRoots:  cleanRoots,
				failedRoots: failedRoots,
			})
		}
		hostStatuses = append(hostStatuses, status)
	}

	// Probe existing DB paths per successfully scanned root so a permission error on one root
	// (e.g. macOS TCC-protected ~/Documents) never suppresses stale/relocate detection under healthy roots (e.g. ~/Codes).
	missingLocs := map[string]bool{}
	if len(probeSpecs) > 0 {
		pathsByHost := map[int64][]string{}
		seenPath := map[string]bool{}
		for _, p := range snapshot.Projects {
			for _, loc := range p.Locations {
				lk := fmt.Sprintf("%d|%s", loc.HostID, loc.Path)
				if seenPath[lk] {
					continue
				}
				seenPath[lk] = true
				pathsByHost[loc.HostID] = append(pathsByHost[loc.HostID], loc.Path)
			}
		}
		for _, spec := range probeSpecs {
			host := spec.host
			allPaths := pathsByHost[host.ID]
			if len(allPaths) == 0 {
				continue
			}
			var paths []string
			if spec.allClean {
				paths = allPaths
			} else {
				for _, p := range allPaths {
					np := normalizeProbeRoot(host.Kind, p)
					underFailed := false
					for _, fr := range spec.failedRoots {
						if isPathUnderRoot(np, fr) {
							underFailed = true
							break
						}
					}
					if underFailed {
						continue
					}
					for _, cr := range spec.cleanRoots {
						if isPathUnderRoot(np, cr) {
							paths = append(paths, p)
							break
						}
					}
				}
			}
			if len(paths) == 0 {
				continue
			}
			if host.Kind == HostKindLocal {
				for _, p := range paths {
					fi, statErr := os.Stat(ExpandHomePath(p))
					if os.IsNotExist(statErr) || (statErr == nil && !fi.IsDir()) {
						missingLocs[fmt.Sprintf("%d|%s", host.ID, p)] = true
					}
				}
			} else {
				pctx, pcancel := context.WithTimeout(ctx, 15*time.Second)
				remMissing := checkRemotePathsExist(pctx, host, paths)
				pcancel()
				for p := range remMissing {
					missingLocs[fmt.Sprintf("%d|%s", host.ID, p)] = true
				}
			}
		}
	}

	items, staleLocs := BuildScanPlanWithLiveness(snapshot.Projects, allDiscovered, missingLocs, hostNameByID)
	return ScanResult{Hosts: hostStatuses, Items: items, StaleLocations: staleLocs}, nil
}

// BuildScanPlan merges cross-machine discoveries and compares them against existing projects.
func BuildScanPlan(existingProjects []Project, discovered []DiscoveredDir) []ScanItem {
	items, _ := BuildScanPlanWithLiveness(existingProjects, discovered, nil, nil)
	return items
}

// BuildScanPlanWithLiveness reconciles discoveries against existing projects and missing path probes,
// turning moved folders into in-place Relocate proposals and reporting remaining dead paths as StaleLocations.
func BuildScanPlanWithLiveness(existingProjects []Project, discovered []DiscoveredDir, missingLocs map[string]bool, hostNameByID map[int64]string) ([]ScanItem, []StaleLocation) {
	type cluster struct {
		key         string
		name        string
		slug        string
		depth       int
		parentKey   string
		parentSlug  string
		parentName  string
		gitURL      string
		gitKey      string
		description string
		locs        []DiscoveredDir
	}

	// Build lookup maps for existing projects (also index lowercase keys for case-insensitive macOS APFS dedup).
	existingByID := map[int64]Project{}
	existingByLoc := map[string]Project{}
	existingByLocCI := map[string]Project{}
	existingByGit := map[string]Project{}
	existingTopBySlug := map[string]Project{}
	existingTopByName := map[string]Project{}
	existingChildByParentAndName := map[string]Project{}
	for _, p := range existingProjects {
		existingByID[p.ID] = p
		for _, loc := range p.Locations {
			existingByLoc[fmt.Sprintf("%d|%s", loc.HostID, loc.Path)] = p
			existingByLocCI[fmt.Sprintf("%d|%s", loc.HostID, strings.ToLower(cleanPathForCompare(loc.Path)))] = p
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
	clusterByPath := map[string]*cluster{} // hostID|path -> cluster (all depths)
	parentKeyByClusterKey := map[string]string{}

	pendingSubs := make([]DiscoveredDir, 0, len(discovered))
	for _, d := range discovered {
		if d.ParentPath != "" {
			pendingSubs = append(pendingSubs, d)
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
				key:   key,
				name:  d.Name,
				slug:  SanitizeSlugSegment(d.Name),
				depth: 0,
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
		clusterByPath[fmt.Sprintf("%d|%s", d.HostID, d.Path)] = c
	}

	// 2. Cluster SUB directories at arbitrary depth level-by-level under their immediate parent cluster.
	subClusters := []*cluster{}
	subByKey := map[string]*cluster{}
	hasChildrenByParentKey := map[string]bool{}

	for len(pendingSubs) > 0 {
		nextPending := make([]DiscoveredDir, 0)
		progressed := false
		for _, d := range pendingSubs {
			parentCluster := clusterByPath[fmt.Sprintf("%d|%s", d.HostID, d.ParentPath)]
			if parentCluster == nil {
				nextPending = append(nextPending, d)
				continue
			}
			progressed = true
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
					// Prefer the repo name from Git URL when cross-machine folder names differ (e.g., llmpool vs llmpool_io),
					// while keeping intermediate prefixes if any were passed directly in d.Name.
					parts := strings.Split(d.GitKey, "/")
					if repoName := parts[len(parts)-1]; repoName != "" {
						if slash := strings.LastIndex(d.Name, "/"); slash >= 0 {
							prefixDir := d.Name[:slash]
							lowRepo := strings.ToLower(repoName)
							lowPref := strings.ToLower(strings.ReplaceAll(prefixDir, "/", "-"))
							if strings.HasPrefix(lowRepo, lowPref+"-") || strings.HasPrefix(lowRepo, lowPref+"_") {
								displayName = repoName
							} else {
								displayName = prefixDir + "/" + repoName
							}
						} else {
							displayName = repoName
						}
					}
				}
				c = &cluster{
					key:        subKey,
					name:       displayName,
					slug:       parentCluster.slug + "/" + SanitizeSlugSegment(displayName),
					depth:      parentCluster.depth + 1,
					parentKey:  parentCluster.key,
					parentSlug: parentCluster.slug,
					parentName: parentCluster.name,
				}
				subClusters = append(subClusters, c)
				subByKey[subKey] = c
				subByKey[parentCluster.key+"|name:"+strings.ToLower(d.Name)] = c
				parentKeyByClusterKey[c.key] = parentCluster.key
			}
			if c.gitURL == "" && d.GitURL != "" {
				c.gitURL = d.GitURL
				c.gitKey = d.GitKey
			}
			if c.description == "" && d.Description != "" {
				c.description = d.Description
			}
			c.locs = append(c.locs, d)
			clusterByPath[fmt.Sprintf("%d|%s", d.HostID, d.Path)] = c
		}
		if !progressed {
			break
		}
		pendingSubs = nextPending
	}

	// Match parent clusters to existing projects first (in DFS pre-order) so child clusters know existing parent IDs.
	matchedParentID := map[string]int64{}
	matchedParentSlug := map[string]string{}
	reconciledMissing := map[string]bool{}
	claimedMissing := map[string]bool{}

	hasMissingOnSameHost := func(p Project, locs []DiscoveredDir) bool {
		if len(missingLocs) == 0 {
			return false
		}
		hostSet := map[int64]bool{}
		for _, l := range locs {
			hostSet[l.HostID] = true
		}
		for _, el := range p.Locations {
			if hostSet[el.HostID] && missingLocs[fmt.Sprintf("%d|%s", el.HostID, el.Path)] {
				return true
			}
		}
		return false
	}

	isAncestorMatchedID := func(startClusterKey string, candidatePID int64) bool {
		cur := startClusterKey
		for cur != "" {
			if matchedParentID[cur] == candidatePID {
				return true
			}
			cur = parentKeyByClusterKey[cur]
		}
		return false
	}

	buildItem := func(c *cluster) ScanItem {
		var matched *Project
		relocateParent := false
		for _, loc := range c.locs {
			if p, ok := existingByLoc[fmt.Sprintf("%d|%s", loc.HostID, loc.Path)]; ok {
				cp := p
				matched = &cp
				break
			}
			if loc.HostKind == HostKindLocal && runtime.GOOS == "darwin" {
				if p, ok := existingByLocCI[fmt.Sprintf("%d|%s", loc.HostID, strings.ToLower(cleanPathForCompare(loc.Path)))]; ok {
					cp := p
					matched = &cp
					break
				}
			}
		}
		if matched == nil && c.gitKey != "" {
			if p, ok := existingByGit[c.gitKey]; ok {
				// Prefer same-hierarchy match; allow cross-hierarchy relocation when the old path on the same host is confirmed missing
				// or when an intermediate container folder was just inserted between p and its previous ancestor.
				if c.parentKey == "" && p.ParentID == nil {
					cp := p
					matched = &cp
				} else if c.parentKey != "" && p.ParentID != nil && matchedParentID[c.parentKey] == *p.ParentID {
					cp := p
					matched = &cp
				} else if c.parentKey != "" && p.ParentID != nil && matchedParentID[c.parentKey] == 0 && isAncestorMatchedID(c.parentKey, *p.ParentID) {
					cp := p
					matched = &cp
					relocateParent = true
				} else if hasMissingOnSameHost(p, c.locs) {
					cp := p
					matched = &cp
					relocateParent = true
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
		// Never collapse a child repository into its own parent container project.
		if c.parentKey != "" && matched != nil && matchedParentID[c.parentKey] > 0 && matched.ID == matchedParentID[c.parentKey] {
			matched = nil
			relocateParent = false
		}
		// If a matched sub-project's current parent_id does not match its immediate discovered parent folder
		// (e.g. upgrading from 2-level to 3-level where an intermediate container like LLM/LLMPool was inserted),
		// mark it to relocate under the immediate parent!
		if matched != nil && c.parentKey != "" {
			expectedPID := matchedParentID[c.parentKey]
			if expectedPID == 0 {
				relocateParent = true
			} else if matched.ParentID == nil || *matched.ParentID != expectedPID {
				relocateParent = true
			}
		}

		item := ScanItem{
			Key:            c.key,
			Slug:           c.slug,
			Name:           c.name,
			Depth:          c.depth,
			ParentKey:      c.parentKey,
			ParentSlug:     c.parentSlug,
			ParentName:     c.parentName,
			GitURL:         c.gitURL,
			GitKey:         c.gitKey,
			Description:    c.description,
			RelocateParent: relocateParent,
			HasChildren:    hasChildrenByParentKey[c.key],
		}
		if c.parentKey != "" && matchedParentSlug[c.parentKey] != "" {
			item.ParentSlug = matchedParentSlug[c.parentKey]
			if matched == nil {
				item.Slug = item.ParentSlug + "/" + SanitizeSlugSegment(c.name)
			}
		}

		// Deduplicate locations in cluster and detect in-place path relocations on the same host.
		existingLocSet := map[string]bool{}
		existingLocSetCI := map[string]bool{}
		missingByHost := map[int64][]string{}
		if matched != nil {
			item.ExistingProjectID = matched.ID
			item.Slug = matched.Slug
			item.Name = matched.Name
			matchedParentID[c.key] = matched.ID
			matchedParentSlug[c.key] = matched.Slug
			for _, loc := range matched.Locations {
				lk := fmt.Sprintf("%d|%s", loc.HostID, loc.Path)
				existingLocSet[lk] = true
				existingLocSetCI[fmt.Sprintf("%d|%s", loc.HostID, strings.ToLower(cleanPathForCompare(loc.Path)))] = true
				if missingLocs[lk] && !claimedMissing[lk] {
					missingByHost[loc.HostID] = append(missingByHost[loc.HostID], loc.Path)
				}
			}
		} else {
			// Record generated slug so newly created intermediate parents propagate their slug to children.
			matchedParentSlug[c.key] = item.Slug
		}

		seenLoc := map[string]bool{}
		newLocCount := 0
		relocateCount := 0
		for _, loc := range c.locs {
			lk := fmt.Sprintf("%d|%s", loc.HostID, loc.Path)
			lkCI := fmt.Sprintf("%d|%s", loc.HostID, strings.ToLower(cleanPathForCompare(loc.Path)))
			dedupKey := lk
			if loc.HostKind == HostKindLocal && runtime.GOOS == "darwin" {
				dedupKey = lkCI
			}
			if seenLoc[dedupKey] {
				continue
			}
			seenLoc[dedupKey] = true
			isNew := !existingLocSet[lk]
			if isNew && loc.HostKind == HostKindLocal && runtime.GOOS == "darwin" && existingLocSetCI[lkCI] {
				isNew = false
			}
			relocateFrom := ""
			if isNew && len(missingByHost[loc.HostID]) > 0 {
				relocateFrom = missingByHost[loc.HostID][0]
				missingByHost[loc.HostID] = missingByHost[loc.HostID][1:]
				oldKey := fmt.Sprintf("%d|%s", loc.HostID, relocateFrom)
				claimedMissing[oldKey] = true
				reconciledMissing[oldKey] = true
				relocateCount++
			} else if isNew {
				newLocCount++
			}
			item.Locations = append(item.Locations, ScanLocationProposal{
				HostID:       loc.HostID,
				HostName:     loc.HostName,
				Path:         loc.Path,
				IsNew:        isNew,
				RelocateFrom: relocateFrom,
			})
		}

		needsGitBackfill := matched != nil && matched.GitURL == "" && c.gitURL != ""
		needsDescBackfill := matched != nil && matched.Description == "" && c.description != ""
		if matched == nil {
			item.Action = "create"
		} else if relocateCount > 0 || relocateParent {
			item.Action = "relocate"
		} else if newLocCount > 0 || needsGitBackfill || needsDescBackfill {
			item.Action = "merge"
		} else {
			item.Action = "exists"
		}
		return item
	}

	// Sort clusters alphabetically at every level and emit in pre-order DFS so every parent precedes its descendants.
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
	var emitCluster func(c *cluster)
	emitCluster = func(c *cluster) {
		items = append(items, buildItem(c))
		for _, child := range childrenByParent[c.key] {
			emitCluster(child)
		}
	}
	for _, tc := range topClusters {
		emitCluster(tc)
	}

	// Collect remaining unreconciled missing paths as StaleLocations for explicit user review.
	staleLocs := []StaleLocation{}
	if len(missingLocs) > 0 {
		for _, p := range existingProjects {
			liveCount := 0
			for _, loc := range p.Locations {
				lk := fmt.Sprintf("%d|%s", loc.HostID, loc.Path)
				if !missingLocs[lk] || reconciledMissing[lk] {
					liveCount++
				}
			}
			for _, loc := range p.Locations {
				lk := fmt.Sprintf("%d|%s", loc.HostID, loc.Path)
				if !missingLocs[lk] || reconciledMissing[lk] {
					continue
				}
				hName := ""
				if hostNameByID != nil {
					hName = hostNameByID[loc.HostID]
				}
				staleLocs = append(staleLocs, StaleLocation{
					LocationID:     loc.ID,
					ProjectID:      p.ID,
					ProjectSlug:    p.Slug,
					ProjectName:    p.Name,
					HostID:         loc.HostID,
					HostName:       hName,
					Path:           loc.Path,
					IsLastLocation: liveCount == 0,
				})
			}
		}
		sort.Slice(staleLocs, func(i, j int) bool {
			if staleLocs[i].HostName != staleLocs[j].HostName {
				return staleLocs[i].HostName < staleLocs[j].HostName
			}
			return strings.ToLower(staleLocs[i].ProjectSlug) < strings.ToLower(staleLocs[j].ProjectSlug)
		})
	}
	return items, staleLocs
}

type ImportRequest struct {
	GroupID        *int64     `json:"groupId"`
	DefaultHarness string     `json:"defaultHarness"`
	Items          []ScanItem `json:"items"`
}

type ImportSummary struct {
	CreatedProjects    int `json:"createdProjects"`
	MergedProjects     int `json:"mergedProjects"`
	AddedLocations     int `json:"addedLocations"`
	RelocatedLocations int `json:"relocatedLocations"`
	UpdatedGitURLs     int `json:"updatedGitUrls"`
}

func ApplyScanImport(store *Store, req ImportRequest) (ImportSummary, error) {
	harness := strings.TrimSpace(req.DefaultHarness)
	if harness == "" {
		harness = store.defaultHarness
	}
	if err := store.ValidateHarness(harness); err != nil {
		return ImportSummary{}, err
	}
	var summary ImportSummary
	parentIDByKey := map[string]int64{}

	// Order items topologically (ancestors before descendants) regardless of caller ordering.
	itemByKey := make(map[string]ScanItem, len(req.Items))
	for _, it := range req.Items {
		if it.Key != "" {
			itemByKey[it.Key] = it
		}
	}
	ordered := make([]ScanItem, 0, len(req.Items))
	added := make([]bool, len(req.Items))
	addedKey := make(map[string]bool, len(req.Items))
	for len(ordered) < len(req.Items) {
		progressed := false
		for i, it := range req.Items {
			if added[i] {
				continue
			}
			if it.ParentKey == "" || addedKey[it.ParentKey] || itemByKey[it.ParentKey].Key == "" {
				ordered = append(ordered, it)
				added[i] = true
				if it.Key != "" {
					addedKey[it.Key] = true
				}
				progressed = true
			}
		}
		if !progressed {
			for i, it := range req.Items {
				if !added[i] {
					ordered = append(ordered, it)
					added[i] = true
				}
			}
			break
		}
	}

	resolveParentID := func(item ScanItem) *int64 {
		if item.ParentKey == "" {
			return nil
		}
		if pid, ok := parentIDByKey[item.ParentKey]; ok && pid > 0 {
			v := pid
			return &v
		}
		if item.ParentSlug != "" {
			if p, err := store.FindProjectBySlug(item.ParentSlug); err == nil {
				v := p.ID
				parentIDByKey[item.ParentKey] = p.ID
				return &v
			}
		}
		return nil
	}

	for _, item := range ordered {
		if item.Action == "exists" {
			if item.ExistingProjectID > 0 && item.Key != "" {
				parentIDByKey[item.Key] = item.ExistingProjectID
			}
			continue
		}
		if item.ExistingProjectID > 0 {
			existing, err := store.GetProject(item.ExistingProjectID)
			if err == nil {
				merged := false
				for _, loc := range item.Locations {
					if loc.RelocateFrom != "" {
						if updated, err := store.RelocateProjectLocation(existing.ID, loc.HostID, loc.RelocateFrom, loc.Path); err == nil && updated {
							summary.RelocatedLocations++
							merged = true
							continue
						}
					}
					if !loc.IsNew {
						continue
					}
					if err := store.AddProjectLocation(existing.ID, loc.HostID, loc.Path, ""); err == nil {
						summary.AddedLocations++
						merged = true
					}
				}
				if item.RelocateParent {
					if item.ParentKey == "" {
						if err := store.UpdateProjectParent(existing.ID, nil); err == nil {
							merged = true
						}
					} else if newParentID := resolveParentID(item); newParentID != nil && *newParentID != existing.ID {
						if err := store.UpdateProjectParent(existing.ID, newParentID); err == nil {
							merged = true
						}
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
				if item.Key != "" {
					parentIDByKey[item.Key] = existing.ID
				}
				continue
			}
		}

		// Create new project or subproject (at any depth).
		parentID := resolveParentID(item)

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
		if item.Key != "" {
			parentIDByKey[item.Key] = created.ID
		}
	}
	return summary, nil
}
