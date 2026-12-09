package usage

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Provider string

const (
	ProviderClaude    Provider = "claude"
	ProviderCodex     Provider = "codex"
	ProviderCopilot   Provider = "copilot"
	ProviderGemini    Provider = "gemini"
	ProviderKimi      Provider = "kimi"
	ProviderQwen      Provider = "qwen"
	ProviderOpenClaw  Provider = "openclaw"
	ProviderPi        Provider = "pi"
	ProviderAmp       Provider = "amp"
	ProviderDroid     Provider = "droid"
	ProviderKilo      Provider = "kilo"
	ProviderHermes    Provider = "hermes"
	ProviderCodebuff  Provider = "codebuff"
	ProviderOpenCode  Provider = "opencode"
	ProviderGoose     Provider = "goose"
	ProviderWorkbuddy Provider = "workbuddy"
	// ProviderAntigravity is Google Antigravity — the desktop app, the IDE
	// and the CLI that took over from Gemini CLI. They share one data format.
	ProviderAntigravity Provider = "antigravity"
	// ProviderCursor is the Cursor desktop app, which its maker renamed Grok
	// Build in late 2026. The data kept Cursor's name, and so does the id.
	ProviderCursor Provider = "cursor"
)

const UnknownLanguage = "Unknown"

// Event kinds. IDE front-ends send heartbeats; every other kind is an AI
// provider's.
//
//   - EventKindAPICall is one API round trip: tokens, model, session. The
//     unit of cost.
//   - EventKindFileEdit is one file modification an agent made: entity,
//     lines added and removed. It carries no tokens — the round trip that
//     issued the edit already carries them, and counting them here again
//     would bill the same call twice.
//   - EventKindToolCall and EventKindToolResult are the two halves of one
//     tool an agent ran: the invocation and, from a later line, its outcome.
//     Both carry Tool and nothing else — no tokens, no lines. The server
//     merges them by call id into a table of their own.
//   - EventKindPrompt and EventKindPromptEnd are the two halves of one
//     prompt an agent worked on: where it began and, for agents that record
//     it, how it ended. Both carry Prompt and nothing else — never the
//     prompt's text. The server reads a prompt's calls and tools back from
//     the session's own events.
//   - EventKindHeartbeat is an editor activity sample.
//
// The server counts requests over api_call rows and sums line changes over
// every row, so a provider that emits both kinds reports both correctly.
const (
	EventKindAPICall    = "api_call"
	EventKindFileEdit   = "file_edit"
	EventKindToolCall   = "tool_call"
	EventKindToolResult = "tool_result"
	EventKindPrompt     = "prompt"
	EventKindPromptEnd  = "prompt_end"
	EventKindHeartbeat  = "heartbeat"
)

// CountsAsRequest reports whether an event of this kind is a request: an API
// call, or an editor heartbeat. Edits, tool calls and prompt boundaries are
// facts about requests that are already counted. An empty kind is an API call — the only
// thing a provider that predates the field ever produced.
func CountsAsRequest(kind string) bool {
	switch kind {
	case EventKindFileEdit, EventKindToolCall, EventKindToolResult,
		EventKindPrompt, EventKindPromptEnd:
		return false
	default:
		return true
	}
}

// ToolCall is one half of a tool an agent ran, keyed by the agent's own call
// id. The invocation half sets Name (and MCPServer, Programs); the outcome
// half sets Status. Neither sets the other's fields.
type ToolCall struct {
	// CallID is the id the API or the agent's runtime gave the call: toolu_…,
	// call_…, exec-<uuid>. It survives a session being forked, which is what
	// makes it the call's identity.
	CallID string `json:"call_id"`
	// MCPServer names the server of an MCP tool, as the agent spells it.
	// Empty for the agent's built-in tools.
	MCPServer string `json:"mcp_server,omitempty"`
	Name      string `json:"name,omitempty"`
	// Programs are the command names a shell call ran, as shellcmd reads
	// them. Never the arguments: commands carry paths and secrets.
	Programs []string `json:"programs,omitempty"`
	// Status is ToolStatusOK or ToolStatusError.
	Status string `json:"status,omitempty"`
}

const (
	ToolStatusOK    = "ok"
	ToolStatusError = "error"
)

// PromptTurn is one half of a prompt an agent worked on, keyed by the
// agent's own id for it. The start half sets Origin; the end half sets
// Outcome and the agent's own timings. Neither sets the other's fields, and
// neither ever carries the prompt's text.
type PromptTurn struct {
	// PromptID is Claude's promptId or Codex's turn_id: one per prompt, and
	// carried unchanged into a forked session.
	PromptID string `json:"prompt_id"`
	// Origin says what submitted the prompt — "human", "task_notification" —
	// and is empty where the agent does not say.
	Origin string `json:"origin,omitempty"`
	// Outcome is PromptCompleted, PromptAborted or PromptFailed.
	Outcome      string `json:"outcome,omitempty"`
	DurationMS   *int64 `json:"duration_ms,omitempty"`
	FirstTokenMS *int64 `json:"first_token_ms,omitempty"`
}

const (
	PromptCompleted = "completed"
	PromptAborted   = "aborted"
	PromptFailed    = "failed"
)

// UnknownProject is the single spelling every provider uses when a project
// name cannot be determined.
const UnknownProject = "Unknown"

// NormalizeProject maps empty and legacy "unknown" spellings to
// UnknownProject so undetermined projects look the same everywhere.
func NormalizeProject(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, "unknown") {
		return UnknownProject
	}
	return name
}

// FileFilter reports whether a source file must be parsed. Returning false
// means the file's events are already ingested and parsing it again would be
// wasted work. A nil FileFilter parses everything.
type FileFilter func(path string) bool

// RowCursor is where a scan stopped reading one database table. Position is
// the last row id read, or the latest update time seen; Mark is a fingerprint
// of something that must still be there for Position to mean what it did —
// when the database has been replaced, the mark no longer matches and the
// table is read from the start.
type RowCursor struct {
	Position int64
	Mark     string
}

// RowCursors keeps one RowCursor per table across scans. A provider loads
// the cursor a table was left at, and saves where it has now read up to; what
// it saves is recorded only once the events of the scan are stored, so a scan
// that fails reads the same rows again. A nil RowCursors reads everything.
type RowCursors interface {
	Load(key string) (RowCursor, bool)
	Save(key string, cursor RowCursor)
}

type TokenUsage struct {
	InputTokens              uint64 `json:"input_tokens"`
	OutputTokens             uint64 `json:"output_tokens"`
	CacheCreationInputTokens uint64 `json:"cache_creation_input_tokens,omitempty"`
	// CacheCreation5m/1hInputTokens are the TTL-tiered portions of
	// CacheCreationInputTokens — classified subsets of it, never additional
	// tokens, so no total may sum them. Only Anthropic breaks its cache
	// writes down by TTL; for every other provider both stay 0, which is the
	// literal truth (no tiered cache) rather than missing data. The 1h tier
	// bills at 2.0x input where the base rate is 1.25x, which is why the
	// split must survive to the server.
	CacheCreation5mInputTokens uint64 `json:"cache_creation_5m_input_tokens,omitempty"`
	CacheCreation1hInputTokens uint64 `json:"cache_creation_1h_input_tokens,omitempty"`
	CacheReadInputTokens       uint64 `json:"cache_read_input_tokens,omitempty"`
	CachedInputTokens          uint64 `json:"cached_input_tokens,omitempty"`
	ReasoningOutputTokens      uint64 `json:"reasoning_output_tokens,omitempty"`
	TotalTokens                uint64 `json:"total_tokens"`
}

// Since is the growth from earlier to u, field by field. A field that shrank
// — a source that reset its count — grew by nothing rather than by a negative
// amount. Every field must be listed: one left out reads as zero growth.
func (u TokenUsage) Since(earlier TokenUsage) TokenUsage {
	return TokenUsage{
		InputTokens:                grown(u.InputTokens, earlier.InputTokens),
		OutputTokens:               grown(u.OutputTokens, earlier.OutputTokens),
		CacheCreationInputTokens:   grown(u.CacheCreationInputTokens, earlier.CacheCreationInputTokens),
		CacheCreation5mInputTokens: grown(u.CacheCreation5mInputTokens, earlier.CacheCreation5mInputTokens),
		CacheCreation1hInputTokens: grown(u.CacheCreation1hInputTokens, earlier.CacheCreation1hInputTokens),
		CacheReadInputTokens:       grown(u.CacheReadInputTokens, earlier.CacheReadInputTokens),
		CachedInputTokens:          grown(u.CachedInputTokens, earlier.CachedInputTokens),
		ReasoningOutputTokens:      grown(u.ReasoningOutputTokens, earlier.ReasoningOutputTokens),
		TotalTokens:                grown(u.TotalTokens, earlier.TotalTokens),
	}
}

func grown(now, before uint64) uint64 {
	if now > before {
		return now - before
	}
	return 0
}

// FileChange records the diff one event applied to a single file.
type FileChange struct {
	Path         string `json:"path"`
	LinesAdded   uint64 `json:"lines_added,omitempty"`
	LinesRemoved uint64 `json:"lines_removed,omitempty"`
}

// ProjectFromCWD derives the project path and name from a working directory an
// agent recorded. It reports false for values that cannot name a project
// (empty, relative, or the filesystem root), so callers keep their fallback.
func ProjectFromCWD(cwd string) (string, string, bool) {
	clean := strings.TrimSpace(cwd)
	if clean == "" || !IsAbs(clean) {
		return "", "", false
	}
	if isPosixAbs(clean) {
		clean = path.Clean(clean)
		name := path.Base(clean)
		if name == "/" || strings.TrimSpace(name) == "" {
			return "", "", false
		}
		return clean, name, true
	}
	clean = filepath.Clean(clean)
	name := filepath.Base(clean)
	if name == "." || name == string(filepath.Separator) || strings.TrimSpace(name) == "" {
		return "", "", false
	}
	return clean, name, true
}

// IsAbs reports whether an agent recorded an absolute path. A path starting
// with one "/" is absolute whatever this machine runs: on Windows it is what
// an agent inside WSL recorded, and the scanner later turns it into a path
// Windows can open (see package wsl). Until then it stays in Linux's form,
// forward slashes and all.
func IsAbs(p string) bool {
	return filepath.IsAbs(p) || isPosixAbs(p)
}

func isPosixAbs(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//")
}

// CountLines counts the source lines in a blob of file content. A trailing
// newline does not add a line, so "a\nb\n" and "a\nb" both count as 2.
func CountLines(content string) uint64 {
	if content == "" {
		return 0
	}
	lines := uint64(strings.Count(content, "\n"))
	if !strings.HasSuffix(content, "\n") {
		lines++
	}
	return lines
}

// ResolvePath makes a file path recorded by an agent absolute, interpreting a
// relative one against the working directory the agent ran in.
func ResolvePath(cwd, recorded string) string {
	recorded = strings.TrimSpace(recorded)
	switch {
	case recorded == "":
		return ""
	case isPosixAbs(recorded):
		return path.Clean(recorded)
	case filepath.IsAbs(recorded):
		return filepath.Clean(recorded)
	case strings.TrimSpace(cwd) == "":
		return recorded
	case isPosixAbs(strings.TrimSpace(cwd)):
		return path.Join(strings.TrimSpace(cwd), filepath.ToSlash(recorded))
	default:
		return filepath.Join(cwd, recorded)
	}
}

// ApplyFileChange folds one file's diff into an entry: it accumulates the
// per-file totals, keeps the entry totals in sync, and re-points Entity at the
// most-changed file. Every provider that records diffs funnels through here so
// "Entity is the biggest change" holds identically everywhere.
func (e *Entry) ApplyFileChange(change FileChange) {
	e.LinesAdded += change.LinesAdded
	e.LinesRemoved += change.LinesRemoved
	write := true
	e.IsWrite = &write
	if change.Path == "" {
		return
	}

	found := false
	for i := range e.Files {
		if e.Files[i].Path == change.Path {
			e.Files[i].LinesAdded += change.LinesAdded
			e.Files[i].LinesRemoved += change.LinesRemoved
			found = true
			break
		}
	}
	if !found {
		e.Files = append(e.Files, change)
	}

	best, bestWeight := "", uint64(0)
	for _, file := range e.Files {
		if weight := file.LinesAdded + file.LinesRemoved; weight >= bestWeight {
			best, bestWeight = file.Path, weight
		}
	}
	e.Entity = best
	e.EntityType = "file"
}

// What kind of activity an event is — the server's closed set, which every
// event names itself rather than leaving the server to assume one.
//
// SourceTypeApp marks a frontmost-app heartbeat: Provider is the app's own id
// (a macOS bundle id) and Client its name. It answers which apps the time went
// to, not what it was for: it names no project, and no figure of coding time
// counts it — here or on the server (0080).
const (
	SourceTypeAI  = "ai"
	SourceTypeIDE = "ide"
	SourceTypeApp = "app"
)

// AnonymousAppProvider is the Provider of an app heartbeat that says when
// and nothing about which app: one its client was told not to name. It
// keeps the day's app time whole — the app before it stops being credited
// when someone switches away — while the app itself stays on the machine.
// Under Tokitoki's own reverse-DNS prefix, so no real bundle id is it; the
// server shows it as "Unnamed apps".
const AnonymousAppProvider = "dev.tokitoki.anonymous-app"

type Entry struct {
	Provider    Provider  `json:"provider"`
	ID          string    `json:"id,omitempty"`
	SourceType  string    `json:"source_type,omitempty"`
	EventKind   string    `json:"event_kind,omitempty"`
	SourceFile  string    `json:"source_file,omitempty"`
	SourceLine  int       `json:"source_line,omitempty"`
	SourceStart int64     `json:"source_start,omitempty"`
	SourceEnd   int64     `json:"source_end,omitempty"`
	Timestamp   time.Time `json:"timestamp"`
	Date        string    `json:"date"`
	Project     string    `json:"project"`
	ProjectPath string    `json:"project_path,omitempty"`
	SessionID   string    `json:"session_id,omitempty"`
	Model       string    `json:"model,omitempty"`
	// ReasoningEffort is the level a request was made at — "low", "medium",
	// "high" — as the agent records it, lower-cased. It stands beside Model
	// and is never folded into it or cut out of it: Model stays exactly what
	// the agent wrote, and agents do not agree on whether the level belongs
	// in the name. Set on api_call events, and empty when the agent does not
	// say (server migration 0084).
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	Language        string `json:"language"`
	// OS is the operating system of the machine that produced this entry,
	// e.g. "macOS", "Windows", "Linux".
	OS string `json:"os,omitempty"`
	// Client is the human-readable IDE or app source the request came from.
	// VS Code plugins are normalized across providers, but standalone apps
	// remain product-specific, e.g. "VS Code", "Codex Desktop", "Claude CLI".
	Client string `json:"client,omitempty"`
	// ProviderVersion is the version of whatever Provider names — the agent
	// that made the call, the editor the heartbeat came from — as that
	// program reports it: "2.1.334", "0.173.0". One version per event, and
	// never this CLI's or an editor plugin's: those describe who reported the
	// event, and travel in the User-Agent and in Raw["plugin"]. Empty when
	// the source does not say.
	ProviderVersion string `json:"provider_version,omitempty"`
	Entity          string `json:"entity,omitempty"`
	EntityType      string `json:"entity_type,omitempty"`
	Branch          string `json:"branch,omitempty"`
	// GitRemote is the remote of the git checkout the work is in, set only
	// when ProjectPath is that checkout's root (project.Result.GitRemote).
	GitRemote string `json:"git_remote,omitempty"`
	Category  string `json:"category,omitempty"`
	IsWrite   *bool  `json:"is_write,omitempty"`
	// LinesAdded/LinesRemoved count the source lines the agent added and
	// removed in this event's file modifications, for providers that record
	// diffs. Zero means "no diff recorded", not "no change".
	LinesAdded   uint64 `json:"lines_added,omitempty"`
	LinesRemoved uint64 `json:"lines_removed,omitempty"`
	// Files breaks the same modifications down per file. Entity is always
	// the most-changed path in here; LinesAdded/LinesRemoved are the totals.
	Files []FileChange   `json:"files,omitempty"`
	Raw   map[string]any `json:"raw,omitempty"`
	Usage TokenUsage     `json:"usage"`
	// Tool is set on tool_call and tool_result events, and only there.
	Tool *ToolCall `json:"tool,omitempty"`
	// Prompt is set on prompt and prompt_end events, and only there.
	Prompt *PromptTurn `json:"prompt,omitempty"`
}

// NormalizeEffort spells a reasoning level the one way events carry it: the
// agent's own word, trimmed and lower-cased. Nothing is mapped or guessed —
// "none" is a level a person chose and stays; an agent that names no level
// gives the empty string.
func NormalizeEffort(level string) string {
	return strings.ToLower(strings.TrimSpace(level))
}

// NormalizeOS maps a Go runtime.GOOS value to a human-readable name.
func NormalizeOS(goos string) string {
	switch goos {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	default:
		return goos
	}
}

// NormalizeClient trims a provider-specific source token (Claude's
// "entrypoint" or Codex's "originator") and reports it verbatim.
//
// The token is deliberately not mapped to a display name here. Every fork of
// an editor reports its own token, so a client-side table can only ever name
// the forks that existed when the binary shipped — anything newer would be
// silently mislabelled as the product it forked from. Reporting the raw token
// keeps that information intact and leaves naming to the server, which can
// learn a new source without waiting for clients to update.
func NormalizeClient(raw string) string {
	return strings.TrimSpace(raw)
}

func NormalizeLanguage(language string) string {
	language = strings.TrimSpace(language)
	if language == "" {
		return UnknownLanguage
	}
	return language
}

func StableID(parts ...string) string {
	hash := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(hash[:])
}

type DailyProjectSummary struct {
	Provider                 Provider `json:"provider"`
	Date                     string   `json:"date"`
	Project                  string   `json:"project"`
	ProjectPath              string   `json:"project_path,omitempty"`
	InputTokens              uint64   `json:"input_tokens"`
	OutputTokens             uint64   `json:"output_tokens"`
	CacheCreationInputTokens uint64   `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     uint64   `json:"cache_read_input_tokens,omitempty"`
	CachedInputTokens        uint64   `json:"cached_input_tokens,omitempty"`
	ReasoningOutputTokens    uint64   `json:"reasoning_output_tokens,omitempty"`
	TotalTokens              uint64   `json:"total_tokens"`
}

func SummarizeDailyProjects(entries []Entry) []DailyProjectSummary {
	type key struct {
		provider Provider
		date     string
		project  string
		path     string
	}
	indexes := map[key]int{}
	summaries := make([]DailyProjectSummary, 0)
	for _, entry := range entries {
		key := key{
			provider: entry.Provider,
			date:     entry.Date,
			project:  entry.Project,
			path:     entry.ProjectPath,
		}
		index, ok := indexes[key]
		if !ok {
			index = len(summaries)
			indexes[key] = index
			summaries = append(summaries, DailyProjectSummary{
				Provider:    entry.Provider,
				Date:        entry.Date,
				Project:     entry.Project,
				ProjectPath: entry.ProjectPath,
			})
		}
		summary := &summaries[index]
		summary.InputTokens += entry.Usage.InputTokens
		summary.OutputTokens += entry.Usage.OutputTokens
		summary.CacheCreationInputTokens += entry.Usage.CacheCreationInputTokens
		summary.CacheReadInputTokens += entry.Usage.CacheReadInputTokens
		summary.CachedInputTokens += entry.Usage.CachedInputTokens
		summary.ReasoningOutputTokens += entry.Usage.ReasoningOutputTokens
		summary.TotalTokens += entry.Usage.TotalTokens
	}
	sort.Slice(summaries, func(i, j int) bool {
		if summaries[i].Provider != summaries[j].Provider {
			return summaries[i].Provider < summaries[j].Provider
		}
		if summaries[i].Project != summaries[j].Project {
			return summaries[i].Project < summaries[j].Project
		}
		return summaries[i].Date < summaries[j].Date
	})
	return summaries
}
