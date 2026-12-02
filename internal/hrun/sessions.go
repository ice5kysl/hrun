package hrun

import (
	"bytes"
	"context"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

type LiveSession struct {
	SessionName string `json:"sessionName"`
	ProjectID   int64  `json:"projectId"`
	ProjectSlug string `json:"projectSlug"`
	ProjectName string `json:"projectName"`
	HostID      int64  `json:"hostId"`
	HostName    string `json:"hostName"`
	Harness     string `json:"harness"`
	Mux         string `json:"mux"` // "tmux" | "screen"
}

type SessionProbeHost struct {
	HostID    int64  `json:"hostId"`
	HostName  string `json:"hostName"`
	Kind      string `json:"kind"`
	Reachable bool   `json:"reachable"`
	LiveCount int    `json:"liveCount"`
}

type SessionRadarResult struct {
	Sessions []LiveSession      `json:"sessions"`
	Hosts    []SessionProbeHost `json:"hosts"`
}

type rawMuxSession struct {
	name string
	mux  string
}

func parseMuxSessionOutput(raw string) []rawMuxSession {
	seen := map[string]bool{}
	out := []rawMuxSession{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		mux := strings.TrimSpace(parts[0])
		name := strings.TrimSpace(parts[1])
		if name == "" || !strings.HasPrefix(name, "hrun-") {
			continue
		}
		key := mux + "|" + name
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, rawMuxSession{name: name, mux: mux})
	}
	return out
}

const probeMuxShellScript = `PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"
if command -v tmux >/dev/null 2>&1; then
  tmux -L hrun list-sessions -F '#{session_name}' 2>/dev/null | while IFS= read -r s; do
    [ -n "$s" ] && printf 'tmux\t%s\n' "$s"
  done
fi
if command -v screen >/dev/null 2>&1; then
  screen -ls 2>/dev/null | sed -n 's/^[[:space:]]*[0-9][0-9]*\.\([^[:space:]]*\).*/\1/p' | while IFS= read -r s; do
    [ -n "$s" ] && printf 'screen\t%s\n' "$s"
  done
fi
`

func probeHostLiveSessions(ctx context.Context, host Host) ([]rawMuxSession, bool) {
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if host.Kind == HostKindLocal {
		cmd = exec.CommandContext(tctx, "/bin/sh", "-c", probeMuxShellScript)
	} else {
		sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=4"}
		sshArgs = append(sshArgs, host.SSHCommonArgs()...)
		sshArgs = append(sshArgs, host.SSHTarget(), "/bin/sh -c "+ShellQuote(probeMuxShellScript))
		cmd = exec.CommandContext(tctx, "ssh", sshArgs...)
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil && host.Kind != HostKindLocal {
		return nil, false
	}
	return parseMuxSessionOutput(stdout.String()), true
}

// ProbeLiveSessions checks Local Mac and SSH hosts in parallel for active HRun tmux/screen sessions.
// Set probeRemote=false in offline/unit tests to skip SSH calls.
func ProbeLiveSessions(ctx context.Context, store *Store, probeRemote bool) (SessionRadarResult, error) {
	snap, err := store.Snapshot()
	if err != nil {
		return SessionRadarResult{}, err
	}

	// Precompute SessionName(project.Slug, harness) -> (project, harness) lookup for exact matching.
	type sessMatch struct {
		project Project
		harness string
	}
	matchMap := map[string]sessMatch{}
	for _, p := range snap.Projects {
		for _, h := range snap.Harnesses {
			matchMap[SessionName(p.Slug, h)] = sessMatch{project: p, harness: h}
		}
	}

	type hostResult struct {
		status   SessionProbeHost
		sessions []LiveSession
	}
	results := make([]hostResult, len(snap.Hosts))
	var wg sync.WaitGroup
	for i, host := range snap.Hosts {
		if host.Kind != HostKindLocal && !probeRemote {
			results[i] = hostResult{
				status: SessionProbeHost{
					HostID: host.ID, HostName: host.Name, Kind: host.Kind, Reachable: false,
				},
			}
			continue
		}
		wg.Add(1)
		go func(idx int, h Host) {
			defer wg.Done()
			raws, ok := probeHostLiveSessions(ctx, h)
			matched := []LiveSession{}
			for _, rs := range raws {
				if m, found := matchMap[rs.name]; found {
					matched = append(matched, LiveSession{
						SessionName: rs.name,
						ProjectID:   m.project.ID,
						ProjectSlug: m.project.Slug,
						ProjectName: m.project.Name,
						HostID:      h.ID,
						HostName:    h.Name,
						Harness:     m.harness,
						Mux:         rs.mux,
					})
				}
			}
			results[idx] = hostResult{
				status: SessionProbeHost{
					HostID:    h.ID,
					HostName:  h.Name,
					Kind:      h.Kind,
					Reachable: ok,
					LiveCount: len(matched),
				},
				sessions: matched,
			}
		}(i, host)
	}
	wg.Wait()

	out := SessionRadarResult{
		Sessions: []LiveSession{},
		Hosts:    make([]SessionProbeHost, 0, len(results)),
	}
	for _, r := range results {
		out.Hosts = append(out.Hosts, r.status)
		out.Sessions = append(out.Sessions, r.sessions...)
	}
	sort.Slice(out.Sessions, func(i, j int) bool {
		if out.Sessions[i].HostName != out.Sessions[j].HostName {
			return out.Sessions[i].HostName < out.Sessions[j].HostName
		}
		return out.Sessions[i].ProjectSlug < out.Sessions[j].ProjectSlug
	})
	return out, nil
}
