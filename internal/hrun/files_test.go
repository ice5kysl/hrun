package hrun

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func setupFileTestStoreAndRepo(t *testing.T) (*Store, Host, Project, string) {
	t.Helper()
	store := newTestStore(t, "")
	tmp := t.TempDir()

	repoDir := filepath.Join(tmp, "demo-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	// Initialize a real git repo with tracked, modified, untracked, and ignored files
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")

	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("ignored.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".gitignore", "README.md", "main.go")
	runGit("commit", "-m", "init")

	// Modify main.go, add untracked note.txt, add ignored.log
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "note.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "ignored.log"), []byte("log\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	hosts, err := store.ListHosts()
	if err != nil || len(hosts) == 0 {
		t.Fatalf("ListHosts: %v", err)
	}
	localHost := hosts[0]

	proj, err := store.CreateProject(Project{
		Name:           "DemoRepo",
		Slug:           "demo-repo",
		DefaultHarness: "agy",
		Locations: []ProjectLocation{
			{HostID: localHost.ID, Path: repoDir},
		},
	})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	return store, localHost, proj, repoDir
}

func TestProjectFilePathValidation(t *testing.T) {
	bad := []string{"../etc/passwd", "a/../../b", "foo\x00bar", "a\nb"}
	for _, p := range bad {
		if _, err := cleanProjectRelPath(p); err == nil {
			t.Fatalf("expected error for invalid rel path %q", p)
		}
	}
	if got, err := cleanProjectRelPath("/docs/sub/"); err != nil || got != "docs/sub" {
		t.Fatalf("unexpected clean result: got=%q err=%v", got, err)
	}
}

func TestProjectFilesGitStatusInitDocsUploadDownloadDelete(t *testing.T) {
	store, host, proj, repoDir := setupFileTestStoreAndRepo(t)

	// 1. List root and check git statuses
	listing, err := ListProjectFiles(store, proj.ID, host.ID, "", false)
	if err != nil {
		t.Fatalf("ListProjectFiles: %v", err)
	}
	if !listing.IsGitRepo {
		t.Fatalf("expected IsGitRepo=true")
	}
	if listing.DocsDirExists {
		t.Fatalf("expected DocsDirExists=false before init")
	}
	statusByName := map[string]string{}
	for _, e := range listing.Entries {
		statusByName[e.Name] = e.GitStatus
	}
	if statusByName["README.md"] != "tracked" {
		t.Fatalf("README.md expected tracked, got %q", statusByName["README.md"])
	}
	if statusByName["main.go"] != "modified" {
		t.Fatalf("main.go expected modified, got %q", statusByName["main.go"])
	}
	if statusByName["note.txt"] != "untracked" {
		t.Fatalf("note.txt expected untracked, got %q", statusByName["note.txt"])
	}
	if statusByName["ignored.log"] != "ignored" {
		t.Fatalf("ignored.log expected ignored, got %q", statusByName["ignored.log"])
	}

	// 2. Init default non-Git docs dir (_local-docs) and verify .git/info/exclude
	docsListing, err := InitProjectDocsDir(store, proj.ID, host.ID, "", false)
	if err != nil {
		t.Fatalf("InitProjectDocsDir: %v", err)
	}
	if docsListing.Path != DefaultLocalDocsDir || !docsListing.DocsDirExists {
		t.Fatalf("expected opened in %s with DocsDirExists=true, got %+v", DefaultLocalDocsDir, docsListing)
	}
	exclRaw, err := os.ReadFile(filepath.Join(repoDir, ".git", "info", "exclude"))
	if err != nil || !strings.Contains(string(exclRaw), DefaultLocalDocsDir+"/") {
		t.Fatalf("expected %s/ in .git/info/exclude, got err=%v content=%q", DefaultLocalDocsDir, err, string(exclRaw))
	}
	// Verify root listing now marks _local-docs as ignored without dirtying .gitignore
	rootAfter, err := ListProjectFiles(store, proj.ID, host.ID, "", false)
	if err != nil {
		t.Fatalf("ListProjectFiles root after init: %v", err)
	}
	foundDocsStatus := ""
	for _, e := range rootAfter.Entries {
		if e.Name == DefaultLocalDocsDir {
			foundDocsStatus = e.GitStatus
		}
	}
	if foundDocsStatus != "ignored" {
		t.Fatalf("expected %s to have gitStatus=ignored, got %q", DefaultLocalDocsDir, foundDocsStatus)
	}

	// 3. Upload nested files into _local-docs
	upRes, err := UploadProjectFiles(store, proj.ID, host.ID, DefaultLocalDocsDir, []UploadedFileItem{
		{RelPath: "spec.md", Reader: strings.NewReader("# Spec\n")},
		{RelPath: "refs/data.csv", Reader: strings.NewReader("a,b\n1,2\n")},
	}, false)
	if err != nil {
		t.Fatalf("UploadProjectFiles: %v", err)
	}
	if upRes.Uploaded != 2 || upRes.TotalBytes != int64(len("# Spec\n")+len("a,b\n1,2\n")) {
		t.Fatalf("unexpected upload stats: %+v", upRes)
	}

	// 4. Attempting to delete non-empty folder refs must fail with 409 Conflict
	if _, err := DeleteProjectFile(store, proj.ID, host.ID, DefaultLocalDocsDir+"/refs", false); err == nil {
		t.Fatalf("expected error deleting non-empty directory")
	}

	// 5. Delete nested file, then empty folder succeeds
	if _, err := DeleteProjectFile(store, proj.ID, host.ID, DefaultLocalDocsDir+"/refs/data.csv", false); err != nil {
		t.Fatalf("delete file failed: %v", err)
	}
	if _, err := DeleteProjectFile(store, proj.ID, host.ID, DefaultLocalDocsDir+"/refs", false); err != nil {
		t.Fatalf("delete empty dir failed: %v", err)
	}
}

func TestProjectFilesHTTPHandlers(t *testing.T) {
	store, host, proj, _ := setupFileTestStoreAndRepo(t)
	app, err := NewWebApp(store, filepath.Join(t.TempDir(), "runtime.json"))
	if err != nil {
		t.Fatalf("NewWebApp: %v", err)
	}
	handler := app.Routes()

	// Unauthorized check
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/projects/1/files", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without token, got %d", rec.Code)
	}

	// Upload multipart file via HTTP
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("hostId", jsonInt(host.ID))
	_ = mw.WriteField("path", "")
	_ = mw.WriteField("relPath", "uploaded/hello.txt")
	fw, err := mw.CreateFormFile("file", "hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(fw, "hello remote model")
	_ = mw.Close()

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/projects/"+jsonInt(proj.ID)+"/files/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-HRun-Token", app.Token())
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload HTTP failed: %d %s", rec.Code, rec.Body.String())
	}
	var upResp struct {
		OK       bool `json:"ok"`
		Uploaded int  `json:"uploaded"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &upResp); err != nil || !upResp.OK || upResp.Uploaded != 1 {
		t.Fatalf("unexpected upload response: %s", rec.Body.String())
	}

	// Download uploaded file via HTTP
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/projects/"+jsonInt(proj.ID)+"/files/download?hostId="+jsonInt(host.ID)+"&path=uploaded/hello.txt", nil)
	req.Header.Set("X-HRun-Token", app.Token())
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello remote model" {
		t.Fatalf("download failed: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
