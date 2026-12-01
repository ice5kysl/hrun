package hrun

import (
	"database/sql"
	"hash/fnv"
	"net/http"
	"os"
	"sort"
	"strings"
)

type Tag struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Color string `json:"color"`
}

var TagColorPalette = []string{
	"#28cc18", // Jiker Green
	"#14b8a6", // Teal
	"#0ea5e9", // Sky
	"#84cc16", // Lime
	"#f59e0b", // Amber
	"#f97316", // Orange
	"#f43f5e", // Rose
	"#64748b", // Slate
}

var wellKnownTagColors = map[string]string{
	"go":         "#0ea5e9",
	"python":     "#f59e0b",
	"typescript": "#14b8a6",
	"node":       "#28cc18",
	"nextjs":     "#64748b",
	"vite":       "#84cc16",
	"rust":       "#f97316",
	"docker":     "#0ea5e9",
	"ios":        "#f43f5e",
	"java":       "#f97316",
	"flutter":    "#14b8a6",
	"multi-host": "#28cc18",
}

func DefaultTagColor(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	if c, ok := wellKnownTagColors[lower]; ok {
		return c
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(lower))
	return TagColorPalette[int(h.Sum32())%len(TagColorPalette)]
}

func NormalizeTagName(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimLeft(s, "#")
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, ",", " ")
	s = strings.Join(strings.Fields(s), "-")
	return s
}

func NormalizeTagList(raw []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		n := NormalizeTagName(item)
		if n == "" || len([]rune(n)) > 32 {
			continue
		}
		key := strings.ToLower(n)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i]) < strings.ToLower(out[j])
	})
	return out
}

func NormalizeTagColor(raw, name string) string {
	c := strings.TrimSpace(raw)
	if len(c) == 7 && c[0] == '#' {
		valid := true
		for _, ch := range c[1:] {
			if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
				valid = false
				break
			}
		}
		if valid {
			return strings.ToLower(c)
		}
	}
	return DefaultTagColor(name)
}

func (s *Store) ListTags() ([]Tag, error) {
	rows, err := s.db.Query("SELECT id, name, color FROM tags ORDER BY name COLLATE NOCASE, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := []Tag{}
	for rows.Next() {
		var t Tag
		if err := rows.Scan(&t.ID, &t.Name, &t.Color); err != nil {
			return nil, err
		}
		if t.Color == "" {
			t.Color = DefaultTagColor(t.Name)
		}
		tags = append(tags, t)
	}
	return tags, rows.Err()
}

func (s *Store) CreateTag(name, color string) (Tag, error) {
	name = NormalizeTagName(name)
	if name == "" {
		return Tag{}, NewAPIError(http.StatusBadRequest, "标签名称不能为空")
	}
	if len([]rune(name)) > 32 {
		return Tag{}, NewAPIError(http.StatusBadRequest, "标签名称不能超过 32 个字符")
	}
	color = NormalizeTagColor(color, name)
	res, err := s.db.Exec("INSERT INTO tags (name, color) VALUES (?, ?)", name, color)
	if isUniqueConstraintErr(err) {
		return Tag{}, NewAPIError(http.StatusConflict, "标签已存在："+name)
	}
	if err != nil {
		return Tag{}, err
	}
	id, err := res.LastInsertId()
	return Tag{ID: id, Name: name, Color: color}, err
}

func (s *Store) UpdateTag(id int64, name, color string) (Tag, error) {
	name = NormalizeTagName(name)
	if name == "" {
		return Tag{}, NewAPIError(http.StatusBadRequest, "标签名称不能为空")
	}
	if len([]rune(name)) > 32 {
		return Tag{}, NewAPIError(http.StatusBadRequest, "标签名称不能超过 32 个字符")
	}
	color = NormalizeTagColor(color, name)
	res, err := s.db.Exec("UPDATE tags SET name = ?, color = ? WHERE id = ?", name, color, id)
	if isUniqueConstraintErr(err) {
		return Tag{}, NewAPIError(http.StatusConflict, "标签名称已存在："+name)
	}
	if err != nil {
		return Tag{}, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return Tag{}, NewAPIError(http.StatusNotFound, "标签不存在")
	}
	return Tag{ID: id, Name: name, Color: color}, nil
}

func (s *Store) DeleteTag(id int64) error {
	res, err := s.db.Exec("DELETE FROM tags WHERE id = ?", id)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return NewAPIError(http.StatusNotFound, "标签不存在")
	}
	return nil
}

func ensureTagIDTx(tx *sql.Tx, rawName string) (int64, string, error) {
	name := NormalizeTagName(rawName)
	if name == "" {
		return 0, "", nil
	}
	var id int64
	var existingName string
	err := tx.QueryRow("SELECT id, name FROM tags WHERE name = ?", name).Scan(&id, &existingName)
	if err == nil {
		return id, existingName, nil
	}
	if err != sql.ErrNoRows {
		return 0, "", err
	}
	color := DefaultTagColor(name)
	res, err := tx.Exec("INSERT INTO tags (name, color) VALUES (?, ?)", name, color)
	if err != nil {
		return 0, "", err
	}
	id, err = res.LastInsertId()
	return id, name, err
}

func syncProjectTagsTx(tx *sql.Tx, projectID int64, rawTags []string) ([]string, error) {
	clean := NormalizeTagList(rawTags)
	if _, err := tx.Exec("DELETE FROM project_tags WHERE project_id = ?", projectID); err != nil {
		return nil, err
	}
	finalNames := make([]string, 0, len(clean))
	for _, name := range clean {
		tagID, canonical, err := ensureTagIDTx(tx, name)
		if err != nil {
			return nil, err
		}
		if tagID <= 0 {
			continue
		}
		if _, err := tx.Exec("INSERT OR IGNORE INTO project_tags (project_id, tag_id) VALUES (?, ?)", projectID, tagID); err != nil {
			return nil, err
		}
		finalNames = append(finalNames, canonical)
	}
	return finalNames, nil
}

func (s *Store) AddProjectTags(projectID int64, tagNames []string) ([]string, error) {
	project, err := s.GetProject(projectID)
	if err != nil {
		return nil, err
	}
	merged := append([]string{}, project.Tags...)
	merged = append(merged, tagNames...)
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	finalNames, err := syncProjectTagsTx(tx, projectID, merged)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return finalNames, nil
}

/* ---------- Auto-Detect Tech Stack & Metadata Tags ---------- */

type AutoTagItem struct {
	ProjectID   int64    `json:"projectId"`
	ProjectSlug string   `json:"projectSlug"`
	ProjectName string   `json:"projectName"`
	AddedTags   []string `json:"addedTags"`
}

type AutoTagReport struct {
	Applied         bool          `json:"applied"`
	UpdatedProjects int           `json:"updatedProjects"`
	AddedLinks      int           `json:"addedLinks"`
	Items           []AutoTagItem `json:"items"`
}

func detectLocalDirTags(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	has := map[string]bool{}
	hasSuffix := func(suf string) bool {
		for _, e := range entries {
			if strings.HasSuffix(strings.ToLower(e.Name()), suf) {
				return true
			}
		}
		return false
	}
	for _, e := range entries {
		has[strings.ToLower(e.Name())] = true
	}
	tags := []string{}
	if has["go.mod"] {
		tags = append(tags, "go")
	}
	if has["pyproject.toml"] || has["requirements.txt"] || has["setup.py"] || has["pipfile"] {
		tags = append(tags, "python")
	}
	if has["tsconfig.json"] {
		tags = append(tags, "typescript")
	}
	if has["package.json"] {
		tags = append(tags, "node")
		if has["next.config.js"] || has["next.config.mjs"] || has["next.config.ts"] {
			tags = append(tags, "nextjs")
		}
		if has["vite.config.js"] || has["vite.config.ts"] || has["vite.config.mjs"] {
			tags = append(tags, "vite")
		}
	}
	if has["cargo.toml"] {
		tags = append(tags, "rust")
	}
	if has["dockerfile"] || has["docker-compose.yml"] || has["docker-compose.yaml"] || has["compose.yml"] {
		tags = append(tags, "docker")
	}
	if has["package.swift"] || hasSuffix(".xcodeproj") || hasSuffix(".xcworkspace") {
		tags = append(tags, "ios")
	}
	if has["pom.xml"] || has["build.gradle"] || has["build.gradle.kts"] {
		tags = append(tags, "java")
	}
	if has["pubspec.yaml"] {
		tags = append(tags, "flutter")
	}
	return tags
}

func (s *Store) AutoTagProjects(apply bool) (AutoTagReport, error) {
	snap, err := s.Snapshot()
	if err != nil {
		return AutoTagReport{}, err
	}
	hostByID := map[int64]Host{}
	for _, h := range snap.Hosts {
		hostByID[h.ID] = h
	}

	report := AutoTagReport{
		Applied: apply,
		Items:   []AutoTagItem{},
	}

	var tx *sql.Tx
	if apply {
		tx, err = s.db.Begin()
		if err != nil {
			return AutoTagReport{}, err
		}
		defer tx.Rollback()
	}

	for _, p := range snap.Projects {
		existing := map[string]bool{}
		for _, tg := range p.Tags {
			existing[strings.ToLower(tg)] = true
		}

		candidates := []string{}
		seenHosts := map[int64]bool{}
		for _, loc := range p.Locations {
			seenHosts[loc.HostID] = true
			if h, ok := hostByID[loc.HostID]; ok && h.Kind == HostKindLocal {
				candidates = append(candidates, detectLocalDirTags(loc.Path)...)
			}
		}
		if len(seenHosts) >= 2 {
			candidates = append(candidates, "multi-host")
		}

		// Filter to only new tags not already present on project
		toAdd := []string{}
		for _, c := range NormalizeTagList(candidates) {
			if !existing[strings.ToLower(c)] {
				toAdd = append(toAdd, c)
			}
		}
		if len(toAdd) == 0 {
			continue
		}

		if apply {
			for _, name := range toAdd {
				tagID, _, err := ensureTagIDTx(tx, name)
				if err != nil {
					return AutoTagReport{}, err
				}
				if tagID > 0 {
					if _, err := tx.Exec("INSERT OR IGNORE INTO project_tags (project_id, tag_id) VALUES (?, ?)", p.ID, tagID); err != nil {
						return AutoTagReport{}, err
					}
				}
			}
		}
		report.UpdatedProjects++
		report.AddedLinks += len(toAdd)
		report.Items = append(report.Items, AutoTagItem{
			ProjectID:   p.ID,
			ProjectSlug: p.Slug,
			ProjectName: p.Name,
			AddedTags:   toAdd,
		})
	}

	if apply {
		if err := tx.Commit(); err != nil {
			return AutoTagReport{}, err
		}
	}
	return report, nil
}
