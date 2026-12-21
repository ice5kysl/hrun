package hrun

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupMCPTestWorkspace(t *testing.T) (*Store, Host, Host, Project, string) {
	t.Helper()
	tmp := t.TempDir()
	store, err := OpenStore(filepath.Join(tmp, "hrun.db"), filepath.Join(tmp, "legacy.tsv"), "ice@macstudio", "agy")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	localHost, err := store.GetLocalHost()
	if err != nil {
		t.Fatalf("GetLocalHost: %v", err)
	}
	localRoot := filepath.Join(tmp, "Codes")
	oldRoot := filepath.Join(tmp, "OldCodes")
	if _, err := store.UpdateHost(localHost.ID, Host{
		Name:         localHost.Name,
		Kind:         HostKindLocal,
		StandardRoot: localRoot,
		ScanRoots:    []string{localRoot, oldRoot},
	}); err != nil {
		t.Fatalf("UpdateHost local: %v", err)
	}
	localHost, _ = store.GetLocalHost()

	remoteHost, err := store.CreateHost(Host{
		Name:         "MacStudio",
		Kind:         HostKindSSH,
		SSHHost:      "mac-studio",
		SSHUser:      "jiker",
		SSHPort:      22,
		StandardRoot: "/Users/jiker/Ice/Codes",
		ScanRoots:    []string{"/Users/jiker/Ice/Codes"},
	})
	if err != nil {
		t.Fatalf("CreateHost remote: %v", err)
	}

	projDir := filepath.Join(localRoot, "HRun", "hrun")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir projDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "README.md"), []byte("# HRun MCP Test\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "bin.dat"), []byte{0x00, 0x01, 0x02}, 0o644); err != nil {
		t.Fatalf("write bin.dat: %v", err)
	}

	proj, err := store.CreateProject(Project{
		Slug:           "hrun/hrun",
		Name:           "hrun",
		DefaultHarness: "agy",
		Status:         ProjectStatusActive,
		Description:    "Multi-host AI harness runner",
		GitURL:         "git@github.com:ice5kysl/hrun.git",
		Tags:           []string{"go", "mcp"},
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: projDir},
			{HostID: remoteHost.ID, Path: "/Users/jiker/Ice/Codes/HRun/hrun"},
		},
	})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Add a drifted local project so plan_directory_alignment + execute_directory_alignment can be tested.
	driftedDir := filepath.Join(oldRoot, "demo")
	if err := os.MkdirAll(driftedDir, 0o755); err != nil {
		t.Fatalf("mkdir driftedDir: %v", err)
	}
	_, err = store.CreateProject(Project{
		Slug:           "lab/demo",
		Name:           "demo",
		DefaultHarness: "claude",
		Status:         ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: remoteHost.ID, Path: "/Users/jiker/Ice/Codes/Lab/demo"},
			{HostID: localHost.ID, Path: driftedDir},
		},
	})
	if err != nil {
		t.Fatalf("CreateProject drifted: %v", err)
	}

	return store, localHost, remoteHost, proj, localRoot
}

func TestMCPStdioLifecycleToolsFilesAndAlignment(t *testing.T) {
	store, _, _, proj, localRoot := setupMCPTestWorkspace(t)
	srv := NewMCPServer(MCPServerOptions{Store: store})

	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"vme.bot","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"resources/list"}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"hrun://workspace/summary"}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"list_projects","arguments":{"query":"hrun","multi_host_only":true}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"write_project_file","arguments":{"project":"hrun/hrun","host":"local","path":"_local-docs/vme-note.md","content":"hello from vme.bot"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"read_project_file","arguments":{"project":"hrun/hrun","host":"local","path":"_local-docs/vme-note.md"}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"read_project_file","arguments":{"project":"hrun/hrun","host":"local","path":"bin.dat"}}}`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"plan_directory_alignment","arguments":{"ref_host":"MacStudio","target_host":"local","check_live":true}}}`,
	}

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(strings.Join(requests, "\n")+"\n"), &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	// 11 requests minus 1 notification = 10 responses
	if len(lines) != 10 {
		t.Fatalf("expected 10 JSON-RPC responses, got %d:\n%s", len(lines), out.String())
	}

	byID := map[string]jsonRPCResponse{}
	for _, l := range lines {
		var r jsonRPCResponse
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("unmarshal response %q: %v", l, err)
		}
		if r.Error != nil {
			t.Fatalf("unexpected RPC error on id=%s: %+v", string(r.ID), r.Error)
		}
		byID[string(r.ID)] = r
	}

	// Verify initialize
	initMap := byID["1"].Result.(map[string]any)
	if initMap["protocolVersion"] != MCPProtocolVersionLatest {
		t.Fatalf("expected protocol %s, got %v", MCPProtocolVersionLatest, initMap["protocolVersion"])
	}

	// Verify tools/list returns all 16 tools
	toolsList := byID["3"].Result.(map[string]any)["tools"].([]any)
	if len(toolsList) != 16 {
		t.Fatalf("expected 16 tools, got %d", len(toolsList))
	}

	// Verify list_projects structured content
	projRes := byID["6"].Result.(map[string]any)
	sc := projRes["structuredContent"].(map[string]any)
	if int(sc["totalMatched"].(float64)) != 1 {
		t.Fatalf("expected 1 matched project for query=hrun, got %+v", sc)
	}

	// Verify write + read round-trip
	readRes := byID["8"].Result.(map[string]any)
	readSC := readRes["structuredContent"].(map[string]any)
	if readSC["content"] != "hello from vme.bot" {
		t.Fatalf("unexpected read content: %+v", readSC)
	}

	// Verify binary file read returns isError=true
	binRes := byID["9"].Result.(map[string]any)
	if binRes["isError"] != true {
		t.Fatalf("expected binary read to set isError=true, got %+v", binRes)
	}

	// Verify plan_directory_alignment found the drifted demo project, then execute it!
	planSC := byID["10"].Result.(map[string]any)["structuredContent"].(map[string]any)
	if int(planSC["readyCount"].(float64)) != 1 {
		t.Fatalf("expected readyCount=1 in align plan, got %+v", planSC)
	}
	planItems := planSC["items"].([]any)
	driftedID := int64(planItems[0].(map[string]any)["projectId"].(float64))

	execReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "execute_directory_alignment",
			"arguments": map[string]any{
				"ref_host":    "MacStudio",
				"target_host": "local",
				"project_ids": []int64{driftedID},
			},
		},
	}
	rawExec, _ := json.Marshal(execReq)
	var out2 bytes.Buffer
	if err := srv.ServeStdio(context.Background(), bytes.NewReader(append(rawExec, '\n')), &out2); err != nil {
		t.Fatalf("ServeStdio execute_align: %v", err)
	}
	var execResp jsonRPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(out2.Bytes()), &execResp); err != nil {
		t.Fatalf("unmarshal execResp: %v", err)
	}
	execSC := execResp.Result.(map[string]any)["structuredContent"].(map[string]any)
	if int(execSC["succeeded"].(float64)) != 1 {
		t.Fatalf("expected execute_directory_alignment succeeded=1, got %+v", execSC)
	}
	movedDir := filepath.Join(localRoot, "Lab", "demo")
	if _, err := os.Stat(movedDir); err != nil {
		t.Fatalf("expected aligned folder %s on disk: %v", movedDir, err)
	}
	_ = proj
}

func TestMCPReadOnlyModeAndStreamableHTTPAuth(t *testing.T) {
	store, _, _, _, _ := setupMCPTestWorkspace(t)

	// 1. Read-only mode hides write tools and blocks write calls.
	ro := NewMCPServer(MCPServerOptions{Store: store, ReadOnly: true})
	resp, ok := ro.handleRequest(context.Background(), jsonRPCRequest{
		JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "tools/list",
	})
	if !ok || resp.Error != nil {
		t.Fatalf("tools/list failed: %+v", resp)
	}
	tools := resp.Result.(map[string]any)["tools"].([]mcpToolDef)
	for _, td := range tools {
		if !td.Annotations.ReadOnlyHint {
			t.Fatalf("non-readonly tool %q exposed in --read-only mode", td.Name)
		}
	}
	callResp, _ := ro.handleRequest(context.Background(), jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`2`),
		Method:  "tools/call",
		Params:  json.RawMessage(`{"name":"write_project_file","arguments":{"project":"hrun/hrun","path":"a.txt","content":"x"}}`),
	})
	if !callResp.Result.(mcpToolResult).IsError {
		t.Fatalf("expected write_project_file to fail in --read-only mode")
	}

	// 2. Streamable HTTP endpoint /mcp on WebApp with Bearer auth.
	app := &WebApp{store: store, token: "secret-mcp-token", syncJobs: NewSyncJobManager()}
	handler := app.Routes()

	// Unauthenticated -> 401
	unauthReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	unauthRec := httptest.NewRecorder()
	handler.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthRec.Code)
	}

	// Bearer token initialize -> 200 + Mcp-Session-Id header
	initReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":"init-1","method":"initialize","params":{"protocolVersion":"2025-03-26"}}`))
	initReq.Header.Set("Authorization", "Bearer secret-mcp-token")
	initRec := httptest.NewRecorder()
	handler.ServeHTTP(initRec, initReq)
	if initRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on Bearer initialize, got %d: %s", initRec.Code, initRec.Body.String())
	}
	sid := initRec.Header().Get("Mcp-Session-Id")
	if !strings.HasPrefix(sid, "hrun-mcp-") {
		t.Fatalf("expected Mcp-Session-Id header, got %q", sid)
	}

	// Notification -> 202 Accepted
	notifReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	notifReq.Header.Set("Authorization", "Bearer secret-mcp-token")
	notifReq.Header.Set("Mcp-Session-Id", sid)
	notifRec := httptest.NewRecorder()
	handler.ServeHTTP(notifRec, notifReq)
	if notifRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on notification, got %d", notifRec.Code)
	}

	// Tool call via query token -> 200 OK
	listReq := httptest.NewRequest(http.MethodPost, "/mcp?token=secret-mcp-token", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"list_hosts","arguments":{}}}`))
	listRec := httptest.NewRecorder()
	handler.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on list_hosts, got %d: %s", listRec.Code, listRec.Body.String())
	}
	if !strings.Contains(listRec.Body.String(), "MacStudio") {
		t.Fatalf("expected MacStudio in list_hosts output, got: %s", listRec.Body.String())
	}

	// DELETE /mcp -> 204 No Content
	delReq := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	delReq.Header.Set("X-HRun-Token", "secret-mcp-token")
	delReq.Header.Set("Mcp-Session-Id", sid)
	delRec := httptest.NewRecorder()
	handler.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 on DELETE /mcp, got %d", delRec.Code)
	}
}

func TestMCPToolSchemasHaveNoEmptyEnumValues(t *testing.T) {
	store, _, _, _, _ := setupMCPTestWorkspace(t)
	srv := NewMCPServer(MCPServerOptions{Store: store})
	defer srv.Close()

	tools := srv.toolCatalog()
	if len(tools) == 0 {
		t.Fatalf("expected non-empty MCP tool catalog")
	}

	var walkSchema func(toolName, path string, node any)
	walkSchema = func(toolName, path string, node any) {
		switch v := node.(type) {
		case map[string]any:
			if rawEnum, ok := v["enum"]; ok {
				items, ok := rawEnum.([]any)
				if !ok || len(items) == 0 {
					t.Errorf("tool %q %s: enum must be a non-empty array, got %#v", toolName, path, rawEnum)
				}
				for idx, elem := range items {
					s, isStr := elem.(string)
					if isStr && strings.TrimSpace(s) == "" {
						t.Errorf("tool %q %s.enum[%d]: empty string enum value is forbidden by Gemini/agy tool schema", toolName, path, idx)
					}
				}
			}
			for k, child := range v {
				walkSchema(toolName, path+"."+k, child)
			}
		case []any:
			for idx, child := range v {
				walkSchema(toolName, path+"[]", child)
				_ = idx
			}
		}
	}

	raw, err := json.Marshal(tools)
	if err != nil {
		t.Fatalf("marshal tool catalog: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal tool catalog: %v", err)
	}

	byName := map[string]map[string]any{}
	for _, tool := range decoded {
		name, _ := tool["name"].(string)
		byName[name] = tool
		walkSchema(name, "inputSchema", tool["inputSchema"])
	}

	// Spot-check the previously affected optional enum properties.
	checkOptionalEnum := func(toolName, prop string, want []string) {
		t.Helper()
		tool, ok := byName[toolName]
		if !ok {
			t.Fatalf("missing tool %q", toolName)
		}
		schema := tool["inputSchema"].(map[string]any)
		if reqRaw, ok := schema["required"].([]any); ok {
			for _, r := range reqRaw {
				if r == prop {
					t.Fatalf("tool %q property %q should be optional (not in required)", toolName, prop)
				}
			}
		}
		props := schema["properties"].(map[string]any)
		propSchema := props[prop].(map[string]any)
		gotEnum := propSchema["enum"].([]any)
		if len(gotEnum) != len(want) {
			t.Fatalf("tool %q.%s enum len=%d, want %v (got %v)", toolName, prop, len(gotEnum), want, gotEnum)
		}
		for i, w := range want {
			if gotEnum[i] != w {
				t.Fatalf("tool %q.%s enum[%d]=%v, want %q", toolName, prop, i, gotEnum[i], w)
			}
		}
	}

	checkOptionalEnum("send_session_input", "mux", []string{"tmux", "screen"})
	checkOptionalEnum("kill_session", "mux", []string{"tmux", "screen"})
	checkOptionalEnum("sync_project_to_host", "method", []string{"git", "rsync"})
}
