package hrun

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	MCPProtocolVersionLatest = "2025-03-26"
	MCPProtocolVersionLegacy = "2024-11-05"
	mcpMaxReadFileBytes      = 512 * 1024
	mcpDefaultReadFileBytes  = 128 * 1024
)

type MCPServerOptions struct {
	Store    *Store
	SyncJobs *SyncJobManager
	HRunBin  string
	ReadOnly bool
	StoreMu  *sync.Mutex
	Notifier *SessionNotifier
	Tracker  *SessionStateTracker
}

// MCPServer implements a zero-dependency Model Context Protocol (JSON-RPC 2.0) server
// supporting both stdio (`hrun mcp`) and Streamable HTTP (`POST /mcp` on `hrun web`).
type MCPServer struct {
	store        *Store
	syncJobs     *SyncJobManager
	hrunBin      string
	readOnly     bool
	storeMu      *sync.Mutex
	notifier     *SessionNotifier
	ownsNotifier bool
	tracker      *SessionStateTracker
	mu           sync.Mutex
	sessions     map[string]time.Time
}

func NewMCPServer(opts MCPServerOptions) *MCPServer {
	sj := opts.SyncJobs
	if sj == nil {
		sj = NewSyncJobManager()
	}
	bin := opts.HRunBin
	if bin == "" {
		if exe, err := os.Executable(); err == nil {
			bin = exe
		}
	}
	notifier := opts.Notifier
	ownsNotifier := false
	if notifier == nil {
		notifier = NewSessionNotifier(opts.Store)
		ownsNotifier = true
	}
	return &MCPServer{
		store:        opts.Store,
		syncJobs:     sj,
		hrunBin:      bin,
		readOnly:     opts.ReadOnly,
		storeMu:      opts.StoreMu,
		notifier:     notifier,
		ownsNotifier: ownsNotifier,
		tracker:      opts.Tracker,
		sessions:     map[string]time.Time{},
	}
}

// Close releases resources owned by MCPServer (such as a standalone SessionNotifier).
func (m *MCPServer) Close() {
	if m != nil && m.ownsNotifier && m.notifier != nil {
		m.notifier.Close()
	}
}

func (m *MCPServer) lockStore() {
	if m.storeMu != nil {
		m.storeMu.Lock()
	}
}

func (m *MCPServer) unlockStore() {
	if m.storeMu != nil {
		m.storeMu.Unlock()
	}
}

// JSON-RPC 2.0 wire types

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

func isNotificationID(id json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(id))
	return trimmed == "" || trimmed == "null"
}

type mcpToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type mcpToolDef struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	InputSchema map[string]any     `json:"inputSchema"`
	Annotations mcpToolAnnotations `json:"annotations"`
}

type mcpResourceDef struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MimeType    string `json:"mimeType"`
}

type mcpContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolResult struct {
	Content           []mcpContentBlock `json:"content"`
	StructuredContent any               `json:"structuredContent,omitempty"`
	IsError           bool              `json:"isError,omitempty"`
}

func mcpOK(payload any) mcpToolResult {
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		raw = []byte(fmt.Sprintf("%v", payload))
	}
	res := mcpToolResult{
		Content: []mcpContentBlock{{Type: "text", Text: string(raw)}},
	}
	// Per MCP spec, structuredContent must be a JSON object when provided.
	if len(raw) > 0 && raw[0] == '{' {
		res.StructuredContent = payload
	}
	return res
}

func mcpErr(msg string) mcpToolResult {
	return mcpToolResult{
		Content: []mcpContentBlock{{Type: "text", Text: msg}},
		IsError: true,
	}
}

func (m *MCPServer) newSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		id := "hrun-mcp-" + hex.EncodeToString(b[:])
		m.mu.Lock()
		m.sessions[id] = time.Now()
		m.mu.Unlock()
		return id
	}
	return fmt.Sprintf("hrun-mcp-%d", time.Now().UnixNano())
}

// ServeStdio runs the MCP JSON-RPC 2.0 server over newline-delimited stdin/stdout.
func (m *MCPServer) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if line[0] == '[' {
			var batch []jsonRPCRequest
			if err := json.Unmarshal(line, &batch); err != nil {
				_ = enc.Encode(jsonRPCResponse{
					JSONRPC: "2.0",
					Error:   &jsonRPCError{Code: -32700, Message: "Parse error: " + err.Error()},
				})
				continue
			}
			resps := make([]jsonRPCResponse, 0, len(batch))
			for _, req := range batch {
				if resp, hasResp := m.handleRequest(ctx, req); hasResp {
					resps = append(resps, resp)
				}
			}
			if len(resps) > 0 {
				if err := enc.Encode(resps); err != nil {
					return err
				}
			}
			continue
		}

		var req jsonRPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(jsonRPCResponse{
				JSONRPC: "2.0",
				Error:   &jsonRPCError{Code: -32700, Message: "Parse error: " + err.Error()},
			})
			continue
		}
		if resp, hasResp := m.handleRequest(ctx, req); hasResp {
			if err := enc.Encode(resp); err != nil {
				return err
			}
		}
	}
	return scanner.Err()
}

// ServeHTTP handles MCP Streamable HTTP (2025-03-26) requests on `/mcp`.
// Authentication is expected to be verified by the caller (WebApp.handleMCP).
func (m *MCPServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodDelete:
		if sid := strings.TrimSpace(r.Header.Get("Mcp-Session-Id")); sid != "" {
			m.mu.Lock()
			delete(m.sessions, sid)
			m.mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet:
		// HRun MCP is stateless/request-response; return 405 per Streamable HTTP spec when SSE stream is not offered.
		w.Header().Set("Allow", "POST, DELETE")
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "HRun MCP HTTP endpoint uses POST JSON-RPC requests"))
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "POST, DELETE")
		writeError(w, NewAPIError(http.StatusMethodNotAllowed, "请求方法不支持"))
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
			JSONRPC: "2.0",
			Error:   &jsonRPCError{Code: -32700, Message: "Failed to read request body: " + err.Error()},
		})
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
			JSONRPC: "2.0",
			Error:   &jsonRPCError{Code: -32600, Message: "Empty request body"},
		})
		return
	}

	sessionID := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))

	if trimmed[0] == '[' {
		var batch []jsonRPCRequest
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
				JSONRPC: "2.0",
				Error:   &jsonRPCError{Code: -32700, Message: "Parse error: " + err.Error()},
			})
			return
		}
		if len(batch) == 0 {
			writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
				JSONRPC: "2.0",
				Error:   &jsonRPCError{Code: -32600, Message: "Empty batch"},
			})
			return
		}
		resps := make([]jsonRPCResponse, 0, len(batch))
		for _, req := range batch {
			if req.Method == "initialize" && sessionID == "" {
				sessionID = m.newSessionID()
			}
			if resp, hasResp := m.handleRequest(r.Context(), req); hasResp {
				resps = append(resps, resp)
			}
		}
		if sessionID != "" {
			w.Header().Set("Mcp-Session-Id", sessionID)
		}
		if len(resps) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeJSON(w, http.StatusOK, resps)
		return
	}

	var req jsonRPCRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
			JSONRPC: "2.0",
			Error:   &jsonRPCError{Code: -32700, Message: "Parse error: " + err.Error()},
		})
		return
	}
	if req.Method == "initialize" && sessionID == "" {
		sessionID = m.newSessionID()
	}
	if sessionID != "" {
		w.Header().Set("Mcp-Session-Id", sessionID)
	}
	resp, hasResp := m.handleRequest(r.Context(), req)
	if !hasResp {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (m *MCPServer) handleRequest(ctx context.Context, req jsonRPCRequest) (jsonRPCResponse, bool) {
	isNotif := isNotificationID(req.ID)
	if req.JSONRPC != "" && req.JSONRPC != "2.0" {
		if isNotif {
			return jsonRPCResponse{}, false
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &jsonRPCError{Code: -32600, Message: "Invalid jsonrpc version, expected 2.0"},
		}, true
	}

	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &params)
		}
		proto := MCPProtocolVersionLatest
		if params.ProtocolVersion == MCPProtocolVersionLegacy {
			proto = MCPProtocolVersionLegacy
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": proto,
				"capabilities": map[string]any{
					"tools":     map[string]any{"listChanged": false},
					"resources": map[string]any{"subscribe": false, "listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    "hrun",
					"version": Version,
				},
				"instructions": "HRun manages multi-machine AI coding workspaces across local Mac and remote SSH hosts. Use list_hosts / list_projects to discover projects, list_live_sessions / launch_session / send_session_input to orchestrate headless AI coding agents, list_project_files / read_project_file / write_project_file to inspect or exchange files across machines, and plan_directory_alignment / sync_project_to_host to keep multi-host directory layouts aligned.",
			},
		}, true

	case "notifications/initialized", "notifications/cancelled":
		return jsonRPCResponse{}, false

	case "ping":
		if isNotif {
			return jsonRPCResponse{}, false
		}
		return jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}, true

	case "tools/list":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": m.toolCatalog(),
			},
		}, true

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			return jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &jsonRPCError{Code: -32602, Message: "Invalid tools/call params: missing tool name"},
			}, true
		}
		result := m.callTool(ctx, strings.TrimSpace(params.Name), params.Arguments)
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  result,
		}, true

	case "resources/list":
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"resources": m.resourceCatalog(),
			},
		}, true

	case "resources/read":
		var params struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.URI) == "" {
			return jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &jsonRPCError{Code: -32602, Message: "Invalid resources/read params: missing uri"},
			}, true
		}
		contents, err := m.readResource(ctx, strings.TrimSpace(params.URI))
		if err != nil {
			return jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &jsonRPCError{Code: -32602, Message: err.Error()},
			}, true
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"contents": contents,
			},
		}, true

	default:
		if isNotif {
			return jsonRPCResponse{}, false
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &jsonRPCError{Code: -32601, Message: fmt.Sprintf("Method not found: %s", req.Method)},
		}, true
	}
}

func (m *MCPServer) resourceCatalog() []mcpResourceDef {
	return []mcpResourceDef{
		{
			URI:         "hrun://workspace/summary",
			Name:        "HRun Workspace Summary",
			Description: "Configured hosts, standard code roots, groups, tags, harnesses, and project counts.",
			MimeType:    "application/json",
		},
		{
			URI:         "hrun://sessions/live",
			Name:        "HRun Live Agent Sessions",
			Description: "Currently active HRun-managed tmux/screen sessions across local and SSH hosts.",
			MimeType:    "application/json",
		},
		{
			URI:         "hrun://analytics/advisor",
			Name:        "HRun Workspace Advisor",
			Description: "Workspace health metrics and directory hygiene recommendations (including cross-host path drift).",
			MimeType:    "application/json",
		},
	}
}

func (m *MCPServer) readResource(ctx context.Context, uri string) ([]map[string]any, error) {
	var payload any
	switch uri {
	case "hrun://workspace/summary":
		m.lockStore()
		snap, err := m.store.Snapshot()
		m.unlockStore()
		if err != nil {
			return nil, err
		}
		payload = map[string]any{
			"hosts":          snap.Hosts,
			"groups":         snap.Groups,
			"tags":           snap.Tags,
			"harnesses":      snap.Harnesses,
			"defaultHarness": snap.DefaultHarness,
			"projectCount":   len(snap.Projects),
		}
	case "hrun://sessions/live":
		radar, err := ProbeLiveSessionsWithOptions(ctx, m.store, SessionProbeOptions{
			ProbeRemote:  true,
			Capture:      true,
			CaptureLines: 24,
		})
		if err != nil {
			return nil, err
		}
		payload = radar
	case "hrun://analytics/advisor":
		m.lockStore()
		report, err := m.store.ComputeAnalytics()
		m.unlockStore()
		if err != nil {
			return nil, err
		}
		payload = map[string]any{
			"overview":        report.Overview,
			"byHost":          report.ByHost,
			"recommendations": report.Recommendations,
		}
	default:
		return nil, fmt.Errorf("unknown resource URI: %s", uri)
	}
	raw, _ := json.MarshalIndent(payload, "", "  ")
	return []map[string]any{
		{
			"uri":      uri,
			"mimeType": "application/json",
			"text":     string(raw),
		},
	}, nil
}

func (m *MCPServer) toolCatalog() []mcpToolDef {
	all := []mcpToolDef{
		{
			Name:        "list_hosts",
			Description: "List all configured local and SSH hosts in HRun, including each host's standard code root, scan roots, proxy mode, and project counts.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
		},
		{
			Name:        "list_projects",
			Description: "Search and list projects across all hosts. Supports filtering by keyword, host, group, tag, status, or multi-host only.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":           map[string]any{"type": "string", "description": "Optional keyword matching slug, name, description, gitUrl, or path"},
					"host":            map[string]any{"type": "string", "description": "Optional host name or destination filter (e.g. 'local', 'MacStudio')"},
					"group":           map[string]any{"type": "string", "description": "Optional group name filter"},
					"tag":             map[string]any{"type": "string", "description": "Optional tag name filter"},
					"status":          map[string]any{"type": "string", "enum": []string{"active", "archived", "deprecated", "all"}, "description": "Project status filter (default 'active')"},
					"multi_host_only": map[string]any{"type": "boolean", "description": "Only return projects present on 2+ hosts"},
					"limit":           map[string]any{"type": "integer", "description": "Max items to return (default 100, max 500)"},
				},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
		},
		{
			Name:        "get_project",
			Description: "Get detailed information for a project by slug, name, or numeric project_id, including all host paths, parent/child hierarchy, tags, and live sessions.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project_id":   map[string]any{"type": "integer", "description": "Numeric project ID"},
					"project":      map[string]any{"type": "string", "description": "Project slug or name (e.g. 'hrun', 'hrun/hrun-bot')"},
					"include_live": map[string]any{"type": "boolean", "description": "Whether to probe live sessions for this project (default false)"},
				},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
		},
		{
			Name:        "get_workspace_analytics",
			Description: "Get workspace overview KPIs, per-host/group stats, and Workspace Advisor recommendations (iCloud risk, single-host no-Git orphans, cross-host path drift, fragmented roots, duplicate paths).",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
		},
		{
			Name:        "list_live_sessions",
			Description: "Probe active HRun-managed tmux/screen AI coding sessions across local Mac and remote SSH hosts, with optional captured terminal tail lines and status classification (waiting / running / idle).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"include_remote": map[string]any{"type": "boolean", "description": "Probe remote SSH hosts in addition to local Mac (default true)"},
					"capture":        map[string]any{"type": "boolean", "description": "Capture recent terminal output lines and classify status (default true)"},
					"lines":          map[string]any{"type": "integer", "description": "Number of terminal lines to capture per session (default 36, max 120)"},
				},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: true},
		},
		{
			Name:        "launch_session",
			Description: "Launch or reattach an AI coding harness (agy, claude, codex, gemini, opencode, kimi, aider, or custom) for a project on a specified host. Defaults to headless background tmux launch (ideal for bots).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project_id": map[string]any{"type": "integer", "description": "Numeric project ID"},
					"project":    map[string]any{"type": "string", "description": "Project slug or name"},
					"host_id":    map[string]any{"type": "integer", "description": "Numeric host ID (optional; defaults to project's default host)"},
					"host":       map[string]any{"type": "string", "description": "Host name or SSH destination (e.g. 'local', 'MacStudio')"},
					"harness":    map[string]any{"type": "string", "description": "Optional harness override (e.g. 'agy', 'claude', 'codex')"},
					"proxy":      map[string]any{"type": "string", "description": "Optional proxy override ('auto', 'none', or profile name)"},
					"background": map[string]any{"type": "boolean", "description": "Launch in headless background tmux session without opening GUI terminal (default true)"},
				},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		},
		{
			Name:        "send_session_input",
			Description: "Send an approval key preset (yes, no, enter, esc, ctrl-c, up, down, tab, 1, 2, 3) or literal prompt text to a running HRun-managed session (hrun-*).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host_id":      map[string]any{"type": "integer", "description": "Numeric host ID"},
					"host":         map[string]any{"type": "string", "description": "Host name or SSH destination"},
					"session_name": map[string]any{"type": "string", "description": "Exact HRun session name (must start with 'hrun-')"},
					"mux":          map[string]any{"type": "string", "enum": []string{"tmux", "screen"}, "description": "Optional multiplexer override (omit to auto-detect)"},
					"action":       map[string]any{"type": "string", "description": "Preset key action: yes|no|enter|esc|ctrl-c|up|down|tab|1|2|3"},
					"text":         map[string]any{"type": "string", "description": "Literal text to type into the session"},
					"enter":        map[string]any{"type": "boolean", "description": "Press Enter after typing text (default true when text is non-empty)"},
				},
				"required": []string{"session_name"},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		},
		{
			Name:        "kill_session",
			Description: "Terminate an HRun-managed live tmux/screen session (hrun-*) on local Mac or an SSH host.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"host_id":      map[string]any{"type": "integer", "description": "Numeric host ID"},
					"host":         map[string]any{"type": "string", "description": "Host name or SSH destination"},
					"session_name": map[string]any{"type": "string", "description": "Exact HRun session name (must start with 'hrun-')"},
					"mux":          map[string]any{"type": "string", "enum": []string{"tmux", "screen"}, "description": "Optional multiplexer override (omit to auto-detect)"},
				},
				"required": []string{"session_name"},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: true, OpenWorldHint: true},
		},
		{
			Name:        "list_project_files",
			Description: "Browse files and subdirectories inside a project on local Mac or a remote SSH host, annotated with Git status (tracked / modified / untracked / ignored).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project_id":  map[string]any{"type": "integer", "description": "Numeric project ID"},
					"project":     map[string]any{"type": "string", "description": "Project slug or name"},
					"host_id":     map[string]any{"type": "integer", "description": "Numeric host ID"},
					"host":        map[string]any{"type": "string", "description": "Host name or SSH destination"},
					"path":        map[string]any{"type": "string", "description": "Relative subdirectory path inside the project (default root)"},
					"show_hidden": map[string]any{"type": "boolean", "description": "Include dotfiles (default false)"},
				},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: true},
		},
		{
			Name:        "read_project_file",
			Description: "Read a UTF-8 text file from a project on local Mac or a remote SSH host (bounded to 512 KB max; blocks .git internals).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project_id": map[string]any{"type": "integer", "description": "Numeric project ID"},
					"project":    map[string]any{"type": "string", "description": "Project slug or name"},
					"host_id":    map[string]any{"type": "integer", "description": "Numeric host ID"},
					"host":       map[string]any{"type": "string", "description": "Host name or SSH destination"},
					"path":       map[string]any{"type": "string", "description": "Relative file path inside the project (e.g. 'README.md', '_local-docs/notes.md')"},
					"max_bytes":  map[string]any{"type": "integer", "description": "Max bytes to read (default 131072, max 524288)"},
				},
				"required": []string{"path"},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: true},
		},
		{
			Name:        "write_project_file",
			Description: "Create or overwrite a text file inside a project directory on local Mac or a remote SSH host (ideal for writing docs/notes into _local-docs/ without polluting Git).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project_id": map[string]any{"type": "integer", "description": "Numeric project ID"},
					"project":    map[string]any{"type": "string", "description": "Project slug or name"},
					"host_id":    map[string]any{"type": "integer", "description": "Numeric host ID"},
					"host":       map[string]any{"type": "string", "description": "Host name or SSH destination"},
					"path":       map[string]any{"type": "string", "description": "Relative file path to write (e.g. '_local-docs/brief.md')"},
					"content":    map[string]any{"type": "string", "description": "UTF-8 file content to write"},
				},
				"required": []string{"path", "content"},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		},
		{
			Name:        "sync_project_context",
			Description: "Push selected non-Git files or directories (e.g. '.env', '_local-docs/') of a project from one host to another via tar|ssh without polluting Git.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project_id":  map[string]any{"type": "integer", "description": "Numeric project ID"},
					"project":     map[string]any{"type": "string", "description": "Project slug or name"},
					"source_host": map[string]any{"type": "string", "description": "Source host name or destination"},
					"target_host": map[string]any{"type": "string", "description": "Target host name or destination"},
					"paths":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Relative file/directory paths to push"},
				},
				"required": []string{"source_host", "target_host", "paths"},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		},
		{
			Name:        "scan_directories",
			Description: "Scan configured local and SSH code roots (up to 4 levels including nested Git sub-repos) to discover new projects, multi-host merges, relocated folders, and stale paths. Set apply=true to import/relocate.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"hosts": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of host names to scan (defaults to all hosts)"},
					"apply": map[string]any{"type": "boolean", "description": "Import discovered new/merge/relocate items into HRun DB (default false = preview only)"},
				},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		},
		{
			Name:        "sync_project_to_host",
			Description: "Pull/clone a project from one host onto another host (using git clone if Git remote exists, else rsync). Automatically derives target_path under target host's standardRoot if omitted.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"project_id":     map[string]any{"type": "integer", "description": "Numeric project ID"},
					"project":        map[string]any{"type": "string", "description": "Project slug or name"},
					"target_host":    map[string]any{"type": "string", "description": "Target host name or SSH destination"},
					"source_host":    map[string]any{"type": "string", "description": "Optional source host name"},
					"target_path":    map[string]any{"type": "string", "description": "Optional destination path on target host (auto-suggested from standardRoot if omitted)"},
					"method":         map[string]any{"type": "string", "enum": []string{"git", "rsync"}, "description": "Optional sync method (omit for auto)"},
					"exclude_caches": map[string]any{"type": "boolean", "description": "Skip node_modules/.venv/target for rsync (default true)"},
					"async":          map[string]any{"type": "boolean", "description": "Run in background and return job ID immediately (default false)"},
				},
				"required": []string{"target_host"},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
		},
		{
			Name:        "plan_directory_alignment",
			Description: "Compare directory layouts between a reference host and a target host (supporting different standardRoots) and return drifted moves, already-aligned projects, and single-host projects with suggested pull paths.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ref_host":             map[string]any{"type": "string", "description": "Reference host name (default: local host)"},
					"target_host":          map[string]any{"type": "string", "description": "Target host name (default: first non-reference host)"},
					"ref_root_override":    map[string]any{"type": "string", "description": "Optional temporary standard root override for reference host"},
					"target_root_override": map[string]any{"type": "string", "description": "Optional temporary standard root override for target host"},
					"check_live":           map[string]any{"type": "boolean", "description": "Run live disk conflict & active session pre-flight check (default true)"},
				},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: true},
		},
		{
			Name:        "execute_directory_alignment",
			Description: "Execute selected cross-host directory alignment moves on the target host and atomically update HRun's SQLite tree. Always call plan_directory_alignment first and pass explicit project_ids.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ref_host":     map[string]any{"type": "string", "description": "Reference host name"},
					"target_host":  map[string]any{"type": "string", "description": "Target host name"},
					"project_ids":  map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "Explicit list of project IDs from plan_directory_alignment to move"},
					"force_active": map[string]any{"type": "boolean", "description": "Allow moving directories that have active agent sessions (default false)"},
				},
				"required": []string{"project_ids"},
			},
			Annotations: mcpToolAnnotations{ReadOnlyHint: false, DestructiveHint: true, OpenWorldHint: true},
		},
	}

	if !m.readOnly {
		return all
	}
	filtered := make([]mcpToolDef, 0, len(all))
	for _, t := range all {
		if t.Annotations.ReadOnlyHint {
			filtered = append(filtered, t)
		}
	}
	return filtered
}

func (m *MCPServer) isWriteTool(name string) bool {
	switch name {
	case "list_hosts", "list_projects", "get_project", "get_workspace_analytics",
		"list_live_sessions", "list_project_files", "read_project_file", "plan_directory_alignment":
		return false
	default:
		return true
	}
}

func (m *MCPServer) resolveMCPHost(hostID int64, hostQuery string) (Host, error) {
	m.lockStore()
	defer m.unlockStore()
	if hostID > 0 {
		return m.store.GetHost(hostID)
	}
	q := strings.TrimSpace(hostQuery)
	if q == "" {
		return Host{}, errors.New("host or host_id is required")
	}
	if strings.EqualFold(q, "local") || q == "本机" {
		if h, err := m.store.GetLocalHost(); err == nil {
			return h, nil
		}
	}
	return m.store.FindHostByQuery(q)
}

func (m *MCPServer) resolveMCPProject(projectID int64, projectQuery string) (Project, error) {
	m.lockStore()
	defer m.unlockStore()
	if projectID > 0 {
		return m.store.GetProject(projectID)
	}
	q := strings.TrimSpace(projectQuery)
	if q == "" {
		return Project{}, errors.New("project or project_id is required")
	}
	if p, err := m.store.FindProjectBySlug(q); err == nil {
		return p, nil
	}
	// Fallback: case-insensitive name match
	snap, err := m.store.Snapshot()
	if err != nil {
		return Project{}, err
	}
	ql := strings.ToLower(q)
	for _, p := range snap.Projects {
		if strings.ToLower(p.Name) == ql || strings.ToLower(p.Slug) == ql {
			return p, nil
		}
	}
	return Project{}, fmt.Errorf("project not found: %s", q)
}

func (m *MCPServer) resolveMCPHostPair(refQuery, targetQuery string) (Host, Host, error) {
	m.lockStore()
	hosts, err := m.store.ListHosts()
	m.unlockStore()
	if err != nil {
		return Host{}, Host{}, err
	}
	if len(hosts) < 2 {
		return Host{}, Host{}, errors.New("at least 2 hosts must be configured")
	}
	var refHost, targetHost Host
	if strings.TrimSpace(refQuery) != "" {
		refHost, err = m.resolveMCPHost(0, refQuery)
		if err != nil {
			return Host{}, Host{}, fmt.Errorf("ref_host: %w", err)
		}
	} else {
		refHost = hosts[0]
		for _, h := range hosts {
			if h.Kind == HostKindLocal {
				refHost = h
				break
			}
		}
	}
	if strings.TrimSpace(targetQuery) != "" {
		targetHost, err = m.resolveMCPHost(0, targetQuery)
		if err != nil {
			return Host{}, Host{}, fmt.Errorf("target_host: %w", err)
		}
	} else {
		for _, h := range hosts {
			if h.ID != refHost.ID {
				targetHost = h
				break
			}
		}
	}
	if refHost.ID == targetHost.ID {
		return Host{}, Host{}, errors.New("ref_host and target_host must be different")
	}
	return refHost, targetHost, nil
}

func (m *MCPServer) resolveProjectHostID(proj Project, hostID int64, hostQuery string) (int64, error) {
	if hostID > 0 || strings.TrimSpace(hostQuery) != "" {
		h, err := m.resolveMCPHost(hostID, hostQuery)
		if err != nil {
			return 0, err
		}
		return h.ID, nil
	}
	if proj.DefaultHostID != nil && *proj.DefaultHostID > 0 {
		return *proj.DefaultHostID, nil
	}
	if len(proj.Locations) > 0 {
		return proj.Locations[0].HostID, nil
	}
	return 0, errors.New("project has no configured host locations")
}

func (m *MCPServer) callTool(ctx context.Context, name string, rawArgs json.RawMessage) mcpToolResult {
	if m.readOnly && m.isWriteTool(name) {
		return mcpErr(fmt.Sprintf("tool %q is disabled because HRun MCP is running in --read-only mode", name))
	}
	if len(bytes.TrimSpace(rawArgs)) == 0 {
		rawArgs = []byte("{}")
	}

	switch name {
	case "list_hosts":
		return m.toolListHosts()
	case "list_projects":
		return m.toolListProjects(rawArgs)
	case "get_project":
		return m.toolGetProject(ctx, rawArgs)
	case "get_workspace_analytics":
		return m.toolGetAnalytics()
	case "list_live_sessions":
		return m.toolListLiveSessions(ctx, rawArgs)
	case "launch_session":
		return m.toolLaunchSession(ctx, rawArgs)
	case "send_session_input":
		return m.toolSendSessionInput(ctx, rawArgs)
	case "kill_session":
		return m.toolKillSession(ctx, rawArgs)
	case "list_project_files":
		return m.toolListProjectFiles(rawArgs)
	case "read_project_file":
		return m.toolReadProjectFile(ctx, rawArgs)
	case "write_project_file":
		return m.toolWriteProjectFile(rawArgs)
	case "sync_project_context":
		return m.toolSyncProjectContext(rawArgs)
	case "scan_directories":
		return m.toolScanDirectories(ctx, rawArgs)
	case "sync_project_to_host":
		return m.toolSyncProjectToHost(rawArgs)
	case "plan_directory_alignment":
		return m.toolPlanAlign(ctx, rawArgs)
	case "execute_directory_alignment":
		return m.toolExecuteAlign(ctx, rawArgs)
	default:
		return mcpErr(fmt.Sprintf("unknown tool: %s", name))
	}
}

func (m *MCPServer) toolListHosts() mcpToolResult {
	m.lockStore()
	snap, err := m.store.Snapshot()
	m.unlockStore()
	if err != nil {
		return mcpErr(err.Error())
	}
	counts := map[int64]int{}
	for _, p := range snap.Projects {
		if p.Status == ProjectStatusDeprecated {
			continue
		}
		seen := map[int64]bool{}
		for _, loc := range p.Locations {
			if !seen[loc.HostID] {
				seen[loc.HostID] = true
				counts[loc.HostID]++
			}
		}
	}
	type hostSummary struct {
		ID           int64    `json:"id"`
		Name         string   `json:"name"`
		Kind         string   `json:"kind"`
		Destination  string   `json:"destination"`
		StandardRoot string   `json:"standardRoot"`
		ScanRoots    []string `json:"scanRoots"`
		ProxyMode    string   `json:"proxyMode"`
		ProjectCount int      `json:"projectCount"`
	}
	out := make([]hostSummary, 0, len(snap.Hosts))
	for _, h := range snap.Hosts {
		out = append(out, hostSummary{
			ID:           h.ID,
			Name:         h.Name,
			Kind:         h.Kind,
			Destination:  h.Destination,
			StandardRoot: h.PreferredStandardRoot(),
			ScanRoots:    h.ScanRoots,
			ProxyMode:    h.ProxyMode,
			ProjectCount: counts[h.ID],
		})
	}
	return mcpOK(map[string]any{"hosts": out, "count": len(out)})
}

func (m *MCPServer) toolListProjects(raw json.RawMessage) mcpToolResult {
	var args struct {
		Query         string `json:"query"`
		Host          string `json:"host"`
		Group         string `json:"group"`
		Tag           string `json:"tag"`
		Status        string `json:"status"`
		MultiHostOnly bool   `json:"multi_host_only"`
		Limit         int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	if args.Status == "" {
		args.Status = ProjectStatusActive
	}
	if args.Limit <= 0 {
		args.Limit = 100
	}
	if args.Limit > 500 {
		args.Limit = 500
	}

	m.lockStore()
	snap, err := m.store.Snapshot()
	m.unlockStore()
	if err != nil {
		return mcpErr(err.Error())
	}

	hostByID := map[int64]Host{}
	for _, h := range snap.Hosts {
		hostByID[h.ID] = h
	}
	groupByID := map[int64]string{}
	for _, g := range snap.Groups {
		groupByID[g.ID] = g.Name
	}

	var wantHostID int64
	if strings.TrimSpace(args.Host) != "" {
		h, err := m.resolveMCPHost(0, args.Host)
		if err != nil {
			return mcpErr(err.Error())
		}
		wantHostID = h.ID
	}

	ql := strings.ToLower(strings.TrimSpace(args.Query))
	groupL := strings.ToLower(strings.TrimSpace(args.Group))
	tagL := strings.ToLower(strings.TrimSpace(args.Tag))

	type locItem struct {
		HostID   int64  `json:"hostId"`
		HostName string `json:"hostName"`
		Path     string `json:"path"`
	}
	type projItem struct {
		ID             int64     `json:"id"`
		Slug           string    `json:"slug"`
		Name           string    `json:"name"`
		ParentID       *int64    `json:"parentId,omitempty"`
		Group          string    `json:"group,omitempty"`
		Status         string    `json:"status"`
		Priority       int       `json:"priority,omitempty"`
		DefaultHarness string    `json:"defaultHarness"`
		GitURL         string    `json:"gitUrl,omitempty"`
		Description    string    `json:"description,omitempty"`
		Tags           []string  `json:"tags,omitempty"`
		Locations      []locItem `json:"locations"`
	}

	matched := make([]projItem, 0)
	totalMatched := 0
	for _, p := range snap.Projects {
		if args.Status != "all" && p.Status != args.Status {
			continue
		}
		gName := ""
		if p.GroupID != nil {
			gName = groupByID[*p.GroupID]
		}
		if groupL != "" && !strings.Contains(strings.ToLower(gName), groupL) {
			continue
		}
		if tagL != "" {
			hasTag := false
			for _, tg := range p.Tags {
				if strings.ToLower(tg) == tagL {
					hasTag = true
					break
				}
			}
			if !hasTag {
				continue
			}
		}
		hostSet := map[int64]bool{}
		locs := make([]locItem, 0, len(p.Locations))
		for _, loc := range p.Locations {
			hostSet[loc.HostID] = true
			locs = append(locs, locItem{
				HostID:   loc.HostID,
				HostName: hostByID[loc.HostID].Name,
				Path:     loc.Path,
			})
		}
		if wantHostID > 0 && !hostSet[wantHostID] {
			continue
		}
		if args.MultiHostOnly && len(hostSet) < 2 {
			continue
		}
		if ql != "" {
			hay := strings.ToLower(p.Slug + " " + p.Name + " " + p.Description + " " + p.GitURL)
			pathHit := false
			for _, l := range p.Locations {
				if strings.Contains(strings.ToLower(l.Path), ql) {
					pathHit = true
					break
				}
			}
			if !strings.Contains(hay, ql) && !pathHit {
				continue
			}
		}
		totalMatched++
		if len(matched) < args.Limit {
			matched = append(matched, projItem{
				ID:             p.ID,
				Slug:           p.Slug,
				Name:           p.Name,
				ParentID:       p.ParentID,
				Group:          gName,
				Status:         p.Status,
				Priority:       p.Priority,
				DefaultHarness: p.DefaultHarness,
				GitURL:         p.GitURL,
				Description:    p.Description,
				Tags:           p.Tags,
				Locations:      locs,
			})
		}
	}

	return mcpOK(map[string]any{
		"totalMatched": totalMatched,
		"returned":     len(matched),
		"projects":     matched,
	})
}

func (m *MCPServer) toolGetProject(ctx context.Context, raw json.RawMessage) mcpToolResult {
	var args struct {
		ProjectID   int64  `json:"project_id"`
		Project     string `json:"project"`
		IncludeLive bool   `json:"include_live"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	proj, err := m.resolveMCPProject(args.ProjectID, args.Project)
	if err != nil {
		return mcpErr(err.Error())
	}

	m.lockStore()
	snap, err := m.store.Snapshot()
	m.unlockStore()
	if err != nil {
		return mcpErr(err.Error())
	}

	hostByID := map[int64]Host{}
	for _, h := range snap.Hosts {
		hostByID[h.ID] = h
	}
	children := []map[string]any{}
	for _, p := range snap.Projects {
		if p.ParentID != nil && *p.ParentID == proj.ID {
			children = append(children, map[string]any{
				"id":   p.ID,
				"slug": p.Slug,
				"name": p.Name,
			})
		}
	}

	locs := make([]map[string]any, 0, len(proj.Locations))
	for _, l := range proj.Locations {
		h := hostByID[l.HostID]
		locs = append(locs, map[string]any{
			"id":              l.ID,
			"hostId":          l.HostID,
			"hostName":        h.Name,
			"hostKind":        h.Kind,
			"path":            l.Path,
			"harnessOverride": l.HarnessOverride,
		})
	}

	out := map[string]any{
		"project":   proj,
		"locations": locs,
		"children":  children,
	}
	if args.IncludeLive {
		radar, _ := ProbeLiveSessionsWithOptions(ctx, m.store, SessionProbeOptions{
			ProbeRemote:  true,
			Capture:      true,
			CaptureLines: 24,
		})
		live := []LiveSession{}
		for _, s := range radar.Sessions {
			if s.ProjectID == proj.ID {
				live = append(live, s)
			}
		}
		out["liveSessions"] = live
	}
	return mcpOK(out)
}

func (m *MCPServer) toolGetAnalytics() mcpToolResult {
	m.lockStore()
	report, err := m.store.ComputeAnalytics()
	m.unlockStore()
	if err != nil {
		return mcpErr(err.Error())
	}
	return mcpOK(map[string]any{
		"overview":        report.Overview,
		"byHost":          report.ByHost,
		"byGroup":         report.ByGroup,
		"recommendations": report.Recommendations,
	})
}

func (m *MCPServer) toolListLiveSessions(ctx context.Context, raw json.RawMessage) mcpToolResult {
	args := struct {
		IncludeRemote *bool `json:"include_remote"`
		Capture       *bool `json:"capture"`
		Lines         int   `json:"lines"`
	}{}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	includeRemote := true
	if args.IncludeRemote != nil {
		includeRemote = *args.IncludeRemote
	}
	capture := true
	if args.Capture != nil {
		capture = *args.Capture
	}
	lines := args.Lines
	if lines <= 0 {
		lines = 36
	}
	if lines > 120 {
		lines = 120
	}

	radar, err := ProbeLiveSessionsWithOptions(ctx, m.store, SessionProbeOptions{
		ProbeRemote:  includeRemote,
		Capture:      capture,
		CaptureLines: lines,
	})
	if err != nil {
		return mcpErr(err.Error())
	}
	if capture && m.tracker != nil && m.notifier != nil {
		if ResolveSessionCallbackConfig(m.store).EffectiveEnabled {
			for _, ev := range m.tracker.Observe(radar, time.Now()) {
				m.notifier.Notify(ev)
			}
		}
	}
	return mcpOK(radar)
}

func (m *MCPServer) toolLaunchSession(ctx context.Context, raw json.RawMessage) mcpToolResult {
	var args struct {
		ProjectID  int64  `json:"project_id"`
		Project    string `json:"project"`
		HostID     int64  `json:"host_id"`
		Host       string `json:"host"`
		Harness    string `json:"harness"`
		Proxy      string `json:"proxy"`
		Background *bool  `json:"background"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	proj, err := m.resolveMCPProject(args.ProjectID, args.Project)
	if err != nil {
		return mcpErr(err.Error())
	}
	hostID, err := m.resolveProjectHostID(proj, args.HostID, args.Host)
	if err != nil {
		return mcpErr(err.Error())
	}

	var loc ProjectLocation
	found := false
	for _, c := range proj.Locations {
		if c.HostID == hostID {
			loc = c
			found = true
			break
		}
	}
	if !found {
		return mcpErr(fmt.Sprintf("project %q has no location on host #%d", proj.Slug, hostID))
	}

	m.lockStore()
	host, err := m.store.GetHost(hostID)
	harness := proj.DefaultHarness
	if loc.HarnessOverride != "" {
		harness = loc.HarnessOverride
	}
	if err == nil && strings.TrimSpace(args.Harness) != "" {
		if herr := m.store.ValidateHarness(strings.TrimSpace(args.Harness)); herr != nil {
			err = herr
		} else {
			harness = strings.ToLower(strings.TrimSpace(args.Harness))
		}
	}
	var target LaunchTarget
	termPref := m.store.DefaultTerminal()
	if err == nil {
		var hcmd []string
		hcmd, err = m.store.ResolveHarnessCommand(harness)
		if err == nil {
			target = LaunchTarget{
				ProjectName: proj.Name,
				ProjectSlug: proj.Slug,
				Host:        host,
				Path:        loc.Path,
				Harness:     harness,
				HarnessCmd:  hcmd,
				LocalMux:    m.store.LocalMux(),
				TmuxMouse:   m.store.TmuxMouse(),
			}
			err = PopulateTargetProxy(m.store, &target, args.Proxy)
		}
	}
	m.unlockStore()
	if err != nil {
		return mcpErr(err.Error())
	}

	background := true
	if args.Background != nil {
		background = *args.Background
	}

	var displayCmd, proxyLabel, usedTerminal string
	if background {
		displayCmd, proxyLabel, err = LaunchInBackgroundTmux(ctx, target)
		usedTerminal = "tmux-headless"
	} else {
		displayCmd, proxyLabel, usedTerminal, err = LaunchInTerminal(m.hrunBin, termPref, target)
	}
	if err != nil {
		m.notifier.NotifyLaunchFailure(proj, host, target.Harness, "mcp", err)
		return mcpErr(err.Error())
	}

	m.lockStore()
	m.store.RecordLaunch(proj.ID, host.ID, target.Harness, "mcp")
	m.unlockStore()

	sessName := SessionName(proj.Slug, target.Harness)
	launchMux := "direct"
	if background || host.Kind != HostKindLocal || target.LocalMux == "tmux" {
		launchMux = "tmux"
	}
	if m.tracker != nil {
		m.tracker.MarkStarted(host.ID, sessName, time.Now())
	}
	m.notifier.NotifyLaunch(proj, host, target.Harness, launchMux, "mcp")

	return mcpOK(map[string]any{
		"ok":          true,
		"projectId":   proj.ID,
		"projectSlug": proj.Slug,
		"hostId":      host.ID,
		"hostName":    host.Name,
		"path":        loc.Path,
		"harness":     target.Harness,
		"sessionName": sessName,
		"terminal":    usedTerminal,
		"proxyLabel":  proxyLabel,
		"command":     displayCmd,
	})
}

func (m *MCPServer) toolSendSessionInput(ctx context.Context, raw json.RawMessage) mcpToolResult {
	var args struct {
		HostID      int64  `json:"host_id"`
		Host        string `json:"host"`
		SessionName string `json:"session_name"`
		Mux         string `json:"mux"`
		Action      string `json:"action"`
		Text        string `json:"text"`
		Enter       *bool  `json:"enter"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	host, err := m.resolveMCPHost(args.HostID, args.Host)
	if err != nil {
		return mcpErr(err.Error())
	}
	err = SendSessionInput(ctx, m.store, SessionInputRequest{
		HostID:      host.ID,
		SessionName: strings.TrimSpace(args.SessionName),
		Mux:         strings.TrimSpace(args.Mux),
		Action:      strings.TrimSpace(args.Action),
		Text:        args.Text,
		Enter:       args.Enter,
	})
	if err != nil {
		return mcpErr(err.Error())
	}
	return mcpOK(map[string]any{
		"ok":          true,
		"hostId":      host.ID,
		"hostName":    host.Name,
		"sessionName": strings.TrimSpace(args.SessionName),
	})
}

func (m *MCPServer) toolKillSession(ctx context.Context, raw json.RawMessage) mcpToolResult {
	var args struct {
		HostID      int64  `json:"host_id"`
		Host        string `json:"host"`
		SessionName string `json:"session_name"`
		Mux         string `json:"mux"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	host, err := m.resolveMCPHost(args.HostID, args.Host)
	if err != nil {
		return mcpErr(err.Error())
	}
	sessName := strings.TrimSpace(args.SessionName)
	muxName := strings.TrimSpace(args.Mux)
	if err := KillLiveSession(ctx, m.store, host.ID, sessName, muxName); err != nil {
		return mcpErr(err.Error())
	}
	var cached *LiveSession
	if m.tracker != nil {
		cached, _ = m.tracker.MarkKilled(host.ID, sessName, time.Now())
	}
	m.notifier.NotifyClosed(host, sessName, muxName, cached, "mcp")
	return mcpOK(map[string]any{
		"ok":          true,
		"hostId":      host.ID,
		"hostName":    host.Name,
		"sessionName": sessName,
	})
}

func (m *MCPServer) toolListProjectFiles(raw json.RawMessage) mcpToolResult {
	var args struct {
		ProjectID  int64  `json:"project_id"`
		Project    string `json:"project"`
		HostID     int64  `json:"host_id"`
		Host       string `json:"host"`
		Path       string `json:"path"`
		ShowHidden bool   `json:"show_hidden"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	proj, err := m.resolveMCPProject(args.ProjectID, args.Project)
	if err != nil {
		return mcpErr(err.Error())
	}
	hostID, err := m.resolveProjectHostID(proj, args.HostID, args.Host)
	if err != nil {
		return mcpErr(err.Error())
	}
	listing, err := ListProjectFiles(m.store, proj.ID, hostID, args.Path, args.ShowHidden)
	if err != nil {
		return mcpErr(err.Error())
	}
	return mcpOK(listing)
}

func readProjectFileText(ctx context.Context, store *Store, projectID, hostID int64, relRaw string, maxBytes int) (map[string]any, error) {
	rel, err := cleanProjectRelPath(relRaw)
	if err != nil {
		return nil, err
	}
	if rel == "" || isProtectedGitRel(rel) {
		return nil, errors.New("invalid or protected file path")
	}
	if maxBytes <= 0 {
		maxBytes = mcpDefaultReadFileBytes
	}
	if maxBytes > mcpMaxReadFileBytes {
		maxBytes = mcpMaxReadFileBytes
	}
	proj, host, loc, err := resolveProjectEndpoint(store, projectID, hostID)
	if err != nil {
		return nil, err
	}

	var data []byte
	var totalSize int64
	if host.Kind == HostKindLocal {
		_, targetAbs, err := resolveLocalProjectPath(loc.Path, rel)
		if err != nil {
			return nil, err
		}
		fi, err := os.Stat(targetAbs)
		if err != nil {
			return nil, err
		}
		if fi.IsDir() {
			return nil, errors.New("target path is a directory, use list_project_files instead")
		}
		totalSize = fi.Size()
		f, err := os.Open(targetAbs)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		data, err = io.ReadAll(io.LimitReader(f, int64(maxBytes+1)))
		if err != nil {
			return nil, err
		}
	} else {
		remoteExpr := remoteJoinedPathExpr(loc.Path, rel)
		script := fmt.Sprintf(`T=%s; if [ ! -f "$T" ]; then echo "__HRUN_NOT_FILE__" >&2; exit 2; fi; head -c %d -- "$T"`, remoteExpr, maxBytes+1)
		readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		out, err := runHostSSHScript(readCtx, host, script, nil)
		if err != nil {
			if strings.Contains(string(out), "__HRUN_NOT_FILE__") {
				return nil, errors.New("remote file not found or is a directory")
			}
			return nil, fmt.Errorf("failed to read remote file: %s", strings.TrimSpace(string(out)))
		}
		data = out
		totalSize = int64(len(out))
	}

	truncated := len(data) > maxBytes
	if truncated {
		data = data[:maxBytes]
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return nil, errors.New("file appears to be binary or non-UTF-8; cannot read as text")
	}
	return map[string]any{
		"projectId":   proj.ID,
		"projectSlug": proj.Slug,
		"hostId":      host.ID,
		"hostName":    host.Name,
		"path":        rel,
		"bytes":       len(data),
		"totalSize":   totalSize,
		"truncated":   truncated,
		"content":     string(data),
	}, nil
}

func (m *MCPServer) toolReadProjectFile(ctx context.Context, raw json.RawMessage) mcpToolResult {
	var args struct {
		ProjectID int64  `json:"project_id"`
		Project   string `json:"project"`
		HostID    int64  `json:"host_id"`
		Host      string `json:"host"`
		Path      string `json:"path"`
		MaxBytes  int    `json:"max_bytes"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	proj, err := m.resolveMCPProject(args.ProjectID, args.Project)
	if err != nil {
		return mcpErr(err.Error())
	}
	hostID, err := m.resolveProjectHostID(proj, args.HostID, args.Host)
	if err != nil {
		return mcpErr(err.Error())
	}
	res, err := readProjectFileText(ctx, m.store, proj.ID, hostID, args.Path, args.MaxBytes)
	if err != nil {
		return mcpErr(err.Error())
	}
	return mcpOK(res)
}

func (m *MCPServer) toolWriteProjectFile(raw json.RawMessage) mcpToolResult {
	var args struct {
		ProjectID int64  `json:"project_id"`
		Project   string `json:"project"`
		HostID    int64  `json:"host_id"`
		Host      string `json:"host"`
		Path      string `json:"path"`
		Content   string `json:"content"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	rel, err := cleanProjectRelPath(args.Path)
	if err != nil || rel == "" || isProtectedGitRel(rel) {
		return mcpErr("invalid or protected target file path")
	}
	proj, err := m.resolveMCPProject(args.ProjectID, args.Project)
	if err != nil {
		return mcpErr(err.Error())
	}
	hostID, err := m.resolveProjectHostID(proj, args.HostID, args.Host)
	if err != nil {
		return mcpErr(err.Error())
	}
	dir := path.Dir(rel)
	if dir == "." || dir == "/" {
		dir = ""
	}
	base := path.Base(rel)
	res, err := UploadProjectFiles(m.store, proj.ID, hostID, dir, []UploadedFileItem{
		{RelPath: base, Reader: strings.NewReader(args.Content)},
	}, false)
	if err != nil {
		return mcpErr(err.Error())
	}
	return mcpOK(map[string]any{
		"ok":         true,
		"projectId":  proj.ID,
		"hostId":     hostID,
		"path":       rel,
		"uploaded":   res.Uploaded,
		"totalBytes": res.TotalBytes,
	})
}

func (m *MCPServer) toolSyncProjectContext(raw json.RawMessage) mcpToolResult {
	var args struct {
		ProjectID  int64    `json:"project_id"`
		Project    string   `json:"project"`
		SourceHost string   `json:"source_host"`
		TargetHost string   `json:"target_host"`
		Paths      []string `json:"paths"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	proj, err := m.resolveMCPProject(args.ProjectID, args.Project)
	if err != nil {
		return mcpErr(err.Error())
	}
	srcHost, err := m.resolveMCPHost(0, args.SourceHost)
	if err != nil {
		return mcpErr("source_host: " + err.Error())
	}
	dstHost, err := m.resolveMCPHost(0, args.TargetHost)
	if err != nil {
		return mcpErr("target_host: " + err.Error())
	}
	res, err := SyncProjectContext(m.store, proj.ID, ContextSyncRequest{
		SourceHostID: srcHost.ID,
		TargetHostID: dstHost.ID,
		Paths:        args.Paths,
	})
	if err != nil {
		return mcpErr(err.Error())
	}
	return mcpOK(res)
}

func (m *MCPServer) toolScanDirectories(ctx context.Context, raw json.RawMessage) mcpToolResult {
	var args struct {
		Hosts []string `json:"hosts"`
		Apply bool     `json:"apply"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	if args.Apply && m.readOnly {
		return mcpErr("scan_directories with apply=true is disabled in --read-only mode")
	}

	var hostIDs []int64
	for _, hq := range args.Hosts {
		h, err := m.resolveMCPHost(0, hq)
		if err != nil {
			return mcpErr(err.Error())
		}
		hostIDs = append(hostIDs, h.ID)
	}

	scanRes, err := ScanHosts(ctx, m.store, hostIDs)
	if err != nil {
		return mcpErr(err.Error())
	}

	actionable := make([]ScanItem, 0)
	for _, it := range scanRes.Items {
		if it.Action != "exists" {
			actionable = append(actionable, it)
		}
	}

	out := map[string]any{
		"hosts":           scanRes.Hosts,
		"totalDiscovered": len(scanRes.Items),
		"actionableCount": len(actionable),
		"actionableItems": actionable,
		"staleLocations":  scanRes.StaleLocations,
		"applied":         false,
	}
	if args.Apply && len(actionable) > 0 {
		m.lockStore()
		imp, err := ApplyScanImport(m.store, ImportRequest{Items: actionable})
		m.unlockStore()
		if err != nil {
			return mcpErr(err.Error())
		}
		out["applied"] = true
		out["importSummary"] = imp
	}
	return mcpOK(out)
}

func (m *MCPServer) toolSyncProjectToHost(raw json.RawMessage) mcpToolResult {
	var args struct {
		ProjectID     int64  `json:"project_id"`
		Project       string `json:"project"`
		TargetHost    string `json:"target_host"`
		SourceHost    string `json:"source_host"`
		TargetPath    string `json:"target_path"`
		Method        string `json:"method"`
		ExcludeCaches *bool  `json:"exclude_caches"`
		Async         bool   `json:"async"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	proj, err := m.resolveMCPProject(args.ProjectID, args.Project)
	if err != nil {
		return mcpErr(err.Error())
	}
	dstHost, err := m.resolveMCPHost(0, args.TargetHost)
	if err != nil {
		return mcpErr("target_host: " + err.Error())
	}
	var srcHostID int64
	if strings.TrimSpace(args.SourceHost) != "" {
		sh, err := m.resolveMCPHost(0, args.SourceHost)
		if err != nil {
			return mcpErr("source_host: " + err.Error())
		}
		srcHostID = sh.ID
	}

	targetPath := strings.TrimSpace(args.TargetPath)
	if targetPath == "" {
		// Derive target path using each host's standardRoot (matching align engine logic).
		m.lockStore()
		snap, snapErr := m.store.Snapshot()
		m.unlockStore()
		if snapErr == nil {
			hostByID := map[int64]Host{}
			for _, h := range snap.Hosts {
				hostByID[h.ID] = h
			}
			projByID := map[int64]Project{}
			allLocs := []ProjectLocation{}
			for _, p := range snap.Projects {
				projByID[p.ID] = p
				allLocs = append(allLocs, p.Locations...)
			}
			var srcLoc ProjectLocation
			hasSrc := false
			for _, l := range proj.Locations {
				if srcHostID > 0 && l.HostID == srcHostID {
					srcLoc = l
					hasSrc = true
					break
				}
			}
			if !hasSrc && len(proj.Locations) > 0 {
				srcLoc = proj.Locations[0]
				hasSrc = true
			}
			if hasSrc {
				sh := hostByID[srcLoc.HostID]
				sRoot, _ := resolveHostRootForAlign(sh, "", allLocs)
				tRoot, _ := resolveHostRootForAlign(dstHost, "", allLocs)
				rel, _ := extractRelativeForHost(srcLoc.Path, sh, sRoot, proj, projByID)
				if rel != "" && tRoot != "" {
					targetPath = joinHostPath(tRoot, rel)
				}
			}
		}
	}
	if targetPath == "" {
		return mcpErr("could not derive target_path automatically; please specify target_path")
	}

	excludeCaches := true
	if args.ExcludeCaches != nil {
		excludeCaches = *args.ExcludeCaches
	}

	syncReq := ProjectSyncRequest{
		TargetHostID:  dstHost.ID,
		TargetPath:    targetPath,
		Method:        strings.TrimSpace(args.Method),
		SourceHostID:  srcHostID,
		ExcludeCaches: excludeCaches,
		Async:         args.Async,
	}
	if args.Async {
		job, alreadyRunning, err := m.syncJobs.Start(m.store, proj.ID, syncReq)
		if err != nil {
			return mcpErr(err.Error())
		}
		return mcpOK(map[string]any{
			"async":          true,
			"alreadyRunning": alreadyRunning,
			"job":            job,
		})
	}
	updatedProj, syncRes, err := SyncProjectToHost(m.store, proj.ID, syncReq)
	if err != nil {
		return mcpErr(err.Error())
	}
	return mcpOK(map[string]any{
		"ok":      true,
		"sync":    syncRes,
		"project": updatedProj,
	})
}

func (m *MCPServer) toolPlanAlign(ctx context.Context, raw json.RawMessage) mcpToolResult {
	var args struct {
		RefHost            string `json:"ref_host"`
		TargetHost         string `json:"target_host"`
		RefRootOverride    string `json:"ref_root_override"`
		TargetRootOverride string `json:"target_root_override"`
		CheckLive          *bool  `json:"check_live"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	refHost, targetHost, err := m.resolveMCPHostPair(args.RefHost, args.TargetHost)
	if err != nil {
		return mcpErr(err.Error())
	}
	checkLive := true
	if args.CheckLive != nil {
		checkLive = *args.CheckLive
	}
	plan, err := BuildAlignPlan(ctx, m.store, AlignPlanRequest{
		RefHostID:          refHost.ID,
		TargetHostID:       targetHost.ID,
		RefRootOverride:    strings.TrimSpace(args.RefRootOverride),
		TargetRootOverride: strings.TrimSpace(args.TargetRootOverride),
		CheckLive:          checkLive,
	})
	if err != nil {
		return mcpErr(err.Error())
	}
	return mcpOK(plan)
}

func (m *MCPServer) toolExecuteAlign(ctx context.Context, raw json.RawMessage) mcpToolResult {
	var args struct {
		RefHost     string  `json:"ref_host"`
		TargetHost  string  `json:"target_host"`
		ProjectIDs  []int64 `json:"project_ids"`
		ForceActive bool    `json:"force_active"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return mcpErr("invalid arguments: " + err.Error())
	}
	if len(args.ProjectIDs) == 0 {
		return mcpErr("project_ids must contain at least one project ID from plan_directory_alignment")
	}
	refHost, targetHost, err := m.resolveMCPHostPair(args.RefHost, args.TargetHost)
	if err != nil {
		return mcpErr(err.Error())
	}

	// Recompute live plan and select only explicitly requested project IDs.
	plan, err := BuildAlignPlan(ctx, m.store, AlignPlanRequest{
		RefHostID:    refHost.ID,
		TargetHostID: targetHost.ID,
		CheckLive:    true,
	})
	if err != nil {
		return mcpErr(err.Error())
	}
	want := map[int64]bool{}
	for _, id := range args.ProjectIDs {
		want[id] = true
	}
	execItems := make([]AlignExecuteItemRequest, 0, len(want))
	for _, it := range plan.Items {
		if !want[it.ProjectID] {
			continue
		}
		if it.Status != AlignStatusReady && !(args.ForceActive && it.Status == AlignStatusActiveSession) {
			return mcpErr(fmt.Sprintf("project %q (id=%d) is not ready to move: status=%s (%s)", it.ProjectName, it.ProjectID, it.Status, it.StatusReason))
		}
		execItems = append(execItems, AlignExecuteItemRequest{
			ProjectID:      it.ProjectID,
			LocationID:     it.LocationID,
			FromPath:       it.FromPath,
			ToPath:         it.ToPath,
			CaseOnlyRename: it.CaseOnlyRename,
		})
	}
	if len(execItems) == 0 {
		return mcpErr("none of the requested project_ids need alignment")
	}

	sort.Slice(execItems, func(i, j int) bool { return execItems[i].ProjectID < execItems[j].ProjectID })
	res, err := ExecuteAlignPlan(ctx, m.store, AlignExecuteRequest{
		RefHostID:    refHost.ID,
		TargetHostID: targetHost.ID,
		ForceActive:  args.ForceActive,
		Items:        execItems,
	})
	if err != nil {
		return mcpErr(err.Error())
	}
	return mcpOK(res)
}
