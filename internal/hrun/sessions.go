package hrun

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	SessionStatusWaiting = "waiting"
	SessionStatusRunning = "running"
	SessionStatusIdle    = "idle"
	SessionStatusUnknown = "unknown"
)

type LiveSession struct {
	SessionName    string   `json:"sessionName"`
	ProjectID      int64    `json:"projectId"`
	ProjectSlug    string   `json:"projectSlug"`
	ProjectName    string   `json:"projectName"`
	HostID         int64    `json:"hostId"`
	HostName       string   `json:"hostName"`
	Harness        string   `json:"harness"`
	Mux            string   `json:"mux"` // "tmux" | "screen"
	Status         string   `json:"status,omitempty"`
	StatusReason   string   `json:"statusReason,omitempty"`
	CanInteract    bool     `json:"canInteract"`
	EncodingWarn   bool     `json:"encodingWarn,omitempty"` // true when legacy macOS screen 4.00.03 hardcopy truncated non-ASCII bytes
	TailLines      []string `json:"tailLines,omitempty"`
	IdleSeconds    int      `json:"idleSeconds,omitempty"`
	UpdatedAt      string   `json:"updatedAt,omitempty"`
	Attached       bool     `json:"attached,omitempty"`
	CreatedUnix    int64    `json:"createdUnix,omitempty"`
}

type SessionProbeHost struct {
	HostID    int64  `json:"hostId"`
	HostName  string `json:"hostName"`
	Kind      string `json:"kind"`
	HostOS    string `json:"hostOs,omitempty"` // "darwin" | "linux"
	HasTmux   bool   `json:"hasTmux"`
	Reachable bool   `json:"reachable"`
	LiveCount int    `json:"liveCount"`
	LatencyMs int64  `json:"latencyMs,omitempty"`
}

type SessionRadarResult struct {
	Sessions     []LiveSession      `json:"sessions"`
	Hosts        []SessionProbeHost `json:"hosts"`
	WaitingCount int                `json:"waitingCount"`
	RunningCount int                `json:"runningCount"`
	IdleCount    int                `json:"idleCount"`
	Captured     bool               `json:"captured"`
	ProbedAt     string             `json:"probedAt"`
}

type SessionProbeOptions struct {
	ProbeRemote  bool
	Capture      bool
	CaptureLines int
}

type SessionInputRequest struct {
	HostID      int64  `json:"hostId"`
	SessionName string `json:"sessionName"`
	Mux         string `json:"mux,omitempty"` // optional: "tmux" | "screen" (auto-detected if empty)
	Action      string `json:"action"`        // optional preset: yes|no|enter|esc|ctrl-c|up|down|tab|1|2|3
	Text        string `json:"text"`          // optional literal text
	Enter       *bool  `json:"enter"`         // defaults to true when text is non-empty
}

type rawMuxSession struct {
	name        string
	mux         string
	attached    bool
	createdUnix int64
	rawPane     string
}

var (
	validHRunSessionNameRe = regexp.MustCompile(`^hrun-[A-Za-z0-9_-]{1,120}$`)
	ansiOSCRe              = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	ansiCSIRe              = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	ansiSingleRe           = regexp.MustCompile(`\x1b[@-Z\\-_]`)
	wideInnerSpaceRe       = regexp.MustCompile(`(\S)[ ]{10,}(\S)`)
	wideLeadingSpaceRe     = regexp.MustCompile(`^[ ]{24,}`)
)

// ValidateHRunSessionName ensures only HRun-managed session names can be targeted for input/kill.
func ValidateHRunSessionName(name string) error {
	if !validHRunSessionNameRe.MatchString(name) {
		return NewAPIError(http.StatusBadRequest, "仅允许操作 HRun 托管的会话（hrun-*）")
	}
	return nil
}

func parseMuxSessionOutput(raw string) []rawMuxSession {
	seen := map[string]bool{}
	out := []rawMuxSession{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 4)
		if len(parts) < 2 {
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
		rs := rawMuxSession{name: name, mux: mux}
		if len(parts) >= 3 {
			rs.attached = strings.TrimSpace(parts[2]) != "" && strings.TrimSpace(parts[2]) != "0"
		}
		if len(parts) >= 4 {
			rs.createdUnix, _ = strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 64)
		}
		out = append(out, rs)
	}
	return out
}

const (
	captureHostMetaMarker    = "<<<HRUN_HOST_META>>>"
	captureTmuxBeginMarker   = "<<<HRUN_TMUX_BEGIN>>>"
	captureTmuxEndMarker     = "<<<HRUN_TMUX_END>>>"
	captureScreenBeginMarker = "<<<HRUN_SCREEN_BEGIN>>>"
	captureScreenEndMarker   = "<<<HRUN_SCREEN_END>>>"
	captureScreenMarker      = "<<<HRUN_SCREEN>>>"
)

type parsedHostMeta struct {
	hostOS  string
	hasTmux bool
}

func parseCapturedMuxOutputWithMeta(raw string) ([]rawMuxSession, parsedHostMeta) {
	seen := map[string]bool{}
	out := []rawMuxSession{}
	meta := parsedHostMeta{}
	lines := strings.Split(raw, "\n")
	var current *rawMuxSession
	var currentEnd string
	var buf []string
	for _, line := range lines {
		trimmed := strings.TrimRight(line, "\r")
		if current != nil {
			if trimmed == currentEnd {
				current.rawPane = strings.Join(buf, "\n")
				key := current.mux + "|" + current.name
				if !seen[key] {
					seen[key] = true
					out = append(out, *current)
				}
				current = nil
				currentEnd = ""
				buf = nil
				continue
			}
			buf = append(buf, trimmed)
			continue
		}
		if strings.HasPrefix(trimmed, captureHostMetaMarker+"\t") {
			parts := strings.Split(trimmed, "\t")
			if len(parts) >= 2 {
				meta.hostOS = strings.ToLower(strings.TrimSpace(parts[1]))
			}
			if len(parts) >= 3 {
				meta.hasTmux = strings.TrimSpace(parts[2]) == "1"
			}
			continue
		}
		if strings.HasPrefix(trimmed, captureTmuxBeginMarker+"\t") {
			parts := strings.Split(trimmed, "\t")
			if len(parts) >= 2 && strings.HasPrefix(parts[1], "hrun-") {
				rs := rawMuxSession{name: parts[1], mux: "tmux"}
				if len(parts) >= 3 {
					rs.attached = parts[2] != "" && parts[2] != "0"
				}
				if len(parts) >= 4 {
					rs.createdUnix, _ = strconv.ParseInt(parts[3], 10, 64)
				}
				current = &rs
				currentEnd = captureTmuxEndMarker
				buf = []string{}
			}
			continue
		}
		if strings.HasPrefix(trimmed, captureScreenBeginMarker+"\t") {
			parts := strings.Split(trimmed, "\t")
			if len(parts) >= 2 && strings.HasPrefix(parts[1], "hrun-") {
				rs := rawMuxSession{name: parts[1], mux: "screen"}
				if len(parts) >= 3 {
					rs.attached = parts[2] != "" && parts[2] != "0"
				}
				current = &rs
				currentEnd = captureScreenEndMarker
				buf = []string{}
			}
			continue
		}
		if strings.HasPrefix(trimmed, captureScreenMarker+"\t") {
			name := strings.TrimSpace(strings.TrimPrefix(trimmed, captureScreenMarker+"\t"))
			if strings.HasPrefix(name, "hrun-") {
				key := "screen|" + name
				if !seen[key] {
					seen[key] = true
					out = append(out, rawMuxSession{name: name, mux: "screen"})
				}
			}
		}
	}
	if current != nil {
		current.rawPane = strings.Join(buf, "\n")
		key := current.mux + "|" + current.name
		if !seen[key] {
			out = append(out, *current)
		}
	}
	return out, meta
}

func parseCapturedMuxOutput(raw string) []rawMuxSession {
	out, _ := parseCapturedMuxOutputWithMeta(raw)
	return out
}

const probeMuxShellScript = `PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"
if command -v tmux >/dev/null 2>&1; then
  tmux -L hrun list-sessions -F '#{session_name}|#{session_attached}|#{session_created}' 2>/dev/null | while IFS='|' read -r s att crt; do
    [ -n "$s" ] && printf 'tmux\t%s\t%s\t%s\n' "$s" "$att" "$crt"
  done
fi
if command -v screen >/dev/null 2>&1; then
  screen -ls 2>/dev/null | grep -vi '(Dead' | sed -n 's/^[[:space:]]*[0-9][0-9]*\.\([^[:space:]]*\).*/\1/p' | while IFS= read -r s; do
    [ -n "$s" ] && printf 'screen\t%s\n' "$s"
  done
fi
`

func buildCaptureMuxScript(lines int) string {
	// Always capture at least 40 lines on the mux side so AnalyzeSessionPane sees a stable window
	// regardless of whether the caller requested lines=10, lines=20, lines=36, or lines=40.
	if lines < 40 {
		lines = 40
	}
	if lines > 80 {
		lines = 80
	}
	return fmt.Sprintf(`PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"
H_OS=$(uname -s 2>/dev/null || echo unknown)
H_TMUX=0
command -v tmux >/dev/null 2>&1 && H_TMUX=1
printf '%s\t%%s\t%%s\n' "$H_OS" "$H_TMUX"
if [ "$H_TMUX" = "1" ]; then
  tmux -L hrun list-sessions -F '#{session_name}|#{session_attached}|#{session_created}' 2>/dev/null | while IFS='|' read -r s att crt; do
    case "$s" in
      hrun-*)
        printf '%s\t%%s\t%%s\t%%s\n' "$s" "$att" "$crt"
        tmux -L hrun capture-pane -p -J -t "$s" -S -%d 2>/dev/null || true
        printf '\n%s\n'
        ;;
    esac
  done
fi
if command -v screen >/dev/null 2>&1; then
  SC_TMP="/tmp/.hrun-scap-$$"
  screen -ls 2>/dev/null | while IFS= read -r line; do
    case "$line" in
      *"(Dead"*|*"(dead"*) continue ;;
    esac
    full=$(printf '%%s\n' "$line" | sed -n 's/^[[:space:]]*\([0-9][0-9]*\.hrun-[^[:space:]]*\).*/\1/p')
    [ -n "$full" ] || continue
    s="${full#*.}"
    att=0
    case "$line" in
      *Attached*) att=1 ;;
    esac
    rm -f "$SC_TMP"
    screen -S "$full" -p 0 -X hardcopy "$SC_TMP" >/dev/null 2>&1 || true
    i=0
    while [ "$i" -lt 6 ] && [ ! -s "$SC_TMP" ]; do
      sleep 0.03
      i=$((i + 1))
    done
    printf '%s\t%%s\t%%s\n' "$s" "$att"
    if [ -f "$SC_TMP" ]; then
      cat "$SC_TMP" 2>/dev/null || true
      rm -f "$SC_TMP"
    fi
    printf '\n%s\n'
  done
fi
`, captureHostMetaMarker, captureTmuxBeginMarker, lines, captureTmuxEndMarker, captureScreenBeginMarker, captureScreenEndMarker)
}

// sanitizePaneUTF8 strips invalid UTF-8 byte runs (commonly produced by legacy macOS screen 4.00.03 hardcopy
// which truncates non-ASCII code points to 8-bit bytes) without emitting ugly U+FFFD replacement glyphs.
func sanitizePaneUTF8(raw string) (string, bool) {
	if utf8.ValidString(raw) && !strings.ContainsRune(raw, utf8.RuneError) {
		return raw, false
	}
	var sb strings.Builder
	sb.Grow(len(raw))
	hadBad := false
	inBadRun := false
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRuneInString(raw[i:])
		if r == utf8.RuneError && size == 1 {
			hadBad = true
			if !inBadRun {
				sb.WriteByte(' ')
				inBadRun = true
			}
			i++
			continue
		}
		if r == utf8.RuneError {
			hadBad = true
			if !inBadRun {
				sb.WriteByte(' ')
				inBadRun = true
			}
			i += size
			continue
		}
		inBadRun = false
		sb.WriteRune(r)
		i += size
	}
	return sb.String(), hadBad
}

// CleanTerminalPane strips ANSI escape codes, invalid screen hardcopy bytes, excessive TUI padding, and blank margins.
func CleanTerminalPane(raw string, maxLines int) []string {
	lines, _ := cleanTerminalPaneWithMeta(raw, maxLines)
	return lines
}

func isRuleRune(r rune) bool {
	switch r {
	case '─', '━', '═', '┄', '┈', '-', '=', '_', '~', '·', '•', '*':
		return true
	}
	return false
}

// shortenHorizontalRules caps long repeated TUI divider lines (e.g. 160-col "────...")
// to maxLen runes so they fit cleanly on a single line inside compact monitor cards.
func shortenHorizontalRules(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	out := make([]rune, 0, len(runes))
	for i := 0; i < len(runes); {
		r := runes[i]
		j := i + 1
		if isRuleRune(r) {
			for j < len(runes) && runes[j] == r {
				j++
			}
			runLen := j - i
			if runLen > maxLen {
				for k := 0; k < maxLen; k++ {
					out = append(out, r)
				}
				i = j
				continue
			}
		}
		out = append(out, runes[i:j]...)
		i = j
	}
	return string(out)
}

// collapseScreenCorruptLine removes isolated 1-2 char ASCII artifacts left over when legacy macOS
// screen 4.00.03 truncates CJK characters to 8-bit bytes (half fall in 0x80-0xFF, half in 0x20-0x7E).
// Only applied to individual lines that actually contained >= 2 invalid UTF-8 runs.
func collapseScreenCorruptLine(line string) string {
	// Preserve leading indentation up to 6 spaces
	indent := ""
	for _, r := range line {
		if r == ' ' && len(indent) < 6 {
			indent += " "
		} else {
			break
		}
	}
	tokens := strings.Fields(line)
	if len(tokens) == 0 {
		return ""
	}
	out := make([]string, 0, len(tokens))
	droppedRun := 0
	flushDrop := func() {
		if droppedRun >= 2 {
			if len(out) == 0 || out[len(out)-1] != "…" {
				out = append(out, "…")
			}
		}
		droppedRun = 0
	}
	for _, tok := range tokens {
		isMeaningful := len(tok) >= 3 ||
			tok == ">" || tok == "❯" || tok == "›" || tok == "-" || tok == "+" || tok == "•" ||
			tok == "1." || tok == "2." || tok == "3." || tok == "Go" || tok == "AI" || tok == "CI" || tok == "PR" || tok == "OK" || tok == "No"
		if isMeaningful {
			flushDrop()
			out = append(out, tok)
		} else {
			droppedRun++
		}
	}
	flushDrop()
	return indent + strings.Join(out, " ")
}

func cleanTerminalPaneWithMeta(raw string, maxLines int) ([]string, bool) {
	if maxLines <= 0 {
		maxLines = 36
	}
	hadAnyBad := false
	rawLines := strings.Split(strings.ReplaceAll(raw, "\r", ""), "\n")
	lines := make([]string, 0, len(rawLines))
	for _, rawLine := range rawLines {
		// Count invalid UTF-8 byte runs on this specific line before stripping
		badRuns := 0
		inBad := false
		for i := 0; i < len(rawLine); {
			r, size := utf8.DecodeRuneInString(rawLine[i:])
			if r == utf8.RuneError && size == 1 {
				if !inBad {
					badRuns++
					inBad = true
				}
				i++
				continue
			}
			if r == utf8.RuneError {
				if !inBad {
					badRuns++
					inBad = true
				}
				i += size
				continue
			}
			inBad = false
			i += size
		}
		if badRuns > 0 {
			hadAnyBad = true
		}
		sanitized, _ := sanitizePaneUTF8(rawLine)
		cleaned := ansiOSCRe.ReplaceAllString(sanitized, "")
		cleaned = ansiCSIRe.ReplaceAllString(cleaned, "")
		cleaned = ansiSingleRe.ReplaceAllString(cleaned, "")

		var sb strings.Builder
		for _, r := range cleaned {
			if r == '\t' {
				sb.WriteString("  ")
			} else if r >= 32 {
				sb.WriteRune(r)
			}
		}
		s := strings.TrimRight(sb.String(), " \t")
		// Right-aligned single-side status lines (24+ leading spaces) snap cleanly to column 0.
		s = wideLeadingSpaceRe.ReplaceAllString(s, "")
		for wideInnerSpaceRe.MatchString(s) {
			s = wideInnerSpaceRe.ReplaceAllString(s, "$1   $2")
		}
		s = shortenHorizontalRules(s, 68)
		if badRuns >= 2 {
			s = collapseScreenCorruptLine(s)
		}
		lines = append(lines, s)
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	// Dedent common redundant leading spaces across all non-empty lines while preserving internal alignment.
	minIndent := -1
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		sp := 0
		for sp < len(l) && l[sp] == ' ' {
			sp++
		}
		if minIndent == -1 || sp < minIndent {
			minIndent = sp
		}
		if minIndent == 0 {
			break
		}
	}
	if minIndent > 0 && minIndent <= 8 {
		for i, l := range lines {
			if len(l) >= minIndent {
				lines[i] = l[minIndent:]
			}
		}
	}
	return lines, hadAnyBad
}

type paneWatchRecord struct {
	hash      string
	changedAt time.Time
	seenAt    time.Time
}

type paneWatchCache struct {
	mu      sync.Mutex
	records map[string]paneWatchRecord
}

var globalPaneWatch = &paneWatchCache{
	records: map[string]paneWatchRecord{},
}

func (c *paneWatchCache) observe(key string, contentHash string, now time.Time) (changed bool, idleSec int, firstSeen bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.records) > 256 {
		cutoff := now.Add(-30 * time.Minute)
		for k, rec := range c.records {
			if rec.seenAt.Before(cutoff) {
				delete(c.records, k)
			}
		}
	}
	rec, ok := c.records[key]
	if !ok {
		c.records[key] = paneWatchRecord{hash: contentHash, changedAt: now, seenAt: now}
		return false, 0, true
	}
	if rec.hash != contentHash {
		c.records[key] = paneWatchRecord{hash: contentHash, changedAt: now, seenAt: now}
		return true, 0, false
	}
	rec.seenAt = now
	c.records[key] = rec
	sec := int(now.Sub(rec.changedAt).Seconds())
	if sec < 0 {
		sec = 0
	}
	return false, sec, false
}

var (
	waitingStrongTokens = []string{
		"do you want to",
		"do you trust",
		"would you like to",
		"requires permission",
		"allow once",
		"allow always",
		"allow for this session",
		"allow this tool",
		"approve this",
		"approve?",
		"permission required",
		"needs approval",
		"waiting for approval",
		"waiting for confirmation",
		"waiting for user",
		"waiting for input",
		"enter to confirm",
		"enter confirm",
		"press enter to continue",
		"press enter",
		"hit enter",
		"proceed?",
		"continue?",
		"confirm?",
		"[y/n]",
		"(y/n)",
		"[yes/no]",
		"(yes/no)",
		"select an option",
		"choose an option",
		"1. yes",
		"> yes,",
		"yes, i trust",
		"❯ 1.",
		"› 1.",
		"❯ yes",
		"› yes",
	}
	runningActiveTokens = []string{
		"running command",
		"esc to interrupt",
		"esc to cancel",
		"ctrl+c to cancel",
		"ctrl+c to interrupt",
		"thinking...",
		"thinking…",
		"working...",
		"working…",
		"running tool",
		"executing",
		"searching...",
		"searching…",
		"reading file",
		"editing file",
		"generating...",
		"generating…",
		"compacting",
		"analyzing...",
		"analyzing…",
		"pondering",
	}
	spinnerRunes = []rune{'⠋', '⠙', '⠹', '⠸', '⠼', '⠴', '⠦', '⠧', '⠇', '⠏'}
	idlePromptRe = regexp.MustCompile(`^(?:[>❯›$%#]|>>>|\([a-zA-Z0-9._-]+\)\s*[$%#>]|\S+[$%#])\s*$`)
)

func truncateHint(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}

func nonEmptyTail(lines []string, limit int) []string {
	out := []string{}
	for i := len(lines) - 1; i >= 0 && len(out) < limit; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			continue
		}
		out = append(out, t)
	}
	// reverse to chronological order
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// AnalyzeSessionPane classifies a cleaned terminal pane into waiting | running | idle with a short human-readable reason.
func AnalyzeSessionPane(hostID int64, sessionName string, lines []string, now time.Time) (status, reason string, idleSec int) {
	tail := nonEmptyTail(lines, 10)
	h := sha256.Sum256([]byte(strings.Join(tail, "\n")))
	key := fmt.Sprintf("%d|%s", hostID, sessionName)
	changed, idleSec, firstSeen := globalPaneWatch.observe(key, hex.EncodeToString(h[:]), now)

	if len(tail) == 0 {
		return SessionStatusIdle, "", idleSec
	}

	// 1. Check explicit waiting-for-confirmation / interactive approval prompts in the last 10 non-empty lines.
	for i := len(tail) - 1; i >= 0; i-- {
		line := tail[i]
		lower := strings.ToLower(line)
		for _, tok := range waitingStrongTokens {
			if strings.Contains(lower, tok) {
				hint := line
				// If matched line is a generic footer like "Esc to cancel", look slightly above for the question line.
				if (strings.Contains(lower, "enter confirm") || strings.Contains(lower, "enter to confirm") || strings.Contains(lower, "> yes") || strings.Contains(lower, "1. yes")) && i > 0 {
					foundQ := ""
					foundFallback := ""
					for j := i - 1; j >= 0 && j >= i-6; j-- {
						cand := strings.TrimSpace(tail[j])
						if strings.HasPrefix(cand, ">") || strings.HasPrefix(cand, "❯") || strings.HasPrefix(cand, "›") || strings.HasPrefix(cand, "1.") {
							continue
						}
						if strings.HasSuffix(cand, "?") {
							foundQ = cand
							break
						}
						lc := strings.ToLower(cand)
						if foundFallback == "" && (strings.Contains(lc, "do you ") || strings.Contains(lc, "would you ") || strings.Contains(lc, "requires permission") || strings.Contains(lc, "allow") || strings.Contains(lc, "approve")) {
							foundFallback = cand
						}
					}
					if foundQ != "" {
						hint = foundQ
					} else if foundFallback != "" {
						hint = foundFallback
					}
				}
				return SessionStatusWaiting, truncateHint(hint, 90), idleSec
			}
		}
	}

	// 2. Check active running/streaming indicators in the last 6 non-empty lines.
	recent := tail
	if len(recent) > 6 {
		recent = recent[len(recent)-6:]
	}
	for i := len(recent) - 1; i >= 0; i-- {
		line := recent[i]
		lower := strings.ToLower(line)
		for _, r := range spinnerRunes {
			if strings.ContainsRune(line, r) {
				return SessionStatusRunning, truncateHint(line, 90), idleSec
			}
		}
		for _, tok := range runningActiveTokens {
			if strings.Contains(lower, tok) {
				return SessionStatusRunning, truncateHint(line, 90), idleSec
			}
		}
	}

	// 3. If output changed since the previous poll, treat as actively running.
	if changed {
		return SessionStatusRunning, truncateHint(tail[len(tail)-1], 90), 0
	}

	// 4. Check explicit idle input prompts in the last 4 non-empty lines.
	lastFew := tail
	if len(lastFew) > 4 {
		lastFew = lastFew[len(lastFew)-4:]
	}
	for i := len(lastFew) - 1; i >= 0; i-- {
		line := lastFew[i]
		lower := strings.ToLower(line)
		if idlePromptRe.MatchString(line) ||
			strings.Contains(lower, "ask anything") ||
			strings.Contains(lower, "type a message") ||
			strings.Contains(lower, "send a message") ||
			strings.Contains(lower, "try \"") {
			return SessionStatusIdle, truncateHint(line, 90), idleSec
		}
	}

	// 5. Fallback heuristic: recently active (< 6s since last change, and not first unseen snapshot) -> running; else idle.
	if !firstSeen && idleSec < 6 {
		return SessionStatusRunning, truncateHint(tail[len(tail)-1], 90), idleSec
	}
	return SessionStatusIdle, truncateHint(tail[len(tail)-1], 90), idleSec
}

func probeHostLiveSessions(ctx context.Context, host Host, opts SessionProbeOptions) ([]rawMuxSession, parsedHostMeta, bool, int64) {
	started := time.Now()
	timeout := 5 * time.Second
	if opts.Capture {
		timeout = 7 * time.Second
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	script := probeMuxShellScript
	if opts.Capture {
		script = buildCaptureMuxScript(opts.CaptureLines)
	}
	var cmd *exec.Cmd
	if host.Kind == HostKindLocal {
		cmd = exec.CommandContext(tctx, "/bin/sh", "-c", script)
	} else {
		sshArgs := host.SSHBatchArgs(4)
		sshArgs = append(sshArgs, host.SSHTarget(), "/bin/sh -c "+ShellQuote(script))
		cmd = exec.CommandContext(tctx, "ssh", sshArgs...)
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil && host.Kind != HostKindLocal {
		return nil, parsedHostMeta{}, false, time.Since(started).Milliseconds()
	}
	latency := time.Since(started).Milliseconds()
	if opts.Capture {
		raws, meta := parseCapturedMuxOutputWithMeta(stdout.String())
		return raws, meta, true, latency
	}
	return parseMuxSessionOutput(stdout.String()), parsedHostMeta{}, true, latency
}

func sessionStatusRank(status string) int {
	switch status {
	case SessionStatusWaiting:
		return 0
	case SessionStatusRunning:
		return 1
	case SessionStatusIdle:
		return 2
	default:
		return 3
	}
}

// ProbeLiveSessions checks Local Mac and SSH hosts in parallel for active HRun tmux/screen sessions.
func ProbeLiveSessions(ctx context.Context, store *Store, probeRemote bool) (SessionRadarResult, error) {
	return ProbeLiveSessionsWithOptions(ctx, store, SessionProbeOptions{ProbeRemote: probeRemote})
}

// ProbeLiveSessionsWithOptions checks active HRun sessions and optionally captures terminal panes + detects status.
func ProbeLiveSessionsWithOptions(ctx context.Context, store *Store, opts SessionProbeOptions) (SessionRadarResult, error) {
	snap, err := store.Snapshot()
	if err != nil {
		return SessionRadarResult{}, err
	}
	if opts.Capture && opts.CaptureLines <= 0 {
		opts.CaptureLines = 36
	}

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
	now := time.Now()
	nowRFC := now.Format(time.RFC3339)
	results := make([]hostResult, len(snap.Hosts))
	var wg sync.WaitGroup
	for i, host := range snap.Hosts {
		if host.Kind != HostKindLocal && !opts.ProbeRemote {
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
			raws, meta, ok, latency := probeHostLiveSessions(ctx, h, opts)
			matched := []LiveSession{}
			for _, rs := range raws {
				ls := LiveSession{
					SessionName: rs.name,
					HostID:      h.ID,
					HostName:    h.Name,
					Mux:         rs.mux,
					CanInteract: rs.mux == "tmux" || rs.mux == "screen",
					Attached:    rs.attached,
					CreatedUnix: rs.createdUnix,
					UpdatedAt:   nowRFC,
				}
				if m, found := matchMap[rs.name]; found {
					ls.ProjectID = m.project.ID
					ls.ProjectSlug = m.project.Slug
					ls.ProjectName = m.project.Name
					ls.Harness = m.harness
				} else {
					trimmed := strings.TrimPrefix(rs.name, "hrun-")
					ls.ProjectSlug = trimmed
					ls.ProjectName = trimmed
					if dash := strings.LastIndex(trimmed, "-"); dash > 0 && dash < len(trimmed)-1 {
						ls.ProjectSlug = trimmed[:dash]
						ls.ProjectName = trimmed[:dash]
						ls.Harness = trimmed[dash+1:]
					}
				}
				if opts.Capture {
					if rs.mux == "tmux" || rs.mux == "screen" {
						analyzeLimit := opts.CaptureLines
						if analyzeLimit < 40 {
							analyzeLimit = 40
						}
						lines, hadBadUTF8 := cleanTerminalPaneWithMeta(rs.rawPane, analyzeLimit)
						ls.EncodingWarn = rs.mux == "screen" && hadBadUTF8
						st, reason, idleSec := AnalyzeSessionPane(h.ID, rs.name, lines, now)
						ls.Status = st
						ls.StatusReason = reason
						ls.IdleSeconds = idleSec
						if opts.CaptureLines > 0 && len(lines) > opts.CaptureLines {
							ls.TailLines = lines[len(lines)-opts.CaptureLines:]
						} else {
							ls.TailLines = lines
						}
					} else {
						ls.Status = SessionStatusUnknown
						ls.StatusReason = "无法识别的会话类型"
					}
				}
				matched = append(matched, ls)
			}
			results[idx] = hostResult{
				status: SessionProbeHost{
					HostID:    h.ID,
					HostName:  h.Name,
					Kind:      h.Kind,
					HostOS:    meta.hostOS,
					HasTmux:   meta.hasTmux,
					Reachable: ok,
					LiveCount: len(matched),
					LatencyMs: latency,
				},
				sessions: matched,
			}
		}(i, host)
	}
	wg.Wait()

	out := SessionRadarResult{
		Sessions: []LiveSession{},
		Hosts:    make([]SessionProbeHost, 0, len(results)),
		Captured: opts.Capture,
		ProbedAt: nowRFC,
	}
	for _, r := range results {
		out.Hosts = append(out.Hosts, r.status)
		for _, s := range r.sessions {
			switch s.Status {
			case SessionStatusWaiting:
				out.WaitingCount++
			case SessionStatusRunning:
				out.RunningCount++
			case SessionStatusIdle:
				out.IdleCount++
			}
			out.Sessions = append(out.Sessions, s)
		}
	}
	// Keep deterministic card order across polls (never jump cards under the user's cursor when status toggles).
	sort.Slice(out.Sessions, func(i, j int) bool {
		if out.Sessions[i].HostName != out.Sessions[j].HostName {
			return out.Sessions[i].HostName < out.Sessions[j].HostName
		}
		if out.Sessions[i].ProjectSlug != out.Sessions[j].ProjectSlug {
			return out.Sessions[i].ProjectSlug < out.Sessions[j].ProjectSlug
		}
		return out.Sessions[i].SessionName < out.Sessions[j].SessionName
	})
	return out, nil
}

func buildScreenInputScript(sessionName, action, text string, sendEnter bool) (string, error) {
	if err := ValidateHRunSessionName(sessionName); err != nil {
		return "", err
	}
	action = strings.ToLower(strings.TrimSpace(action))
	qSess := ShellQuote(sessionName)
	// Resolve exact pid.sessionName from `screen -ls` to avoid prefix ambiguity.
	lines := []string{
		`PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"`,
		fmt.Sprintf(`SC_TARGET=$(screen -ls 2>/dev/null | sed -n 's/^[[:space:]]*\([0-9][0-9]*\.%s\)[[:space:]].*/\1/p' | head -n 1)`, sessionName),
		`[ -n "$SC_TARGET" ] || { echo '会话不存在或已结束' >&2; exit 44; }`,
	}
	_ = qSess

	if action != "" {
		var seq string
		switch action {
		case "yes":
			seq = `y\r`
		case "no":
			seq = `n\r`
		case "enter":
			seq = `\r`
		case "esc":
			seq = `\033`
		case "ctrl-c":
			seq = `\003`
		case "up":
			seq = `\033[A`
		case "down":
			seq = `\033[B`
		case "tab":
			seq = `\t`
		case "1", "2", "3", "4":
			seq = action + `\r`
		default:
			return "", NewAPIError(http.StatusBadRequest, "不支持的快捷动作："+action)
		}
		lines = append(lines, fmt.Sprintf(`screen -S "$SC_TARGET" -p 0 -X stuff "$(printf '%s')"`, seq))
	}

	if text != "" {
		cleanText := strings.ReplaceAll(text, "\r\n", "\n")
		cleanText = strings.ReplaceAll(cleanText, "\r", "\n")
		// Write literal text via readreg+paste so UTF-8 / Chinese / symbols (^, \, $, `) are never mangled by screen's stuff parser.
		lines = append(lines,
			`SC_IN="/tmp/.hrun-sin-$$"`,
			fmt.Sprintf(`printf '%%s' %s > "$SC_IN"`, ShellQuote(cleanText)),
			`screen -S "$SC_TARGET" -p 0 -X readreg p "$SC_IN"`,
			`screen -S "$SC_TARGET" -p 0 -X paste p`,
			`rm -f "$SC_IN"`,
		)
		if sendEnter {
			lines = append(lines, `screen -S "$SC_TARGET" -p 0 -X stuff "$(printf '\r')"`)
		}
	}

	return strings.Join(lines, " && "), nil
}

func buildSessionInputScript(sessionName, action, text string, sendEnter bool) (string, error) {
	return buildSessionInputScriptForMux("", sessionName, action, text, sendEnter)
}

func buildSessionInputScriptForMux(mux, sessionName, action, text string, sendEnter bool) (string, error) {
	if err := ValidateHRunSessionName(sessionName); err != nil {
		return "", err
	}
	action = strings.ToLower(strings.TrimSpace(action))
	if len(text) > 2000 {
		return "", NewAPIError(http.StatusBadRequest, "单次发送内容不能超过 2000 字节")
	}
	if strings.ContainsRune(text, 0) {
		return "", NewAPIError(http.StatusBadRequest, "发送内容包含非法空字节")
	}
	if action == "" && text == "" {
		return "", NewAPIError(http.StatusBadRequest, "请提供快捷动作或输入内容")
	}

	mux = strings.ToLower(strings.TrimSpace(mux))
	if mux == "screen" {
		return buildScreenInputScript(sessionName, action, text, sendEnter)
	}

	qSess := ShellQuote(sessionName)
	tmuxCmds := []string{
		`PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"`,
		fmt.Sprintf(`tmux -L hrun has-session -t %s 2>/dev/null || { echo '会话不存在或已结束' >&2; exit 44; }`, qSess),
	}

	if action != "" {
		switch action {
		case "yes":
			tmuxCmds = append(tmuxCmds,
				fmt.Sprintf(`tmux -L hrun send-keys -t %s -l -- 'y'`, qSess),
				fmt.Sprintf(`tmux -L hrun send-keys -t %s Enter`, qSess),
			)
		case "no":
			tmuxCmds = append(tmuxCmds,
				fmt.Sprintf(`tmux -L hrun send-keys -t %s -l -- 'n'`, qSess),
				fmt.Sprintf(`tmux -L hrun send-keys -t %s Enter`, qSess),
			)
		case "enter":
			tmuxCmds = append(tmuxCmds, fmt.Sprintf(`tmux -L hrun send-keys -t %s Enter`, qSess))
		case "esc":
			tmuxCmds = append(tmuxCmds, fmt.Sprintf(`tmux -L hrun send-keys -t %s Escape`, qSess))
		case "ctrl-c":
			tmuxCmds = append(tmuxCmds, fmt.Sprintf(`tmux -L hrun send-keys -t %s C-c`, qSess))
		case "up":
			tmuxCmds = append(tmuxCmds, fmt.Sprintf(`tmux -L hrun send-keys -t %s Up`, qSess))
		case "down":
			tmuxCmds = append(tmuxCmds, fmt.Sprintf(`tmux -L hrun send-keys -t %s Down`, qSess))
		case "tab":
			tmuxCmds = append(tmuxCmds, fmt.Sprintf(`tmux -L hrun send-keys -t %s Tab`, qSess))
		case "1", "2", "3", "4":
			tmuxCmds = append(tmuxCmds,
				fmt.Sprintf(`tmux -L hrun send-keys -t %s -l -- %s`, qSess, ShellQuote(action)),
				fmt.Sprintf(`tmux -L hrun send-keys -t %s Enter`, qSess),
			)
		default:
			return "", NewAPIError(http.StatusBadRequest, "不支持的快捷动作："+action)
		}
	}

	if text != "" {
		cleanText := strings.ReplaceAll(text, "\r\n", "\n")
		cleanText = strings.ReplaceAll(cleanText, "\r", "\n")
		tmuxCmds = append(tmuxCmds, fmt.Sprintf(`tmux -L hrun send-keys -t %s -l -- %s`, qSess, ShellQuote(cleanText)))
		if sendEnter {
			tmuxCmds = append(tmuxCmds, fmt.Sprintf(`tmux -L hrun send-keys -t %s Enter`, qSess))
		}
	}

	tmuxScript := strings.Join(tmuxCmds, " && ")
	if mux == "tmux" {
		return tmuxScript, nil
	}
	// Auto mode: prefer tmux -L hrun if session exists, otherwise fall back to screen.
	screenScript, err := buildScreenInputScript(sessionName, action, text, sendEnter)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(
		`PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"; if command -v tmux >/dev/null 2>&1 && tmux -L hrun has-session -t %s 2>/dev/null; then %s; else %s; fi`,
		qSess, tmuxScript, screenScript,
	), nil
}

func runSessionHostScript(ctx context.Context, host Host, script string) (string, error) {
	tctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if host.Kind == HostKindLocal {
		cmd = exec.CommandContext(tctx, "/bin/sh", "-c", script)
	} else {
		sshArgs := host.SSHBatchArgs(4)
		sshArgs = append(sshArgs, host.SSHTarget(), "/bin/sh -c "+ShellQuote(script))
		cmd = exec.CommandContext(tctx, "ssh", sshArgs...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		if strings.Contains(msg, "会话不存在") {
			return "", NewAPIError(http.StatusNotFound, msg)
		}
		return "", NewAPIError(http.StatusBadGateway, "执行会话操作失败："+msg)
	}
	return stdout.String(), nil
}

// SendSessionInput sends a safe preset key or literal text input to an HRun-managed tmux or screen session.
func SendSessionInput(ctx context.Context, store *Store, req SessionInputRequest) error {
	host, err := store.GetHost(req.HostID)
	if err != nil {
		return err
	}
	sendEnter := true
	if req.Enter != nil {
		sendEnter = *req.Enter
	}
	script, err := buildSessionInputScriptForMux(req.Mux, req.SessionName, req.Action, req.Text, sendEnter)
	if err != nil {
		return err
	}
	_, err = runSessionHostScript(ctx, host, script)
	return err
}

// KillLiveSession terminates an HRun-managed tmux or screen session cleanly.
func KillLiveSession(ctx context.Context, store *Store, hostID int64, sessionName string, mux string) error {
	if err := ValidateHRunSessionName(sessionName); err != nil {
		return err
	}
	host, err := store.GetHost(hostID)
	if err != nil {
		return err
	}
	qSess := ShellQuote(sessionName)
	mux = strings.ToLower(strings.TrimSpace(mux))
	screenKill := fmt.Sprintf(
		`SC_TARGET=$(screen -ls 2>/dev/null | sed -n 's/^[[:space:]]*\([0-9][0-9]*\.%s\)[[:space:]].*/\1/p' | head -n 1); [ -n "$SC_TARGET" ] && screen -S "$SC_TARGET" -X quit || { echo '会话不存在或已结束' >&2; exit 44; }`,
		sessionName,
	)
	var script string
	switch mux {
	case "screen":
		script = `PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"; ` + screenKill
	case "tmux":
		script = fmt.Sprintf(`PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"; tmux -L hrun kill-session -t %s`, qSess)
	default:
		script = fmt.Sprintf(
			`PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"; if command -v tmux >/dev/null 2>&1 && tmux -L hrun has-session -t %s 2>/dev/null; then tmux -L hrun kill-session -t %s; else %s; fi`,
			qSess, qSess, screenKill,
		)
	}
	_, err = runSessionHostScript(ctx, host, script)
	return err
}
