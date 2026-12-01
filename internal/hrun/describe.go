package hrun

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	reMDLink       = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	reMDImage      = regexp.MustCompile(`!\[[^\]]*\]\([^)]+\)`)
	reHTMLTag      = regexp.MustCompile(`<[^>]+>`)
	reMultiSpace   = regexp.MustCompile(`\s+`)
	reTOMLDesc     = regexp.MustCompile(`(?m)^\s*description\s*=\s*["']([^"'\n]+)["']`)
	reYAMLDesc     = regexp.MustCompile(`(?m)^\s*description\s*:\s*["']?([^"'\n]+)["']?`)
	reHeadingSep   = regexp.MustCompile(`\s*(?:—|–|-{1,2}|:|：|\|)\s+`)
)

var genericHeadings = map[string]bool{
	"readme": true, "overview": true, "introduction": true, "about": true,
	"getting started": true, "installation": true, "usage": true, "features": true,
	"documentation": true, "table of contents": true, "license": true,
	"简介": true, "概述": true, "介绍": true, "说明": true, "目录": true, "快速开始": true, "安装": true, "文档": true,
}

func truncateRunes(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return strings.TrimRight(string(r[:maxRunes-1]), " ,;，；、-—:") + "…"
}

func cleanInlineMarkdown(s string) string {
	s = reMDImage.ReplaceAllString(s, "")
	s = reMDLink.ReplaceAllString(s, "$1")
	s = reHTMLTag.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	s = strings.ReplaceAll(s, "`", "")
	s = reMultiSpace.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func isBoilerplateDesc(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	if len([]rune(lower)) < 6 {
		return true
	}
	for _, prefix := range []string{
		"this template provides a minimal setup",
		"this is a next.js project bootstrapped",
		"a new flutter project",
		"project setup",
		"recommended ide setup",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func ExtractMarkdownSummary(raw, projectName string) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(raw, "\n")

	// Strip YAML frontmatter if present at very start.
	start := 0
	for start < len(lines) && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	if start < len(lines) && strings.TrimSpace(lines[start]) == "---" {
		end := start + 1
		for end < len(lines) && strings.TrimSpace(lines[end]) != "---" {
			end++
		}
		if end < len(lines) {
			start = end + 1
		}
	}

	normProj := strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "", ".", "").Replace(projectName))
	inCode := false
	inHTMLComment := false
	headingSubtitle := ""
	paraLines := []string{}

	flushPara := func() string {
		if len(paraLines) == 0 {
			return ""
		}
		joined := cleanInlineMarkdown(strings.Join(paraLines, " "))
		paraLines = nil
		if joined == "" || isBoilerplateDesc(joined) {
			return ""
		}
		if strings.HasPrefix(joined, "http://") || strings.HasPrefix(joined, "https://") {
			return ""
		}
		return truncateRunes(joined, 180)
	}

	for i := start; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			if got := flushPara(); got != "" {
				return got
			}
			inCode = !inCode
			continue
		}
		if inCode {
			continue
		}
		if strings.Contains(trimmed, "<!--") {
			if !strings.Contains(trimmed, "-->") {
				inHTMLComment = true
			}
			continue
		}
		if inHTMLComment {
			if strings.Contains(trimmed, "-->") {
				inHTMLComment = false
			}
			continue
		}
		if trimmed == "" {
			if got := flushPara(); got != "" {
				return got
			}
			continue
		}
		// Skip horizontal rules, badges, pure HTML layout lines, markdown tables.
		if strings.HasPrefix(trimmed, "---") || strings.HasPrefix(trimmed, "===") || strings.HasPrefix(trimmed, "***") {
			continue
		}
		if strings.HasPrefix(trimmed, "![") || strings.HasPrefix(trimmed, "[![") || strings.HasPrefix(trimmed, "|") {
			continue
		}
		if strings.HasPrefix(trimmed, "<") && (strings.HasPrefix(trimmed, "<p") || strings.HasPrefix(trimmed, "<div") || strings.HasPrefix(trimmed, "<img") || strings.HasPrefix(trimmed, "<a ") || strings.HasPrefix(trimmed, "</") || strings.HasPrefix(trimmed, "<br") || strings.HasPrefix(trimmed, "<h") || strings.HasPrefix(trimmed, "<center")) {
			continue
		}

		// Heading handling: extract informative subtitle if present, otherwise skip title-only heading.
		if strings.HasPrefix(trimmed, "#") {
			if got := flushPara(); got != "" {
				return got
			}
			heading := cleanInlineMarkdown(strings.TrimLeft(trimmed, "# "))
			if heading == "" {
				continue
			}
			lowerH := strings.ToLower(heading)
			if genericHeadings[lowerH] {
				continue
			}
			if headingSubtitle == "" {
				if idx := reHeadingSep.FindStringIndex(heading); idx != nil {
					sub := strings.TrimSpace(heading[idx[1]:])
					if !isBoilerplateDesc(sub) {
						headingSubtitle = truncateRunes(sub, 180)
					}
				} else {
					normH := strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "", ".", "").Replace(heading))
					if normH != normProj && len([]rune(heading)) >= 8 && !genericHeadings[lowerH] {
						headingSubtitle = truncateRunes(heading, 180)
					}
				}
			}
			continue
		}

		// Blockquote tagline (e.g. `> Fast CLI workspace for ...`)
		if strings.HasPrefix(trimmed, ">") {
			q := cleanInlineMarkdown(strings.TrimLeft(trimmed, "> "))
			if q != "" && !isBoilerplateDesc(q) {
				paraLines = append(paraLines, q)
			}
			continue
		}

		// Bullet item only if we already started collecting or nothing else found yet
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			item := cleanInlineMarkdown(trimmed[2:])
			if item != "" && !isBoilerplateDesc(item) && headingSubtitle == "" {
				headingSubtitle = truncateRunes(item, 180)
			}
			continue
		}

		cleaned := cleanInlineMarkdown(trimmed)
		if cleaned != "" {
			paraLines = append(paraLines, cleaned)
			if len([]rune(strings.Join(paraLines, " "))) >= 180 {
				if got := flushPara(); got != "" {
					return got
				}
			}
		}
	}
	if got := flushPara(); got != "" {
		return got
	}
	return headingSubtitle
}

func extractManifestDescription(filename, raw string) string {
	lower := strings.ToLower(filename)
	switch lower {
	case "package.json", "composer.json":
		var pkg struct {
			Description string `json:"description"`
		}
		if err := json.Unmarshal([]byte(raw), &pkg); err == nil {
			d := strings.TrimSpace(pkg.Description)
			if d != "" && !isBoilerplateDesc(d) {
				return truncateRunes(d, 180)
			}
		}
	case "pyproject.toml", "cargo.toml":
		if m := reTOMLDesc.FindStringSubmatch(raw); len(m) == 2 {
			d := strings.TrimSpace(m[1])
			if d != "" && !isBoilerplateDesc(d) {
				return truncateRunes(d, 180)
			}
		}
	case "pubspec.yaml":
		if m := reYAMLDesc.FindStringSubmatch(raw); len(m) == 2 {
			d := strings.TrimSpace(m[1])
			if d != "" && !isBoilerplateDesc(d) {
				return truncateRunes(d, 180)
			}
		}
	}
	return ""
}

func readHeadFile(path string, maxBytes int64) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	buf := make([]byte, maxBytes)
	n, _ := f.Read(buf)
	if n <= 0 {
		return "", false
	}
	return string(buf[:n]), true
}

var (
	readmeCandidates = []string{
		"README.md", "README.zh.md", "README_CN.md", "README.zh-CN.md",
		"readme.md", "Readme.md", "README.txt", "README",
	}
	manifestCandidates = []string{
		"package.json", "pyproject.toml", "Cargo.toml", "pubspec.yaml", "composer.json",
	}
	secondaryDocCandidates = []string{
		"CLAUDE.md", "AGENTS.md", "PRD.md", "DESIGN.md",
		filepath.Join("docs", "README.md"),
	}
)

func ExtractLocalDescription(dir, projectName string) string {
	// 1. README files (primary human description)
	for _, name := range readmeCandidates {
		if raw, ok := readHeadFile(filepath.Join(dir, name), 6144); ok {
			if desc := ExtractMarkdownSummary(raw, projectName); desc != "" {
				return desc
			}
		}
	}
	// 2. Package manifests (package.json, pyproject.toml, Cargo.toml, pubspec.yaml)
	for _, name := range manifestCandidates {
		if raw, ok := readHeadFile(filepath.Join(dir, name), 4096); ok {
			if desc := extractManifestDescription(name, raw); desc != "" {
				return desc
			}
		}
	}
	// 3. AI / design docs (CLAUDE.md, AGENTS.md, PRD.md, DESIGN.md, docs/README.md)
	for _, name := range secondaryDocCandidates {
		if raw, ok := readHeadFile(filepath.Join(dir, name), 6144); ok {
			if desc := ExtractMarkdownSummary(raw, projectName); desc != "" {
				return desc
			}
		}
	}
	// 4. First top-level .md file if any
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				continue
			}
			if raw, ok := readHeadFile(filepath.Join(dir, e.Name()), 4096); ok {
				if desc := ExtractMarkdownSummary(raw, projectName); desc != "" {
					return desc
				}
			}
			break
		}
	}
	return ""
}

// ExtractRemoteDescriptions fetches raw README/manifest heads for multiple remote paths in a single SSH call.
func ExtractRemoteDescriptions(ctx context.Context, host Host, pathNames map[string]string) map[string]string {
	out := map[string]string{}
	if len(pathNames) == 0 || host.Kind == HostKindLocal {
		return out
	}
	paths := make([]string, 0, len(pathNames))
	for p := range pathNames {
		paths = append(paths, p)
	}
	pathsJSON, err := json.Marshal(paths)
	if err != nil {
		return out
	}

	pyScript := `import base64, json, os, sys
paths = json.loads(sys.argv[1])
cands = [
    ("md", "README.md"), ("md", "README.zh.md"), ("md", "README_CN.md"), ("md", "readme.md"), ("md", "README.txt"),
    ("mf", "package.json"), ("mf", "pyproject.toml"), ("mf", "Cargo.toml"), ("mf", "pubspec.yaml"),
    ("md", "CLAUDE.md"), ("md", "AGENTS.md"), ("md", "PRD.md"), ("md", "DESIGN.md"), ("md", "docs/README.md"),
]
for d in paths:
    if not os.path.isdir(d):
        continue
    for kind, rel in cands:
        fp = os.path.join(d, rel)
        if os.path.isfile(fp):
            try:
                with open(fp, "rb") as f:
                    data = f.read(6144)
                if data.strip():
                    b64 = base64.b64encode(data).decode("ascii")
                    print(f"{d}\t{kind}\t{os.path.basename(rel)}\t{b64}")
            except Exception:
                pass
`
	sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=8"}
	sshArgs = append(sshArgs, host.SSHCommonArgs()...)
	remoteCmd := "python3 -c " + ShellQuote(pyScript) + " " + ShellQuote(string(pathsJSON))
	sshArgs = append(sshArgs, host.SSHTarget(), remoteCmd)

	cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return out
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 4)
		if len(parts) < 4 {
			continue
		}
		dir, kind, fname, b64 := parts[0], parts[1], parts[2], parts[3]
		if out[dir] != "" {
			continue
		}
		rawBytes, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			continue
		}
		raw := string(rawBytes)
		var desc string
		if kind == "mf" {
			desc = extractManifestDescription(fname, raw)
		} else {
			desc = ExtractMarkdownSummary(raw, pathNames[dir])
		}
		if desc != "" {
			out[dir] = desc
		}
	}
	return out
}

type EnrichSummary struct {
	Scanned int `json:"scanned"`
	Updated int `json:"updated"`
}

func EnrichProjectDescriptions(ctx context.Context, store *Store, projectID int64, overwrite bool) (EnrichSummary, error) {
	snap, err := store.Snapshot()
	if err != nil {
		return EnrichSummary{}, err
	}
	hostByID := map[int64]Host{}
	for _, h := range snap.Hosts {
		hostByID[h.ID] = h
	}

	targets := []Project{}
	for _, p := range snap.Projects {
		if projectID > 0 && p.ID != projectID {
			continue
		}
		if !overwrite && strings.TrimSpace(p.Description) != "" {
			continue
		}
		targets = append(targets, p)
	}

	summary := EnrichSummary{Scanned: len(targets)}
	if len(targets) == 0 {
		return summary, nil
	}

	// Pass 1: try local paths first (instant).
	remaining := []Project{}
	for _, p := range targets {
		found := ""
		for _, loc := range p.Locations {
			if h, ok := hostByID[loc.HostID]; ok && h.Kind == HostKindLocal {
				if desc := ExtractLocalDescription(loc.Path, p.Name); desc != "" {
					found = desc
					break
				}
			}
		}
		if found != "" {
			if err := store.UpdateProjectDescription(p.ID, found, overwrite); err == nil {
				summary.Updated++
			}
		} else {
			remaining = append(remaining, p)
		}
	}

	// Pass 2: batch remote SSH hosts for any remaining projects.
	if len(remaining) > 0 {
		pathsByHost := map[int64]map[string]string{}
		for _, p := range remaining {
			for _, loc := range p.Locations {
				h, ok := hostByID[loc.HostID]
				if !ok || h.Kind == HostKindLocal {
					continue
				}
				if pathsByHost[h.ID] == nil {
					pathsByHost[h.ID] = map[string]string{}
				}
				pathsByHost[h.ID][loc.Path] = p.Name
			}
		}
		remoteDescs := map[string]string{} // hostID|path -> desc
		for hid, pmap := range pathsByHost {
			h := hostByID[hid]
			rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			got := ExtractRemoteDescriptions(rctx, h, pmap)
			cancel()
			for path, desc := range got {
				remoteDescs[fmt.Sprintf("%d|%s", hid, path)] = desc
			}
		}
		for _, p := range remaining {
			for _, loc := range p.Locations {
				if desc := remoteDescs[fmt.Sprintf("%d|%s", loc.HostID, loc.Path)]; desc != "" {
					if err := store.UpdateProjectDescription(p.ID, desc, overwrite); err == nil {
						summary.Updated++
					}
					break
				}
			}
		}
	}

	return summary, nil
}
