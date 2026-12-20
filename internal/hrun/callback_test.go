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
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func clearCallbackEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"HRUN_CALLBACK_URL",
		"HRUN_WEBHOOK_URL",
		"HRUN_CALLBACK_AUTH_HEADER",
		"HRUN_CALLBACK_AUTH_VALUE",
		"HRUN_CALLBACK_TOKEN",
		"HRUN_CALLBACK_HEADERS",
		"HRUN_CALLBACK_TIMEOUT_MS",
		"HRUN_CALLBACK_POLL_SEC",
		"HRUN_CALLBACK_EVENTS",
		"HRUN_CALLBACK_PROBE_REMOTE",
		"HRUN_CALLBACK_ENABLED",
		"HRUN_CALLBACK_FILE",
	} {
		t.Setenv(k, "")
	}
}

func openCallbackTestStore(t *testing.T) *Store {
	t.Helper()
	clearCallbackEnv(t)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "hrun.db")
	legacyFile := filepath.Join(dir, "projects.conf")
	store, err := OpenStore(dbFile, legacyFile, "user@dev-server", "agy")
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestSessionCallbackConfigValidationAndLayering(t *testing.T) {
	store := openCallbackTestStore(t)

	// Default: disabled
	res := ResolveSessionCallbackConfig(store)
	if res.EffectiveEnabled || res.Source != "none" {
		t.Fatalf("expected disabled default config, got enabled=%v source=%q", res.EffectiveEnabled, res.Source)
	}
	if res.TimeoutMs != defaultCallbackTimeoutMs || res.PollIntervalSec != defaultCallbackPollSec {
		t.Fatalf("unexpected defaults: timeout=%d poll=%d", res.TimeoutMs, res.PollIntervalSec)
	}

	// Reject invalid URL & CRLF injection
	if _, err := ValidateSessionCallbackConfig(SessionCallbackConfig{URL: "ftp://example.com/hook"}); err == nil {
		t.Fatalf("expected error for non-http URL")
	}
	if _, err := ValidateSessionCallbackConfig(SessionCallbackConfig{URL: "https://example.com/hook", AuthValue: "bad\r\nheader"}); err == nil {
		t.Fatalf("expected error for CRLF in authValue")
	}

	// Layer 1: DB config
	_, err := store.SetSessionCallbackConfig(SessionCallbackConfig{
		URL:       "https://db.example.com/hook",
		Token:     "db-secret",
		TimeoutMs: 2500,
		Events:    []string{"closed", "error"},
	})
	if err != nil {
		t.Fatalf("SetSessionCallbackConfig failed: %v", err)
	}
	res = ResolveSessionCallbackConfig(store)
	if !res.EffectiveEnabled || res.Source != "db" || res.URL != "https://db.example.com/hook" {
		t.Fatalf("unexpected db resolved config: %+v", res)
	}
	if res.EffectiveAuthHeader != "Authorization" || res.EffectiveAuthValue != "Bearer db-secret" {
		t.Fatalf("unexpected auth resolution: %q = %q", res.EffectiveAuthHeader, res.EffectiveAuthValue)
	}
	if !res.AllowsEvent(SessionEventClosed) || !res.AllowsEvent(SessionEventAbnormalExit) || res.AllowsEvent(SessionEventIdle) {
		t.Fatalf("unexpected event filter behavior: events=%v", res.Events)
	}

	// Layer 2: callback.json overrides DB
	cfgFile := filepath.Join(filepath.Dir(store.File()), defaultCallbackFileName)
	fileJSON := `{"url":"https://file.example.com/events","authHeader":"X-Vme-Token","token":"file-tok","timeoutMs":150,"pollIntervalSec":999}`
	if err := os.WriteFile(cfgFile, []byte(fileJSON), 0o600); err != nil {
		t.Fatalf("write callback.json: %v", err)
	}
	res = ResolveSessionCallbackConfig(store)
	if !res.EffectiveEnabled || res.Source != "file" || res.URL != "https://file.example.com/events" {
		t.Fatalf("expected file override, got %+v", res)
	}
	if res.EffectiveAuthHeader != "X-Vme-Token" || res.EffectiveAuthValue != "file-tok" {
		t.Fatalf("expected raw custom header token, got %q = %q", res.EffectiveAuthHeader, res.EffectiveAuthValue)
	}
	if res.TimeoutMs != minCallbackTimeoutMs || res.PollIntervalSec != maxCallbackPollSec {
		t.Fatalf("expected clamped timeout=%d poll=%d, got timeout=%d poll=%d", minCallbackTimeoutMs, maxCallbackPollSec, res.TimeoutMs, res.PollIntervalSec)
	}

	// Layer 3: Env overrides file
	t.Setenv("HRUN_CALLBACK_URL", "https://env.example.com/vme")
	t.Setenv("HRUN_CALLBACK_AUTH_HEADER", "X-Custom-Auth")
	t.Setenv("HRUN_CALLBACK_AUTH_VALUE", "SecretValue 123")
	t.Setenv("HRUN_CALLBACK_HEADERS", `{"X-Origin":"hrun-mac","X-Env":"prod"}`)
	t.Setenv("HRUN_CALLBACK_EVENTS", "waiting,exited_abnormal")
	res = ResolveSessionCallbackConfig(store)
	if !res.EffectiveEnabled || res.Source != "env" || res.URL != "https://env.example.com/vme" {
		t.Fatalf("expected env override, got %+v", res)
	}
	if res.EffectiveAuthHeader != "X-Custom-Auth" || res.EffectiveAuthValue != "SecretValue 123" {
		t.Fatalf("unexpected env auth: %q = %q", res.EffectiveAuthHeader, res.EffectiveAuthValue)
	}
	if res.Headers["X-Origin"] != "hrun-mac" || res.Headers["X-Env"] != "prod" {
		t.Fatalf("unexpected env headers: %+v", res.Headers)
	}
	if !res.AllowsEvent(SessionEventWaiting) || !res.AllowsEvent(SessionEventAbnormalExit) || res.AllowsEvent(SessionEventClosed) {
		t.Fatalf("unexpected env event filter: %v", res.Events)
	}

	// Explicit disable via env
	t.Setenv("HRUN_CALLBACK_ENABLED", "0")
	res = ResolveSessionCallbackConfig(store)
	if res.EffectiveEnabled {
		t.Fatalf("expected HRUN_CALLBACK_ENABLED=0 to disable callback")
	}
}

func TestSessionNotifierAsyncDeliveryAndAuthHeaders(t *testing.T) {
	store := openCallbackTestStore(t)

	var mu sync.Mutex
	var gotPayload SessionEventPayload
	var gotAuth, gotEventHeader, gotCustomHeader string
	received := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotEventHeader = r.Header.Get("X-HRun-Event")
		gotCustomHeader = r.Header.Get("X-Client")
		_ = json.NewDecoder(r.Body).Decode(&gotPayload)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		select {
		case received <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	t.Setenv("HRUN_CALLBACK_URL", srv.URL)
	t.Setenv("HRUN_CALLBACK_TOKEN", "vme-token-xyz")
	t.Setenv("HRUN_CALLBACK_HEADERS", "X-Client: hrun-test")

	notifier := NewSessionNotifier(store)
	defer notifier.Close()

	start := time.Now()
	notifier.Notify(SessionEventPayload{
		Event:       SessionEventClosed,
		SessionName: "hrun-demo-agy",
		Project:     "demo",
		ProjectName: "Demo App",
		Host:        "MacStudio",
		Harness:     "agy",
		Mux:         "tmux",
		Status:      SessionCallbackStatusClosed,
		Reason:      "会话已主动结束",
		Source:      "web",
	})
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("Notify should be non-blocking, took %v", elapsed)
	}

	select {
	case <-received:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for async callback delivery")
	}

	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Bearer vme-token-xyz" {
		t.Fatalf("expected Bearer auth header, got %q", gotAuth)
	}
	if gotEventHeader != SessionEventClosed {
		t.Fatalf("expected X-HRun-Event=%q, got %q", SessionEventClosed, gotEventHeader)
	}
	if gotCustomHeader != "hrun-test" {
		t.Fatalf("expected X-Client=hrun-test, got %q", gotCustomHeader)
	}
	if gotPayload.SessionName != "hrun-demo-agy" || gotPayload.Project != "demo" || gotPayload.Host != "MacStudio" || gotPayload.Status != "closed" {
		t.Fatalf("unexpected payload: %+v", gotPayload)
	}
	if !strings.Contains(gotPayload.Summary, "demo") || !strings.Contains(gotPayload.Summary, "MacStudio") {
		t.Fatalf("expected concise summary with project & host, got %q", gotPayload.Summary)
	}
}

func TestSessionNotifierShortTimeoutAndSilentDegradation(t *testing.T) {
	store := openCallbackTestStore(t)

	// Slow server that hangs longer than configured timeout
	unblock := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer func() {
		close(unblock)
		slowSrv.Close()
	}()

	t.Setenv("HRUN_CALLBACK_URL", slowSrv.URL)
	t.Setenv("HRUN_CALLBACK_TIMEOUT_MS", "500")

	notifier := NewSessionNotifier(store)
	defer notifier.Close()

	// Notify must return immediately (non-blocking)
	t0 := time.Now()
	notifier.Notify(SessionEventPayload{
		Event:       SessionEventAbnormalExit,
		SessionName: "hrun-slow-agy",
		Project:     "slow",
		Host:        "local",
		Status:      SessionCallbackStatusError,
	})
	if d := time.Since(t0); d > 50*time.Millisecond {
		t.Fatalf("Notify blocked caller for %v", d)
	}

	// Wait for worker to time out (~500ms) and record failure silently
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st := notifier.Stats(); st.Failed >= 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	st := notifier.Stats()
	if st.Failed < 1 || st.LastError == "" {
		t.Fatalf("expected timeout failure recorded silently, got stats=%+v", st)
	}

	// Non-2xx response should also degrade silently without affecting caller
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal error"))
	}))
	defer errSrv.Close()

	cfg := finalizeResolvedCallbackConfig(SessionCallbackConfig{URL: errSrv.URL, TimeoutMs: 1000}, "test", "")
	res := notifier.SendSync(context.Background(), cfg, SessionEventPayload{
		Event:       SessionEventClosed,
		SessionName: "hrun-err-agy",
		Project:     "err",
		Host:        "local",
		Status:      SessionCallbackStatusClosed,
	})
	if res.OK || res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected non-2xx failure result, got %+v", res)
	}
}

func TestSessionStateTrackerTransitionsAndExitClassification(t *testing.T) {
	tracker := NewSessionStateTracker()
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	makeRadar := func(reachable bool, sessions ...LiveSession) SessionRadarResult {
		return SessionRadarResult{
			Captured: true,
			ProbedAt: base.Format(time.RFC3339),
			Hosts: []SessionProbeHost{
				{HostID: 1, HostName: "本机 Mac", Kind: HostKindLocal, Reachable: true},
				{HostID: 2, HostName: "MacStudio", Kind: HostKindSSH, Reachable: reachable},
			},
			Sessions: sessions,
		}
	}

	sessA := LiveSession{
		SessionName:  "hrun-alpha-agy",
		ProjectID:    10,
		ProjectSlug:  "alpha",
		ProjectName:  "Alpha",
		HostID:       2,
		HostName:     "MacStudio",
		Harness:      "agy",
		Mux:          "tmux",
		Status:       SessionStatusRunning,
		StatusReason: "Working...",
		TailLines:    []string{"compiling...", "Working..."},
	}
	sessB := LiveSession{
		SessionName:  "hrun-beta-claude",
		ProjectID:    11,
		ProjectSlug:  "beta",
		ProjectName:  "Beta",
		HostID:       1,
		HostName:     "本机 Mac",
		Harness:      "claude",
		Mux:          "tmux",
		Status:       SessionStatusIdle,
		StatusReason: ">",
		TailLines:    []string{"Done.", ">"},
	}

	// 1. Baseline observation should NOT emit any events.
	if evs := tracker.Observe(makeRadar(true, sessA, sessB), base); len(evs) != 0 {
		t.Fatalf("baseline observe should emit 0 events, got %d: %+v", len(evs), evs)
	}

	// 2. alpha transitions running -> waiting
	sessAWaiting := sessA
	sessAWaiting.Status = SessionStatusWaiting
	sessAWaiting.StatusReason = "Do you want to run tests?"
	sessAWaiting.TailLines = []string{"Do you want to run tests?", "[y/n]"}
	evs := tracker.Observe(makeRadar(true, sessAWaiting, sessB), base.Add(15*time.Second))
	if len(evs) != 1 || evs[0].Event != SessionEventWaiting || evs[0].Status != SessionCallbackStatusWaiting || evs[0].PreviousStatus != SessionStatusRunning {
		t.Fatalf("expected waiting event, got %+v", evs)
	}

	// 3. Same waiting reason within cooldown should NOT re-emit
	if evs = tracker.Observe(makeRadar(true, sessAWaiting, sessB), base.Add(30*time.Second)); len(evs) != 0 {
		t.Fatalf("expected cooldown suppression for unchanged waiting, got %+v", evs)
	}

	// 4. alpha resumes waiting -> running
	evs = tracker.Observe(makeRadar(true, sessA, sessB), base.Add(45*time.Second))
	if len(evs) != 1 || evs[0].Event != SessionEventStatusChanged || evs[0].Status != SessionCallbackStatusRunning || evs[0].PreviousStatus != SessionStatusWaiting {
		t.Fatalf("expected status_changed running event, got %+v", evs)
	}

	// 5. alpha finishes turn: running -> idle
	sessAIdle := sessA
	sessAIdle.Status = SessionStatusIdle
	sessAIdle.StatusReason = "Ask anything"
	sessAIdle.TailLines = []string{"All tests passed.", "Ask anything"}
	evs = tracker.Observe(makeRadar(true, sessAIdle, sessB), base.Add(60*time.Second))
	if len(evs) != 1 || evs[0].Event != SessionEventIdle || evs[0].Status != SessionCallbackStatusIdle {
		t.Fatalf("expected idle event, got %+v", evs)
	}

	// 6. MacStudio temporarily unreachable -> alpha missing from radar must NOT trigger exit!
	if evs = tracker.Observe(makeRadar(false, sessB), base.Add(75*time.Second)); len(evs) != 0 {
		t.Fatalf("unreachable host must not emit exit event, got %+v", evs)
	}

	// 7. MacStudio back reachable & alpha vanished after being idle -> normal close (session.closed)
	evs = tracker.Observe(makeRadar(true, sessB), base.Add(90*time.Second))
	if len(evs) != 1 || evs[0].Event != SessionEventClosed || evs[0].Status != SessionCallbackStatusClosed || evs[0].SessionName != "hrun-alpha-agy" {
		t.Fatalf("expected normal session.closed for idle vanished session, got %+v", evs)
	}

	// 8. New external session appears running with panic tail, then disappears -> abnormal exit!
	sessCrash := LiveSession{
		SessionName:  "hrun-gamma-codex",
		ProjectID:    12,
		ProjectSlug:  "gamma",
		ProjectName:  "Gamma",
		HostID:       2,
		HostName:     "MacStudio",
		Harness:      "codex",
		Mux:          "tmux",
		Status:       SessionStatusRunning,
		StatusReason: "panic: runtime error: index out of range",
		TailLines:    []string{"running build...", "panic: runtime error: index out of range"},
	}
	evs = tracker.Observe(makeRadar(true, sessB, sessCrash), base.Add(105*time.Second))
	if len(evs) != 1 || evs[0].Event != SessionEventStarted || evs[0].SessionName != "hrun-gamma-codex" {
		t.Fatalf("expected session.started for newly observed external session, got %+v", evs)
	}

	evs = tracker.Observe(makeRadar(true, sessB), base.Add(120*time.Second))
	if len(evs) != 1 || evs[0].Event != SessionEventAbnormalExit || evs[0].Status != SessionCallbackStatusError {
		t.Fatalf("expected session.exited_abnormal for crashed session, got %+v", evs)
	}
	if !strings.Contains(evs[0].Summary, "panic:") {
		t.Fatalf("expected crash reason in summary, got %q", evs[0].Summary)
	}

	// 9. Explicitly killed session via MarkKilled returns cached info & suppresses duplicate close
	cached, ok := tracker.MarkKilled(1, "hrun-beta-claude", base.Add(130*time.Second))
	if !ok || cached == nil || cached.ProjectSlug != "beta" {
		t.Fatalf("expected cached session from MarkKilled, got ok=%v cached=%+v", ok, cached)
	}
	if evs = tracker.Observe(makeRadar(true), base.Add(135*time.Second)); len(evs) != 0 {
		t.Fatalf("expected MarkKilled to suppress duplicate exit event, got %+v", evs)
	}
}

func TestSessionEventWatcherSkipsWhenDisabledAndFiresWhenEnabled(t *testing.T) {
	store := openCallbackTestStore(t)
	notifier := NewSessionNotifier(store)
	defer notifier.Close()

	var probeCalls atomic.Int32
	watcher := NewSessionEventWatcher(store, notifier)
	watcher.probeFn = func(ctx context.Context, s *Store, opts SessionProbeOptions) (SessionRadarResult, error) {
		n := probeCalls.Add(1)
		hosts := []SessionProbeHost{{HostID: 1, HostName: "本机 Mac", Kind: HostKindLocal, Reachable: true}}
		switch n {
		case 1:
			return SessionRadarResult{
				Captured: true,
				Hosts:    hosts,
				Sessions: []LiveSession{{
					SessionName: "hrun-watch-agy", ProjectSlug: "watch", HostID: 1, HostName: "本机 Mac",
					Harness: "agy", Mux: "tmux", Status: SessionStatusRunning, StatusReason: "Working...",
				}},
			}, nil
		default:
			return SessionRadarResult{
				Captured: true,
				Hosts:    hosts,
				Sessions: []LiveSession{{
					SessionName: "hrun-watch-agy", ProjectSlug: "watch", HostID: 1, HostName: "本机 Mac",
					Harness: "agy", Mux: "tmux", Status: SessionStatusWaiting, StatusReason: "Proceed?",
				}},
			}, nil
		}
	}

	// Disabled: Start + Wake should not invoke probeFn
	ctx, cancel := context.WithCancel(context.Background())
	watcher.Start(ctx)
	time.Sleep(60 * time.Millisecond)
	if got := probeCalls.Load(); got != 0 {
		cancel()
		t.Fatalf("expected 0 probe calls when callback disabled, got %d", got)
	}

	// Enable callback and point to test server
	gotCh := make(chan SessionEventPayload, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p SessionEventPayload
		if err := json.NewDecoder(r.Body).Decode(&p); err == nil {
			gotCh <- p
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("HRUN_CALLBACK_URL", srv.URL)
	watcher.Wake()
	time.Sleep(80 * time.Millisecond) // 1st poll: baseline
	watcher.Wake()                    // 2nd poll: running -> waiting

	select {
	case ev := <-gotCh:
		if ev.Event != SessionEventWaiting || ev.SessionName != "hrun-watch-agy" || ev.Status != "waiting" {
			cancel()
			t.Fatalf("unexpected watcher event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for watcher webhook")
	}
	cancel()
}

func TestWebAppCallbackSettingsAndTestEndpoint(t *testing.T) {
	store := openCallbackTestStore(t)
	app, err := NewWebApp(store, "/usr/local/bin/hrun")
	if err != nil {
		t.Fatalf("NewWebApp failed: %v", err)
	}
	defer app.notifier.Close()
	handler := app.Routes()

	var receivedAuth string
	var receivedEvent SessionEventPayload
	recvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("X-Hook-Key")
		_ = json.NewDecoder(r.Body).Decode(&receivedEvent)
		w.WriteHeader(http.StatusOK)
	}))
	defer recvSrv.Close()

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("X-HRun-Token", app.Token())
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// PUT valid settings
	rec := doReq(http.MethodPut, "/api/settings/callback", map[string]any{
		"url":        recvSrv.URL,
		"authHeader": "X-Hook-Key",
		"token":      "super-secret-token",
		"timeoutMs":  2000,
		"events":     []string{"closed", "error", "waiting"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings/callback failed: %d %s", rec.Code, rec.Body.String())
	}
	// Ensure raw secret is NOT leaked in API response
	if strings.Contains(rec.Body.String(), "super-secret-token") {
		t.Fatalf("raw auth secret must not be returned in public view: %s", rec.Body.String())
	}

	// GET settings reflects saved config & keepAuth works
	rec = doReq(http.MethodPut, "/api/settings/callback", map[string]any{
		"url":       recvSrv.URL,
		"timeoutMs": 2500,
		"keepAuth":  true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT keepAuth failed: %d %s", rec.Code, rec.Body.String())
	}
	var view SessionCallbackPublicView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal view: %v", err)
	}
	if !view.EffectiveEnabled || !view.HasAuth || view.AuthHeader != "X-Hook-Key" || view.TimeoutMs != 2500 {
		t.Fatalf("unexpected public view after keepAuth: %+v", view)
	}

	// POST /api/settings/callback/test sends synchronous test event with stored auth
	rec = doReq(http.MethodPost, "/api/settings/callback/test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/settings/callback/test failed: %d %s", rec.Code, rec.Body.String())
	}
	var testRes CallbackDeliveryResult
	if err := json.Unmarshal(rec.Body.Bytes(), &testRes); err != nil {
		t.Fatalf("unmarshal test result: %v", err)
	}
	if !testRes.OK || testRes.StatusCode != http.StatusOK {
		t.Fatalf("expected OK test delivery, got %+v", testRes)
	}
	if receivedAuth != "super-secret-token" || receivedEvent.Event != SessionEventTest || receivedEvent.Status != SessionCallbackStatusTest {
		t.Fatalf("unexpected received test webhook: auth=%q payload=%+v", receivedAuth, receivedEvent)
	}

	// Invalid URL rejected with 400
	rec = doReq(http.MethodPut, "/api/settings/callback", map[string]any{"url": "not-a-url"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid URL, got %d", rec.Code)
	}
}

func TestSessionCallbackQueueDropAndAbnormalHeuristics(t *testing.T) {
	// Test abnormal vs clean exit heuristics
	cleanSess := LiveSession{
		Status:    SessionStatusIdle,
		TailLines: []string{"All done", "exit status 0", "Goodbye!"},
	}
	if abn, _ := detectAbnormalExitReason(cleanSess); abn {
		t.Fatalf("expected clean exit for exit status 0 + Goodbye")
	}

	crashSess := LiveSession{
		Status:    SessionStatusIdle,
		TailLines: []string{"building...", "fatal error: concurrent map writes"},
	}
	if abn, reason := detectAbnormalExitReason(crashSess); !abn || !strings.Contains(reason, "fatal error") {
		t.Fatalf("expected abnormal exit with fatal error reason, got abn=%v reason=%q", abn, reason)
	}

	midRunSess := LiveSession{
		Status:       SessionStatusRunning,
		StatusReason: "Compiling main.go",
		TailLines:    []string{"Compiling main.go"},
	}
	if abn, _ := detectAbnormalExitReason(midRunSess); !abn {
		t.Fatalf("expected abnormal exit when session vanishes mid-running")
	}

	// Test queue saturation drops silently without blocking
	store := openCallbackTestStore(t)
	blocker := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-blocker:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer func() {
		close(blocker)
		slowSrv.Close()
	}()

	t.Setenv("HRUN_CALLBACK_URL", slowSrv.URL)
	t.Setenv("HRUN_CALLBACK_TIMEOUT_MS", "2000")

	notifier := NewSessionNotifier(store)
	defer notifier.Close()

	start := time.Now()
	for i := 0; i < callbackQueueSize+20; i++ {
		notifier.Notify(SessionEventPayload{
			Event:       SessionEventStatusChanged,
			SessionName: "hrun-burst-agy",
			Project:     "burst",
			Host:        "local",
			Status:      SessionCallbackStatusRunning,
		})
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("burst Notify should never block, took %v", elapsed)
	}
	if st := notifier.Stats(); st.Dropped == 0 {
		t.Fatalf("expected overflow events to be dropped silently, got stats=%+v", st)
	}
}
