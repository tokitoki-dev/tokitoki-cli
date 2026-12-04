package antigravity

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/langdetect"
	"github.com/tokitoki-dev/tokitoki-cli/internal/shellcmd"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

// What a conversation yields:
//
//   - an api_call for every request to the model that used tokens — one per
//     reply step, one per request that was retried before it, and one per
//     request the database lists that left no step behind;
//   - a tool_call and, once it has ended, a tool_result for every tool step;
//   - a file_edit for every tool step that changed a file;
//   - a prompt for every prompt step and, once the model has answered it, a
//     prompt_end.
//
// Events are keyed by the ids Antigravity itself gave: the model's response
// id, the tool call id, the id shared by the steps of one prompt. A copy of
// a conversation — the backup directory holds them — therefore yields the
// same events, and the store keeps one of each.

// session is the session a conversation's events are reported under: its
// own, or for a subagent the one that launched it — a subagent's work is
// part of the prompt that asked for it.
func (c *conversation) session() string {
	if c.parent != "" {
		return c.parent
	}
	return c.id
}

func (c *conversation) entries() []usage.Entry {
	projectPath, project, ok := usage.ProjectFromCWD(c.workspace)
	if !ok {
		projectPath, project = "", usage.UnknownProject
	}
	models := c.models()
	event := func(kind string, at time.Time, model string) usage.Entry {
		entry := usageprovider.BaseEntry(usage.ProviderAntigravity, at, project, projectPath, c.session(), model, c.client, usage.TokenUsage{})
		entry.EventKind = kind
		entry.SourceFile = c.path
		return entry
	}

	entries := make([]usage.Entry, 0, len(c.steps)*2)
	entries = append(entries, c.calls(event, models)...)
	entries = append(entries, c.tools(event, models)...)
	entries = append(entries, c.prompts(event)...)
	return entries
}

type eventFunc func(kind string, at time.Time, model string) usage.Entry

// modelNames resolves the model of a step: by the request that produced the
// step, or else by the model's number, which the same conversation names
// elsewhere.
type modelNames struct {
	byStep map[uint64]string
	byID   map[uint64]string
	// effortByStep is the thinking level of the request behind a step.
	effortByStep map[uint64]string
}

func (c *conversation) models() modelNames {
	names := modelNames{byStep: make(map[uint64]string), byID: make(map[uint64]string), effortByStep: make(map[uint64]string)}
	for _, req := range c.requests {
		for _, index := range req.steps {
			if req.effort != "" {
				names.effortByStep[index] = req.effort
			}
		}
		if req.model == "" {
			continue
		}
		for _, index := range req.steps {
			names.byStep[index] = req.model
		}
		if req.modelID != 0 {
			names.byID[req.modelID] = req.model
		}
	}
	return names
}

func (m modelNames) of(s step) string {
	if name := m.byStep[uint64(s.index)]; name != "" {
		return name
	}
	id := s.modelID
	if id == 0 {
		id = s.usage.uint(1)
	}
	return m.named(id)
}

// named is the name of a model known only by number. A number nothing in
// the conversation names is reported as the number: a wrong guess would price
// the tokens as some other model's.
func (m modelNames) named(id uint64) string {
	if name := m.byID[id]; name != "" {
		return name
	}
	if id == 0 {
		return ""
	}
	return fmt.Sprintf("antigravity-model-%d", id)
}

// tokens reads a usage message: 2 is the input not read from cache, 5 the
// input read from cache and 4 the input written to it; 3 is everything the
// model produced, of which 9 was reasoning; 10 is the visible part alone.
func tokens(spent message) usage.TokenUsage {
	reasoning := spent.uint(9)
	output := spent.uint(3)
	switch {
	case output >= reasoning:
		output -= reasoning
	default:
		// A total smaller than its own reasoning is not a total; the
		// visible count is then the only statement of the output there is.
		output = spent.uint(10)
	}
	if visible := spent.uint(10); visible > output {
		output = visible
	}
	result := usage.TokenUsage{
		InputTokens:              spent.uint(2),
		OutputTokens:             output,
		CacheCreationInputTokens: spent.uint(4),
		CacheReadInputTokens:     spent.uint(5),
		ReasoningOutputTokens:    reasoning,
	}
	result.TotalTokens = usageprovider.TotalUsage(result)
	return result
}

// responseID is the id the model's API gave a request. The message carries
// it up to three times, under 11, 12 and 7.
func responseID(spent message) string {
	return firstText(spent.text(11), spent.text(12), spent.text(7))
}

func (c *conversation) calls(event eventFunc, models modelNames) []usage.Entry {
	entries := make([]usage.Entry, 0)
	seen := make(map[string]bool)
	counted := make(map[uint64]bool)

	add := func(spent message, at time.Time, model, effort string, fallback ...string) bool {
		used := tokens(spent)
		if !usageprovider.NonZero(used) || at.IsZero() {
			return false
		}
		id := responseID(spent)
		if id != "" {
			if seen[id] {
				return false
			}
			seen[id] = true
		}
		entry := event(usage.EventKindAPICall, at, model)
		entry.Usage = used
		entry.ReasoningEffort = effort
		if id != "" {
			entry.ID = usageprovider.EventID(usage.ProviderAntigravity, "response", id)
		} else {
			entry.ID = usageprovider.EventID(usage.ProviderAntigravity, append([]string{"call", c.id}, fallback...)...)
		}
		entries = append(entries, entry)
		return true
	}

	for _, s := range c.steps {
		// A step still being written has not said its last word on what it
		// used, and the store keeps the first figure it is given.
		if len(s.usage) == 0 || !s.over() {
			continue
		}
		at := s.finished
		if at.IsZero() {
			at = s.created
		}
		model, effort := models.of(s), models.effortByStep[uint64(s.index)]
		if add(s.usage, at, model, effort, "step", strconv.FormatInt(s.index, 10)) {
			counted[uint64(s.index)] = true
		}
		// The requests retried before this one used tokens too. The list
		// may repeat the request that succeeded; its response id, already
		// seen, drops it.
		for n, retry := range s.retries {
			if responseID(retry) == "" && tokens(retry) == tokens(s.usage) {
				continue
			}
			add(retry, s.created, model, effort, "step", strconv.FormatInt(s.index, 10), "retry", strconv.Itoa(n))
		}
	}

	// A request that left no step behind — one made to summarize the
	// conversation, say — is known only from the list of requests.
	for _, req := range c.requests {
		if len(req.usage) == 0 {
			continue
		}
		if responseID(req.usage) == "" && c.anyCounted(req.steps, counted) {
			continue
		}
		model := req.model
		if model == "" {
			model = models.named(req.modelID)
		}
		add(req.usage, c.requestTime(req), model, req.effort, "request", strconv.FormatInt(req.index, 10))
	}
	return entries
}

func (c *conversation) anyCounted(steps []uint64, counted map[uint64]bool) bool {
	for _, index := range steps {
		if counted[index] {
			return true
		}
	}
	return false
}

// requestTime is when a request was made: the time it records, or else the
// time its last step ended, or else when the conversation began. A request
// that offers none of them has no place in time and is not reported.
func (c *conversation) requestTime(req request) time.Time {
	if !req.at.IsZero() {
		return req.at
	}
	var latest time.Time
	for _, index := range req.steps {
		for _, s := range c.steps {
			if uint64(s.index) != index {
				continue
			}
			for _, at := range []time.Time{s.finished, s.created} {
				if at.After(latest) {
					latest = at
				}
			}
		}
	}
	if !latest.IsZero() {
		return latest
	}
	return c.created
}

// Any type names of the tool results read below.
const (
	resultFileEdit   = "exa.cortex.core.tools.FileEdit"
	resultRunCommand = "exa.cortex.core.tools.RunCommand"
)

// result returns what a tool step's payload says the tool did: the name of
// the result's type and the result. The payload keeps the call under 140:
// the arguments under 1, and under 2 the outcome, whose 6 is a
// google.protobuf.Any — a type URL under 1, the value under 2.
func (s step) result() (string, message) {
	packed := s.payload.sub(140).sub(2).sub(6)
	name := packed.text(1)
	if cut := strings.LastIndex(name, "/"); cut >= 0 {
		name = name[cut+1:]
	}
	return name, packed.sub(2)
}

func (c *conversation) tools(event eventFunc, models modelNames) []usage.Entry {
	entries := make([]usage.Entry, 0)
	for _, s := range c.steps {
		if s.kind != stepTool || s.callID == "" || s.tool == "" || s.created.IsZero() {
			continue
		}
		model := models.of(s)
		call := event(usage.EventKindToolCall, s.created, model)
		call.ID = usageprovider.EventID(usage.ProviderAntigravity, usage.EventKindToolCall, s.callID)
		call.Tool = &usage.ToolCall{CallID: s.callID, Name: s.tool, Programs: programs(s.arguments)}
		entries = append(entries, call)

		if s.status != statusDone && s.status != statusError {
			continue
		}
		ended := s.finished
		if ended.IsZero() {
			ended = s.created
		}
		kind, value := s.result()
		status := usage.ToolStatusOK
		// A command that ran and exited non-zero is a step that is done:
		// the failure is in its exit code, 1, which is left out when zero.
		if s.status == statusError || (kind == resultRunCommand && value.uint(1) != 0) {
			status = usage.ToolStatusError
		}
		result := event(usage.EventKindToolResult, ended, "")
		result.ID = usageprovider.EventID(usage.ProviderAntigravity, usage.EventKindToolResult, s.callID)
		result.Tool = &usage.ToolCall{CallID: s.callID, Status: status}
		entries = append(entries, result)

		// A file edit's result names the file under 2.
		if kind != resultFileEdit || s.status != statusDone {
			continue
		}
		path := filepath.FromSlash(strings.TrimSpace(value.text(2)))
		if path == "" {
			continue
		}
		added, removed := editedLines(value)
		edit := event(usage.EventKindFileEdit, ended, model)
		edit.ID = usageprovider.EventID(usage.ProviderAntigravity, "edit", s.callID)
		edit.ApplyFileChange(usage.FileChange{
			Path:         path,
			LinesAdded:   added,
			LinesRemoved: removed,
		})
		edit.Language = usage.NormalizeLanguage(langdetect.FromPath(path))
		entries = append(entries, edit)
	}
	return entries
}

// Kinds of line in a file edit's diff.
const (
	lineAdded   = 1
	lineRemoved = 2
)

// editedLines counts the lines a file edit added and removed. The result
// keeps the diff under 3 — blocks under 3, and in each block a line under 3:
// its text under 1 and its kind under 2 — and its own count under 4: added
// under 1, removed under 2.
//
// The diff is counted rather than the count trusted, because the count is one
// too many for a file that ends in a newline: Antigravity splits the text on
// newlines and counts the empty piece after the last one as a line. That piece
// is the diff's last line, and it is not a line of the file.
func editedLines(value message) (added, removed uint64) {
	type line struct {
		kind  uint64
		empty bool
	}
	lines := make([]line, 0)
	value.sub(3).each(3, func(block []byte) {
		hunk, ok := decode(block)
		if !ok {
			return
		}
		hunk.each(3, func(data []byte) {
			if l, ok := decode(data); ok {
				lines = append(lines, line{kind: l.uint(2), empty: len(l.raw(1)) == 0})
			}
		})
	})
	if len(lines) == 0 {
		return value.sub(4).uint(1), value.sub(4).uint(2)
	}
	if lines[len(lines)-1].empty {
		lines = lines[:len(lines)-1]
	}
	for _, l := range lines {
		switch l.kind {
		case lineAdded:
			added++
		case lineRemoved:
			removed++
		}
	}
	return added, removed
}

// programs names the programs a shell tool ran. The arguments are JSON; a
// command line is under CommandLine, whatever the tool is called. Only the
// program names leave here, never the command.
func programs(arguments string) []string {
	if !strings.Contains(arguments, "CommandLine") {
		return nil
	}
	var args struct {
		CommandLine string `json:"CommandLine"`
	}
	if json.Unmarshal([]byte(arguments), &args) != nil || strings.TrimSpace(args.CommandLine) == "" {
		return nil
	}
	return shellcmd.Programs(args.CommandLine)
}

func (c *conversation) prompts(event eventFunc) []usage.Entry {
	entries := make([]usage.Entry, 0)
	opened := make(map[string]bool)
	for at, s := range c.steps {
		if s.turn == "" || opened[s.turn] {
			continue
		}
		// The first step carrying a turn's id is what set the turn off: what
		// a person typed, or a notice from the system — a command left
		// running in the background has ended — that the model then answers
		// unprompted. A subagent's conversation opens with a notice too, the
		// task it was handed; that is part of the prompt that launched it.
		opened[s.turn] = true
		origin := ""
		switch {
		case s.kind == stepPrompt:
			origin = "human"
		case s.kind == stepNotice && c.parent == "":
			origin = "task_notification"
		}
		if origin == "" || s.created.IsZero() {
			continue
		}
		start := event(usage.EventKindPrompt, s.created, "")
		start.ID = usageprovider.EventID(usage.ProviderAntigravity, usage.EventKindPrompt, s.turn)
		start.Prompt = &usage.PromptTurn{PromptID: s.turn, Origin: origin}
		entries = append(entries, start)

		// The steps answering the prompt carry its id. The answer is over
		// when the last of them is a reply that asks for no tool, or a
		// reply that failed; until then nothing says how the prompt ended.
		var first, last *step
		for i := at + 1; i < len(c.steps); i++ {
			if c.steps[i].turn != s.turn {
				continue
			}
			if first == nil && c.steps[i].kind == stepResponse {
				first = &c.steps[i]
			}
			last = &c.steps[i]
		}
		if last == nil || last.kind != stepResponse {
			continue
		}
		outcome := ""
		switch {
		case last.status == statusError:
			outcome = usage.PromptFailed
		case last.status == statusDone && !last.asksForTool():
			outcome = usage.PromptCompleted
		}
		ended := last.finished
		if outcome == "" || ended.IsZero() {
			continue
		}
		end := event(usage.EventKindPromptEnd, ended, "")
		end.ID = usageprovider.EventID(usage.ProviderAntigravity, usage.EventKindPromptEnd, s.turn)
		end.Prompt = &usage.PromptTurn{PromptID: s.turn, Outcome: outcome}
		if duration := ended.Sub(s.created).Milliseconds(); duration >= 0 {
			end.Prompt.DurationMS = &duration
		}
		if first != nil && !first.started.IsZero() {
			if wait := first.started.Sub(s.created).Milliseconds(); wait >= 0 {
				end.Prompt.FirstTokenMS = &wait
			}
		}
		entries = append(entries, end)
	}
	return entries
}

// asksForTool reports whether a reply ends by calling a tool: its payload
// keeps the reply under 20, and each tool call the reply makes under 7.
func (s step) asksForTool() bool {
	return s.payload.sub(20).has(7)
}
