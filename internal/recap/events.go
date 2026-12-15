package recap

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"time"
)

// The local events as the server keeps them, so that the recap's data is
// worked out from the same rows the web app's data tools read
// (tokitoki-nextjs lib/recap/tools.ts): what the server makes of an uploaded
// event (lib/ingest-normalize.ts, lib/ingest.ts) is done here to the queued
// copy instead.
//
//   - Events: the rows of usage_events_view — every AI api_call and
//     file_edit and every editor heartbeat; app time is left out, and tool
//     and prompt events are not rows of it.
//   - Prompts: ai_prompts, one per prompt id, started when its first
//     "prompt" half was recorded.
//   - Tool calls: ai_tool_calls, one per call id, at its first "tool_call"
//     half; a call whose invocation was never recorded has no time and
//     counts nowhere.
//   - First seen: when each project first appeared.
type Events struct {
	Events    []Event
	Prompts   []time.Time
	ToolCalls []ToolCall
	FirstSeen map[string]time.Time
}

// Event is one row of usage_events_view, with the columns the data tools read.
type Event struct {
	At           time.Time
	Project      string
	Language     string
	Provider     string
	SourceType   string
	Client       string
	Model        string
	Session      string
	TotalTokens  int64
	LinesAdded   int64
	LinesRemoved int64
}

// ToolCall is one row of ai_tool_calls: when it was called and its name
// ("server:tool" for an MCP tool).
type ToolCall struct {
	At   time.Time
	Tool string
}

// payload is the part of a queued usage.Entry the server reads.
type payload struct {
	ID           string `json:"id"`
	Provider     string `json:"provider"`
	SourceType   string `json:"source_type"`
	EventKind    string `json:"event_kind"`
	Timestamp    string `json:"timestamp"`
	Project      string `json:"project"`
	Language     string `json:"language"`
	Client       string `json:"client"`
	Model        string `json:"model"`
	SessionID    string `json:"session_id"`
	Entity       string `json:"entity"`
	LinesAdded   int64  `json:"lines_added"`
	LinesRemoved int64  `json:"lines_removed"`
	Files        []struct {
		LinesAdded   int64 `json:"lines_added"`
		LinesRemoved int64 `json:"lines_removed"`
	} `json:"files"`
	Usage struct {
		InputTokens              int64 `json:"input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
		CachedInputTokens        int64 `json:"cached_input_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		ReasoningOutputTokens    int64 `json:"reasoning_output_tokens"`
		TotalTokens              int64 `json:"total_tokens"`
	} `json:"usage"`
	Tool *struct {
		CallID    string `json:"call_id"`
		MCPServer string `json:"mcp_server"`
		Name      string `json:"name"`
	} `json:"tool"`
	Prompt *struct {
		PromptID string `json:"prompt_id"`
	} `json:"prompt"`
}

// Collector builds Events from queued payloads, in the order they are
// handed to it (oldest first).
type Collector struct {
	seen    map[string]bool
	events  []Event
	prompts map[string]time.Time
	calls   map[string]ToolCall
	first   map[string]time.Time
}

func NewCollector() *Collector {
	return &Collector{
		seen:    map[string]bool{},
		prompts: map[string]time.Time{},
		calls:   map[string]ToolCall{},
		first:   map[string]time.Time{},
	}
}

// Add takes one queued payload; one the server would reject is skipped,
// as the server skips it.
func (c *Collector) Add(raw []byte) {
	var p payload
	if err := json.Unmarshal(raw, &p); err != nil {
		return
	}
	id := strings.TrimSpace(p.ID)
	if id == "" || c.seen[id] {
		return
	}
	sourceType := strings.TrimSpace(p.SourceType)
	if sourceType == "" {
		sourceType = "ai"
	}
	if sourceType != "ai" && sourceType != "ide" && sourceType != "app" {
		return
	}
	// App time is not coding time: no row of the view, no project.
	if sourceType == "app" {
		return
	}
	provider := editorSlug(p.Provider)
	if provider == "" {
		return
	}
	kind := ""
	if sourceType == "ai" {
		switch k := strings.TrimSpace(p.EventKind); k {
		case "", "api_call":
			kind = "api_call"
		case "file_edit", "tool_call", "tool_result", "prompt", "prompt_end":
			kind = k
		default:
			return
		}
	}
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(p.Timestamp))
	if err != nil {
		return
	}
	// The server reads the instant through a JavaScript Date: milliseconds.
	at = at.Truncate(time.Millisecond).UTC()
	session := strings.TrimSpace(p.SessionID)
	project := strings.TrimSpace(p.Project)
	if project == "" {
		project = "unknown"
	}

	switch kind {
	case "tool_call", "tool_result":
		if p.Tool == nil || strings.TrimSpace(p.Tool.CallID) == "" || session == "" {
			return
		}
		name := strings.TrimSpace(p.Tool.Name)
		if kind == "tool_call" && name == "" {
			return
		}
		c.seen[id] = true
		c.firstSeen(project, at)
		callID := strings.TrimSpace(p.Tool.CallID)
		if kind == "tool_call" {
			if _, ok := c.calls[callID]; !ok {
				if server := strings.TrimSpace(p.Tool.MCPServer); server != "" {
					name = server + ":" + name
				}
				c.calls[callID] = ToolCall{At: at, Tool: name}
			}
		}
		return
	case "prompt", "prompt_end":
		if p.Prompt == nil || strings.TrimSpace(p.Prompt.PromptID) == "" || session == "" {
			return
		}
		c.seen[id] = true
		c.firstSeen(project, at)
		promptID := strings.TrimSpace(p.Prompt.PromptID)
		if kind == "prompt" {
			if _, ok := c.prompts[promptID]; !ok {
				c.prompts[promptID] = at
			}
		}
		return
	}

	if sourceType == "ide" && strings.TrimSpace(p.Entity) == "" {
		return
	}
	c.seen[id] = true
	c.firstSeen(project, at)
	e := Event{
		At:           at,
		Project:      project,
		Language:     normalizeLanguage(strings.TrimSpace(p.Language)),
		Provider:     provider,
		SourceType:   sourceType,
		Client:       strings.TrimSpace(p.Client),
		LinesAdded:   p.LinesAdded,
		LinesRemoved: p.LinesRemoved,
	}
	if e.LinesAdded <= 0 || e.LinesRemoved <= 0 {
		var added, removed int64
		for _, f := range p.Files {
			added += max(f.LinesAdded, 0)
			removed += max(f.LinesRemoved, 0)
		}
		if e.LinesAdded <= 0 {
			e.LinesAdded = added
		}
		if e.LinesRemoved <= 0 {
			e.LinesRemoved = removed
		}
	}
	// Tokens, the model and the session are the AI detail row's: an editor
	// heartbeat has none.
	if sourceType == "ai" {
		u := p.Usage
		e.TotalTokens = u.TotalTokens
		if e.TotalTokens <= 0 {
			e.TotalTokens = max(u.InputTokens, 0) + max(u.OutputTokens, 0) + max(u.CachedInputTokens, 0) +
				max(u.CacheCreationInputTokens, 0) + max(u.CacheReadInputTokens, 0) + max(u.ReasoningOutputTokens, 0)
		}
		e.Model = strings.TrimSpace(p.Model)
		if session == "" {
			session = "event:" + id
		}
		e.Session = provider + "\x00" + session
	}
	c.events = append(c.events, e)
}

func (c *Collector) firstSeen(project string, at time.Time) {
	if t, ok := c.first[project]; !ok || at.Before(t) {
		c.first[project] = at
	}
}

// Events is everything collected, events in time order.
func (c *Collector) Events() *Events {
	sort.SliceStable(c.events, func(i, j int) bool { return c.events[i].At.Before(c.events[j].At) })
	out := &Events{Events: c.events, FirstSeen: c.first}
	for _, at := range c.prompts {
		out.Prompts = append(out.Prompts, at)
	}
	for _, call := range c.calls {
		out.ToolCalls = append(out.ToolCalls, call)
	}
	return out
}

// normalizeLanguage is lib/ingest-normalize.ts's.
func normalizeLanguage(language string) string {
	if language == "" {
		return "Unknown"
	}
	if language == "C/C++ Header" {
		return "C"
	}
	return language
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// providerAliases and editorSlug are lib/ingest-normalize.ts's: one spelling
// of each editor, whatever it called itself.
var providerAliases = map[string]string{
	"visualstudiocode":         "vscode",
	"visualstudiocodeinsiders": "vscode",
	"vscodeinsiders":           "vscode",
	"intellijidea":             "intellij",
	"nvim":                     "neovim",
}

func editorSlug(name string) string {
	slug := nonSlug.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "")
	if alias, ok := providerAliases[slug]; ok {
		return alias
	}
	return slug
}
