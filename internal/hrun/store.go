package hrun

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	_ "modernc.org/sqlite"
)

// Version can be overridden at build time via -ldflags "-X github.com/ice5kysl/hrun/internal/hrun.Version=v2.1.0".
var Version = "v2.5.1"

const (
	HostKindLocal = "local"
	HostKindSSH   = "ssh"

	ProxyModeAuto    = "auto"
	ProxyModeProfile = "profile"
	ProxyModeNone    = "none"

	ProjectStatusActive     = "active"
	ProjectStatusArchived   = "archived"
	ProjectStatusDeprecated = "deprecated"
)

type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return e.Message }

func NewAPIError(status int, message string) error {
	return &APIError{Status: status, Message: message}
}

type ProxyProfile struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	HTTPProxy  string `json:"httpProxy"`
	HTTPSProxy string `json:"httpsProxy"`
	AllProxy   string `json:"allProxy"`
	SortOrder  int    `json:"sortOrder"`
}

type Host struct {
	ID             int64    `json:"id"`
	Name           string   `json:"name"`
	Kind           string   `json:"kind"`        // "local" | "ssh"
	Destination    string   `json:"destination"` // "local" or "user@host" (compat)
	SSHHost        string   `json:"sshHost"`     // IP or hostname
	SSHPort        int      `json:"sshPort"`     // default 22
	SSHUser        string   `json:"sshUser"`     // SSH login account
	IdentityFile   string   `json:"identityFile"` // path to private key (e.g. ~/.ssh/id_ed25519)
	StandardRoot   string   `json:"standardRoot"` // preferred standard code root for migrations & cross-host pull
	ScanRoots      []string `json:"scanRoots"`
	IsDefault      bool     `json:"isDefault"`
	ProxyMode      string   `json:"proxyMode"`      // "auto" | "profile" | "none"
	ProxyProfileID *int64   `json:"proxyProfileId"` // used when proxyMode == "profile"
}

func (h Host) SSHTarget() string {
	host := strings.TrimSpace(h.SSHHost)
	user := strings.TrimSpace(h.SSHUser)
	if host != "" {
		if user != "" {
			return user + "@" + host
		}
		return host
	}
	return strings.TrimSpace(h.Destination)
}

func ExpandHomePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" {
		return os.Getenv("HOME")
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(os.Getenv("HOME"), p[2:])
	}
	return p
}

func (h Host) SSHCommonArgs() []string {
	args := []string{}
	if h.SSHPort > 0 && h.SSHPort != 22 {
		args = append(args, "-p", fmt.Sprintf("%d", h.SSHPort))
	}
	if key := ExpandHomePath(h.IdentityFile); key != "" {
		args = append(args, "-i", key)
	}
	return args
}

// SSHMultiplexEnabled reports whether SSH ControlMaster connection reuse is enabled.
// Set HRUN_SSH_MULTIPLEX=0 to disable.
func SSHMultiplexEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("HRUN_SSH_MULTIPLEX")))
	return v != "0" && v != "false" && v != "off"
}

// SSHControlSocketDir returns a 0700 directory for SSH ControlMaster sockets,
// staying safely under macOS/Unix sun_path (104-byte) limits.
func SSHControlSocketDir() string {
	dir := filepath.Join(DefaultConfigDir(), "sockets")
	// %C expands to a 40-char hash; keep dir + "/" + 40 chars safely below 100 bytes.
	if len(dir) > 54 {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("hrun-ssh-%d", os.Getuid()))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fallback := filepath.Join(os.TempDir(), fmt.Sprintf("hrun-ssh-%d", os.Getuid()))
		_ = os.MkdirAll(fallback, 0o700)
		return fallback
	}
	return dir
}

// SSHControlArgs returns ControlMaster options for fast multiplexed non-interactive SSH commands.
func (h Host) SSHControlArgs() []string {
	if h.Kind == HostKindLocal || !SSHMultiplexEnabled() {
		return nil
	}
	sockPath := filepath.Join(SSHControlSocketDir(), "%C")
	return []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPersist=300",
		"-o", "ControlPath=" + sockPath,
	}
}

// SSHBatchArgs builds non-interactive SSH flags combining BatchMode, ConnectTimeout, ControlMaster, and host options.
func (h Host) SSHBatchArgs(timeoutSec int) []string {
	if timeoutSec <= 0 {
		timeoutSec = 5
	}
	args := []string{"-o", "BatchMode=yes", "-o", fmt.Sprintf("ConnectTimeout=%d", timeoutSec)}
	args = append(args, h.SSHControlArgs()...)
	args = append(args, h.SSHCommonArgs()...)
	return args
}

type ProjectGroup struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	SortOrder int    `json:"sortOrder"`
}

type ProjectLocation struct {
	ID              int64  `json:"id"`
	ProjectID       int64  `json:"projectId"`
	HostID          int64  `json:"hostId"`
	Path            string `json:"path"`
	HarnessOverride string `json:"harnessOverride"`
}

type Project struct {
	ID             int64             `json:"id"`
	Slug           string            `json:"slug"`
	Name           string            `json:"name"`
	GroupID        *int64            `json:"groupId"`
	ParentID       *int64            `json:"parentId"`
	GitURL         string            `json:"gitUrl"`
	GitKey         string            `json:"gitKey"`
	GitWebURL      string            `json:"gitWebUrl"`
	DefaultHarness string            `json:"defaultHarness"`
	DefaultHostID  *int64            `json:"defaultHostId"`
	Description    string            `json:"description"`
	Notes          string            `json:"notes"`
	Priority       int               `json:"priority"` // 0 (unset) .. 5 (highest)
	Status         string            `json:"status"`   // "active" | "archived" | "deprecated"
	SortOrder      int               `json:"sortOrder"`
	Locations      []ProjectLocation `json:"locations"`
	Tags           []string          `json:"tags"`
}

type WorkspaceSnapshot struct {
	Hosts              []Host          `json:"hosts"`
	Groups             []ProjectGroup  `json:"groups"`
	Tags               []Tag           `json:"tags"`
	Projects           []Project       `json:"projects"`
	ProxyProfiles      []ProxyProfile  `json:"proxyProfiles"`
	ActiveLocalProxyID int64           `json:"activeLocalProxyId"`
	DatabaseFile       string          `json:"databaseFile"`
	LegacyFile         string          `json:"legacyFile"`
	Harnesses          []string        `json:"harnesses"`
	HarnessConfigs     []HarnessConfig `json:"harnessConfigs"`
	DefaultHarness     string          `json:"defaultHarness"`
	DefaultTerminal     string          `json:"defaultTerminal"`
	ResolvedTerminal    string          `json:"resolvedTerminal"`
	Terminals           []TerminalInfo  `json:"terminals"`
	LocalMux            string          `json:"localMux"`
	TmuxMouse           string          `json:"tmuxMouse"`
	HasLocalTmux        bool            `json:"hasLocalTmux"`
	SSHMultiplexEnabled bool            `json:"sshMultiplexEnabled"`
	HasMuM              bool            `json:"hasMum"`
	Version             string          `json:"version"`
}

type Store struct {
	db              *sql.DB
	file            string
	legacyFile      string
	defaultHost     string
	defaultHarness  string
	defaultTerminal string
	localMux        string
	tmuxMouse       string
}

func EnvPath(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func DefaultConfigDir() string {
	if value := os.Getenv("HRUN_HOME"); value != "" {
		return value
	}
	return filepath.Join(os.Getenv("HOME"), ".hrun")
}

func LegacyXDGConfigDir() string {
	configHome := EnvPath("XDG_CONFIG_HOME", filepath.Join(os.Getenv("HOME"), ".config"))
	return filepath.Join(configHome, "hrun")
}

func ResolveLegacyProjectsFile(configDir string) string {
	if value := os.Getenv("HRUN_PROJECTS_FILE"); value != "" {
		return value
	}
	preferred := filepath.Join(configDir, "projects.conf")
	candidates := []string{
		preferred,
		filepath.Join(configDir, "projects.txt"),
		filepath.Join(configDir, "projects"),
	}
	if legacyDir := LegacyXDGConfigDir(); legacyDir != configDir {
		candidates = append(candidates,
			filepath.Join(legacyDir, "projects.conf"),
			filepath.Join(legacyDir, "projects.txt"),
			filepath.Join(legacyDir, "projects"),
		)
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return preferred
}

func ResolveDBFile(configDir string) string {
	if value := os.Getenv("HRUN_DB_FILE"); value != "" {
		return value
	}
	if legacy := os.Getenv("HRUN_PROJECTS_FILE"); legacy != "" {
		return filepath.Join(filepath.Dir(legacy), "hrun.db")
	}
	return filepath.Join(configDir, "hrun.db")
}

func ValidateHarness(harness string) error {
	h := strings.ToLower(strings.TrimSpace(harness))
	if _, ok := BuiltinHarnessByID(h); ok {
		return nil
	}
	return NewAPIError(http.StatusBadRequest, "不支持的 Harness："+harness+"（内置支持 agy、claude、codex、gemini、opencode、kimi、aider 或自定义 Harness）")
}

func NormalizeHarnessAlias(input string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(input)) {
	case "agy", "antigravity":
		return "agy", nil
	case "claude", "claude-code", "cc":
		return "claude", nil
	case "codex", "openai":
		return "codex", nil
	case "gemini", "gemini-cli":
		return "gemini", nil
	case "opencode", "oc":
		return "opencode", nil
	case "kimi", "kimi-code":
		return "kimi", nil
	case "aider":
		return "aider", nil
	default:
		return "", NewAPIError(http.StatusBadRequest, fmt.Sprintf("不支持的 Harness：%s（可选：agy、claude、codex、gemini、opencode、kimi、aider 或自定义）", input))
	}
}

var scpGitRegex = regexp.MustCompile(`^(?:[^@/\s]+@)?([^:/\s]+):(.+)$`)

// NormalizeGitURL converts SSH or HTTPS Git URLs into a canonical "host/path" key for cross-machine matching.
func NormalizeGitURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if parsed, err := url.Parse(s); err == nil && parsed.Host != "" {
			host := strings.ToLower(parsed.Hostname())
			p := strings.Trim(strings.TrimSuffix(parsed.Path, ".git"), "/")
			if p != "" {
				return host + "/" + strings.ToLower(p)
			}
		}
	}
	if matches := scpGitRegex.FindStringSubmatch(s); len(matches) == 3 {
		host := strings.ToLower(matches[1])
		p := strings.Trim(strings.TrimSuffix(matches[2], ".git"), "/")
		if p != "" {
			return host + "/" + strings.ToLower(p)
		}
	}
	return strings.ToLower(strings.TrimSuffix(s, ".git"))
}

// GitWebURL converts SSH or HTTPS Git URLs into an https:// URL suitable for opening in a browser.
func GitWebURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") {
		return strings.TrimSuffix(s, ".git")
	}
	if strings.HasPrefix(s, "ssh://") {
		if parsed, err := url.Parse(s); err == nil && parsed.Hostname() != "" {
			p := strings.Trim(strings.TrimSuffix(parsed.Path, ".git"), "/")
			if p != "" {
				return "https://" + parsed.Hostname() + "/" + p
			}
		}
	}
	if matches := scpGitRegex.FindStringSubmatch(s); len(matches) == 3 {
		p := strings.Trim(strings.TrimSuffix(matches[2], ".git"), "/")
		if p != "" {
			return "https://" + matches[1] + "/" + p
		}
	}
	return ""
}

func SanitizeSlugSegment(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return "project"
	}
	return out
}

func OpenStore(dbFile, legacyFile, defaultHost, defaultHarness string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbFile), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dbFile)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if defaultHost == "" {
		defaultHost = "user@dev-server"
	}
	if defaultHarness == "" {
		defaultHarness = "agy"
	}
	store := &Store{
		db:             db,
		file:           dbFile,
		legacyFile:     legacyFile,
		defaultHost:    defaultHost,
		defaultHarness: defaultHarness,
	}
	if err := store.initSchema(); err != nil {
		db.Close()
		return nil, err
	}
	if err := os.Chmod(dbFile, 0o600); err != nil {
		db.Close()
		return nil, err
	}
	if err := store.ensureDefaultProxyProfiles(); err != nil {
		db.Close()
		return nil, err
	}
	if err := store.ensureLocalHost(); err != nil {
		db.Close()
		return nil, err
	}
	if err := store.migrateLegacyProjectsIfNeeded(); err != nil {
		db.Close()
		return nil, err
	}
	if os.Getenv("HRUN_HARNESS") == "" {
		if saved := store.getMeta("default_harness"); store.ValidateHarness(saved) == nil {
			store.defaultHarness = saved
		}
	}
	store.defaultTerminal = TerminalAuto
	if savedTerm := store.getMeta("default_terminal"); savedTerm != "" && ValidateTerminal(savedTerm) == nil {
		store.defaultTerminal = strings.ToLower(strings.TrimSpace(savedTerm))
	}
	store.localMux = "direct"
	if savedMux := strings.ToLower(strings.TrimSpace(store.getMeta("local_mux"))); savedMux == "tmux" || savedMux == "direct" {
		store.localMux = savedMux
	}
	store.tmuxMouse = "off"
	if savedMouse := strings.ToLower(strings.TrimSpace(store.getMeta("tmux_mouse"))); savedMouse == "on" || savedMouse == "off" {
		store.tmuxMouse = savedMouse
	}
	return store, nil
}

func (s *Store) getMeta(key string) string {
	var val string
	if err := s.db.QueryRow("SELECT value FROM meta WHERE key = ?", key).Scan(&val); err != nil {
		return ""
	}
	return strings.TrimSpace(val)
}

func (s *Store) DefaultHarness() string {
	return s.defaultHarness
}

func (s *Store) SetDefaultHarness(harness string) error {
	harness = strings.ToLower(strings.TrimSpace(harness))
	if err := s.ValidateHarness(harness); err != nil {
		return err
	}
	if _, err := s.db.Exec(
		"INSERT INTO meta (key, value) VALUES ('default_harness', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		harness,
	); err != nil {
		return err
	}
	s.defaultHarness = harness
	return nil
}

func (s *Store) DefaultTerminal() string {
	if s.defaultTerminal == "" {
		return TerminalAuto
	}
	return s.defaultTerminal
}

func (s *Store) SetDefaultTerminal(term string) error {
	term = strings.ToLower(strings.TrimSpace(term))
	if term == "" {
		term = TerminalAuto
	}
	if err := ValidateTerminal(term); err != nil {
		return err
	}
	if _, err := s.db.Exec(
		"INSERT INTO meta (key, value) VALUES ('default_terminal', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		term,
	); err != nil {
		return err
	}
	s.defaultTerminal = term
	return nil
}

func (s *Store) LocalMux() string {
	if s.localMux == "tmux" {
		return "tmux"
	}
	return "direct"
}

func (s *Store) SetLocalMux(mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "direct"
	}
	if mode != "direct" && mode != "tmux" {
		return NewAPIError(http.StatusBadRequest, "不支持的本机模式（仅支持 direct 或 tmux）")
	}
	if _, err := s.db.Exec(
		"INSERT INTO meta (key, value) VALUES ('local_mux', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		mode,
	); err != nil {
		return err
	}
	s.localMux = mode
	return nil
}

func (s *Store) TmuxMouse() string {
	if s.tmuxMouse == "on" {
		return "on"
	}
	return "off"
}

func (s *Store) SetTmuxMouse(mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "off"
	}
	if mode != "off" && mode != "on" {
		return NewAPIError(http.StatusBadRequest, "不支持的 tmux 鼠标模式（仅支持 off 或 on）")
	}
	if _, err := s.db.Exec(
		"INSERT INTO meta (key, value) VALUES ('tmux_mouse', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		mode,
	); err != nil {
		return err
	}
	s.tmuxMouse = mode
	return nil
}

func (s *Store) Close() {
	if s != nil && s.db != nil {
		_ = s.db.Close()
	}
}

func (s *Store) File() string       { return s.file }
func (s *Store) LegacyFile() string { return s.legacyFile }

func (s *Store) initSchema() error {
	statements := []string{
		"PRAGMA busy_timeout = 5000",
		"PRAGMA journal_mode = WAL",
		"PRAGMA foreign_keys = ON",
		`CREATE TABLE IF NOT EXISTS meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS custom_harnesses (
			id TEXT PRIMARY KEY COLLATE NOCASE,
			name TEXT NOT NULL,
			vendor TEXT NOT NULL DEFAULT 'Custom',
			command TEXT NOT NULL,
			args TEXT NOT NULL DEFAULT '[]',
			color TEXT NOT NULL DEFAULT '#64748b',
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS proxy_profiles (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL COLLATE NOCASE UNIQUE,
			http_proxy TEXT NOT NULL DEFAULT '',
			https_proxy TEXT NOT NULL DEFAULT '',
			all_proxy TEXT NOT NULL DEFAULT '',
			sort_order INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS hosts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL COLLATE NOCASE UNIQUE,
			destination TEXT NOT NULL UNIQUE,
			kind TEXT NOT NULL DEFAULT 'ssh',
			ssh_host TEXT NOT NULL DEFAULT '',
			ssh_port INTEGER NOT NULL DEFAULT 22,
			ssh_user TEXT NOT NULL DEFAULT '',
			identity_file TEXT NOT NULL DEFAULT '',
			standard_root TEXT NOT NULL DEFAULT '',
			scan_roots TEXT NOT NULL DEFAULT '[]',
			is_default INTEGER NOT NULL DEFAULT 0,
			proxy_mode TEXT NOT NULL DEFAULT 'auto',
			proxy_profile_id INTEGER REFERENCES proxy_profiles(id) ON DELETE SET NULL,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS launch_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER REFERENCES projects(id) ON DELETE CASCADE,
			host_id INTEGER REFERENCES hosts(id) ON DELETE SET NULL,
			harness TEXT NOT NULL DEFAULT 'agy',
			source TEXT NOT NULL DEFAULT 'web',
			launched_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_launch_logs_time ON launch_logs(launched_at)`,
		`CREATE INDEX IF NOT EXISTS idx_launch_logs_project ON launch_logs(project_id)`,
		`CREATE TABLE IF NOT EXISTS project_groups (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL COLLATE NOCASE UNIQUE,
			sort_order INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS projects (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			slug TEXT NOT NULL COLLATE NOCASE UNIQUE,
			name TEXT NOT NULL,
			group_id INTEGER REFERENCES project_groups(id) ON DELETE SET NULL,
			parent_id INTEGER REFERENCES projects(id) ON DELETE CASCADE,
			git_url TEXT NOT NULL DEFAULT '',
			git_key TEXT NOT NULL DEFAULT '',
			default_harness TEXT NOT NULL DEFAULT 'agy',
			default_host_id INTEGER REFERENCES hosts(id) ON DELETE SET NULL,
			description TEXT NOT NULL DEFAULT '',
			notes TEXT NOT NULL DEFAULT '',
			priority INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'active',
			sort_order INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS project_locations (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			host_id INTEGER NOT NULL REFERENCES hosts(id) ON DELETE RESTRICT,
			path TEXT NOT NULL,
			harness_override TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(project_id, host_id, path)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_projects_parent ON projects(parent_id)`,
		`CREATE INDEX IF NOT EXISTS idx_projects_git_key ON projects(git_key)`,
		`CREATE INDEX IF NOT EXISTS idx_locations_project ON project_locations(project_id)`,
		`CREATE INDEX IF NOT EXISTS idx_locations_host ON project_locations(host_id)`,
		`CREATE TABLE IF NOT EXISTS tags (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL COLLATE NOCASE UNIQUE,
			color TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS project_tags (
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			tag_id INTEGER NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
			PRIMARY KEY (project_id, tag_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tags_tag ON project_tags(tag_id)`,
	}
	for _, stmt := range statements {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("初始化数据库表失败：%w", err)
		}
	}
	// Upgrade legacy v1 hosts table columns if missing.
	cols, err := s.tableColumns("hosts")
	if err != nil {
		return err
	}
	if !cols["kind"] {
		if _, err := s.db.Exec("ALTER TABLE hosts ADD COLUMN kind TEXT NOT NULL DEFAULT 'ssh'"); err != nil {
			return err
		}
	}
	if !cols["scan_roots"] {
		if _, err := s.db.Exec("ALTER TABLE hosts ADD COLUMN scan_roots TEXT NOT NULL DEFAULT '[]'"); err != nil {
			return err
		}
	}
	if !cols["standard_root"] {
		if _, err := s.db.Exec("ALTER TABLE hosts ADD COLUMN standard_root TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if !cols["is_default"] {
		if _, err := s.db.Exec("ALTER TABLE hosts ADD COLUMN is_default INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	if !cols["proxy_mode"] {
		if _, err := s.db.Exec("ALTER TABLE hosts ADD COLUMN proxy_mode TEXT NOT NULL DEFAULT 'auto'"); err != nil {
			return err
		}
	}
	if !cols["proxy_profile_id"] {
		if _, err := s.db.Exec("ALTER TABLE hosts ADD COLUMN proxy_profile_id INTEGER REFERENCES proxy_profiles(id) ON DELETE SET NULL"); err != nil {
			return err
		}
	}
	if !cols["ssh_host"] {
		if _, err := s.db.Exec("ALTER TABLE hosts ADD COLUMN ssh_host TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if !cols["ssh_port"] {
		if _, err := s.db.Exec("ALTER TABLE hosts ADD COLUMN ssh_port INTEGER NOT NULL DEFAULT 22"); err != nil {
			return err
		}
	}
	if !cols["ssh_user"] {
		if _, err := s.db.Exec("ALTER TABLE hosts ADD COLUMN ssh_user TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if !cols["identity_file"] {
		if _, err := s.db.Exec("ALTER TABLE hosts ADD COLUMN identity_file TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	projCols, err := s.tableColumns("projects")
	if err != nil {
		return err
	}
	if !projCols["description"] {
		if _, err := s.db.Exec("ALTER TABLE projects ADD COLUMN description TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	if !projCols["priority"] {
		if _, err := s.db.Exec("ALTER TABLE projects ADD COLUMN priority INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	if !projCols["status"] {
		if _, err := s.db.Exec("ALTER TABLE projects ADD COLUMN status TEXT NOT NULL DEFAULT 'active'"); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) tableColumns(table string) (map[string]bool, error) {
	rows, err := s.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func (s *Store) ensureDefaultProxyProfiles() error {
	var seeded string
	if err := s.db.QueryRow("SELECT value FROM meta WHERE key = 'proxy_profiles_seeded'").Scan(&seeded); err == nil && seeded == "1" {
		return nil
	}
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM proxy_profiles").Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		defaults := []ProxyProfile{
			{
				Name:       "Clash",
				HTTPProxy:  "http://127.0.0.1:7890",
				HTTPSProxy: "http://127.0.0.1:7890",
				AllProxy:   "socks5://127.0.0.1:7890",
				SortOrder:  10,
			},
			{
				Name:       "V2Ray",
				HTTPProxy:  "http://127.0.0.1:10809",
				HTTPSProxy: "http://127.0.0.1:10809",
				AllProxy:   "socks5://127.0.0.1:10808",
				SortOrder:  20,
			},
		}
		for _, p := range defaults {
			if _, err := s.db.Exec(
				"INSERT OR IGNORE INTO proxy_profiles (name, http_proxy, https_proxy, all_proxy, sort_order) VALUES (?, ?, ?, ?, ?)",
				p.Name, p.HTTPProxy, p.HTTPSProxy, p.AllProxy, p.SortOrder,
			); err != nil {
				return err
			}
		}
	}
	_, err := s.db.Exec("INSERT OR REPLACE INTO meta (key, value) VALUES ('proxy_profiles_seeded', '1')")
	return err
}

func ValidateProxyProfile(p ProxyProfile) (ProxyProfile, error) {
	p.Name = strings.TrimSpace(p.Name)
	p.HTTPProxy = strings.TrimSpace(p.HTTPProxy)
	p.HTTPSProxy = strings.TrimSpace(p.HTTPSProxy)
	p.AllProxy = strings.TrimSpace(p.AllProxy)
	if p.Name == "" {
		return p, NewAPIError(http.StatusBadRequest, "代理方案名称不能为空")
	}
	if strings.ContainsAny(p.Name, " \t|\r\n") {
		return p, NewAPIError(http.StatusBadRequest, "代理方案名称不能包含空白或竖线")
	}
	if p.HTTPProxy == "" && p.HTTPSProxy == "" && p.AllProxy == "" {
		return p, NewAPIError(http.StatusBadRequest, "至少填写一个代理地址（HTTP / HTTPS / ALL）")
	}
	for label, raw := range map[string]string{"HTTP 代理": p.HTTPProxy, "HTTPS 代理": p.HTTPSProxy, "ALL 代理": p.AllProxy} {
		if raw == "" {
			continue
		}
		if strings.ContainsAny(raw, " \t\r\n") {
			return p, NewAPIError(http.StatusBadRequest, label+"不能包含空白字符")
		}
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return p, NewAPIError(http.StatusBadRequest, label+"格式不正确（例如 http://127.0.0.1:1235）")
		}
	}
	return p, nil
}

func (s *Store) ListProxyProfiles() ([]ProxyProfile, error) {
	rows, err := s.db.Query("SELECT id, name, http_proxy, https_proxy, all_proxy, sort_order FROM proxy_profiles ORDER BY sort_order, name COLLATE NOCASE, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProxyProfile{}
	for rows.Next() {
		var p ProxyProfile
		if err := rows.Scan(&p.ID, &p.Name, &p.HTTPProxy, &p.HTTPSProxy, &p.AllProxy, &p.SortOrder); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) GetProxyProfile(id int64) (ProxyProfile, error) {
	var p ProxyProfile
	err := s.db.QueryRow(
		"SELECT id, name, http_proxy, https_proxy, all_proxy, sort_order FROM proxy_profiles WHERE id = ?",
		id,
	).Scan(&p.ID, &p.Name, &p.HTTPProxy, &p.HTTPSProxy, &p.AllProxy, &p.SortOrder)
	if errors.Is(err, sql.ErrNoRows) {
		return p, NewAPIError(http.StatusNotFound, "代理方案不存在")
	}
	return p, err
}

func (s *Store) FindProxyProfileByName(name string) (ProxyProfile, error) {
	var p ProxyProfile
	err := s.db.QueryRow(
		"SELECT id, name, http_proxy, https_proxy, all_proxy, sort_order FROM proxy_profiles WHERE name = ? COLLATE NOCASE",
		strings.TrimSpace(name),
	).Scan(&p.ID, &p.Name, &p.HTTPProxy, &p.HTTPSProxy, &p.AllProxy, &p.SortOrder)
	if errors.Is(err, sql.ErrNoRows) {
		return p, NewAPIError(http.StatusNotFound, "代理方案不存在："+name)
	}
	return p, err
}

func (s *Store) CreateProxyProfile(p ProxyProfile) (ProxyProfile, error) {
	p, err := ValidateProxyProfile(p)
	if err != nil {
		return p, err
	}
	res, err := s.db.Exec(
		"INSERT INTO proxy_profiles (name, http_proxy, https_proxy, all_proxy, sort_order) VALUES (?, ?, ?, ?, ?)",
		p.Name, p.HTTPProxy, p.HTTPSProxy, p.AllProxy, p.SortOrder,
	)
	if isUniqueConstraintErr(err) {
		return p, NewAPIError(http.StatusConflict, "代理方案名称已存在："+p.Name)
	}
	if err != nil {
		return p, err
	}
	p.ID, err = res.LastInsertId()
	return p, err
}

func (s *Store) UpdateProxyProfile(id int64, p ProxyProfile) (ProxyProfile, error) {
	p, err := ValidateProxyProfile(p)
	if err != nil {
		return p, err
	}
	res, err := s.db.Exec(
		"UPDATE proxy_profiles SET name = ?, http_proxy = ?, https_proxy = ?, all_proxy = ?, sort_order = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?",
		p.Name, p.HTTPProxy, p.HTTPSProxy, p.AllProxy, p.SortOrder, id,
	)
	if isUniqueConstraintErr(err) {
		return p, NewAPIError(http.StatusConflict, "代理方案名称已存在："+p.Name)
	}
	if err != nil {
		return p, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return p, NewAPIError(http.StatusNotFound, "代理方案不存在")
	}
	p.ID = id
	return p, nil
}

func (s *Store) DeleteProxyProfile(id int64) error {
	var used int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM hosts WHERE proxy_mode = ? AND proxy_profile_id = ?", ProxyModeProfile, id).Scan(&used); err != nil {
		return err
	}
	if used > 0 {
		return NewAPIError(http.StatusConflict, fmt.Sprintf("该代理方案正被 %d 台端固定绑定，请先更改对应端的代理策略", used))
	}
	res, err := s.db.Exec("DELETE FROM proxy_profiles WHERE id = ?", id)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return NewAPIError(http.StatusNotFound, "代理方案不存在")
	}
	return nil
}

func (s *Store) ensureLocalHost() error {
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM hosts WHERE kind = ?", HostKindLocal).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	defaultRoots := []string{}
	if home := os.Getenv("HOME"); home != "" {
		codesDir := filepath.Join(home, "Codes")
		if info, err := os.Stat(codesDir); err == nil && info.IsDir() {
			defaultRoots = append(defaultRoots, codesDir)
		}
	}
	rootsJSON, _ := json.Marshal(defaultRoots)
	_, err := s.db.Exec(
		"INSERT OR IGNORE INTO hosts (name, destination, kind, scan_roots, is_default) VALUES (?, ?, ?, ?, 0)",
		"本机 Mac", HostKindLocal, HostKindLocal, string(rootsJSON),
	)
	return err
}

func (s *Store) migrateLegacyProjectsIfNeeded() error {
	if s.legacyFile == "" {
		return nil
	}
	var migrated string
	err := s.db.QueryRow("SELECT value FROM meta WHERE key = 'legacy_migrated'").Scan(&migrated)
	if err == nil && migrated == "1" {
		return nil
	}
	var existingProjects int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM projects").Scan(&existingProjects); err != nil {
		return err
	}
	if existingProjects > 0 {
		_, _ = s.db.Exec("INSERT OR REPLACE INTO meta (key, value) VALUES ('legacy_migrated', '1')")
		return nil
	}
	content, err := os.ReadFile(s.legacyFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, rawLine := range strings.Split(string(content), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "|")
		var name, hostDest, dirPath, harness string
		switch len(fields) {
		case 2:
			name, hostDest, dirPath, harness = fields[0], s.defaultHost, fields[1], s.defaultHarness
		case 3:
			name, hostDest, dirPath, harness = fields[0], fields[1], fields[2], s.defaultHarness
		case 4:
			name, hostDest, dirPath, harness = fields[0], fields[1], fields[2], fields[3]
		default:
			continue
		}
		name = strings.TrimSpace(name)
		hostDest = strings.TrimSpace(hostDest)
		dirPath = strings.TrimSpace(dirPath)
		harness = strings.TrimSpace(harness)
		if name == "" || hostDest == "" || !strings.HasPrefix(dirPath, "/") {
			continue
		}
		if normalized, nerr := NormalizeHarnessAlias(harness); nerr == nil {
			harness = normalized
		} else {
			harness = s.defaultHarness
		}
		hostID, herr := s.EnsureSSHHost(hostDest)
		if herr != nil {
			return herr
		}
		// Infer scan root from parent directory of migrated remote paths.
		parentRoot := filepath.Dir(dirPath)
		if parentRoot != "/" && parentRoot != "." {
			_ = s.AddHostScanRoot(hostID, parentRoot)
		}
		hID := hostID
		_, _ = s.CreateProject(Project{
			Slug:           name,
			Name:           filepath.Base(dirPath),
			DefaultHarness: harness,
			DefaultHostID:  &hID,
			Locations: []ProjectLocation{
				{HostID: hostID, Path: dirPath},
			},
		})
	}
	_, _ = s.db.Exec("INSERT OR REPLACE INTO meta (key, value) VALUES ('legacy_migrated', '1')")
	return nil
}

/* ---------- Hosts ---------- */

func parseScanRoots(raw string) []string {
	var roots []string
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	if err := json.Unmarshal([]byte(raw), &roots); err != nil {
		return []string{}
	}
	return normalizeScanRoots(roots)
}

func normalizeScanRoots(roots []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		cleaned := strings.TrimSpace(r)
		if cleaned == "" {
			continue
		}
		if cleaned != "/" {
			cleaned = strings.TrimRight(cleaned, "/")
		}
		if !strings.HasPrefix(cleaned, "/") {
			continue
		}
		if !seen[cleaned] {
			seen[cleaned] = true
			out = append(out, cleaned)
		}
	}
	return out
}

func splitDestination(dest string) (user, host string) {
	dest = strings.TrimSpace(dest)
	if at := strings.LastIndex(dest, "@"); at >= 0 {
		return dest[:at], dest[at+1:]
	}
	return "", dest
}

func ValidateHost(host Host) (Host, error) {
	host.Name = strings.TrimSpace(host.Name)
	host.Destination = strings.TrimSpace(host.Destination)
	host.SSHHost = strings.TrimSpace(host.SSHHost)
	host.SSHUser = strings.TrimSpace(host.SSHUser)
	host.IdentityFile = strings.TrimSpace(host.IdentityFile)
	host.Kind = strings.TrimSpace(host.Kind)
	if host.Kind == "" {
		host.Kind = HostKindSSH
	}
	if host.Kind != HostKindLocal && host.Kind != HostKindSSH {
		return host, NewAPIError(http.StatusBadRequest, "端类型必须是 local 或 ssh")
	}
	if host.Name == "" {
		return host, NewAPIError(http.StatusBadRequest, "端名称不能为空")
	}
	if strings.ContainsAny(host.Name, "|\r\n") {
		return host, NewAPIError(http.StatusBadRequest, "端名称不能包含竖线或换行")
	}
	if host.Kind == HostKindLocal {
		host.Destination = HostKindLocal
		host.SSHHost = ""
		host.SSHUser = ""
		host.SSHPort = 22
		host.IdentityFile = ""
	} else {
		if host.SSHPort == 0 {
			host.SSHPort = 22
		}
		if host.SSHPort < 1 || host.SSHPort > 65535 {
			return host, NewAPIError(http.StatusBadRequest, "SSH 端口必须在 1 到 65535 之间")
		}
		if host.SSHHost == "" && host.Destination != "" {
			u, h := splitDestination(host.Destination)
			if host.SSHUser == "" {
				host.SSHUser = u
			}
			host.SSHHost = h
		}
		if host.SSHHost == "" {
			return host, NewAPIError(http.StatusBadRequest, "SSH 主机/IP 不能为空")
		}
		if strings.ContainsAny(host.SSHHost, " \t|\r\n@") {
			return host, NewAPIError(http.StatusBadRequest, "SSH 主机/IP 不能包含空白、@ 或竖线")
		}
		if strings.ContainsAny(host.SSHUser, " \t|\r\n@") {
			return host, NewAPIError(http.StatusBadRequest, "SSH 账号不能包含空白、@ 或竖线")
		}
		if strings.ContainsAny(host.IdentityFile, "\r\n|") {
			return host, NewAPIError(http.StatusBadRequest, "私钥路径包含非法字符")
		}
		if strings.EqualFold(host.SSHHost, HostKindLocal) && host.SSHUser == "" {
			return host, NewAPIError(http.StatusBadRequest, "SSH 主机不能使用保留字 local")
		}
		// Build canonical destination for uniqueness & display.
		base := host.SSHHost
		if host.SSHUser != "" {
			base = host.SSHUser + "@" + host.SSHHost
		}
		if host.SSHPort != 22 {
			host.Destination = fmt.Sprintf("%s:%d", base, host.SSHPort)
		} else {
			host.Destination = base
		}
	}
	host.StandardRoot = strings.TrimRight(strings.TrimSpace(host.StandardRoot), "/")
	if host.StandardRoot != "" {
		if host.Kind == HostKindLocal && (host.StandardRoot == "~" || strings.HasPrefix(host.StandardRoot, "~/")) {
			host.StandardRoot = ExpandHomePath(host.StandardRoot)
		}
		if !strings.HasPrefix(host.StandardRoot, "/") && !strings.HasPrefix(host.StandardRoot, "~/") {
			return host, NewAPIError(http.StatusBadRequest, "标准代码目录必须以 / 或 ~/ 开头："+host.StandardRoot)
		}
		// Automatically include StandardRoot in ScanRoots (both / and ~/ paths are supported by scanner).
		host.ScanRoots = append([]string{host.StandardRoot}, host.ScanRoots...)
	}
	normalizedInputRoots := make([]string, 0, len(host.ScanRoots))
	for _, root := range host.ScanRoots {
		trimmed := strings.TrimRight(strings.TrimSpace(root), "/")
		if trimmed == "" {
			continue
		}
		if host.Kind == HostKindLocal && (trimmed == "~" || strings.HasPrefix(trimmed, "~/")) {
			trimmed = ExpandHomePath(trimmed)
		}
		if !strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "~/") {
			return host, NewAPIError(http.StatusBadRequest, "代码根目录必须以 / 或 ~/ 开头："+trimmed)
		}
		normalizedInputRoots = append(normalizedInputRoots, trimmed)
	}
	host.ScanRoots = normalizeScanRoots(normalizedInputRoots)
	host.ProxyMode = strings.TrimSpace(host.ProxyMode)
	if host.ProxyMode == "" {
		host.ProxyMode = ProxyModeAuto
	}
	switch host.ProxyMode {
	case ProxyModeAuto, ProxyModeNone:
		host.ProxyProfileID = nil
	case ProxyModeProfile:
		if host.ProxyProfileID == nil || *host.ProxyProfileID <= 0 {
			return host, NewAPIError(http.StatusBadRequest, "固定代理模式必须选择一个代理方案")
		}
	default:
		return host, NewAPIError(http.StatusBadRequest, "代理模式必须是 auto、profile 或 none")
	}
	return host, nil
}

func isUniqueConstraintErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func (s *Store) EnsureSSHHost(destination string) (int64, error) {
	destination = strings.TrimSpace(destination)
	if destination == HostKindLocal {
		host, err := s.GetLocalHost()
		if err != nil {
			return 0, err
		}
		return host.ID, nil
	}
	var id int64
	err := s.db.QueryRow("SELECT id FROM hosts WHERE destination = ?", destination).Scan(&id)
	if err == nil {
		return id, nil
	}
	display := destination
	if at := strings.LastIndex(destination, "@"); at >= 0 && at+1 < len(destination) {
		display = destination[at+1:]
	}
	res, err := s.db.Exec(
		"INSERT INTO hosts (name, destination, kind, scan_roots) VALUES (?, ?, ?, '[]')",
		display, destination, HostKindSSH,
	)
	if isUniqueConstraintErr(err) {
		// Name collided; fall back to destination as name.
		res, err = s.db.Exec(
			"INSERT OR IGNORE INTO hosts (name, destination, kind, scan_roots) VALUES (?, ?, ?, '[]')",
			destination, destination, HostKindSSH,
		)
	}
	if err != nil {
		return 0, err
	}
	if err := s.db.QueryRow("SELECT id FROM hosts WHERE destination = ?", destination).Scan(&id); err == nil {
		return id, nil
	}
	return res.LastInsertId()
}

func (s *Store) AddHostScanRoot(hostID int64, root string) error {
	host, err := s.GetHost(hostID)
	if err != nil {
		return err
	}
	next := normalizeScanRoots(append(host.ScanRoots, root))
	raw, _ := json.Marshal(next)
	_, err = s.db.Exec("UPDATE hosts SET scan_roots = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", string(raw), hostID)
	return err
}

const hostSelectCols = "id, name, destination, kind, ssh_host, ssh_port, ssh_user, identity_file, standard_root, scan_roots, is_default, proxy_mode, proxy_profile_id"

// PreferredStandardRoot returns the host's configured StandardRoot, or falls back to the
// first non-protected ScanRoot, or "~/Codes".
func (h Host) PreferredStandardRoot() string {
	if s := strings.TrimRight(strings.TrimSpace(h.StandardRoot), "/"); s != "" {
		return s
	}
	for _, r := range h.ScanRoots {
		r = strings.TrimRight(strings.TrimSpace(r), "/")
		if r != "" && !isProtectedOrICloudPath(r+"/") {
			return r
		}
	}
	return "~/Codes"
}

func scanHostRow(scanner interface{ Scan(dest ...any) error }) (Host, error) {
	var h Host
	var rootsRaw string
	var isDef int
	var proxyProfileID sql.NullInt64
	if err := scanner.Scan(
		&h.ID, &h.Name, &h.Destination, &h.Kind,
		&h.SSHHost, &h.SSHPort, &h.SSHUser, &h.IdentityFile,
		&h.StandardRoot, &rootsRaw, &isDef, &h.ProxyMode, &proxyProfileID,
	); err != nil {
		return h, err
	}
	if h.Kind == HostKindSSH {
		if h.SSHPort <= 0 {
			h.SSHPort = 22
		}
		if h.SSHHost == "" && h.Destination != "" {
			u, hostPart := splitDestination(h.Destination)
			if h.SSHUser == "" {
				h.SSHUser = u
			}
			h.SSHHost = hostPart
		}
	}
	h.ScanRoots = parseScanRoots(rootsRaw)
	h.IsDefault = isDef != 0
	if h.ProxyMode == "" {
		h.ProxyMode = ProxyModeAuto
	}
	if proxyProfileID.Valid {
		v := proxyProfileID.Int64
		h.ProxyProfileID = &v
	}
	return h, nil
}

func (s *Store) GetLocalHost() (Host, error) {
	row := s.db.QueryRow(
		"SELECT "+hostSelectCols+" FROM hosts WHERE kind = ? ORDER BY id LIMIT 1",
		HostKindLocal,
	)
	host, err := scanHostRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return host, NewAPIError(http.StatusNotFound, "本机端不存在")
	}
	return host, err
}

func (s *Store) ListHosts() ([]Host, error) {
	rows, err := s.db.Query("SELECT " + hostSelectCols + " FROM hosts ORDER BY CASE WHEN kind = 'local' THEN 0 ELSE 1 END, name COLLATE NOCASE, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hosts := []Host{}
	for rows.Next() {
		h, err := scanHostRow(rows)
		if err != nil {
			return nil, err
		}
		hosts = append(hosts, h)
	}
	return hosts, rows.Err()
}

func (s *Store) GetHost(id int64) (Host, error) {
	row := s.db.QueryRow(
		"SELECT "+hostSelectCols+" FROM hosts WHERE id = ?",
		id,
	)
	h, err := scanHostRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return h, NewAPIError(http.StatusNotFound, "端不存在")
	}
	return h, err
}

func (s *Store) FindHostByQuery(query string) (Host, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return Host{}, NewAPIError(http.StatusNotFound, "端不存在")
	}
	hosts, err := s.ListHosts()
	if err != nil {
		return Host{}, err
	}
	if strings.EqualFold(q, "local") || q == "本机" || q == "本地" {
		for _, h := range hosts {
			if h.Kind == HostKindLocal {
				return h, nil
			}
		}
	}
	for _, h := range hosts {
		if strings.EqualFold(h.Name, q) || strings.EqualFold(h.Destination, q) {
			return h, nil
		}
		if at := strings.LastIndex(h.Destination, "@"); at >= 0 && strings.EqualFold(h.Destination[at+1:], q) {
			return h, nil
		}
	}
	return Host{}, NewAPIError(http.StatusNotFound, "找不到匹配的端："+q)
}

func (s *Store) CreateHost(host Host) (Host, error) {
	host, err := ValidateHost(host)
	if err != nil {
		return host, err
	}
	if host.Kind == HostKindLocal {
		if _, err := s.GetLocalHost(); err == nil {
			return host, NewAPIError(http.StatusConflict, "本机端已存在，直接编辑即可")
		}
	}
	if host.ProxyMode == ProxyModeProfile && host.ProxyProfileID != nil {
		if _, err := s.GetProxyProfile(*host.ProxyProfileID); err != nil {
			return host, NewAPIError(http.StatusBadRequest, "指定的代理方案不存在")
		}
	}
	rootsJSON, _ := json.Marshal(host.ScanRoots)
	tx, err := s.db.Begin()
	if err != nil {
		return host, err
	}
	defer tx.Rollback()
	if host.IsDefault {
		if _, err := tx.Exec("UPDATE hosts SET is_default = 0"); err != nil {
			return host, err
		}
	}
	isDef := 0
	if host.IsDefault {
		isDef = 1
	}
	res, err := tx.Exec(
		"INSERT INTO hosts (name, destination, kind, ssh_host, ssh_port, ssh_user, identity_file, standard_root, scan_roots, is_default, proxy_mode, proxy_profile_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		host.Name, host.Destination, host.Kind, host.SSHHost, host.SSHPort, host.SSHUser, host.IdentityFile, host.StandardRoot, string(rootsJSON), isDef, host.ProxyMode, nullableInt64(host.ProxyProfileID),
	)
	if isUniqueConstraintErr(err) {
		return host, NewAPIError(http.StatusConflict, "端名称或 SSH 地址已存在")
	}
	if err != nil {
		return host, err
	}
	host.ID, err = res.LastInsertId()
	if err != nil {
		return host, err
	}
	if err := tx.Commit(); err != nil {
		return host, err
	}
	return host, nil
}

func (s *Store) UpdateHost(id int64, host Host) (Host, error) {
	existing, err := s.GetHost(id)
	if err != nil {
		return host, err
	}
	// Preserve kind for local host so user cannot turn local into ssh or vice versa accidentally.
	if existing.Kind == HostKindLocal {
		host.Kind = HostKindLocal
	} else if host.Kind == "" {
		host.Kind = existing.Kind
	}
	host, err = ValidateHost(host)
	if err != nil {
		return host, err
	}
	if host.ProxyMode == ProxyModeProfile && host.ProxyProfileID != nil {
		if _, err := s.GetProxyProfile(*host.ProxyProfileID); err != nil {
			return host, NewAPIError(http.StatusBadRequest, "指定的代理方案不存在")
		}
	}
	rootsJSON, _ := json.Marshal(host.ScanRoots)
	tx, err := s.db.Begin()
	if err != nil {
		return host, err
	}
	defer tx.Rollback()
	if host.IsDefault {
		if _, err := tx.Exec("UPDATE hosts SET is_default = 0"); err != nil {
			return host, err
		}
	}
	isDef := 0
	if host.IsDefault {
		isDef = 1
	}
	_, err = tx.Exec(
		"UPDATE hosts SET name = ?, destination = ?, kind = ?, ssh_host = ?, ssh_port = ?, ssh_user = ?, identity_file = ?, standard_root = ?, scan_roots = ?, is_default = ?, proxy_mode = ?, proxy_profile_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?",
		host.Name, host.Destination, host.Kind, host.SSHHost, host.SSHPort, host.SSHUser, host.IdentityFile, host.StandardRoot, string(rootsJSON), isDef, host.ProxyMode, nullableInt64(host.ProxyProfileID), id,
	)
	if isUniqueConstraintErr(err) {
		return host, NewAPIError(http.StatusConflict, "端名称或 SSH 地址已存在")
	}
	if err != nil {
		return host, err
	}
	if err := tx.Commit(); err != nil {
		return host, err
	}
	host.ID = id
	return host, nil
}

func (s *Store) DeleteHost(id int64) error {
	existing, err := s.GetHost(id)
	if err != nil {
		return err
	}
	if existing.Kind == HostKindLocal {
		return NewAPIError(http.StatusConflict, "本机端不可删除")
	}
	var used int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM project_locations WHERE host_id = ?", id).Scan(&used); err != nil {
		return err
	}
	if used > 0 {
		return NewAPIError(http.StatusConflict, fmt.Sprintf("该端仍关联 %d 个项目目录，不能删除", used))
	}
	_, err = s.db.Exec("DELETE FROM hosts WHERE id = ?", id)
	return err
}

/* ---------- Groups ---------- */

func (s *Store) ListGroups() ([]ProjectGroup, error) {
	rows, err := s.db.Query("SELECT id, name, sort_order FROM project_groups ORDER BY sort_order, name COLLATE NOCASE, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := []ProjectGroup{}
	for rows.Next() {
		var g ProjectGroup
		if err := rows.Scan(&g.ID, &g.Name, &g.SortOrder); err != nil {
			return nil, err
		}
		groups = append(groups, g)
	}
	return groups, rows.Err()
}

func (s *Store) CreateGroup(name string) (ProjectGroup, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return ProjectGroup{}, NewAPIError(http.StatusBadRequest, "分组名称不能为空")
	}
	if len([]rune(name)) > 60 {
		return ProjectGroup{}, NewAPIError(http.StatusBadRequest, "分组名称过长")
	}
	res, err := s.db.Exec("INSERT INTO project_groups (name) VALUES (?)", name)
	if isUniqueConstraintErr(err) {
		return ProjectGroup{}, NewAPIError(http.StatusConflict, "分组已存在："+name)
	}
	if err != nil {
		return ProjectGroup{}, err
	}
	id, err := res.LastInsertId()
	return ProjectGroup{ID: id, Name: name}, err
}

func (s *Store) EnsureGroup(name string) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, nil
	}
	var id int64
	if err := s.db.QueryRow("SELECT id FROM project_groups WHERE name = ?", name).Scan(&id); err == nil {
		return id, nil
	}
	g, err := s.CreateGroup(name)
	if err != nil {
		return 0, err
	}
	return g.ID, nil
}

func (s *Store) UpdateGroup(id int64, name string) (ProjectGroup, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return ProjectGroup{}, NewAPIError(http.StatusBadRequest, "分组名称不能为空")
	}
	res, err := s.db.Exec("UPDATE project_groups SET name = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", name, id)
	if isUniqueConstraintErr(err) {
		return ProjectGroup{}, NewAPIError(http.StatusConflict, "分组名称已存在："+name)
	}
	if err != nil {
		return ProjectGroup{}, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ProjectGroup{}, NewAPIError(http.StatusNotFound, "分组不存在")
	}
	return ProjectGroup{ID: id, Name: name}, nil
}

func (s *Store) DeleteGroup(id int64) error {
	res, err := s.db.Exec("DELETE FROM project_groups WHERE id = ?", id)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return NewAPIError(http.StatusNotFound, "分组不存在")
	}
	return nil
}

/* ---------- Projects & Locations ---------- */

func ValidateProject(project Project) (Project, error) {
	project.Slug = strings.TrimSpace(project.Slug)
	project.Name = strings.TrimSpace(project.Name)
	project.GitURL = strings.TrimSpace(project.GitURL)
	project.DefaultHarness = strings.ToLower(strings.TrimSpace(project.DefaultHarness))
	project.Description = strings.TrimSpace(project.Description)
	project.Notes = strings.TrimSpace(project.Notes)
	if project.DefaultHarness == "" {
		project.DefaultHarness = "agy"
	}
	if project.Name == "" && project.Slug != "" {
		parts := strings.Split(project.Slug, "/")
		project.Name = parts[len(parts)-1]
	}
	if project.Slug == "" && project.Name != "" {
		project.Slug = SanitizeSlugSegment(project.Name)
	}
	if project.Slug == "" {
		return project, NewAPIError(http.StatusBadRequest, "项目别名不能为空")
	}
	if strings.ContainsAny(project.Slug, " \t|\r\n@") {
		return project, NewAPIError(http.StatusBadRequest, "项目别名不能包含空白、@、竖线或换行")
	}
	if strings.HasPrefix(project.Slug, "/") || strings.HasSuffix(project.Slug, "/") || strings.Contains(project.Slug, "//") {
		return project, NewAPIError(http.StatusBadRequest, "项目别名斜杠格式不正确")
	}
	if project.Name == "" {
		return project, NewAPIError(http.StatusBadRequest, "项目名称不能为空")
	}
	if err := ValidateHarnessID(project.DefaultHarness); err != nil {
		return project, err
	}
	if len(project.Locations) == 0 {
		return project, NewAPIError(http.StatusBadRequest, "项目至少需要配置一个端的目录位置")
	}
	seenLoc := map[string]bool{}
	cleanLocs := make([]ProjectLocation, 0, len(project.Locations))
	for _, loc := range project.Locations {
		loc.Path = strings.TrimSpace(loc.Path)
		loc.HarnessOverride = strings.ToLower(strings.TrimSpace(loc.HarnessOverride))
		if loc.HostID <= 0 {
			return project, NewAPIError(http.StatusBadRequest, "目录位置缺少有效的端")
		}
		if !strings.HasPrefix(loc.Path, "/") {
			return project, NewAPIError(http.StatusBadRequest, "目录路径必须是绝对路径："+loc.Path)
		}
		if loc.Path != "/" {
			loc.Path = strings.TrimRight(loc.Path, "/")
		}
		if loc.HarnessOverride != "" {
			if err := ValidateHarnessID(loc.HarnessOverride); err != nil {
				return project, err
			}
		}
		key := fmt.Sprintf("%d|%s", loc.HostID, loc.Path)
		if seenLoc[key] {
			continue
		}
		seenLoc[key] = true
		cleanLocs = append(cleanLocs, loc)
	}
	project.Locations = cleanLocs
	project.Tags = NormalizeTagList(project.Tags)
	project.GitKey = NormalizeGitURL(project.GitURL)
	project.GitWebURL = GitWebURL(project.GitURL)
	if project.Priority < 0 || project.Priority > 5 {
		return project, NewAPIError(http.StatusBadRequest, "重要度星级必须在 0 到 5 之间")
	}
	project.Status = NormalizeProjectStatus(project.Status)
	if project.Status == "" {
		return project, NewAPIError(http.StatusBadRequest, "项目状态必须是 active、archived 或 deprecated")
	}
	return project, nil
}

func NormalizeProjectStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ProjectStatusActive:
		return ProjectStatusActive
	case ProjectStatusArchived:
		return ProjectStatusArchived
	case ProjectStatusDeprecated:
		return ProjectStatusDeprecated
	default:
		return ""
	}
}

func (s *Store) ListProjects() ([]Project, error) {
	rows, err := s.db.Query(`
		SELECT id, slug, name, group_id, parent_id, git_url, git_key, default_harness, default_host_id, description, notes, priority, status, sort_order
		FROM projects
		ORDER BY
			CASE WHEN parent_id IS NULL THEN 0 ELSE 1 END,
			CASE status WHEN 'active' THEN 0 WHEN 'archived' THEN 1 ELSE 2 END,
			priority DESC,
			sort_order,
			name COLLATE NOCASE,
			id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projects := []Project{}
	byID := map[int64]int{}
	for rows.Next() {
		var p Project
		var groupID, parentID, defaultHostID sql.NullInt64
		if err := rows.Scan(
			&p.ID, &p.Slug, &p.Name, &groupID, &parentID,
			&p.GitURL, &p.GitKey, &p.DefaultHarness, &defaultHostID, &p.Description, &p.Notes, &p.Priority, &p.Status, &p.SortOrder,
		); err != nil {
			return nil, err
		}
		if p.Status == "" {
			p.Status = ProjectStatusActive
		}
		if groupID.Valid {
			v := groupID.Int64
			p.GroupID = &v
		}
		if parentID.Valid {
			v := parentID.Int64
			p.ParentID = &v
		}
		if defaultHostID.Valid {
			v := defaultHostID.Int64
			p.DefaultHostID = &v
		}
		p.GitWebURL = GitWebURL(p.GitURL)
		p.Locations = []ProjectLocation{}
		p.Tags = []string{}
		byID[p.ID] = len(projects)
		projects = append(projects, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	locRows, err := s.db.Query(`
		SELECT id, project_id, host_id, path, harness_override
		FROM project_locations
		ORDER BY id
	`)
	if err != nil {
		return nil, err
	}
	defer locRows.Close()
	for locRows.Next() {
		var loc ProjectLocation
		if err := locRows.Scan(&loc.ID, &loc.ProjectID, &loc.HostID, &loc.Path, &loc.HarnessOverride); err != nil {
			return nil, err
		}
		if idx, ok := byID[loc.ProjectID]; ok {
			projects[idx].Locations = append(projects[idx].Locations, loc)
		}
	}
	if err := locRows.Err(); err != nil {
		return nil, err
	}

	tagRows, err := s.db.Query(`
		SELECT pt.project_id, t.name
		FROM project_tags pt
		JOIN tags t ON t.id = pt.tag_id
		ORDER BY t.name COLLATE NOCASE, t.id
	`)
	if err != nil {
		return nil, err
	}
	defer tagRows.Close()
	for tagRows.Next() {
		var projectID int64
		var tagName string
		if err := tagRows.Scan(&projectID, &tagName); err != nil {
			return nil, err
		}
		if idx, ok := byID[projectID]; ok {
			projects[idx].Tags = append(projects[idx].Tags, tagName)
		}
	}
	return projects, tagRows.Err()
}

func (s *Store) GetProject(id int64) (Project, error) {
	projects, err := s.ListProjects()
	if err != nil {
		return Project{}, err
	}
	for _, p := range projects {
		if p.ID == id {
			return p, nil
		}
	}
	return Project{}, NewAPIError(http.StatusNotFound, "项目不存在")
}

func (s *Store) FindProjectBySlug(slug string) (Project, error) {
	projects, err := s.ListProjects()
	if err != nil {
		return Project{}, err
	}
	q := strings.TrimSpace(slug)
	for _, p := range projects {
		if strings.EqualFold(p.Slug, q) {
			return p, nil
		}
	}
	// Secondary fallback: unique child suffix match (e.g., "acme_client" matches "acme/acme_client")
	var matches []Project
	for _, p := range projects {
		if strings.EqualFold(p.Name, q) {
			matches = append(matches, p)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	return Project{}, NewAPIError(http.StatusNotFound, "项目不存在："+slug)
}

const MaxProjectDepth = 6

func (s *Store) projectSubtreeHeight(projectID int64) int {
	if projectID <= 0 {
		return 0
	}
	var maxDepth int
	err := s.db.QueryRow(`
		WITH RECURSIVE tree(id, depth) AS (
			SELECT id, 0 FROM projects WHERE id = ?
			UNION ALL
			SELECT p.id, t.depth + 1
			FROM projects p
			JOIN tree t ON p.parent_id = t.id
			WHERE t.depth < ?
		)
		SELECT COALESCE(MAX(depth), 0) FROM tree
	`, projectID, MaxProjectDepth+2).Scan(&maxDepth)
	if err != nil {
		return 0
	}
	return maxDepth
}

func (s *Store) syncDescendantsGroupTx(tx *sql.Tx, ancestorID int64, groupID *int64) error {
	_, err := tx.Exec(`
		WITH RECURSIVE desc_ids(id) AS (
			SELECT id FROM projects WHERE parent_id = ?
			UNION ALL
			SELECT p.id FROM projects p JOIN desc_ids d ON p.parent_id = d.id
		)
		UPDATE projects SET group_id = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id IN (SELECT id FROM desc_ids)
	`, ancestorID, nullableInt64(groupID))
	return err
}

func (s *Store) validateProjectRelations(project *Project, selfID int64) error {
	if project.ParentID != nil {
		if *project.ParentID == selfID && selfID > 0 {
			return NewAPIError(http.StatusBadRequest, "项目不能把自己设为父项目")
		}
		// Walk up the ancestor chain to prevent cycles, enforce MaxProjectDepth, and inherit root group_id.
		visited := map[int64]bool{}
		if selfID > 0 {
			visited[selfID] = true
		}
		curID := *project.ParentID
		ancestorDepth := 0
		var rootGroupID *int64
		for {
			if visited[curID] {
				return NewAPIError(http.StatusBadRequest, "项目不能形成循环父子关系")
			}
			visited[curID] = true
			parent, err := s.GetProject(curID)
			if err != nil {
				if ancestorDepth == 0 {
					return NewAPIError(http.StatusBadRequest, "指定的父项目不存在")
				}
				break
			}
			ancestorDepth++
			if ancestorDepth > MaxProjectDepth {
				return NewAPIError(http.StatusBadRequest, fmt.Sprintf("项目层级最多支持 %d 级", MaxProjectDepth))
			}
			rootGroupID = parent.GroupID
			if parent.ParentID == nil {
				break
			}
			curID = *parent.ParentID
		}
		subtreeH := 0
		if selfID > 0 {
			subtreeH = s.projectSubtreeHeight(selfID)
		}
		if ancestorDepth+1+subtreeH > MaxProjectDepth {
			return NewAPIError(http.StatusBadRequest, fmt.Sprintf("项目层级最多支持 %d 级", MaxProjectDepth))
		}
		// Subprojects inherit root ancestor group for clean hierarchy.
		project.GroupID = rootGroupID
	}
	if project.GroupID != nil {
		var exists int
		if err := s.db.QueryRow("SELECT COUNT(*) FROM project_groups WHERE id = ?", *project.GroupID).Scan(&exists); err != nil || exists == 0 {
			return NewAPIError(http.StatusBadRequest, "指定的分组不存在")
		}
	}
	hostValid := map[int64]bool{}
	hostKindByID := map[int64]string{}
	hosts, err := s.ListHosts()
	if err != nil {
		return err
	}
	for _, h := range hosts {
		hostValid[h.ID] = true
		hostKindByID[h.ID] = h.Kind
	}
	// Deduplicate same-host locations using host-aware path comparison (case-insensitive on local macOS APFS).
	deduped := make([]ProjectLocation, 0, len(project.Locations))
	seenLocKey := map[string]bool{}
	locHosts := map[int64]bool{}
	for _, loc := range project.Locations {
		if !hostValid[loc.HostID] {
			return NewAPIError(http.StatusBadRequest, fmt.Sprintf("端 ID %d 不存在", loc.HostID))
		}
		k := canonicalHostPathKey(hostKindByID[loc.HostID], loc.HostID, loc.Path)
		if seenLocKey[k] {
			continue
		}
		seenLocKey[k] = true
		deduped = append(deduped, loc)
		locHosts[loc.HostID] = true
	}
	project.Locations = deduped
	if len(project.Locations) > 0 && (project.DefaultHostID == nil || !locHosts[*project.DefaultHostID]) {
		firstHost := project.Locations[0].HostID
		project.DefaultHostID = &firstHost
	}
	return nil
}

func nullableInt64(v *int64) any {
	if v == nil || *v <= 0 {
		return nil
	}
	return *v
}

func (s *Store) CreateProject(project Project) (Project, error) {
	project, err := ValidateProject(project)
	if err != nil {
		return project, err
	}
	if err := s.validateProjectRelations(&project, 0); err != nil {
		return project, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return project, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`
		INSERT INTO projects (slug, name, group_id, parent_id, git_url, git_key, default_harness, default_host_id, description, notes, priority, status, sort_order)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, project.Slug, project.Name, nullableInt64(project.GroupID), nullableInt64(project.ParentID),
		project.GitURL, project.GitKey, project.DefaultHarness, nullableInt64(project.DefaultHostID),
		project.Description, project.Notes, project.Priority, project.Status, project.SortOrder)
	if isUniqueConstraintErr(err) {
		return project, NewAPIError(http.StatusConflict, "项目别名已存在："+project.Slug)
	}
	if err != nil {
		return project, err
	}
	projectID, err := res.LastInsertId()
	if err != nil {
		return project, err
	}
	for i := range project.Locations {
		locRes, err := tx.Exec(`
			INSERT INTO project_locations (project_id, host_id, path, harness_override)
			VALUES (?, ?, ?, ?)
		`, projectID, project.Locations[i].HostID, project.Locations[i].Path, project.Locations[i].HarnessOverride)
		if err != nil {
			return project, err
		}
		locID, _ := locRes.LastInsertId()
		project.Locations[i].ID = locID
		project.Locations[i].ProjectID = projectID
	}
	finalTags, err := syncProjectTagsTx(tx, projectID, project.Tags)
	if err != nil {
		return project, err
	}
	if err := tx.Commit(); err != nil {
		return project, err
	}
	project.ID = projectID
	project.Tags = finalTags
	return project, nil
}

func (s *Store) UpdateProject(id int64, project Project) (Project, error) {
	existing, err := s.GetProject(id)
	if err != nil {
		return project, err
	}
	project, err = ValidateProject(project)
	if err != nil {
		return project, err
	}
	if err := s.validateProjectRelations(&project, id); err != nil {
		return project, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return project, err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
		UPDATE projects
		SET slug = ?, name = ?, group_id = ?, parent_id = ?, git_url = ?, git_key = ?,
		    default_harness = ?, default_host_id = ?, description = ?, notes = ?, priority = ?, status = ?, sort_order = ?, updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
	`, project.Slug, project.Name, nullableInt64(project.GroupID), nullableInt64(project.ParentID),
		project.GitURL, project.GitKey, project.DefaultHarness, nullableInt64(project.DefaultHostID),
		project.Description, project.Notes, project.Priority, project.Status, project.SortOrder, id)
	if isUniqueConstraintErr(err) {
		return project, NewAPIError(http.StatusConflict, "项目别名已存在："+project.Slug)
	}
	if err != nil {
		return project, err
	}
	// If this project's group changed (directly or via reparenting), sync all descendants' group_id recursively.
	if !equalInt64Ptr(existing.GroupID, project.GroupID) {
		if err := s.syncDescendantsGroupTx(tx, id, project.GroupID); err != nil {
			return project, err
		}
	}
	if _, err := tx.Exec("DELETE FROM project_locations WHERE project_id = ?", id); err != nil {
		return project, err
	}
	for i := range project.Locations {
		locRes, err := tx.Exec(`
			INSERT INTO project_locations (project_id, host_id, path, harness_override)
			VALUES (?, ?, ?, ?)
		`, id, project.Locations[i].HostID, project.Locations[i].Path, project.Locations[i].HarnessOverride)
		if err != nil {
			return project, err
		}
		locID, _ := locRes.LastInsertId()
		project.Locations[i].ID = locID
		project.Locations[i].ProjectID = id
	}
	finalTags, err := syncProjectTagsTx(tx, id, project.Tags)
	if err != nil {
		return project, err
	}
	if err := tx.Commit(); err != nil {
		return project, err
	}
	project.ID = id
	project.Tags = finalTags
	return project, nil
}

func (s *Store) PatchProjectMeta(id int64, priority *int, status *string, defaultHostID *int64) (Project, error) {
	existing, err := s.GetProject(id)
	if err != nil {
		return Project{}, err
	}
	newPriority := existing.Priority
	if priority != nil {
		if *priority < 0 || *priority > 5 {
			return Project{}, NewAPIError(http.StatusBadRequest, "重要度星级必须在 0 到 5 之间")
		}
		newPriority = *priority
	}
	newStatus := existing.Status
	if status != nil {
		norm := NormalizeProjectStatus(*status)
		if norm == "" {
			return Project{}, NewAPIError(http.StatusBadRequest, "项目状态必须是 active、archived 或 deprecated")
		}
		newStatus = norm
	}
	newDefaultHostID := existing.DefaultHostID
	if defaultHostID != nil {
		found := false
		for _, loc := range existing.Locations {
			if loc.HostID == *defaultHostID {
				found = true
				break
			}
		}
		if !found {
			return Project{}, NewAPIError(http.StatusBadRequest, "默认端必须是项目已挂载的机器之一")
		}
		hid := *defaultHostID
		newDefaultHostID = &hid
	}
	if _, err := s.db.Exec(
		"UPDATE projects SET priority = ?, status = ?, default_host_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?",
		newPriority, newStatus, nullableInt64(newDefaultHostID), id,
	); err != nil {
		return Project{}, err
	}
	existing.Priority = newPriority
	existing.Status = newStatus
	existing.DefaultHostID = newDefaultHostID
	return existing, nil
}

func cleanPathForCompare(p string) string {
	p = strings.TrimSpace(p)
	if p != "/" {
		p = strings.TrimRight(p, "/")
	}
	return p
}

func sameHostPath(hostKind, a, b string) bool {
	ca := cleanPathForCompare(a)
	cb := cleanPathForCompare(b)
	if runtime.GOOS == "darwin" && hostKind == HostKindLocal {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func canonicalHostPathKey(hostKind string, hostID int64, p string) string {
	cp := cleanPathForCompare(p)
	if runtime.GOOS == "darwin" && hostKind == HostKindLocal {
		cp = strings.ToLower(cp)
	}
	return fmt.Sprintf("%d|%s", hostID, cp)
}

func (s *Store) AddProjectLocation(projectID, hostID int64, path, harnessOverride string) error {
	path = cleanPathForCompare(path)
	if !strings.HasPrefix(path, "/") {
		return NewAPIError(http.StatusBadRequest, "目录路径必须是绝对路径")
	}
	hostKind := ""
	_ = s.db.QueryRow("SELECT kind FROM hosts WHERE id = ?", hostID).Scan(&hostKind)

	// On case-insensitive local macOS, deduplicate paths that differ only in casing (e.g. diansuan vs Diansuan).
	if runtime.GOOS == "darwin" && hostKind == HostKindLocal {
		rows, err := s.db.Query("SELECT id, path FROM project_locations WHERE project_id = ? AND host_id = ?", projectID, hostID)
		if err == nil {
			var matchID int64
			var matchPath string
			for rows.Next() {
				var id int64
				var existing string
				if rows.Scan(&id, &existing) == nil && sameHostPath(hostKind, existing, path) {
					matchID = id
					matchPath = existing
					break
				}
			}
			rows.Close()
			if matchID > 0 {
				if matchPath != path {
					_, _ = s.db.Exec("UPDATE project_locations SET path = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", path, matchID)
				}
				return nil
			}
		}
	}

	_, err := s.db.Exec(
		"INSERT OR IGNORE INTO project_locations (project_id, host_id, path, harness_override) VALUES (?, ?, ?, ?)",
		projectID, hostID, path, strings.TrimSpace(harnessOverride),
	)
	return err
}

// RelocateProjectLocation updates an existing stale path on (projectID, hostID) to newPath in place,
// preserving project metadata (stars, tags, group, launch logs, and harness_override).
func (s *Store) RelocateProjectLocation(projectID, hostID int64, oldPath, newPath string) (bool, error) {
	oldPath = strings.TrimSpace(oldPath)
	newPath = strings.TrimSpace(newPath)
	if oldPath != "/" {
		oldPath = strings.TrimRight(oldPath, "/")
	}
	if newPath != "/" {
		newPath = strings.TrimRight(newPath, "/")
	}
	if !strings.HasPrefix(newPath, "/") || oldPath == "" || oldPath == newPath {
		return false, nil
	}
	// If newPath already exists on this project/host, simply delete the stale oldPath to deduplicate.
	var exists int
	if err := s.db.QueryRow(
		"SELECT COUNT(*) FROM project_locations WHERE project_id = ? AND host_id = ? AND path = ?",
		projectID, hostID, newPath,
	).Scan(&exists); err == nil && exists > 0 {
		res, err := s.db.Exec(
			"DELETE FROM project_locations WHERE project_id = ? AND host_id = ? AND path = ?",
			projectID, hostID, oldPath,
		)
		if err != nil {
			return false, err
		}
		n, _ := res.RowsAffected()
		return n > 0, nil
	}
	res, err := s.db.Exec(
		"UPDATE project_locations SET path = ? WHERE project_id = ? AND host_id = ? AND path = ?",
		newPath, projectID, hostID, oldPath,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		_, _ = s.db.Exec("UPDATE projects SET updated_at = CURRENT_TIMESTAMP WHERE id = ?", projectID)
		return true, nil
	}
	return false, nil
}

// RelocateDirectoryTree updates every project_locations entry on hostID whose path equals oldRoot
// or sits strictly underneath oldRoot/ to the corresponding path under newRoot, in a single transaction.
// It handles both exact prefixes and ~/ vs /Users/<user>/ home-normalized equivalents, and deduplicates
// if a project already has the destination path recorded on hostID.
func (s *Store) RelocateDirectoryTree(hostID int64, oldRoot, newRoot string) (int, error) {
	oldRoot = strings.TrimSpace(oldRoot)
	newRoot = strings.TrimSpace(newRoot)
	if oldRoot != "/" {
		oldRoot = strings.TrimRight(oldRoot, "/")
	}
	if newRoot != "/" {
		newRoot = strings.TrimRight(newRoot, "/")
	}
	if hostID <= 0 || oldRoot == "" || newRoot == "" || oldRoot == newRoot {
		return 0, nil
	}
	if !strings.HasPrefix(newRoot, "/") && !strings.HasPrefix(newRoot, "~/") {
		return 0, NewAPIError(http.StatusBadRequest, "目标路径必须以 / 或 ~/ 开头")
	}

	normOld := normalizeHomeComparablePath(oldRoot)

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	rows, err := tx.Query(
		"SELECT id, project_id, path FROM project_locations WHERE host_id = ?",
		hostID,
	)
	if err != nil {
		return 0, err
	}
	type locRow struct {
		id        int64
		projectID int64
		path      string
	}
	var candidates []locRow
	for rows.Next() {
		var r locRow
		if err := rows.Scan(&r.id, &r.projectID, &r.path); err != nil {
			_ = rows.Close()
			return 0, err
		}
		candidates = append(candidates, r)
	}
	_ = rows.Close()

	updated := 0
	touchedProjects := map[int64]bool{}
	for _, r := range candidates {
		cleanP := strings.TrimSpace(r.path)
		if cleanP != "/" {
			cleanP = strings.TrimRight(cleanP, "/")
		}
		normP := normalizeHomeComparablePath(cleanP)

		var targetPath string
		switch {
		case cleanP == oldRoot || (normOld != "" && normP == normOld):
			targetPath = newRoot
		case strings.HasPrefix(cleanP, oldRoot+"/"):
			targetPath = newRoot + cleanP[len(oldRoot):]
		case normOld != "" && strings.HasPrefix(normP, normOld+"/"):
			targetPath = newRoot + normP[len(normOld):]
		default:
			continue
		}
		if targetPath == cleanP {
			continue
		}

		// Deduplicate if (project_id, host_id, targetPath) already exists.
		var dupID int64
		err := tx.QueryRow(
			"SELECT id FROM project_locations WHERE project_id = ? AND host_id = ? AND path = ? AND id != ?",
			r.projectID, hostID, targetPath, r.id,
		).Scan(&dupID)
		if err == nil && dupID > 0 {
			if _, err := tx.Exec("DELETE FROM project_locations WHERE id = ?", r.id); err != nil {
				return 0, err
			}
		} else {
			if _, err := tx.Exec("UPDATE project_locations SET path = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", targetPath, r.id); err != nil {
				return 0, err
			}
		}
		updated++
		touchedProjects[r.projectID] = true
	}

	for pid := range touchedProjects {
		_, _ = tx.Exec("UPDATE projects SET updated_at = CURRENT_TIMESTAMP WHERE id = ?", pid)
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	tx = nil
	return updated, nil
}

func (s *Store) UpdateProjectParent(projectID int64, parentID *int64) error {
	if parentID != nil && *parentID == projectID {
		return nil
	}
	var inheritedGroupID *int64
	if parentID != nil {
		// Prevent cycle & respect MaxProjectDepth.
		visited := map[int64]bool{projectID: true}
		curID := *parentID
		ancestorDepth := 0
		for {
			if visited[curID] {
				return NewAPIError(http.StatusBadRequest, "项目不能形成循环父子关系")
			}
			visited[curID] = true
			parent, err := s.GetProject(curID)
			if err != nil {
				return NewAPIError(http.StatusBadRequest, "指定的父项目不存在")
			}
			ancestorDepth++
			if ancestorDepth > MaxProjectDepth {
				return NewAPIError(http.StatusBadRequest, fmt.Sprintf("项目层级最多支持 %d 级", MaxProjectDepth))
			}
			inheritedGroupID = parent.GroupID
			if parent.ParentID == nil {
				break
			}
			curID = *parent.ParentID
		}
		if ancestorDepth+1+s.projectSubtreeHeight(projectID) > MaxProjectDepth {
			return NewAPIError(http.StatusBadRequest, fmt.Sprintf("项目层级最多支持 %d 级", MaxProjectDepth))
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if parentID != nil {
		if _, err := tx.Exec(
			"UPDATE projects SET parent_id = ?, group_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?",
			parentID, nullableInt64(inheritedGroupID), projectID,
		); err != nil {
			return err
		}
		if err := s.syncDescendantsGroupTx(tx, projectID, inheritedGroupID); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(
			"UPDATE projects SET parent_id = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = ?",
			projectID,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type DeleteLocationOutcome struct {
	ProjectID          int64 `json:"projectId"`
	RemainingLocations int   `json:"remainingLocations"`
	ProjectDeleted     bool  `json:"projectDeleted"`
}

type BatchDeleteLocationsResult struct {
	RemovedLocations int `json:"removedLocations"`
	DeletedProjects  int `json:"deletedProjects"`
}

func (s *Store) DeleteProjectLocationByID(locationID int64) error {
	_, err := s.DeleteProjectLocationByIDWithOptions(locationID, false)
	return err
}

// DeleteProjectLocationByIDWithOptions removes a project_location row, auto-reconciles the project's
// default_host_id to a remaining valid host if needed, and optionally deletes the parent project when
// it has zero locations and zero subprojects left.
func (s *Store) DeleteProjectLocationByIDWithOptions(locationID int64, deleteEmptyProject bool) (DeleteLocationOutcome, error) {
	if locationID <= 0 {
		return DeleteLocationOutcome{}, NewAPIError(http.StatusBadRequest, "无效的路径 ID")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return DeleteLocationOutcome{}, err
	}
	defer tx.Rollback()

	var projectID int64
	if err := tx.QueryRow("SELECT project_id FROM project_locations WHERE id = ?", locationID).Scan(&projectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DeleteLocationOutcome{}, NewAPIError(http.StatusNotFound, "路径记录不存在")
		}
		return DeleteLocationOutcome{}, err
	}

	if _, err := tx.Exec("DELETE FROM project_locations WHERE id = ?", locationID); err != nil {
		return DeleteLocationOutcome{}, err
	}

	// Inspect remaining locations for this project.
	rows, err := tx.Query("SELECT host_id FROM project_locations WHERE project_id = ? ORDER BY id ASC", projectID)
	if err != nil {
		return DeleteLocationOutcome{}, err
	}
	var remainingHostIDs []int64
	for rows.Next() {
		var hid int64
		if err := rows.Scan(&hid); err == nil {
			remainingHostIDs = append(remainingHostIDs, hid)
		}
	}
	rows.Close()

	outcome := DeleteLocationOutcome{
		ProjectID:          projectID,
		RemainingLocations: len(remainingHostIDs),
	}

	if len(remainingHostIDs) == 0 {
		var childCount int
		_ = tx.QueryRow("SELECT COUNT(*) FROM projects WHERE parent_id = ?", projectID).Scan(&childCount)
		if deleteEmptyProject && childCount == 0 {
			if _, err := tx.Exec("DELETE FROM projects WHERE id = ?", projectID); err != nil {
				return DeleteLocationOutcome{}, err
			}
			outcome.ProjectDeleted = true
		} else {
			if _, err := tx.Exec("UPDATE projects SET default_host_id = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = ?", projectID); err != nil {
				return DeleteLocationOutcome{}, err
			}
		}
	} else {
		var curDefault sql.NullInt64
		_ = tx.QueryRow("SELECT default_host_id FROM projects WHERE id = ?", projectID).Scan(&curDefault)
		stillValid := false
		if curDefault.Valid {
			for _, hid := range remainingHostIDs {
				if hid == curDefault.Int64 {
					stillValid = true
					break
				}
			}
		}
		if !stillValid {
			if _, err := tx.Exec("UPDATE projects SET default_host_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?", remainingHostIDs[0], projectID); err != nil {
				return DeleteLocationOutcome{}, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return DeleteLocationOutcome{}, err
	}
	return outcome, nil
}

func (s *Store) DeleteProjectLocationsBatch(locationIDs []int64, deleteEmptyProjects bool) (BatchDeleteLocationsResult, error) {
	var res BatchDeleteLocationsResult
	seen := make(map[int64]bool, len(locationIDs))
	for _, id := range locationIDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		outcome, err := s.DeleteProjectLocationByIDWithOptions(id, deleteEmptyProjects)
		if err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
				continue
			}
			return res, err
		}
		res.RemovedLocations++
		if outcome.ProjectDeleted {
			res.DeletedProjects++
		}
	}
	return res, nil
}

func (s *Store) UpdateProjectGitURL(projectID int64, gitURL string) error {
	gitURL = strings.TrimSpace(gitURL)
	if gitURL == "" {
		return nil
	}
	_, err := s.db.Exec(
		"UPDATE projects SET git_url = ?, git_key = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND git_url = ''",
		gitURL, NormalizeGitURL(gitURL), projectID,
	)
	return err
}

func (s *Store) UpdateProjectDescription(projectID int64, description string, overwrite bool) error {
	description = strings.TrimSpace(description)
	if description == "" {
		return nil
	}
	if overwrite {
		_, err := s.db.Exec(
			"UPDATE projects SET description = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?",
			description, projectID,
		)
		return err
	}
	_, err := s.db.Exec(
		"UPDATE projects SET description = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND description = ''",
		description, projectID,
	)
	return err
}

func (s *Store) DeleteProject(id int64) error {
	res, err := s.db.Exec("DELETE FROM projects WHERE id = ?", id)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return NewAPIError(http.StatusNotFound, "项目不存在")
	}
	return nil
}

func (s *Store) Snapshot() (WorkspaceSnapshot, error) {
	hosts, err := s.ListHosts()
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	groups, err := s.ListGroups()
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	tags, err := s.ListTags()
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	projects, err := s.ListProjects()
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	proxies, err := s.ListProxyProfiles()
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	var activeLocalProxyID int64
	if detected := DetectLocalProxy(proxies); detected != nil {
		activeLocalProxyID = detected.ID
	}
	// Keep project locations ordered consistently (local first, then host order).
	hostOrder := map[int64]int{}
	for idx, h := range hosts {
		hostOrder[h.ID] = idx
	}
	for i := range projects {
		sort.SliceStable(projects[i].Locations, func(a, b int) bool {
			return hostOrder[projects[i].Locations[a].HostID] < hostOrder[projects[i].Locations[b].HostID]
		})
	}
	harnessConfigs, err := s.ListHarnessConfigs()
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	harnessIDs := make([]string, 0, len(harnessConfigs))
	for _, hc := range harnessConfigs {
		harnessIDs = append(harnessIDs, hc.ID)
	}
	terminals, resolvedTerminal := InspectTerminals(s.DefaultTerminal())
	return WorkspaceSnapshot{
		Hosts:              hosts,
		Groups:             groups,
		Tags:               tags,
		Projects:           projects,
		ProxyProfiles:      proxies,
		ActiveLocalProxyID: activeLocalProxyID,
		DatabaseFile:       s.file,
		LegacyFile:         s.legacyFile,
		Harnesses:          harnessIDs,
		HarnessConfigs:     harnessConfigs,
		DefaultHarness:     s.defaultHarness,
		DefaultTerminal:     s.DefaultTerminal(),
		ResolvedTerminal:    resolvedTerminal,
		Terminals:           terminals,
		LocalMux:            s.LocalMux(),
		TmuxMouse:           s.TmuxMouse(),
		HasLocalTmux:        DetectLocalTmux(),
		SSHMultiplexEnabled: SSHMultiplexEnabled(),
		HasMuM:              DetectMuM(),
		Version:             Version,
	}, nil
}

func equalInt64Ptr(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}
