package hrun

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type HarnessInfo struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Vendor        string `json:"vendor"`
	Command       string `json:"command"`
	Installed     bool   `json:"installed"`
	BinaryPath    string `json:"binaryPath,omitempty"`
	Version       string `json:"version,omitempty"`
	IsDefault     bool   `json:"isDefault"`
	ProjectCount  int    `json:"projectCount"`
	OverrideCount int    `json:"overrideCount"`
	LaunchCount   int    `json:"launchCount"`
}

var harnessCatalog = []struct {
	ID      string
	Name    string
	Vendor  string
	Command string
}{
	{ID: "agy", Name: "Antigravity CLI", Vendor: "Google", Command: "agy"},
	{ID: "kimi", Name: "Kimi CLI", Vendor: "Moonshot", Command: "kimi"},
	{ID: "claude", Name: "Claude Code", Vendor: "Anthropic", Command: "claude"},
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

func InspectHarnesses(ctx context.Context, store *Store) ([]HarnessInfo, error) {
	snap, err := store.Snapshot()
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

	results := make([]HarnessInfo, len(harnessCatalog))
	var wg sync.WaitGroup
	for i, item := range harnessCatalog {
		wg.Add(1)
		go func(idx int, cat struct {
			ID      string
			Name    string
			Vendor  string
			Command string
		}) {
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
	return results, nil
}
