package copilot

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdata"
	"github.com/tokitoki-dev/tokitoki-cli/internal/langdetect"
	"github.com/tokitoki-dev/tokitoki-cli/internal/shellcmd"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

// Each Copilot CLI session keeps a transcript in
// ~/.copilot/session-state/<session>/events.jsonl. The session-store database
// is the source of truth for tokens; the transcript contributes what the
// database lacks: which files were modified and how many lines changed, the
// working directory for sessions missing from the sessions table, the CLI's
// version, the tools the session ran and the prompts it worked on. It also
// records every API call a second time, which is what a session the database
// does not hold is counted from.
//
// One transcript holds everything the session did, a subagent's calls and
// tools included: those lines carry the subagent's agentId on the envelope,
// and belong to the session that launched it.
//
// Everything the transcript contributes is timestamped rather than keyed by
// turn: the transcript's turnId counts agent-loop iterations while the
// database's turn_index counts user messages, so the two numberings never
// align and time is the only shared axis.

// Weights for the paths a session touched, mirroring the other providers:
// writing a file says the most about what is being worked on, reading less,
// and a path merely mentioned in a shell command or search pattern least.
const (
	writeWeight = 4
	readWeight  = 2
	textWeight  = 1
)

type timedChange struct {
	timestamp time.Time
	change    usage.FileChange
}

type timedCandidate struct {
	timestamp time.Time
	candidate langdetect.Candidate
}

// usageRecord is one API call as the transcript recorded it.
type usageRecord struct {
	timestamp time.Time
	model     string
	tokens    usage.TokenUsage
	// turnKey is the store's turn_index for the call: how many prompts the
	// session had taken before the one this call answers.
	turnKey string
	// sourceSession is the session the call was made in, which is not the
	// transcript's own when the transcript was copied from another.
	sourceSession string
	// effort is the reasoning level the call was made at.
	effort string
}

// toolRun is one tool call: where it started and, once it has, how it ended.
type toolRun struct {
	callID    string
	name      string
	mcpServer string
	model     string
	programs  []string
	startedAt time.Time
	endedAt   time.Time
	status    string
}

// promptRun is one prompt the user gave the session.
type promptRun struct {
	id string
	at time.Time
	// turnStartedAt is when the agent took the prompt up; answeredAt is when
	// it last replied without asking for a tool, which is a turn's last word.
	turnStartedAt time.Time
	answeredAt    time.Time
	endedAt       time.Time
	outcome       string
	firstTokenMS  *int64
}

type sessionContext struct {
	path    string
	version string
	cwd     string
	gitRoot string

	records []usageRecord
	tools   []*toolRun
	prompts []*promptRun

	changes    []timedChange
	candidates []timedCandidate
	// shutdownChanges holds the session summary's modified files, used only
	// for paths no tool telemetry already reported.
	shutdownChanges []usage.FileChange
}

func (c *sessionContext) projectDir() string {
	if c == nil {
		return ""
	}
	if c.gitRoot != "" {
		return c.gitRoot
	}
	return c.cwd
}

func (c *sessionContext) addCandidate(timestamp time.Time, candidate langdetect.Candidate) {
	c.candidates = append(c.candidates, timedCandidate{timestamp: timestamp, candidate: candidate})
}

// loadSessionContexts parses the session transcripts under the given
// session-state directories. A transcript the filter rejects is skipped — the
// usage entries it would have enriched are already ingested — unless its
// session is in wanted: the store has new rows for it, and they need what the
// transcript says about the session. The filter is asked about every
// transcript regardless, since asking is also how its state gets recorded.
func loadSessionContexts(stateDirs []string, filter usage.FileFilter, wanted map[string]bool) map[string]*sessionContext {
	contexts := make(map[string]*sessionContext)
	for _, dir := range stateDirs {
		sessions, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, session := range sessions {
			if !session.IsDir() {
				continue
			}
			path := filepath.Join(dir, session.Name(), "events.jsonl")
			changed := filter == nil || filter(path)
			if !changed && !wanted[session.Name()] {
				continue
			}
			context := parseSessionEvents(path)
			if context == nil {
				continue
			}
			contexts[session.Name()] = context
		}
	}
	return contexts
}

func parseSessionEvents(path string) *sessionContext {
	lines, err := agentdata.ReadJSONLines(path)
	if err != nil || len(lines) == 0 {
		return nil
	}

	context := &sessionContext{path: path}
	// tool.execution_start carries the tool name and arguments;
	// tool.execution_complete carries the telemetry. The call id joins them.
	toolNames := make(map[string]string)
	runs := make(map[string]*toolRun)
	// turn counts the prompts taken so far, from zero: the store's
	// turn_index. prompt is the one being worked on.
	turn := -1
	var prompt *promptRun

	for _, line := range lines {
		record := line.Value
		data := agentdata.ObjectAt(record["data"])
		if data == nil {
			continue
		}
		timestamp, _ := agentdata.ParseTimestamp(record["timestamp"])
		// A subagent's lines carry its id; the session's own carry none.
		main := agentdata.StringField(record, "agentId") == ""
		switch agentdata.StringField(record, "type") {
		case "session.start":
			handleSessionStart(data, context)
		case "tool.execution_start":
			handleToolStart(data, timestamp, context, toolNames)
			context.startTool(data, timestamp, runs)
		case "tool.execution_complete":
			handleToolComplete(data, timestamp, context, toolNames)
			context.completeTool(data, timestamp, runs)
		case "session.shutdown":
			handleShutdown(data, context)

		case "user.message":
			// The task a subagent is handed is a user message too, and part
			// of the prompt that launched it.
			if !main || strings.HasPrefix(agentdata.StringField(data, "source"), "agent-") {
				continue
			}
			turn++
			prompt = &promptRun{
				id: agentdata.FirstNonEmpty(agentdata.StringField(data, "messageId"), agentdata.StringField(record, "id")),
				at: timestamp,
			}
			context.prompts = append(context.prompts, prompt)
		case "assistant.turn_start":
			if main && prompt != nil && prompt.turnStartedAt.IsZero() {
				prompt.turnStartedAt = timestamp
			}
		case "session.usage_record":
			used := agentdata.ObjectAt(data["usage"])
			context.addRecord(used, timestamp, turn, agentdata.StringField(used, "reasoningEffort"))
			if main && prompt != nil {
				prompt.sawFirstToken(used)
			}
		case "session.compaction_complete":
			// A compaction's call has no usage record of its own; what it
			// used is reported here.
			// Its level stands beside the counters, not among them.
			context.addRecord(agentdata.ObjectAt(data["compactionTokensUsed"]), timestamp, turn, agentdata.StringField(data, "reasoningEffort"))
		case "assistant.message":
			if !main || prompt == nil {
				continue
			}
			// A reply that asks for tools is not the last; whatever said the
			// prompt had ended is overtaken by it.
			prompt.answeredAt, prompt.endedAt, prompt.outcome = time.Time{}, time.Time{}, ""
			if len(agentdata.ArrayAt(data["toolRequests"])) == 0 {
				prompt.answeredAt = timestamp
			}
		case "assistant.turn_end":
			if main && prompt != nil && !prompt.answeredAt.IsZero() {
				prompt.endedAt, prompt.outcome = timestamp, usage.PromptCompleted
			}
		case "abort":
			if prompt != nil {
				prompt.endedAt, prompt.outcome = timestamp, usage.PromptAborted
			}
		case "session.error":
			if prompt != nil {
				prompt.endedAt, prompt.outcome = timestamp, usage.PromptFailed
			}
		}
	}
	return context
}

// addRecord keeps one API call's usage. used holds the counters either as a
// usage record or as a compaction's summary spells them, which is the same;
// effort is the reasoning level the event names for the call.
func (c *sessionContext) addRecord(used map[string]any, timestamp time.Time, turn int, effort string) {
	if used == nil || timestamp.IsZero() {
		return
	}
	tokens := normalizeStoreTokens(
		int64(agentdata.UintField(used, "inputTokens")),
		int64(agentdata.UintField(used, "outputTokens")),
		int64(agentdata.UintField(used, "cacheReadTokens")),
		int64(agentdata.UintField(used, "cacheWriteTokens")),
		int64(agentdata.UintField(used, "reasoningTokens")),
		"",
	)
	if !nonZeroTokens(tokens) {
		return
	}
	turnKey := ""
	if turn >= 0 {
		turnKey = strconv.Itoa(turn)
	}
	c.records = append(c.records, usageRecord{
		timestamp:     timestamp,
		model:         strings.TrimSpace(agentdata.StringField(used, "model")),
		tokens:        tokens,
		turnKey:       turnKey,
		sourceSession: agentdata.StringField(agentdata.ObjectAt(used["accounting"]), "sourceSessionId"),
		effort:        usage.NormalizeEffort(effort),
	})
}

// sawFirstToken times the prompt's first token from its first call: how long
// the agent took to start the turn, plus how long that call took to answer.
func (p *promptRun) sawFirstToken(used map[string]any) {
	if p.firstTokenMS != nil {
		return
	}
	wait := agentdata.UintValue(used["timeToFirstTokenMs"])
	if wait == 0 {
		return
	}
	ms := int64(wait)
	if !p.turnStartedAt.IsZero() && p.turnStartedAt.After(p.at) {
		ms += p.turnStartedAt.Sub(p.at).Milliseconds()
	}
	p.firstTokenMS = &ms
}

func (c *sessionContext) startTool(data map[string]any, timestamp time.Time, runs map[string]*toolRun) {
	callID := agentdata.StringField(data, "toolCallId")
	name := agentdata.FirstStringField(data, "toolName", "name")
	if callID == "" || name == "" || runs[callID] != nil {
		return
	}
	run := &toolRun{
		callID:    callID,
		name:      agentdata.FirstNonEmpty(agentdata.StringField(data, "mcpToolName"), name),
		mcpServer: agentdata.StringField(data, "mcpServerName"),
		model:     agentdata.StringField(data, "model"),
		startedAt: timestamp,
	}
	switch name {
	case "powershell", "bash", "shell":
		run.programs = shellcmd.Programs(agentdata.StringField(agentdata.ObjectAt(data["arguments"]), "command"))
	}
	runs[callID] = run
	c.tools = append(c.tools, run)
}

// completeTool records how a call ended. A shell command that ran and exited
// non-zero is a success to the CLI — the tool worked — but the command
// failed, and that is what a tool's status means everywhere else.
func (c *sessionContext) completeTool(data map[string]any, timestamp time.Time, runs map[string]*toolRun) {
	run := runs[agentdata.StringField(data, "toolCallId")]
	if run == nil || run.status != "" {
		return
	}
	run.endedAt = timestamp
	run.status = usage.ToolStatusOK
	if success, ok := data["success"].(bool); ok && !success {
		run.status = usage.ToolStatusError
	}
	if exit, ok := agentdata.ObjectAt(data["shellExecution"])["exitCode"]; ok && exit != nil && fmt.Sprint(exit) != "0" {
		run.status = usage.ToolStatusError
	}
}

// transcriptEvents returns the API calls the transcripts record and the
// store does not. A record is left out when:
//
//   - it was made in another session whose own transcript is on disk: a
//     transcript copied from another carries that one's records, and they
//     are counted where they were made. A subagent's records name a session
//     too, but one that has no transcript — they exist only here;
//   - the store holds the same call, under any session;
//   - the store has already begun recording this session. From its first row
//     on, the store is the session's record: a later call it lacks is one it
//     is about to write, and counting it here first would count it twice —
//     the store stamps its row a millisecond or so after the transcript
//     stamps the record, and the time is part of the id.
//
// What is left is keyed the way a store row is.
func transcriptEvents(contexts map[string]*sessionContext, recorded fingerprintSet, stateDirs []string) []storeEvent {
	sessionIDs := make([]string, 0, len(contexts))
	for sessionID := range contexts {
		sessionIDs = append(sessionIDs, sessionID)
	}
	sort.Strings(sessionIDs)
	storeBegan := recorded.firstSeen()

	events := make([]storeEvent, 0)
	for _, sessionID := range sessionIDs {
		began, known := storeBegan[sessionID]
		for _, record := range contexts[sessionID].records {
			if record.sourceSession != "" && record.sourceSession != sessionID && hasTranscript(stateDirs, record.sourceSession) {
				continue
			}
			if row := recorded.claim("", record.model, record.tokens, record.timestamp); row != nil {
				// The store leaves the level off some rows — a compaction's
				// — that the transcript names it for.
				if row.effort == "" {
					row.effort = record.effort
				}
				continue
			}
			if known && record.timestamp.After(began) {
				continue
			}
			events = append(events, storeEvent{
				sessionID: sessionID,
				turnKey:   record.turnKey,
				model:     record.model,
				timestamp: record.timestamp,
				tokens:    record.tokens,
				effort:    record.effort,
			})
		}
	}
	return events
}

func hasTranscript(stateDirs []string, sessionID string) bool {
	for _, dir := range stateDirs {
		if _, err := os.Stat(filepath.Join(dir, sessionID, "events.jsonl")); err == nil {
			return true
		}
	}
	return false
}

// sessionEventEntries turns each transcript's tools and prompts into events.
// Both carry no tokens and no lines — the calls already do — and never
// anything the user typed.
func sessionEventEntries(contexts map[string]*sessionContext, sessions map[string]storeSession) []usage.Entry {
	entries := make([]usage.Entry, 0)
	for sessionID, context := range contexts {
		project, projectPath := sessionProject(sessions[sessionID], context)
		event := func(kind, id string, at time.Time) usage.Entry {
			entry := usageprovider.BaseEntry(usage.ProviderCopilot, at, project, projectPath, sessionID, "", "GitHub Copilot CLI", usage.TokenUsage{})
			entry.EventKind = kind
			entry.ID = usageprovider.EventID(usage.ProviderCopilot, kind, sessionID, id)
			entry.SourceFile = context.path
			entry.ProviderVersion = context.version
			return entry
		}

		for _, run := range context.tools {
			call := event(usage.EventKindToolCall, run.callID, run.startedAt)
			call.Model = run.model
			call.Tool = &usage.ToolCall{CallID: run.callID, MCPServer: run.mcpServer, Name: run.name, Programs: run.programs}
			entries = append(entries, call)
			if run.status == "" {
				continue
			}
			result := event(usage.EventKindToolResult, run.callID, run.endedAt)
			result.Tool = &usage.ToolCall{CallID: run.callID, Status: run.status}
			entries = append(entries, result)
		}

		for _, prompt := range context.prompts {
			if prompt.id == "" {
				continue
			}
			start := event(usage.EventKindPrompt, prompt.id, prompt.at)
			start.Prompt = &usage.PromptTurn{PromptID: prompt.id}
			entries = append(entries, start)
			// A prompt nothing ended is still running, or its process died;
			// either way nothing says how it ended.
			if prompt.outcome == "" {
				continue
			}
			end := event(usage.EventKindPromptEnd, prompt.id, prompt.endedAt)
			end.Prompt = &usage.PromptTurn{PromptID: prompt.id, Outcome: prompt.outcome, FirstTokenMS: prompt.firstTokenMS}
			if duration := prompt.endedAt.Sub(prompt.at).Milliseconds(); duration >= 0 {
				end.Prompt.DurationMS = &duration
			}
			entries = append(entries, end)
		}
	}
	return entries
}

func handleSessionStart(data map[string]any, context *sessionContext) {
	context.version = agentdata.FirstNonEmpty(agentdata.StringField(data, "copilotVersion"), context.version)
	block := agentdata.ObjectAt(data["context"])
	if block == nil {
		return
	}
	context.cwd = agentdata.FirstNonEmpty(agentdata.StringField(block, "cwd"), context.cwd)
	context.gitRoot = agentdata.FirstNonEmpty(agentdata.StringField(block, "gitRoot"), context.gitRoot)
}

func handleToolStart(data map[string]any, timestamp time.Time, context *sessionContext, toolNames map[string]string) {
	callID := agentdata.StringField(data, "toolCallId")
	name := agentdata.FirstStringField(data, "toolName", "name")
	if callID != "" && name != "" {
		toolNames[callID] = name
	}
	for _, candidate := range argumentCandidates(agentdata.ObjectAt(data["arguments"]), context.cwd) {
		context.addCandidate(timestamp, candidate)
	}
}

// argumentCandidates extracts language evidence from a tool's arguments: the
// file a read names outright, or the paths a command or pattern mentions.
func argumentCandidates(arguments map[string]any, cwd string) []langdetect.Candidate {
	if arguments == nil {
		return nil
	}
	candidates := make([]langdetect.Candidate, 0)
	if path := agentdata.StringField(arguments, "path"); path != "" {
		candidates = append(candidates, langdetect.Candidate{Path: usage.ResolvePath(cwd, path), Weight: readWeight})
	}
	for _, value := range agentdata.ArrayAt(arguments["paths"]) {
		if path := agentdata.StringValue(value); path != "" {
			candidates = append(candidates, langdetect.Candidate{Path: usage.ResolvePath(cwd, path), Weight: readWeight})
		}
	}
	for _, key := range []string{"command", "pattern", "query"} {
		for _, path := range langdetect.PathsFromText(agentdata.StringField(arguments, key)) {
			candidates = append(candidates, langdetect.Candidate{Path: path, Weight: textWeight})
		}
	}
	return candidates
}

func handleToolComplete(data map[string]any, timestamp time.Time, context *sessionContext, toolNames map[string]string) {
	if success, ok := data["success"].(bool); ok && !success {
		return
	}
	callID := agentdata.StringField(data, "toolCallId")
	tool := agentdata.FirstStringField(data, "toolName", "name")
	if tool == "" {
		tool = toolNames[callID]
	}

	telemetry := toolTelemetry(data)
	if telemetry == nil || !hasWriteSignals(tool, telemetry) {
		return
	}
	paths := telemetryFilePaths(telemetry)
	if len(paths) == 0 {
		return
	}
	blocks := telemetryCodeBlocks(telemetry, len(paths))
	for i, path := range paths {
		if !trackablePath(path) {
			continue
		}
		change := usage.FileChange{Path: usage.ResolvePath(context.cwd, path)}
		if blocks != nil {
			change.LinesAdded = blocks[i].added
			change.LinesRemoved = blocks[i].removed
		}
		context.changes = append(context.changes, timedChange{timestamp: timestamp, change: change})
		context.addCandidate(timestamp, langdetect.Candidate{Path: change.Path, Weight: writeWeight})
	}
}

// handleShutdown records the session summary's code changes so files that no
// tool telemetry reported still surface, on CLI versions without it.
func handleShutdown(data map[string]any, context *sessionContext) {
	changes := agentdata.ObjectAt(data["codeChanges"])
	if changes == nil {
		return
	}
	files := stringValues(changes["filesModified"])
	added := agentdata.UintField(changes, "linesAdded")
	removed := agentdata.UintField(changes, "linesRemoved")
	for _, path := range files {
		if !trackablePath(path) {
			continue
		}
		change := usage.FileChange{Path: usage.ResolvePath(context.cwd, path)}
		// The summary totals are per session, not per file; they are only
		// attributable when a single file changed.
		if len(files) == 1 {
			change.LinesAdded = added
			change.LinesRemoved = removed
		}
		context.shutdownChanges = append(context.shutdownChanges, change)
	}
}

// toolTelemetry finds the telemetry block, which moved between CLI versions:
// toolTelemetry, then toolResultTelemetry, then result.toolTelemetry.
func toolTelemetry(data map[string]any) map[string]any {
	if telemetry := agentdata.ObjectAt(data["toolTelemetry"]); telemetry != nil {
		return telemetry
	}
	if telemetry := agentdata.ObjectAt(data["toolResultTelemetry"]); telemetry != nil {
		return telemetry
	}
	return agentdata.ObjectAt(agentdata.ObjectAt(data["result"])["toolTelemetry"])
}

func hasWriteSignals(tool string, telemetry map[string]any) bool {
	switch tool {
	case "write", "edit", "apply_patch", "str_replace_editor", "create":
		return true
	}
	metrics := agentdata.ObjectAt(telemetry["metrics"])
	if metrics != nil && (metrics["linesAdded"] != nil || metrics["linesRemoved"] != nil) {
		return true
	}
	restricted := agentdata.ObjectAt(telemetry["restrictedProperties"])
	return len(stringValues(restricted["addedPaths"])) > 0 ||
		len(stringValues(restricted["deletedPaths"])) > 0
}

func telemetryFilePaths(telemetry map[string]any) []string {
	restricted := agentdata.ObjectAt(telemetry["restrictedProperties"])
	if restricted == nil {
		return nil
	}
	paths := stringValues(restricted["filePaths"])
	if len(paths) == 0 {
		paths = append(paths, stringValues(restricted["addedPaths"])...)
		paths = append(paths, stringValues(restricted["deletedPaths"])...)
	}
	return agentdata.UniqueStrings(paths)
}

type lineCounts struct {
	added   uint64
	removed uint64
}

// telemetryCodeBlocks aligns per-file line counts with the file list. The
// codeBlocks array matches when the tool reported one block per file; the
// flat metrics only apply when a single file changed.
func telemetryCodeBlocks(telemetry map[string]any, pathCount int) []lineCounts {
	blocks := arrayValues(agentdata.ObjectAt(telemetry["properties"])["codeBlocks"])
	if len(blocks) == pathCount {
		counts := make([]lineCounts, 0, len(blocks))
		for _, block := range blocks {
			counts = append(counts, lineCounts{
				added:   agentdata.UintField(agentdata.ObjectAt(block), "linesAdded"),
				removed: agentdata.UintField(agentdata.ObjectAt(block), "linesRemoved"),
			})
		}
		return counts
	}
	metrics := agentdata.ObjectAt(telemetry["metrics"])
	if pathCount == 1 && metrics != nil && (metrics["linesAdded"] != nil || metrics["linesRemoved"] != nil) {
		return []lineCounts{{
			added:   agentdata.UintField(metrics, "linesAdded"),
			removed: agentdata.UintField(metrics, "linesRemoved"),
		}}
	}
	return nil
}

// trackablePath rejects the CLI's own bookkeeping files, like the plan.md it
// writes under its session-state directory.
func trackablePath(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	return !strings.Contains(filepath.ToSlash(path), ".copilot/session-state/")
}

// stringValues decodes a value that is either a JSON array of strings or a
// string holding an encoded JSON array, which is how telemetry properties
// arrive.
func stringValues(value any) []string {
	values := make([]string, 0)
	for _, entry := range arrayValues(value) {
		if text := agentdata.StringValue(entry); text != "" {
			values = append(values, text)
		}
	}
	return values
}

func arrayValues(value any) []any {
	switch typed := value.(type) {
	case []any:
		return typed
	case string:
		var decoded []any
		if err := json.Unmarshal([]byte(typed), &decoded); err != nil {
			return nil
		}
		return decoded
	default:
		return nil
	}
}
