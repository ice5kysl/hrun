package hrun

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	SessionEventStarted       = "session.started"
	SessionEventStatusChanged = "session.status_changed"
	SessionEventWaiting       = "session.waiting"
	SessionEventIdle          = "session.idle"
	SessionEventClosed        = "session.closed"
	SessionEventAbnormalExit  = "session.exited_abnormal"
	SessionEventTest          = "session.test"

	SessionCallbackStatusStarted = "started"
	SessionCallbackStatusRunning = "running"
	SessionCallbackStatusWaiting = "waiting"
	SessionCallbackStatusIdle    = "idle"
	SessionCallbackStatusClosed  = "closed"
	SessionCallbackStatusError   = "error"
	SessionCallbackStatusTest    = "test"

	defaultCallbackTimeoutMs    = 3000
	minCallbackTimeoutMs        = 500
	maxCallbackTimeoutMs        = 10000
	defaultCallbackPollSec      = 15
	minCallbackPollSec          = 5
	maxCallbackPollSec          = 300
	callbackQueueSize           = 64
	callbackWorkerCount         = 2
	callbackMetaKey             = "session_callback_config"
	defaultCallbackFileName     = "callback.json"
	callbackMaxSummaryRunes     = 280
	callbackMaxReasonRunes      = 140
	callbackMaxTailSnippetRunes = 480
)

// SessionCallbackConfig configures lightweight outbound HTTP webhook notifications
// for coding session lifecycle and status change events.
type SessionCallbackConfig struct {
	URL             string            `json:"url"`
	AuthHeader      string            `json:"authHeader,omitempty"`
	AuthValue       string            `json:"authValue,omitempty"`
	Token           string            `json:"token,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	TimeoutMs       int               `json:"timeoutMs,omitempty"`
	Events          []string          `json:"events,omitempty"`
	PollIntervalSec int               `json:"pollIntervalSec,omitempty"`
	ProbeRemote     *bool             `json:"probeRemote,omitempty"`
	Enabled         *bool             `json:"enabled,omitempty"`
}

// ResolvedSessionCallbackConfig is the effective runtime configuration after layering
// SQLite meta -> callback.json file -> environment variables.
type ResolvedSessionCallbackConfig struct {
	SessionCallbackConfig
	EffectiveEnabled     bool
	EffectiveAuthHeader  string
	EffectiveAuthValue   string
	EffectiveTimeout     time.Duration
	EffectivePoll        time.Duration
	EffectiveProbeRemote bool
	Source               string // "none" | "db" | "file" | "env"
	ConfigFile           string
}

// SessionCallbackPublicView is a sanitized view safe to expose over local management APIs.
type SessionCallbackPublicView struct {
	URL              string               `json:"url"`
	AuthHeader       string               `json:"authHeader,omitempty"`
	HasAuth          bool                 `json:"hasAuth"`
	HeaderKeys       []string             `json:"headerKeys,omitempty"`
	TimeoutMs        int                  `json:"timeoutMs"`
	Events           []string             `json:"events,omitempty"`
	PollIntervalSec  int                  `json:"pollIntervalSec"`
	ProbeRemote      bool                 `json:"probeRemote"`
	Enabled          bool                 `json:"enabled"`
	EffectiveEnabled bool                 `json:"effectiveEnabled"`
	Source           string               `json:"source"`
	ConfigFile       string               `json:"configFile"`
	Stats            SessionCallbackStats `json:"stats"`
}

// SessionCallbackStats tracks in-memory delivery metrics for diagnostics.
type SessionCallbackStats struct {
	Sent           int64  `json:"sent"`
	Failed         int64  `json:"failed"`
	Dropped        int64  `json:"dropped"`
	LastSentAt     string `json:"lastSentAt,omitempty"`
	LastError      string `json:"lastError,omitempty"`
	LastStatusCode int    `json:"lastStatusCode,omitempty"`
}

// CallbackDeliveryResult describes a single synchronous callback delivery attempt.
type CallbackDeliveryResult struct {
	OK         bool   `json:"ok"`
	URL        string `json:"url,omitempty"`
	StatusCode int    `json:"statusCode,omitempty"`
	LatencyMs  int64  `json:"latencyMs,omitempty"`
	Error      string `json:"error,omitempty"`
}

// SessionEventPayload is the compact JSON payload posted to external receivers (e.g. Vme).
type SessionEventPayload struct {
	Event          string `json:"event"`
	SessionName    string `json:"sessionName"`
	Project        string `json:"project"`
	ProjectName    string `json:"projectName,omitempty"`
	ProjectID      int64  `json:"projectId,omitempty"`
	Host           string `json:"host"`
	HostID         int64  `json:"hostId,omitempty"`
	Harness        string `json:"harness,omitempty"`
	Mux            string `json:"mux,omitempty"`
	Status         string `json:"status"`
	PreviousStatus string `json:"previousStatus,omitempty"`
	Summary        string `json:"summary"`
	Reason         string `json:"reason,omitempty"`
	TailSnippet    string `json:"tailSnippet,omitempty"`
	Source         string `json:"source,omitempty"`
	Timestamp      string `json:"timestamp"`
	Version        string `json:"version,omitempty"`
}

func containsHeaderCRLF(s string) bool {
	return strings.ContainsAny(s, "\r\n")
}

func parseOptionalBoolEnv(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

func clampInt(val, minVal, maxVal int) int {
	if val < minVal {
		return minVal
	}
	if val > maxVal {
		return maxVal
	}
	return val
}

func normalizeCallbackEventName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "none":
		return ""
	case "*", "all":
		return "*"
	case "started", SessionEventStarted:
		return SessionEventStarted
	case "status_changed", "status", "changed", SessionEventStatusChanged:
		return SessionEventStatusChanged
	case "waiting", "approval", SessionEventWaiting:
		return SessionEventWaiting
	case "idle", "turn_done", SessionEventIdle:
		return SessionEventIdle
	case "closed", "completed", "finished", SessionEventClosed:
		return SessionEventClosed
	case "error", "abnormal", "crashed", "exited_abnormal", "failed", SessionEventAbnormalExit:
		return SessionEventAbnormalExit
	case "test", SessionEventTest:
		return SessionEventTest
	default:
		return s
	}
}

func normalizeCallbackEvents(events []string) []string {
	if len(events) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(events))
	for _, ev := range events {
		norm := normalizeCallbackEventName(ev)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	return out
}

// ValidateSessionCallbackConfig validates and normalizes user-supplied callback settings.
func ValidateSessionCallbackConfig(cfg SessionCallbackConfig) (SessionCallbackConfig, error) {
	cfg.URL = strings.TrimSpace(cfg.URL)
	if cfg.URL != "" {
		parsed, err := url.Parse(cfg.URL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || strings.TrimSpace(parsed.Host) == "" {
			return SessionCallbackConfig{}, NewAPIError(http.StatusBadRequest, "回调 URL 必须是有效的 http:// 或 https:// 地址")
		}
	}
	cfg.AuthHeader = strings.TrimSpace(cfg.AuthHeader)
	cfg.AuthValue = strings.TrimSpace(cfg.AuthValue)
	cfg.Token = strings.TrimSpace(cfg.Token)
	if containsHeaderCRLF(cfg.AuthHeader) || containsHeaderCRLF(cfg.AuthValue) || containsHeaderCRLF(cfg.Token) {
		return SessionCallbackConfig{}, NewAPIError(http.StatusBadRequest, "鉴权头名称或值不能包含换行符")
	}
	if cfg.AuthHeader == "" && (cfg.AuthValue != "" || cfg.Token != "") {
		cfg.AuthHeader = "Authorization"
	}
	if len(cfg.Headers) > 0 {
		cleanHeaders := make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			ck := strings.TrimSpace(k)
			cv := strings.TrimSpace(v)
			if ck == "" || cv == "" {
				continue
			}
			if containsHeaderCRLF(ck) || containsHeaderCRLF(cv) {
				return SessionCallbackConfig{}, NewAPIError(http.StatusBadRequest, "自定义请求头不能包含换行符")
			}
			cleanHeaders[ck] = cv
		}
		if len(cleanHeaders) > 0 {
			cfg.Headers = cleanHeaders
		} else {
			cfg.Headers = nil
		}
	}
	if cfg.TimeoutMs > 0 {
		cfg.TimeoutMs = clampInt(cfg.TimeoutMs, minCallbackTimeoutMs, maxCallbackTimeoutMs)
	}
	if cfg.PollIntervalSec > 0 {
		cfg.PollIntervalSec = clampInt(cfg.PollIntervalSec, minCallbackPollSec, maxCallbackPollSec)
	}
	cfg.Events = normalizeCallbackEvents(cfg.Events)
	return cfg, nil
}

// SessionCallbackConfig loads the callback configuration stored in SQLite meta.
func (s *Store) SessionCallbackConfig() SessionCallbackConfig {
	if s == nil {
		return SessionCallbackConfig{}
	}
	raw := s.getMeta(callbackMetaKey)
	if raw == "" {
		return SessionCallbackConfig{}
	}
	var cfg SessionCallbackConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return SessionCallbackConfig{}
	}
	return cfg
}

// SetSessionCallbackConfig validates and persists callback configuration in SQLite meta.
func (s *Store) SetSessionCallbackConfig(cfg SessionCallbackConfig) (SessionCallbackConfig, error) {
	validated, err := ValidateSessionCallbackConfig(cfg)
	if err != nil {
		return SessionCallbackConfig{}, err
	}
	raw, err := json.Marshal(validated)
	if err != nil {
		return SessionCallbackConfig{}, err
	}
	if _, err := s.db.Exec(
		"INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		callbackMetaKey, string(raw),
	); err != nil {
		return SessionCallbackConfig{}, err
	}
	return validated, nil
}

func resolveCallbackConfigFilePath(store *Store) string {
	if envFile := strings.TrimSpace(os.Getenv("HRUN_CALLBACK_FILE")); envFile != "" {
		return ExpandHomePath(envFile)
	}
	if store != nil && strings.TrimSpace(store.File()) != "" {
		return filepath.Join(filepath.Dir(store.File()), defaultCallbackFileName)
	}
	return filepath.Join(DefaultConfigDir(), defaultCallbackFileName)
}

func loadCallbackConfigFile(path string) (SessionCallbackConfig, bool) {
	if strings.TrimSpace(path) == "" {
		return SessionCallbackConfig{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return SessionCallbackConfig{}, false
	}
	var cfg SessionCallbackConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return SessionCallbackConfig{}, false
	}
	return cfg, true
}

func mergeCallbackConfig(base *SessionCallbackConfig, over SessionCallbackConfig) {
	if u := strings.TrimSpace(over.URL); u != "" {
		base.URL = u
	}
	if ah := strings.TrimSpace(over.AuthHeader); ah != "" {
		base.AuthHeader = ah
	}
	if av := strings.TrimSpace(over.AuthValue); av != "" {
		base.AuthValue = av
		base.Token = ""
	} else if tk := strings.TrimSpace(over.Token); tk != "" {
		base.Token = tk
		base.AuthValue = ""
	}
	if len(over.Headers) > 0 {
		if base.Headers == nil {
			base.Headers = map[string]string{}
		}
		for k, v := range over.Headers {
			ck := strings.TrimSpace(k)
			cv := strings.TrimSpace(v)
			if ck != "" && cv != "" {
				base.Headers[ck] = cv
			}
		}
	}
	if over.TimeoutMs > 0 {
		base.TimeoutMs = over.TimeoutMs
	}
	if len(over.Events) > 0 {
		base.Events = over.Events
	}
	if over.PollIntervalSec > 0 {
		base.PollIntervalSec = over.PollIntervalSec
	}
	if over.ProbeRemote != nil {
		b := *over.ProbeRemote
		base.ProbeRemote = &b
	}
	if over.Enabled != nil {
		b := *over.Enabled
		base.Enabled = &b
	}
}

func parseCallbackHeadersEnv(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := map[string]string{}
	if strings.HasPrefix(raw, "{") {
		var parsed map[string]string
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			for k, v := range parsed {
				ck := strings.TrimSpace(k)
				cv := strings.TrimSpace(v)
				if ck != "" && cv != "" && !containsHeaderCRLF(ck) && !containsHeaderCRLF(cv) {
					out[ck] = cv
				}
			}
			return out
		}
	}
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		ck := strings.TrimSpace(k)
		cv := strings.TrimSpace(v)
		if ck != "" && cv != "" && !containsHeaderCRLF(ck) && !containsHeaderCRLF(cv) {
			out[ck] = cv
		}
	}
	return out
}

func finalizeResolvedCallbackConfig(cfg SessionCallbackConfig, source, configFile string) ResolvedSessionCallbackConfig {
	res := ResolvedSessionCallbackConfig{
		Source:     source,
		ConfigFile: configFile,
	}
	validated, err := ValidateSessionCallbackConfig(cfg)
	if err != nil {
		// Invalid URL or header in env/file degrades silently to disabled.
		cfg.URL = ""
		res.SessionCallbackConfig = cfg
		res.EffectiveTimeout = defaultCallbackTimeoutMs * time.Millisecond
		res.EffectivePoll = defaultCallbackPollSec * time.Second
		res.EffectiveProbeRemote = true
		res.EffectiveEnabled = false
		return res
	}
	res.SessionCallbackConfig = validated

	timeoutMs := validated.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = defaultCallbackTimeoutMs
	}
	timeoutMs = clampInt(timeoutMs, minCallbackTimeoutMs, maxCallbackTimeoutMs)
	res.TimeoutMs = timeoutMs
	res.EffectiveTimeout = time.Duration(timeoutMs) * time.Millisecond

	pollSec := validated.PollIntervalSec
	if pollSec <= 0 {
		pollSec = defaultCallbackPollSec
	}
	pollSec = clampInt(pollSec, minCallbackPollSec, maxCallbackPollSec)
	res.PollIntervalSec = pollSec
	res.EffectivePoll = time.Duration(pollSec) * time.Second

	res.EffectiveProbeRemote = true
	if validated.ProbeRemote != nil {
		res.EffectiveProbeRemote = *validated.ProbeRemote
	}

	// Resolve effective auth header & value.
	authHeader := strings.TrimSpace(validated.AuthHeader)
	authValue := strings.TrimSpace(validated.AuthValue)
	if authValue == "" && strings.TrimSpace(validated.Token) != "" {
		tok := strings.TrimSpace(validated.Token)
		if authHeader == "" || strings.EqualFold(authHeader, "Authorization") {
			authHeader = "Authorization"
			if !strings.Contains(tok, " ") {
				authValue = "Bearer " + tok
			} else {
				authValue = tok
			}
		} else {
			authValue = tok
		}
	}
	if authValue != "" && authHeader == "" {
		authHeader = "Authorization"
	}
	res.EffectiveAuthHeader = authHeader
	res.EffectiveAuthValue = authValue

	enabled := true
	if validated.Enabled != nil {
		enabled = *validated.Enabled
	}
	res.EffectiveEnabled = validated.URL != "" && enabled
	return res
}

// ResolveSessionCallbackConfig resolves effective callback settings from DB -> file -> env.
func ResolveSessionCallbackConfig(store *Store) ResolvedSessionCallbackConfig {
	var merged SessionCallbackConfig
	source := "none"

	if store != nil {
		dbCfg := store.SessionCallbackConfig()
		if dbCfg.URL != "" || dbCfg.Enabled != nil || dbCfg.AuthValue != "" || dbCfg.Token != "" {
			mergeCallbackConfig(&merged, dbCfg)
			source = "db"
		}
	}

	cfgFile := resolveCallbackConfigFilePath(store)
	if fileCfg, ok := loadCallbackConfigFile(cfgFile); ok {
		mergeCallbackConfig(&merged, fileCfg)
		if fileCfg.URL != "" || source == "none" {
			source = "file"
		}
	}

	envTouched := false
	if u := strings.TrimSpace(os.Getenv("HRUN_CALLBACK_URL")); u != "" {
		merged.URL = u
		envTouched = true
	} else if u := strings.TrimSpace(os.Getenv("HRUN_WEBHOOK_URL")); u != "" {
		merged.URL = u
		envTouched = true
	}
	if ah := strings.TrimSpace(os.Getenv("HRUN_CALLBACK_AUTH_HEADER")); ah != "" {
		merged.AuthHeader = ah
		envTouched = true
	}
	if av := strings.TrimSpace(os.Getenv("HRUN_CALLBACK_AUTH_VALUE")); av != "" {
		merged.AuthValue = av
		merged.Token = ""
		envTouched = true
	} else if tk := strings.TrimSpace(os.Getenv("HRUN_CALLBACK_TOKEN")); tk != "" {
		merged.Token = tk
		merged.AuthValue = ""
		envTouched = true
	}
	if hdrs := parseCallbackHeadersEnv(os.Getenv("HRUN_CALLBACK_HEADERS")); len(hdrs) > 0 {
		if merged.Headers == nil {
			merged.Headers = map[string]string{}
		}
		for k, v := range hdrs {
			merged.Headers[k] = v
		}
		envTouched = true
	}
	if rawTimeout := strings.TrimSpace(os.Getenv("HRUN_CALLBACK_TIMEOUT_MS")); rawTimeout != "" {
		if n, err := strconv.Atoi(rawTimeout); err == nil && n > 0 {
			merged.TimeoutMs = n
			envTouched = true
		}
	}
	if rawPoll := strings.TrimSpace(os.Getenv("HRUN_CALLBACK_POLL_SEC")); rawPoll != "" {
		if n, err := strconv.Atoi(rawPoll); err == nil && n > 0 {
			merged.PollIntervalSec = n
			envTouched = true
		}
	}
	if rawEvents := strings.TrimSpace(os.Getenv("HRUN_CALLBACK_EVENTS")); rawEvents != "" {
		merged.Events = strings.Split(rawEvents, ",")
		envTouched = true
	}
	if b, ok := parseOptionalBoolEnv(os.Getenv("HRUN_CALLBACK_PROBE_REMOTE")); ok {
		merged.ProbeRemote = &b
		envTouched = true
	}
	if b, ok := parseOptionalBoolEnv(os.Getenv("HRUN_CALLBACK_ENABLED")); ok {
		merged.Enabled = &b
		envTouched = true
	}
	if envTouched && (strings.TrimSpace(os.Getenv("HRUN_CALLBACK_URL")) != "" || strings.TrimSpace(os.Getenv("HRUN_WEBHOOK_URL")) != "" || source == "none") {
		source = "env"
	}

	return finalizeResolvedCallbackConfig(merged, source, cfgFile)
}

// AllowsEvent reports whether the configured event filter permits dispatching the given event.
func (c ResolvedSessionCallbackConfig) AllowsEvent(event string) bool {
	norm := normalizeCallbackEventName(event)
	if norm == SessionEventTest {
		return true
	}
	if len(c.Events) == 0 {
		return true
	}
	for _, allowed := range c.Events {
		if allowed == "*" || allowed == norm {
			return true
		}
	}
	return false
}

// PublicView returns a redacted summary of the resolved callback config + runtime stats.
func (c ResolvedSessionCallbackConfig) PublicView(stats SessionCallbackStats) SessionCallbackPublicView {
	enabled := true
	if c.Enabled != nil {
		enabled = *c.Enabled
	}
	keys := make([]string, 0, len(c.Headers))
	for k := range c.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return SessionCallbackPublicView{
		URL:              c.URL,
		AuthHeader:       c.EffectiveAuthHeader,
		HasAuth:          c.EffectiveAuthValue != "",
		HeaderKeys:       keys,
		TimeoutMs:        c.TimeoutMs,
		Events:           c.Events,
		PollIntervalSec:  c.PollIntervalSec,
		ProbeRemote:      c.EffectiveProbeRemote,
		Enabled:          enabled,
		EffectiveEnabled: c.EffectiveEnabled,
		Source:           c.Source,
		ConfigFile:       c.ConfigFile,
		Stats:            stats,
	}
}

func compactTailSnippet(lines []string, maxLines, maxRunes int) string {
	tail := nonEmptyTail(lines, maxLines)
	if len(tail) == 0 {
		return ""
	}
	joined := strings.Join(tail, "\n")
	return truncateHint(joined, maxRunes)
}

func fallbackProjectFromSession(sessionName string) (project, harness string) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(sessionName), "hrun-")
	if trimmed == "" {
		return "", ""
	}
	if dash := strings.LastIndex(trimmed, "-"); dash > 0 && dash < len(trimmed)-1 {
		return trimmed[:dash], trimmed[dash+1:]
	}
	return trimmed, ""
}

func formatSessionLabel(project, harness, host string) string {
	label := strings.TrimSpace(project)
	if label == "" {
		label = "unknown"
	}
	if strings.TrimSpace(harness) != "" {
		label += " (" + strings.TrimSpace(harness) + ")"
	}
	if strings.TrimSpace(host) != "" {
		label += " @ " + strings.TrimSpace(host)
	}
	return label
}

func buildEventSummary(event, project, harness, host, reason string) string {
	label := formatSessionLabel(project, harness, host)
	var prefix string
	switch event {
	case SessionEventStarted:
		prefix = "会话已启动：" + label
	case SessionEventWaiting:
		prefix = "会话等待确认：" + label
	case SessionEventIdle:
		prefix = "会话阶段完成（已空闲）：" + label
	case SessionEventStatusChanged:
		prefix = "会话状态变更：" + label
	case SessionEventClosed:
		prefix = "会话已结项：" + label
	case SessionEventAbnormalExit:
		prefix = "会话异常退出：" + label
	case SessionEventTest:
		prefix = "HRun 回调连通性测试"
	default:
		prefix = "会话事件：" + label
	}
	reason = truncateHint(reason, callbackMaxReasonRunes)
	if reason != "" {
		return truncateHint(prefix+" — "+reason, callbackMaxSummaryRunes)
	}
	return truncateHint(prefix, callbackMaxSummaryRunes)
}

func sanitizeSessionEventPayload(p SessionEventPayload) SessionEventPayload {
	if p.Timestamp == "" {
		p.Timestamp = time.Now().Format(time.RFC3339)
	}
	if p.Version == "" {
		p.Version = Version
	}
	if p.Project == "" && p.ProjectName != "" {
		p.Project = p.ProjectName
	}
	if p.Project == "" && p.SessionName != "" {
		proj, h := fallbackProjectFromSession(p.SessionName)
		p.Project = proj
		if p.Harness == "" {
			p.Harness = h
		}
	}
	p.Reason = truncateHint(p.Reason, callbackMaxReasonRunes)
	p.TailSnippet = truncateHint(p.TailSnippet, callbackMaxTailSnippetRunes)
	if strings.TrimSpace(p.Summary) == "" {
		p.Summary = buildEventSummary(p.Event, p.Project, p.Harness, p.Host, p.Reason)
	} else {
		p.Summary = truncateHint(p.Summary, callbackMaxSummaryRunes)
	}
	return p
}

// SessionNotifier dispatches lightweight session event webhooks asynchronously without blocking HRun.
type SessionNotifier struct {
	store     *Store
	transport http.RoundTripper
	queue     chan SessionEventPayload
	ctx       context.Context
	cancel    context.CancelFunc
	startOnce sync.Once
	closeOnce sync.Once
	wg        sync.WaitGroup

	mu    sync.Mutex
	stats SessionCallbackStats
}

func newDefaultCallbackTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   2 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   2 * time.Second,
		ResponseHeaderTimeout: maxCallbackTimeoutMs * time.Millisecond,
		ExpectContinueTimeout: 500 * time.Millisecond,
		MaxIdleConns:          8,
		IdleConnTimeout:       30 * time.Second,
	}
}

// NewSessionNotifier creates a bounded async webhook dispatcher bound to store.
// Worker goroutines are started lazily on first enabled Notify call so idle instances incur zero overhead.
func NewSessionNotifier(store *Store) *SessionNotifier {
	ctx, cancel := context.WithCancel(context.Background())
	return &SessionNotifier{
		store:     store,
		transport: newDefaultCallbackTransport(),
		queue:     make(chan SessionEventPayload, callbackQueueSize),
		ctx:       ctx,
		cancel:    cancel,
	}
}

func (n *SessionNotifier) ensureWorkers() {
	n.startOnce.Do(func() {
		for range callbackWorkerCount {
			n.wg.Add(1)
			go n.worker()
		}
	})
}

func (n *SessionNotifier) worker() {
	defer n.wg.Done()
	for {
		select {
		case <-n.ctx.Done():
			return
		case ev := <-n.queue:
			func() {
				defer func() { _ = recover() }()
				cfg := ResolveSessionCallbackConfig(n.store)
				if !cfg.EffectiveEnabled || !cfg.AllowsEvent(ev.Event) {
					return
				}
				_ = n.SendSync(n.ctx, cfg, ev)
			}()
		}
	}
}

// Close cancels in-flight webhook requests and shuts down background workers cleanly.
func (n *SessionNotifier) Close() {
	if n == nil {
		return
	}
	n.closeOnce.Do(func() {
		n.cancel()
		n.wg.Wait()
	})
}

// Stats returns a snapshot of callback delivery metrics.
func (n *SessionNotifier) Stats() SessionCallbackStats {
	if n == nil {
		return SessionCallbackStats{}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.stats
}

// Notify enqueues a session event for non-blocking async delivery.
// It always returns immediately and silently drops events if disabled, filtered, or queue-full.
func (n *SessionNotifier) Notify(payload SessionEventPayload) {
	if n == nil {
		return
	}
	cfg := ResolveSessionCallbackConfig(n.store)
	if !cfg.EffectiveEnabled || !cfg.AllowsEvent(payload.Event) {
		return
	}
	payload = sanitizeSessionEventPayload(payload)
	select {
	case <-n.ctx.Done():
		return
	default:
	}
	n.ensureWorkers()
	select {
	case n.queue <- payload:
	default:
		n.mu.Lock()
		n.stats.Dropped++
		n.mu.Unlock()
	}
}

// SendSync delivers one callback event synchronously with short timeout.
// Primarily used by background workers and POST /api/settings/callback/test.
func (n *SessionNotifier) SendSync(ctx context.Context, cfg ResolvedSessionCallbackConfig, payload SessionEventPayload) CallbackDeliveryResult {
	started := time.Now()
	if !cfg.EffectiveEnabled && payload.Event != SessionEventTest {
		return CallbackDeliveryResult{OK: false, URL: cfg.URL, Error: "回调未启用"}
	}
	if strings.TrimSpace(cfg.URL) == "" {
		return CallbackDeliveryResult{OK: false, Error: "未配置回调 URL"}
	}
	payload = sanitizeSessionEventPayload(payload)
	body, err := json.Marshal(payload)
	if err != nil {
		return CallbackDeliveryResult{OK: false, URL: cfg.URL, Error: err.Error()}
	}

	timeout := cfg.EffectiveTimeout
	if timeout <= 0 {
		timeout = defaultCallbackTimeoutMs * time.Millisecond
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cfg.URL, bytes.NewReader(body))
	if err != nil {
		n.recordResult(0, err.Error())
		return CallbackDeliveryResult{OK: false, URL: cfg.URL, LatencyMs: time.Since(started).Milliseconds(), Error: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "HRun/"+Version)
	req.Header.Set("X-HRun-Event", payload.Event)
	for k, v := range cfg.Headers {
		req.Header.Set(k, v)
	}
	if cfg.EffectiveAuthHeader != "" && cfg.EffectiveAuthValue != "" {
		req.Header.Set(cfg.EffectiveAuthHeader, cfg.EffectiveAuthValue)
	}

	transport := n.transport
	if transport == nil {
		transport = newDefaultCallbackTransport()
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
	resp, err := client.Do(req)
	latency := time.Since(started).Milliseconds()
	if err != nil {
		n.recordResult(0, err.Error())
		return CallbackDeliveryResult{OK: false, URL: cfg.URL, LatencyMs: latency, Error: err.Error()}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		n.recordResult(resp.StatusCode, msg)
		return CallbackDeliveryResult{OK: false, URL: cfg.URL, StatusCode: resp.StatusCode, LatencyMs: latency, Error: msg}
	}
	n.recordResult(resp.StatusCode, "")
	return CallbackDeliveryResult{OK: true, URL: cfg.URL, StatusCode: resp.StatusCode, LatencyMs: latency}
}

func (n *SessionNotifier) recordResult(statusCode int, errMsg string) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.stats.LastStatusCode = statusCode
	if errMsg != "" {
		n.stats.Failed++
		n.stats.LastError = truncateHint(errMsg, 180)
		return
	}
	n.stats.Sent++
	n.stats.LastError = ""
	n.stats.LastSentAt = time.Now().Format(time.RFC3339)
}

// NotifyLaunch emits an async session.started event.
func (n *SessionNotifier) NotifyLaunch(project Project, host Host, harness, mux, source string) {
	if n == nil {
		return
	}
	sessName := SessionName(project.Slug, harness)
	n.Notify(SessionEventPayload{
		Event:       SessionEventStarted,
		SessionName: sessName,
		Project:     project.Slug,
		ProjectName: project.Name,
		ProjectID:   project.ID,
		Host:        host.Name,
		HostID:      host.ID,
		Harness:     harness,
		Mux:         mux,
		Status:      SessionCallbackStatusStarted,
		Source:      source,
	})
}

// NotifyLaunchFailure emits an async session.exited_abnormal event when launching a session fails.
func (n *SessionNotifier) NotifyLaunchFailure(project Project, host Host, harness, source string, err error) {
	if n == nil || err == nil {
		return
	}
	sessName := SessionName(project.Slug, harness)
	reason := truncateHint(err.Error(), callbackMaxReasonRunes)
	n.Notify(SessionEventPayload{
		Event:       SessionEventAbnormalExit,
		SessionName: sessName,
		Project:     project.Slug,
		ProjectName: project.Name,
		ProjectID:   project.ID,
		Host:        host.Name,
		HostID:      host.ID,
		Harness:     harness,
		Status:      SessionCallbackStatusError,
		Reason:      reason,
		Summary:     truncateHint("会话启动失败："+formatSessionLabel(project.Slug, harness, host.Name)+" — "+reason, callbackMaxSummaryRunes),
		Source:      source,
	})
}

// NotifyClosed emits an async session.closed event for an explicitly terminated session.
func (n *SessionNotifier) NotifyClosed(host Host, sessionName, mux string, cached *LiveSession, source string) {
	if n == nil {
		return
	}
	ev := SessionEventPayload{
		Event:       SessionEventClosed,
		SessionName: sessionName,
		Host:        host.Name,
		HostID:      host.ID,
		Mux:         mux,
		Status:      SessionCallbackStatusClosed,
		Reason:      "会话已主动结束",
		Source:      source,
	}
	if cached != nil {
		ev.Project = cached.ProjectSlug
		ev.ProjectName = cached.ProjectName
		ev.ProjectID = cached.ProjectID
		ev.Harness = cached.Harness
		if ev.Mux == "" {
			ev.Mux = cached.Mux
		}
		ev.PreviousStatus = cached.Status
		ev.TailSnippet = compactTailSnippet(cached.TailLines, 4, callbackMaxTailSnippetRunes)
	}
	n.Notify(ev)
}

var (
	abnormalExitErrorTokens = []string{
		"panic:",
		"fatal error",
		"fatal:",
		"segmentation fault",
		"sigsegv",
		"sigkill",
		"sigabrt",
		"out of memory",
		"oom-killer",
		"traceback (most recent call last)",
		"unhandled exception",
		"uncaught exception",
		"command not found",
		"permission denied",
		"exec format error",
		"exit status ",
		"exited with code ",
		"exited with status ",
		"connection refused",
		"econnrefused",
		"terminated unexpectedly",
		"crashed",
		"broken pipe",
		"error:",
	}
	cleanExitTokens = []string{
		"goodbye",
		"bye!",
		"bye.",
		"session ended",
		"exited cleanly",
		"exit status 0",
		"exited with code 0",
		"exited with status 0",
		"/exit",
		"/quit",
	}
)

func detectAbnormalExitReason(prev LiveSession) (bool, string) {
	tail := nonEmptyTail(prev.TailLines, 8)
	// First check clean exit markers in the very end of the pane.
	lastCleanWindow := tail
	if len(lastCleanWindow) > 4 {
		lastCleanWindow = lastCleanWindow[len(lastCleanWindow)-4:]
	}
	for i := len(lastCleanWindow) - 1; i >= 0; i-- {
		lower := strings.ToLower(lastCleanWindow[i])
		for _, tok := range cleanExitTokens {
			if strings.Contains(lower, tok) {
				return false, truncateHint(lastCleanWindow[i], callbackMaxReasonRunes)
			}
		}
	}

	// Scan recent tail lines for crash / error signatures.
	for i := len(tail) - 1; i >= 0; i-- {
		line := tail[i]
		lower := strings.ToLower(line)
		if strings.Contains(lower, "exit status 0") || strings.Contains(lower, "exited with code 0") || strings.Contains(lower, "exited with status 0") {
			continue
		}
		for _, tok := range abnormalExitErrorTokens {
			if strings.Contains(lower, tok) {
				return true, truncateHint(line, callbackMaxReasonRunes)
			}
		}
	}

	// If session vanished while actively running without reaching idle prompt, treat as abnormal exit.
	if prev.Status == SessionStatusRunning {
		reason := strings.TrimSpace(prev.StatusReason)
		if reason == "" {
			reason = "运行中意外退出"
		}
		return true, truncateHint(reason, callbackMaxReasonRunes)
	}
	return false, truncateHint(prev.StatusReason, callbackMaxReasonRunes)
}

type trackedSessionState struct {
	session        LiveSession
	lastSeenAt     time.Time
	lastWaitAt     time.Time
	lastWaitReason string
}

// SessionStateTracker detects key coding session lifecycle transitions and exits across polls.
type SessionStateTracker struct {
	mu              sync.Mutex
	initialized     bool
	known           map[string]trackedSessionState
	recentlyKilled  map[string]time.Time
	recentlyStarted map[string]time.Time
	waitCooldown    time.Duration
}

func NewSessionStateTracker() *SessionStateTracker {
	return &SessionStateTracker{
		known:           map[string]trackedSessionState{},
		recentlyKilled:  map[string]time.Time{},
		recentlyStarted: map[string]time.Time{},
		waitCooldown:    60 * time.Second,
	}
}

func sessionTrackKey(hostID int64, sessionName string) string {
	return fmt.Sprintf("%d|%s", hostID, sessionName)
}

// MarkStarted suppresses duplicate watcher session.started notifications when already emitted by launch API.
func (t *SessionStateTracker) MarkStarted(hostID int64, sessionName string, now time.Time) {
	if t == nil || sessionName == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recentlyStarted[sessionTrackKey(hostID, sessionName)] = now
}

// MarkKilled records an intentional session kill and returns any cached LiveSession metadata.
func (t *SessionStateTracker) MarkKilled(hostID int64, sessionName string, now time.Time) (*LiveSession, bool) {
	if t == nil || sessionName == "" {
		return nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	key := sessionTrackKey(hostID, sessionName)
	t.recentlyKilled[key] = now
	if prev, ok := t.known[key]; ok {
		delete(t.known, key)
		copySess := prev.session
		return &copySess, true
	}
	return nil, false
}

// Observe diffs a captured SessionRadarResult against previous state and returns key session events.
func (t *SessionStateTracker) Observe(radar SessionRadarResult, now time.Time) []SessionEventPayload {
	if t == nil || !radar.Captured {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	// Prune stale suppression entries.
	cutoff := now.Add(-2 * time.Minute)
	for k, ts := range t.recentlyKilled {
		if ts.Before(cutoff) {
			delete(t.recentlyKilled, k)
		}
	}
	for k, ts := range t.recentlyStarted {
		if ts.Before(cutoff) {
			delete(t.recentlyStarted, k)
		}
	}

	// First observation establishes a clean baseline without spamming existing sessions.
	if !t.initialized {
		for _, s := range radar.Sessions {
			key := sessionTrackKey(s.HostID, s.SessionName)
			t.known[key] = trackedSessionState{
				session:    s,
				lastSeenAt: now,
			}
		}
		t.initialized = true
		return nil
	}

	reachableHosts := make(map[int64]bool, len(radar.Hosts))
	for _, h := range radar.Hosts {
		if h.Reachable {
			reachableHosts[h.HostID] = true
		}
	}

	currentKeys := make(map[string]bool, len(radar.Sessions))
	events := make([]SessionEventPayload, 0)

	for _, cur := range radar.Sessions {
		key := sessionTrackKey(cur.HostID, cur.SessionName)
		currentKeys[key] = true
		prev, existed := t.known[key]

		if !existed {
			state := trackedSessionState{
				session:    cur,
				lastSeenAt: now,
			}
			_, alreadyNotifiedStart := t.recentlyStarted[key]
			delete(t.recentlyStarted, key)

			if cur.Status == SessionStatusWaiting {
				state.lastWaitAt = now
				state.lastWaitReason = cur.StatusReason
				events = append(events, buildSessionPayloadFromLive(SessionEventWaiting, SessionCallbackStatusWaiting, "", cur, cur.StatusReason, "watcher", now))
			} else if !alreadyNotifiedStart {
				events = append(events, buildSessionPayloadFromLive(SessionEventStarted, SessionCallbackStatusStarted, "", cur, cur.StatusReason, "watcher", now))
			}
			t.known[key] = state
			continue
		}

		prevStatus := prev.session.Status
		curStatus := cur.Status
		state := trackedSessionState{
			session:        cur,
			lastSeenAt:     now,
			lastWaitAt:     prev.lastWaitAt,
			lastWaitReason: prev.lastWaitReason,
		}

		if curStatus != "" && curStatus != SessionStatusUnknown {
			switch {
			case curStatus == SessionStatusWaiting && prevStatus != SessionStatusWaiting:
				shouldFire := true
				if cur.StatusReason != "" && cur.StatusReason == prev.lastWaitReason && !prev.lastWaitAt.IsZero() && now.Sub(prev.lastWaitAt) < t.waitCooldown {
					shouldFire = false
				}
				if shouldFire {
					state.lastWaitAt = now
					state.lastWaitReason = cur.StatusReason
					events = append(events, buildSessionPayloadFromLive(SessionEventWaiting, SessionCallbackStatusWaiting, prevStatus, cur, cur.StatusReason, "watcher", now))
				}
			case prevStatus == SessionStatusRunning && curStatus == SessionStatusIdle:
				events = append(events, buildSessionPayloadFromLive(SessionEventIdle, SessionCallbackStatusIdle, prevStatus, cur, cur.StatusReason, "watcher", now))
			case prevStatus == SessionStatusWaiting && curStatus == SessionStatusRunning:
				events = append(events, buildSessionPayloadFromLive(SessionEventStatusChanged, SessionCallbackStatusRunning, prevStatus, cur, cur.StatusReason, "watcher", now))
			}
		}

		t.known[key] = state
	}

	// Detect disappeared sessions on reachable hosts.
	for key, prev := range t.known {
		if currentKeys[key] {
			continue
		}
		if !reachableHosts[prev.session.HostID] {
			// Host unreachable or not probed: preserve known state to avoid false exit alerts.
			continue
		}
		delete(t.known, key)
		if _, wasKilled := t.recentlyKilled[key]; wasKilled {
			delete(t.recentlyKilled, key)
			continue
		}
		abnormal, reason := detectAbnormalExitReason(prev.session)
		if abnormal {
			events = append(events, buildSessionPayloadFromLive(SessionEventAbnormalExit, SessionCallbackStatusError, prev.session.Status, prev.session, reason, "watcher", now))
		} else {
			events = append(events, buildSessionPayloadFromLive(SessionEventClosed, SessionCallbackStatusClosed, prev.session.Status, prev.session, reason, "watcher", now))
		}
	}

	return events
}

func buildSessionPayloadFromLive(event, status, prevStatus string, s LiveSession, reason, source string, now time.Time) SessionEventPayload {
	proj := s.ProjectSlug
	if proj == "" {
		proj = s.ProjectName
	}
	return sanitizeSessionEventPayload(SessionEventPayload{
		Event:          event,
		SessionName:    s.SessionName,
		Project:        proj,
		ProjectName:    s.ProjectName,
		ProjectID:      s.ProjectID,
		Host:           s.HostName,
		HostID:         s.HostID,
		Harness:        s.Harness,
		Mux:            s.Mux,
		Status:         status,
		PreviousStatus: prevStatus,
		Reason:         reason,
		TailSnippet:    compactTailSnippet(s.TailLines, 4, callbackMaxTailSnippetRunes),
		Source:         source,
		Timestamp:      now.Format(time.RFC3339),
		Version:        Version,
	})
}

// SessionEventWatcher periodically observes live HRun sessions while `hrun web` is running
// and dispatches async callbacks when callback notifications are enabled.
type SessionEventWatcher struct {
	store    *Store
	notifier *SessionNotifier
	tracker  *SessionStateTracker
	probeFn  func(ctx context.Context, store *Store, opts SessionProbeOptions) (SessionRadarResult, error)
	wakeCh   chan struct{}
}

func NewSessionEventWatcher(store *Store, notifier *SessionNotifier) *SessionEventWatcher {
	return &SessionEventWatcher{
		store:    store,
		notifier: notifier,
		tracker:  NewSessionStateTracker(),
		probeFn:  ProbeLiveSessionsWithOptions,
		wakeCh:   make(chan struct{}, 1),
	}
}

func (w *SessionEventWatcher) Tracker() *SessionStateTracker {
	if w == nil {
		return nil
	}
	return w.tracker
}

// Wake nudges the watcher loop to re-check callback configuration immediately.
func (w *SessionEventWatcher) Wake() {
	if w == nil {
		return
	}
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// ObserveRadar feeds an already-captured SessionRadarResult (e.g. from /api/sessions) into the tracker.
func (w *SessionEventWatcher) ObserveRadar(radar SessionRadarResult) {
	if w == nil || w.notifier == nil || w.tracker == nil || !radar.Captured {
		return
	}
	cfg := ResolveSessionCallbackConfig(w.store)
	if !cfg.EffectiveEnabled {
		return
	}
	events := w.tracker.Observe(radar, time.Now())
	for _, ev := range events {
		w.notifier.Notify(ev)
	}
}

// Start runs the lightweight background watcher until ctx is cancelled.
// When callback notifications are not enabled, zero tmux/SSH probes are executed.
func (w *SessionEventWatcher) Start(ctx context.Context) {
	if w == nil || w.store == nil || w.notifier == nil {
		return
	}
	go func() {
		defer func() { _ = recover() }()
		for {
			cfg := ResolveSessionCallbackConfig(w.store)
			interval := cfg.EffectivePoll
			if interval <= 0 {
				interval = defaultCallbackPollSec * time.Second
			}
			if cfg.EffectiveEnabled {
				w.pollOnce(ctx, cfg)
			}
			timer := time.NewTimer(interval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-w.wakeCh:
				timer.Stop()
			case <-timer.C:
			}
		}
	}()
}

func (w *SessionEventWatcher) pollOnce(ctx context.Context, cfg ResolvedSessionCallbackConfig) {
	defer func() { _ = recover() }()
	pollCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	probe := w.probeFn
	if probe == nil {
		probe = ProbeLiveSessionsWithOptions
	}
	radar, err := probe(pollCtx, w.store, SessionProbeOptions{
		ProbeRemote:  cfg.EffectiveProbeRemote,
		Capture:      true,
		CaptureLines: 40,
	})
	if err != nil {
		return
	}
	events := w.tracker.Observe(radar, time.Now())
	for _, ev := range events {
		w.notifier.Notify(ev)
	}
}
