package hrun

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCrossHostAlignPlanDifferentRootsAndTreeCollapse(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "hrun.db")
	store, err := OpenStore(dbPath, filepath.Join(tmp, "legacy.tsv"), "ice@macstudio", "agy")
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	defer store.Close()

	localHost, err := store.GetLocalHost()
	if err != nil {
		t.Fatalf("GetLocalHost: %v", err)
	}
	localRoot := filepath.Join(tmp, "local-codes")
	if _, err := store.UpdateHost(localHost.ID, Host{
		Name:         localHost.Name,
		Kind:         HostKindLocal,
		StandardRoot: localRoot,
		ScanRoots:    []string{localRoot},
	}); err != nil {
		t.Fatalf("UpdateHost local: %v", err)
	}

	// Remote MacStudio has a DIFFERENT standard root (~/Ice/Codes) and scanned paths under /Users/ice/...
	remoteHost, err := store.CreateHost(Host{
		Name:         "macstudio",
		Kind:         HostKindSSH,
		SSHHost:      "macstudio.local",
		SSHUser:      "ice",
		SSHPort:      22,
		StandardRoot: "~/Ice/Codes",
		ScanRoots:    []string{"~/Ice/Codes", "~/OldCode"},
	})
	if err != nil {
		t.Fatalf("CreateHost remote: %v", err)
	}

	// 1. Already aligned across different roots:
	//    local:  <localRoot>/Tools/alpha
	//    remote: /Users/ice/Ice/Codes/Tools/alpha
	_, err = store.CreateProject(Project{
		Slug: "tools-alpha", Name: "alpha", DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: filepath.Join(localRoot, "Tools", "alpha")},
			{HostID: remoteHost.ID, Path: "/Users/ice/Ice/Codes/Tools/alpha"},
		},
	})
	if err != nil {
		t.Fatalf("CreateProject alpha: %v", err)
	}

	// 2. Parent container + 2 children drifted together on remote:
	//    local:  <localRoot>/HRun, .../HRun/hrun, .../HRun/hrun-bot
	//    remote: /Users/ice/OldCode/HRun, .../OldCode/HRun/hrun, .../OldCode/HRun/hrun-bot
	parentProj, err := store.CreateProject(Project{
		Slug: "hrun-ws", Name: "HRun", DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: filepath.Join(localRoot, "HRun")},
			{HostID: remoteHost.ID, Path: "/Users/ice/OldCode/HRun"},
		},
	})
	if err != nil {
		t.Fatalf("CreateProject parent: %v", err)
	}
	pid := parentProj.ID
	_, err = store.CreateProject(Project{
		Slug: "hrun-ws/hrun", Name: "hrun", ParentID: &pid, DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: filepath.Join(localRoot, "HRun", "hrun")},
			{HostID: remoteHost.ID, Path: "/Users/ice/OldCode/HRun/hrun"},
		},
	})
	if err != nil {
		t.Fatalf("CreateProject child1: %v", err)
	}
	_, err = store.CreateProject(Project{
		Slug: "hrun-ws/hrun-bot", Name: "hrun-bot", ParentID: &pid, DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: filepath.Join(localRoot, "HRun", "hrun-bot")},
			{HostID: remoteHost.ID, Path: "/Users/ice/OldCode/HRun/hrun-bot"},
		},
	})
	if err != nil {
		t.Fatalf("CreateProject child2: %v", err)
	}

	// 3. Flat project drifted on remote (different subpath inside standard root):
	//    local:  <localRoot>/LLM/demo
	//    remote: /Users/ice/Ice/Codes/demo
	_, err = store.CreateProject(Project{
		Slug: "llm-demo", Name: "demo", DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: filepath.Join(localRoot, "LLM", "demo")},
			{HostID: remoteHost.ID, Path: "/Users/ice/Ice/Codes/demo"},
		},
	})
	if err != nil {
		t.Fatalf("CreateProject demo: %v", err)
	}

	// 4. Case-only drift:
	//    local:  <localRoot>/Lab/MyApp
	//    remote: /Users/ice/Ice/Codes/Lab/myapp
	_, err = store.CreateProject(Project{
		Slug: "lab-myapp", Name: "MyApp", DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: filepath.Join(localRoot, "Lab", "MyApp")},
			{HostID: remoteHost.ID, Path: "/Users/ice/Ice/Codes/Lab/myapp"},
		},
	})
	if err != nil {
		t.Fatalf("CreateProject MyApp: %v", err)
	}

	// 5. Single-host projects (1 local-only, 1 remote-only)
	_, err = store.CreateProject(Project{
		Slug: "dsh/dsh-why", Name: "dsh-why", GitURL: "git@github.com:ice5kysl/dsh-why.git", DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: filepath.Join(localRoot, "dsh", "dsh-why")},
		},
	})
	if err != nil {
		t.Fatalf("CreateProject local-only: %v", err)
	}
	_, err = store.CreateProject(Project{
		Slug: "cordis/qforge", Name: "qforge", GitURL: "https://git.jiker-inc.com/qforge/qforge.git", DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: remoteHost.ID, Path: "/Users/ice/Ice/Codes/Cordis/qforge"},
		},
	})
	if err != nil {
		t.Fatalf("CreateProject remote-only: %v", err)
	}

	// Build static plan: local -> macstudio
	plan, err := BuildAlignPlan(context.Background(), store, AlignPlanRequest{
		RefHostID:    localHost.ID,
		TargetHostID: remoteHost.ID,
		CheckLive:    false,
	})
	if err != nil {
		t.Fatalf("BuildAlignPlan failed: %v", err)
	}

	// Remote standardRoot ~/Ice/Codes should automatically resolve remote home prefix /Users/ice
	if plan.TargetHost.StandardRoot != "/Users/ice/Ice/Codes" {
		t.Fatalf("expected inferred remote standardRoot /Users/ice/Ice/Codes, got %q", plan.TargetHost.StandardRoot)
	}
	if plan.AlignedCount != 1 {
		t.Fatalf("expected 1 aligned project (alpha), got %d (%+v)", plan.AlignedCount, plan.AlignedItems)
	}
	// Expect 3 top-level moves: HRun (covering 2 children), demo, MyApp (case-only)
	if len(plan.Items) != 3 {
		t.Fatalf("expected 3 top-level drifted items (children collapsed), got %d: %+v", len(plan.Items), plan.Items)
	}

	byName := map[string]AlignPlanItem{}
	for _, it := range plan.Items {
		byName[it.ProjectName] = it
	}

	hrunItem, ok := byName["HRun"]
	if !ok {
		t.Fatalf("missing HRun move item")
	}
	if hrunItem.FromPath != "/Users/ice/OldCode/HRun" || hrunItem.ToPath != "/Users/ice/Ice/Codes/HRun" {
		t.Fatalf("unexpected HRun move: %s -> %s", hrunItem.FromPath, hrunItem.ToPath)
	}
	if len(hrunItem.CoveredChildren) != 2 {
		t.Fatalf("expected HRun to cover 2 children, got %d: %+v", len(hrunItem.CoveredChildren), hrunItem.CoveredChildren)
	}

	demoItem, ok := byName["demo"]
	if !ok || demoItem.ToPath != "/Users/ice/Ice/Codes/LLM/demo" {
		t.Fatalf("unexpected demo move: %+v", demoItem)
	}

	myAppItem, ok := byName["MyApp"]
	if !ok || !myAppItem.CaseOnlyRename || myAppItem.ToPath != "/Users/ice/Ice/Codes/Lab/MyApp" {
		t.Fatalf("expected MyApp case-only rename, got %+v", myAppItem)
	}

	if plan.RefOnlyCount != 1 || len(plan.RefOnlyItems) != 1 {
		t.Fatalf("expected 1 ref-only item, got %d (%+v)", plan.RefOnlyCount, plan.RefOnlyItems)
	}
	if plan.RefOnlyItems[0].SourceRelPath != "dsh/dsh-why" || plan.RefOnlyItems[0].SuggestedTarget != "/Users/ice/Ice/Codes/dsh/dsh-why" || !plan.RefOnlyItems[0].HasGit {
		t.Fatalf("unexpected ref-only item: %+v", plan.RefOnlyItems[0])
	}
	if plan.TargetOnlyCount != 1 || len(plan.TargetOnlyItems) != 1 {
		t.Fatalf("expected 1 target-only item, got %d (%+v)", plan.TargetOnlyCount, plan.TargetOnlyItems)
	}
	wantTargetOnlyDst := filepath.Join(localRoot, "Cordis", "qforge")
	if plan.TargetOnlyItems[0].SourceRelPath != "Cordis/qforge" || plan.TargetOnlyItems[0].SuggestedTarget != wantTargetOnlyDst {
		t.Fatalf("unexpected target-only item: %+v (want dst %s)", plan.TargetOnlyItems[0], wantTargetOnlyDst)
	}

	// Workspace Advisor should report cross_host_path_drift!
	analytics, err := store.ComputeAnalytics()
	if err != nil {
		t.Fatalf("ComputeAnalytics: %v", err)
	}
	var driftRec *WorkspaceRecommendation
	for i := range analytics.Recommendations {
		if analytics.Recommendations[i].Code == "cross_host_path_drift" {
			driftRec = &analytics.Recommendations[i]
			break
		}
	}
	if driftRec == nil {
		t.Fatalf("expected cross_host_path_drift recommendation in analytics, got %+v", analytics.Recommendations)
	}
	if driftRec.Count != 5 { // HRun + 2 children + demo + MyApp
		t.Fatalf("expected driftRec.Count=5, got %d", driftRec.Count)
	}
}

func TestCrossHostAlignExecuteLocalMovesAndUpdatesDB(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "hrun.db")
	store, err := OpenStore(dbPath, filepath.Join(tmp, "legacy.tsv"), "ice@macstudio", "agy")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	localHost, err := store.GetLocalHost()
	if err != nil {
		t.Fatalf("GetLocalHost: %v", err)
	}
	localRoot := filepath.Join(tmp, "Codes")
	oldRoot := filepath.Join(tmp, "LegacyWork")
	if _, err := store.UpdateHost(localHost.ID, Host{
		Name:         localHost.Name,
		Kind:         HostKindLocal,
		StandardRoot: localRoot,
		ScanRoots:    []string{localRoot, oldRoot},
	}); err != nil {
		t.Fatalf("UpdateHost local: %v", err)
	}

	// Reference host = macstudio with a different standardRoot (/Users/studio/Workspace)
	studioHost, err := store.CreateHost(Host{
		Name:         "macstudio",
		Kind:         HostKindSSH,
		SSHHost:      "macstudio.local",
		SSHUser:      "studio",
		SSHPort:      22,
		StandardRoot: "/Users/studio/Workspace",
		ScanRoots:    []string{"/Users/studio/Workspace"},
	})
	if err != nil {
		t.Fatalf("CreateHost studio: %v", err)
	}

	// Create actual local directories to be aligned against macstudio!
	// 1. Parent + child in LegacyWork/HRun -> should move to Codes/HRun
	oldHRun := filepath.Join(oldRoot, "HRun")
	oldChild := filepath.Join(oldHRun, "hrun-core")
	if err := os.MkdirAll(oldChild, 0o755); err != nil {
		t.Fatalf("mkdir oldChild: %v", err)
	}
	if err := os.WriteFile(filepath.Join(oldChild, "marker.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	// 2. Standalone child whose parent container ("LLM") only exists on macstudio!
	oldSolo := filepath.Join(localRoot, "solo-agent")
	if err := os.MkdirAll(oldSolo, 0o755); err != nil {
		t.Fatalf("mkdir oldSolo: %v", err)
	}

	// 3. Conflict item whose destination already exists on disk!
	oldConflict := filepath.Join(oldRoot, "conflict-app")
	dstConflict := filepath.Join(localRoot, "conflict-app")
	if err := os.MkdirAll(oldConflict, 0o755); err != nil {
		t.Fatalf("mkdir oldConflict: %v", err)
	}
	if err := os.MkdirAll(dstConflict, 0o755); err != nil {
		t.Fatalf("mkdir dstConflict: %v", err)
	}

	// Seed DB projects
	hrunParent, err := store.CreateProject(Project{
		Slug: "hrun", Name: "HRun", DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: studioHost.ID, Path: "/Users/studio/Workspace/HRun"},
			{HostID: localHost.ID, Path: oldHRun},
		},
	})
	if err != nil {
		t.Fatalf("create hrunParent: %v", err)
	}
	hrunPID := hrunParent.ID
	hrunChild, err := store.CreateProject(Project{
		Slug: "hrun/hrun-core", Name: "hrun-core", ParentID: &hrunPID, DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: studioHost.ID, Path: "/Users/studio/Workspace/HRun/hrun-core"},
			{HostID: localHost.ID, Path: oldChild},
		},
	})
	if err != nil {
		t.Fatalf("create hrunChild: %v", err)
	}

	llmContainer, err := store.CreateProject(Project{
		Slug: "llm", Name: "LLM", DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: studioHost.ID, Path: "/Users/studio/Workspace/LLM"},
		},
	})
	if err != nil {
		t.Fatalf("create llmContainer: %v", err)
	}
	llmPID := llmContainer.ID
	soloProj, err := store.CreateProject(Project{
		Slug: "llm/solo-agent", Name: "solo-agent", ParentID: &llmPID, DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: studioHost.ID, Path: "/Users/studio/Workspace/LLM/solo-agent"},
			{HostID: localHost.ID, Path: oldSolo},
		},
	})
	if err != nil {
		t.Fatalf("create soloProj: %v", err)
	}

	_, err = store.CreateProject(Project{
		Slug: "conflict-app", Name: "conflict-app", DefaultHarness: "agy", Status: ProjectStatusActive,
		Locations: []ProjectLocation{
			{HostID: studioHost.ID, Path: "/Users/studio/Workspace/conflict-app"},
			{HostID: localHost.ID, Path: oldConflict},
		},
	})
	if err != nil {
		t.Fatalf("create conflictProj: %v", err)
	}

	// Test HTTP API: POST /api/align/plan with CheckLive=true (target is localHost -> real disk check!)
	app := &WebApp{store: store, token: "test-token", syncJobs: NewSyncJobManager()}
	handler := app.Routes()

	planReqBody, _ := json.Marshal(AlignPlanRequest{
		RefHostID:    studioHost.ID,
		TargetHostID: localHost.ID,
		CheckLive:    true,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/align/plan", bytes.NewReader(planReqBody))
	req.Header.Set("X-HRun-Token", "test-token")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/align/plan status=%d body=%s", rec.Code, rec.Body.String())
	}

	var plan AlignPlanResult
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
		t.Fatalf("decode plan: %v", err)
	}
	if plan.ReadyCount != 2 || plan.BlockedCount != 1 {
		t.Fatalf("expected ready=2 blocked=1, got ready=%d blocked=%d items=%+v", plan.ReadyCount, plan.BlockedCount, plan.Items)
	}

	var readyExec []AlignExecuteItemRequest
	foundConflict := false
	for _, it := range plan.Items {
		if it.ProjectName == "conflict-app" {
			foundConflict = true
			if it.Status != AlignStatusConflictTargetExists {
				t.Fatalf("expected conflict-app status=%s, got %s", AlignStatusConflictTargetExists, it.Status)
			}
		}
		if it.Status == AlignStatusReady {
			readyExec = append(readyExec, AlignExecuteItemRequest{
				ProjectID:      it.ProjectID,
				LocationID:     it.LocationID,
				FromPath:       it.FromPath,
				ToPath:         it.ToPath,
				CaseOnlyRename: it.CaseOnlyRename,
			})
		}
	}
	if !foundConflict {
		t.Fatalf("conflict-app not found in plan")
	}

	// Execute ready items via HTTP API: POST /api/align/execute
	execReqBody, _ := json.Marshal(AlignExecuteRequest{
		RefHostID:    studioHost.ID,
		TargetHostID: localHost.ID,
		Items:        readyExec,
	})
	req2 := httptest.NewRequest(http.MethodPost, "/api/align/execute", bytes.NewReader(execReqBody))
	req2.Header.Set("X-HRun-Token", "test-token")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("POST /api/align/execute status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var execRes AlignExecuteResult
	if err := json.Unmarshal(rec2.Body.Bytes(), &execRes); err != nil {
		t.Fatalf("decode execRes: %v", err)
	}
	if execRes.Succeeded != 2 || execRes.Failed != 0 {
		t.Fatalf("expected succeeded=2 failed=0, got %+v", execRes)
	}
	// UpdatedLocations should be 3: HRun + covered child hrun-core + solo-agent
	if execRes.UpdatedLocations != 3 {
		t.Fatalf("expected UpdatedLocations=3 (parent+child+solo), got %d (%+v)", execRes.UpdatedLocations, execRes)
	}

	// Verify marker file moved cleanly on disk!
	newChildMarker := filepath.Join(localRoot, "HRun", "hrun-core", "marker.txt")
	if _, err := os.Stat(newChildMarker); err != nil {
		t.Fatalf("expected moved file %s to exist: %v", newChildMarker, err)
	}
	if _, err := os.Stat(oldHRun); !os.IsNotExist(err) {
		t.Fatalf("expected old folder %s to be gone", oldHRun)
	}

	// Verify DB locations updated for parent, child, solo, AND auto-attached LLM ancestor!
	gotChild, err := store.GetProject(hrunChild.ID)
	if err != nil {
		t.Fatalf("GetProject child: %v", err)
	}
	expectedChildPath := filepath.Join(localRoot, "HRun", "hrun-core")
	childUpdated := false
	for _, l := range gotChild.Locations {
		if l.HostID == localHost.ID && l.Path == expectedChildPath {
			childUpdated = true
		}
	}
	if !childUpdated {
		t.Fatalf("expected hrun-core local path updated to %s, got %+v", expectedChildPath, gotChild.Locations)
	}

	gotSolo, err := store.GetProject(soloProj.ID)
	if err != nil {
		t.Fatalf("GetProject solo: %v", err)
	}
	expectedSoloPath := filepath.Join(localRoot, "LLM", "solo-agent")
	soloUpdated := false
	for _, l := range gotSolo.Locations {
		if l.HostID == localHost.ID && l.Path == expectedSoloPath {
			soloUpdated = true
		}
	}
	if !soloUpdated {
		t.Fatalf("expected solo-agent local path updated to %s, got %+v", expectedSoloPath, gotSolo.Locations)
	}

	// LLM container should now be auto-attached on localHost at <localRoot>/LLM!
	gotLLM, err := store.GetProject(llmContainer.ID)
	if err != nil {
		t.Fatalf("GetProject llmContainer: %v", err)
	}
	expectedLLMPath := filepath.Join(localRoot, "LLM")
	llmAttached := false
	for _, l := range gotLLM.Locations {
		if l.HostID == localHost.ID && l.Path == expectedLLMPath {
			llmAttached = true
		}
	}
	if !llmAttached {
		t.Fatalf("expected LLM container auto-attached at %s, got %+v", expectedLLMPath, gotLLM.Locations)
	}

	// Re-run plan: the 4 aligned items (HRun, hrun-core, LLM, solo-agent) should now be aligned, leaving only conflict-app!
	afterPlan, err := BuildAlignPlan(context.Background(), store, AlignPlanRequest{
		RefHostID:    studioHost.ID,
		TargetHostID: localHost.ID,
		CheckLive:    true,
	})
	if err != nil {
		t.Fatalf("afterPlan: %v", err)
	}
	if afterPlan.ReadyCount != 0 || afterPlan.AlignedCount != 4 || afterPlan.BlockedCount != 1 {
		t.Fatalf("unexpected afterPlan: ready=%d aligned=%d blocked=%d items=%+v", afterPlan.ReadyCount, afterPlan.AlignedCount, afterPlan.BlockedCount, afterPlan.Items)
	}
}

func TestScanDiscoversNestedGitReposInsideGitRepo(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "Codes")
	initFakeGit := func(dir, url string) {
		t.Helper()
		gitDir := filepath.Join(dir, ".git")
		if err := os.MkdirAll(gitDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", gitDir, err)
		}
		cfg := "[remote \"origin\"]\n\turl = " + url + "\n"
		if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(cfg), 0o644); err != nil {
			t.Fatalf("write config: %v", err)
		}
	}

	// Cordis (non-git, d=1) -> qforge (git, d=2) -> platform (git, d=3) & mcp (non-git, d=3) -> mcp-knowledge (git, d=4)
	initFakeGit(filepath.Join(root, "Cordis", "qforge"), "https://example.com/qforge/qforge.git")
	initFakeGit(filepath.Join(root, "Cordis", "qforge", "platform"), "https://example.com/qforge/platform.git")
	initFakeGit(filepath.Join(root, "Cordis", "qforge", "mcp", "mcp-knowledge"), "https://example.com/qforge/mcp-knowledge.git")

	host := Host{ID: 1, Name: "local", Kind: HostKindLocal}
	dirs, err := scanLocalRoot(host, root)
	if err != nil {
		t.Fatalf("scanLocalRoot failed: %v", err)
	}

	found := map[string]DiscoveredDir{}
	for _, d := range dirs {
		rel, _ := filepath.Rel(root, d.Path)
		found[filepath.ToSlash(rel)] = d
	}
	for _, want := range []string{
		"Cordis",
		"Cordis/qforge",
		"Cordis/qforge/platform",
		"Cordis/qforge/mcp",
		"Cordis/qforge/mcp/mcp-knowledge",
	} {
		if _, ok := found[want]; !ok {
			t.Fatalf("expected scanLocalRoot to discover %q, got keys=%v", want, found)
		}
	}
	if !found["Cordis/qforge/platform"].IsGit || !found["Cordis/qforge/mcp/mcp-knowledge"].IsGit {
		t.Fatalf("expected nested repos to have IsGit=true: %+v", found)
	}
	if found["Cordis/qforge/mcp"].IsGit {
		t.Fatalf("expected intermediate container Cordis/qforge/mcp to have IsGit=false")
	}
}
