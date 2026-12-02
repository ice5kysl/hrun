package hrun

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type HarnessConfig struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Vendor    string   `json:"vendor"`
	Command   string   `json:"command"`
	Args      []string `json:"args"`
	Color     string   `json:"color"`
	IsBuiltin bool     `json:"isBuiltin"`
	IsCustom  bool     `json:"isCustom"`
}

type HarnessHostStatus struct {
	HostID     int64  `json:"hostId"`
	HostName   string `json:"hostName"`
	Kind       string `json:"kind"`
	Installed  bool   `json:"installed"`
	BinaryPath string `json:"binaryPath,omitempty"`
	Reachable  bool   `json:"reachable"`
}

type HarnessInfo struct {
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	Vendor        string              `json:"vendor"`
	Command       string              `json:"command"`
	Args          []string            `json:"args"`
	Color         string              `json:"color"`
	IsBuiltin     bool                `json:"isBuiltin"`
	IsCustom      bool                `json:"isCustom"`
	Installed     bool                `json:"installed"`
	BinaryPath    string              `json:"binaryPath,omitempty"`
	Version       string              `json:"version,omitempty"`
	IsDefault     bool                `json:"isDefault"`
	ProjectCount  int                 `json:"projectCount"`
	OverrideCount int                 `json:"overrideCount"`
	LaunchCount   int                 `json:"launchCount"`
	HostStatuses  []HarnessHostStatus `json:"hostStatuses,omitempty"`
}

var builtinHarnessPresets = []HarnessConfig{
	{
		ID: "agy", Name: "Antigravity CLI", Vendor: "Google",
		Command: "agy", Args: []string{"--dangerously-skip-permissions"},
		Color: "#28cc18", IsBuiltin: true,
	},
	{
		ID: "claude", Name: "Claude Code", Vendor: "Anthropic",
		Command: "claude", Args: []string{"--dangerously-skip-permissions"},
		Color: "#d97706", IsBuiltin: true,
	},
	{
		ID: "codex", Name: "Codex CLI", Vendor: "OpenAI",
		Command: "codex", Args: []string{"--full-auto"},
		Color: "#10b981", IsBuiltin: true,
	},
	{
		ID: "gemini", Name: "Gemini CLI", Vendor: "Google",
		Command: "gemini", Args: []string{"--yolo"},
		Color: "#3b82f6", IsBuiltin: true,
	},
	{
		ID: "opencode", Name: "OpenCode", Vendor: "SST",
		Command: "opencode", Args: []string{},
		Color: "#8b5cf6", IsBuiltin: true,
	},
	{
		ID: "kimi", Name: "Kimi CLI", Vendor: "Moonshot",
		Command: "kimi", Args: []string{"--auto"},
		Color: "#0ea5e9", IsBuiltin: true,
	},
	{
		ID: "aider", Name: "Aider", Vendor: "Aider",
		Command: "aider", Args: []string{},
		Color: "#ec4899", IsBuiltin: true,
	},
}

var validHarnessIDRegex = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

func BuiltinHarnessPresets() []HarnessConfig {
	out := make([]HarnessConfig, len(builtinHarnessPresets))
	for i, p := range builtinHarnessPresets {
		cp := p
		cp.Args = append([]string{}, p.Args...)
		out[i] = cp
	}
	return out
}

func BuiltinHarnessByID(id string) (HarnessConfig, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, p := range builtinHarnessPresets {
		if p.ID == id {
			cp := p
			cp.Args = append([]string{}, p.Args...)
			return cp, true
		}
	}
	return HarnessConfig{}, false
}

func ValidateHarnessID(id string) error {
	id = strings.ToLower(strings.TrimSpace(id))
	if !validHarnessIDRegex.MatchString(id) {
		return NewAPIError(http.StatusBadRequest, "Harness ID 只能包含小写字母、数字、- 和 _（1–32 位）")
	}
	return nil
}

func (s *Store) ListHarnessConfigs() ([]HarnessConfig, error) {
	customMap := map[string]HarnessConfig{}
	if s != nil && s.db != nil {
		rows, err := s.db.Query(`SELECT id, name, vendor, command, args, color FROM custom_harnesses ORDER BY id ASC`)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var c HarnessConfig
				var argsJSON string
				if err := rows.Scan(&c.ID, &c.Name, &c.Vendor, &c.Command, &argsJSON, &c.Color); err != nil {
					continue
				}
				c.ID = strings.ToLower(strings.TrimSpace(c.ID))
				if err := json.Unmarshal([]byte(argsJSON), &c.Args); err != nil || c.Args == nil {
					c.Args = []string{}
				}
				if strings.TrimSpace(c.Color) == "" {
					c.Color = "#64748b"
				}
				c.IsCustom = true
				customMap[c.ID] = c
			}
		}
	}

	out := make([]HarnessConfig, 0, len(builtinHarnessPresets)+len(customMap))
	seen := map[string]bool{}
	for _, preset := range builtinHarnessPresets {
		seen[preset.ID] = true
		if ov, ok := customMap[preset.ID]; ok {
			ov.IsBuiltin = true
			ov.IsCustom = true
			if ov.Name == "" {
				ov.Name = preset.Name
			}
			if ov.Vendor == "" {
				ov.Vendor = preset.Vendor
			}
			if ov.Command == "" {
				ov.Command = preset.Command
			}
			if ov.Color == "" {
				ov.Color = preset.Color
			}
			out = append(out, ov)
		} else {
			cp := preset
			cp.Args = append([]string{}, preset.Args...)
			out = append(out, cp)
		}
	}

	var extraIDs []string
	for id := range customMap {
		if !seen[id] {
			extraIDs = append(extraIDs, id)
		}
	}
	sort.Strings(extraIDs)
	for _, id := range extraIDs {
		c := customMap[id]
		c.IsBuiltin = false
		c.IsCustom = true
		out = append(out, c)
	}
	return out, nil
}

func (s *Store) GetHarnessConfig(id string) (HarnessConfig, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	list, err := s.ListHarnessConfigs()
	if err == nil {
		for _, c := range list {
			if c.ID == id {
				return c, true
			}
		}
	}
	return BuiltinHarnessByID(id)
}

func (s *Store) UpsertCustomHarness(cfg HarnessConfig) (HarnessConfig, error) {
	cfg.ID = strings.ToLower(strings.TrimSpace(cfg.ID))
	if err := ValidateHarnessID(cfg.ID); err != nil {
		return HarnessConfig{}, err
	}
	cfg.Name = strings.TrimSpace(cfg.Name)
	cfg.Vendor = strings.TrimSpace(cfg.Vendor)
	cfg.Command = strings.TrimSpace(cfg.Command)
	cfg.Color = strings.TrimSpace(cfg.Color)
	if cfg.Command == "" {
		return HarnessConfig{}, NewAPIError(http.StatusBadRequest, "Harness 启动命令（Binary）不能为空")
	}
	if strings.ContainsAny(cfg.Command, " \t\r\n") {
		return HarnessConfig{}, NewAPIError(http.StatusBadRequest, "命令字段仅填写可执行文件名或路径，参数请填在参数栏")
	}
	if cfg.Name == "" {
		cfg.Name = cfg.ID
	}
	if cfg.Vendor == "" {
		cfg.Vendor = "Custom"
	}
	if cfg.Color == "" {
		if preset, ok := BuiltinHarnessByID(cfg.ID); ok {
			cfg.Color = preset.Color
		} else {
			cfg.Color = "#64748b"
		}
	}
	cleanArgs := make([]string, 0, len(cfg.Args))
	for _, a := range cfg.Args {
		a = strings.TrimSpace(a)
		if a != "" {
			cleanArgs = append(cleanArgs, a)
		}
	}
	argsJSON, err := json.Marshal(cleanArgs)
	if err != nil {
		return HarnessConfig{}, err
	}
	if _, err := s.db.Exec(`
		INSERT INTO custom_harnesses (id, name, vendor, command, args, color, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			vendor = excluded.vendor,
			command = excluded.command,
			args = excluded.args,
			color = excluded.color,
			updated_at = CURRENT_TIMESTAMP
	`, cfg.ID, cfg.Name, cfg.Vendor, cfg.Command, string(argsJSON), cfg.Color); err != nil {
		return HarnessConfig{}, err
	}
	saved, _ := s.GetHarnessConfig(cfg.ID)
	return saved, nil
}

func (s *Store) DeleteCustomHarness(id string) error {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" {
		return NewAPIError(http.StatusBadRequest, "无效的 Harness ID")
	}
	_, isBuiltin := BuiltinHarnessByID(id)
	if !isBuiltin && s.defaultHarness == id {
		return NewAPIError(http.StatusBadRequest, "请先将默认 Harness 切换为其他项再删除")
	}
	res, err := s.db.Exec("DELETE FROM custom_harnesses WHERE id = ?", id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		if isBuiltin {
			return NewAPIError(http.StatusBadRequest, "内置预设未修改，无需重置")
		}
		return NewAPIError(http.StatusNotFound, "自定义 Harness 不存在")
	}
	if !isBuiltin {
		// Reassign any projects still referencing the deleted custom harness to store default.
		_, _ = s.db.Exec("UPDATE projects SET default_harness = ? WHERE default_harness = ?", s.defaultHarness, id)
		_, _ = s.db.Exec("UPDATE project_locations SET harness_override = '' WHERE harness_override = ?", id)
	}
	return nil
}

func (s *Store) ValidateHarness(harness string) error {
	h := strings.ToLower(strings.TrimSpace(harness))
	if h == "" {
		return NewAPIError(http.StatusBadRequest, "Harness 不能为空")
	}
	if _, ok := s.GetHarnessConfig(h); ok {
		return nil
	}
	return NewAPIError(http.StatusBadRequest, fmt.Sprintf("不支持的 Harness：%s", harness))
}

func (s *Store) NormalizeHarnessAlias(input string) (string, error) {
	low := strings.ToLower(strings.TrimSpace(input))
	if low == "" {
		return "", NewAPIError(http.StatusBadRequest, "Harness 不能为空")
	}
	if _, ok := s.GetHarnessConfig(low); ok {
		return low, nil
	}
	if canonical, err := NormalizeHarnessAlias(low); err == nil {
		return canonical, nil
	}
	return "", NewAPIError(http.StatusBadRequest, fmt.Sprintf("不支持的 Harness：%s", input))
}

func (s *Store) ResolveHarnessCommand(harness string) ([]string, error) {
	if cfg, ok := s.GetHarnessConfig(harness); ok {
		cmd := make([]string, 0, 1+len(cfg.Args))
		cmd = append(cmd, cfg.Command)
		cmd = append(cmd, cfg.Args...)
		return cmd, nil
	}
	return HarnessCommand(harness)
}

func resolveHarnessBinary(cmd string) string {
	if p, err := exec.LookPath(cmd); err == nil && p != "" {
		return p
	}
	home := os.Getenv("HOME")
	extraDirs := []string{
		filepath.Join(home, ".local", "bin"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
		filepath.Join(home, ".npm-global", "bin"),
		filepath.Join(home, ".cargo", "bin"),
	}
	for _, dir := range extraDirs {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, cmd)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return cand
		}
	}
	return ""
}

func probeHarnessVersion(ctx context.Context, binPath string) string {
	if binPath == "" {
		return ""
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c := exec.CommandContext(tctx, binPath, "--version")
	var out bytes.Buffer
	c.Stdout = &out
	c.Stderr = &out
	if err := c.Run(); err != nil {
		return ""
	}
	for _, line := range strings.Split(out.String(), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len([]rune(line)) > 64 {
				return truncateRunes(line, 64)
			}
			return line
		}
	}
	return ""
}

// probeRemoteHostHarnesses checks which harness commands exist on a remote SSH host in one lightweight SSH call.
func probeRemoteHostHarnesses(ctx context.Context, host Host, commands []string) (map[string]string, bool) {
	found := map[string]string{}
	if host.Kind == HostKindLocal || len(commands) == 0 {
		return found, false
	}
	var quoted []string
	seen := map[string]bool{}
	for _, c := range commands {
		c = strings.TrimSpace(c)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		quoted = append(quoted, ShellQuote(c))
	}
	if len(quoted) == 0 {
		return found, true
	}
	script := `PATH="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:$HOME/.npm-global/bin:$HOME/.cargo/bin:$PATH"; ` +
		`for c in ` + strings.Join(quoted, " ") + `; do p=$(command -v "$c" 2>/dev/null || true); printf '%s\t%s\n' "$c" "$p"; done`
	tctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=4"}
	sshArgs = append(sshArgs, host.SSHCommonArgs()...)
	sshArgs = append(sshArgs, host.SSHTarget(), "/bin/sh -c "+ShellQuote(script))
	cmd := exec.CommandContext(tctx, "ssh", sshArgs...)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return found, false
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
			found[parts[0]] = strings.TrimSpace(parts[1])
		}
	}
	return found, true
}

func InspectHarnesses(ctx context.Context, store *Store) ([]HarnessInfo, error) {
	return InspectHarnessesWithRemote(ctx, store, false)
}

func InspectHarnessesWithRemote(ctx context.Context, store *Store, probeRemote bool) ([]HarnessInfo, error) {
	snap, err := store.Snapshot()
	if err != nil {
		return nil, err
	}
	configs, err := store.ListHarnessConfigs()
	if err != nil {
		return nil, err
	}

	projCounts := map[string]int{}
	overrideCounts := map[string]int{}
	for _, p := range snap.Projects {
		projCounts[p.DefaultHarness]++
		for _, loc := range p.Locations {
			if loc.HarnessOverride != "" && loc.HarnessOverride != p.DefaultHarness {
				overrideCounts[loc.HarnessOverride]++
			}
		}
	}

	launchCounts := map[string]int{}
	if rows, err := store.db.Query("SELECT harness, COUNT(*) FROM launch_logs GROUP BY harness"); err == nil {
		for rows.Next() {
			var h string
			var cnt int
			if rows.Scan(&h, &cnt) == nil {
				launchCounts[h] = cnt
			}
		}
		rows.Close()
	}

	// Probe remote SSH hosts in parallel (1 lightweight SSH call per host) when requested.
	type remoteProbeRes struct {
		found     map[string]string
		reachable bool
	}
	remoteResults := map[int64]remoteProbeRes{}
	var remoteMu sync.Mutex
	var remoteWG sync.WaitGroup
	if probeRemote {
		allCmds := make([]string, 0, len(configs))
		for _, c := range configs {
			allCmds = append(allCmds, c.Command)
		}
		for _, h := range snap.Hosts {
			if h.Kind == HostKindLocal {
				continue
			}
			remoteWG.Add(1)
			go func(host Host) {
				defer remoteWG.Done()
				found, ok := probeRemoteHostHarnesses(ctx, host, allCmds)
				remoteMu.Lock()
				remoteResults[host.ID] = remoteProbeRes{found: found, reachable: ok}
				remoteMu.Unlock()
			}(h)
		}
	}

	results := make([]HarnessInfo, len(configs))
	var wg sync.WaitGroup
	for i, item := range configs {
		wg.Add(1)
		go func(idx int, cat HarnessConfig) {
			defer wg.Done()
			binPath := resolveHarnessBinary(cat.Command)
			ver := ""
			if binPath != "" {
				ver = probeHarnessVersion(ctx, binPath)
			}
			results[idx] = HarnessInfo{
				ID:            cat.ID,
				Name:          cat.Name,
				Vendor:        cat.Vendor,
				Command:       cat.Command,
				Args:          cat.Args,
				Color:         cat.Color,
				IsBuiltin:     cat.IsBuiltin,
				IsCustom:      cat.IsCustom,
				Installed:     binPath != "",
				BinaryPath:    binPath,
				Version:       ver,
				IsDefault:     snap.DefaultHarness == cat.ID,
				ProjectCount:  projCounts[cat.ID],
				OverrideCount: overrideCounts[cat.ID],
				LaunchCount:   launchCounts[cat.ID],
			}
		}(i, item)
	}
	wg.Wait()
	remoteWG.Wait()

	// Attach per-host availability across Local Mac and probed SSH hosts.
	for i := range results {
		hInfo := &results[i]
		statuses := make([]HarnessHostStatus, 0, len(snap.Hosts))
		for _, host := range snap.Hosts {
			if host.Kind == HostKindLocal {
				statuses = append(statuses, HarnessHostStatus{
					HostID:     host.ID,
					HostName:   host.Name,
					Kind:       host.Kind,
					Installed:  hInfo.BinaryPath != "",
					BinaryPath: hInfo.BinaryPath,
					Reachable:  true,
				})
			} else if probeRemote {
				rr := remoteResults[host.ID]
				rPath := rr.found[hInfo.Command]
				statuses = append(statuses, HarnessHostStatus{
					HostID:     host.ID,
					HostName:   host.Name,
					Kind:       host.Kind,
					Installed:  rPath != "",
					BinaryPath: rPath,
					Reachable:  rr.reachable,
				})
			}
		}
		hInfo.HostStatuses = statuses
	}
	return results, nil
}
