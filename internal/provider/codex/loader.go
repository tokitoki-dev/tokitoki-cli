package codex

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/langdetect"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

var ErrNoDataDirs = errors.New("no valid Codex data directories found")

// recordSettle is how long a token_usage_record at the end of a file waits
// for its token_count before it is billed from the record itself. Codex writes
// the two a few milliseconds apart, so a record still alone after this long
// belongs to a process that died before writing the rest.
const recordSettle = 2 * time.Minute

// recordRecheck is how long after its last write a session file is re-read on
// every scan even though it has not changed, so that a record left waiting at
// its end is seen again once recordSettle has passed. It spans several scan
// intervals.
const recordRecheck = 30 * time.Minute

// now is the clock, replaceable in tests.
var now = time.Now

type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type sessionMetaPayload struct {
	ID         string `json:"id"`
	CWD        string `json:"cwd"`
	Originator string `json:"originator"`
	CLIVersion string `json:"cli_version"`
	// "vscode", "cli", or for a thread another thread spawned,
	// {"subagent": {...}}. Raw: only that last shape is read.
	Source json.RawMessage `json:"source"`
}

type turnContextPayload struct {
	CWD   string `json:"cwd"`
	Model string `json:"model"`
	// Effort is the reasoning level the turn's requests are made at. Absent
	// from rollouts written before the CLI recorded it.
	Effort *string `json:"effort"`
}

type eventPayload struct {
	Type    string `json:"type"`
	CallID  string `json:"call_id"`
	Success *bool  `json:"success"`
	// item_completed only. Raw: items are every kind of thing a turn
	// produces, and only the tool kinds are read.
	Item json.RawMessage `json:"item"`
	// task_started, task_complete and turn_aborted.
	TurnID string `json:"turn_id"`
	// task_complete and turn_aborted: codex's own timings for the turn.
	// Floats, though codex writes whole numbers: a fraction must not fail
	// the decode of the line.
	DurationMS   *float64 `json:"duration_ms"`
	FirstTokenMS *float64 `json:"time_to_first_token_ms"`
	// task_complete: set when the turn ended on an error.
	Error json.RawMessage `json:"error"`
	Info  struct {
		LastTokenUsage  *tokenUsagePayload `json:"last_token_usage"`
		TotalTokenUsage *tokenUsagePayload `json:"total_token_usage"`
		// IncludesReasoning is codex saying outright whether output_tokens
		// already counts the reasoning tokens. Older rollouts do not say.
		IncludesReasoning *bool `json:"last_usage_includes_reasoning"`
	} `json:"info"`
}

type tokenUsagePayload struct {
	InputTokens           uint64 `json:"input_tokens"`
	CachedInputTokens     uint64 `json:"cached_input_tokens"`
	CacheWriteInputTokens uint64 `json:"cache_write_input_tokens"`
	OutputTokens          uint64 `json:"output_tokens"`
	ReasoningOutputTokens uint64 `json:"reasoning_output_tokens"`
	TotalTokens           uint64 `json:"total_tokens"`
}

// usageRecordPayload is a top-level token_usage_record: what one API response
// cost, written the moment the response ends. The token_count that normally
// follows repeats the same usage; a response the turn was aborted on, or a
// compaction request, gets no token_count at all and is only ever here.
type usageRecordPayload struct {
	ResponseID string             `json:"response_id"`
	Usage      *tokenUsagePayload `json:"usage"`
}

// usageRecord is a token_usage_record waiting to learn whether a token_count
// will bill it.
type usageRecord struct {
	timestamp  time.Time
	responseID string
	usage      tokenUsagePayload
	// effort is the level of the turn the response was made in. The record
	// may not be billed until a later turn has begun at another level.
	effort string
}

func LoadEntriesFromPaths(paths []string, projectFilter string, fileFilter usage.FileFilter) ([]usage.Entry, error) {
	var skipped usage.UnreadableFiles
	files := UsageFiles(paths)
	entries := make([]usage.Entry, 0)
	for _, file := range files {
		// The filter is always asked, so that it records the file's state;
		// a file whose last record is still waiting is read regardless.
		if fileFilter != nil && !fileFilter(file) && !awaitsRecord(file) {
			continue
		}
		fileEntries, err := ReadUsageFile(file)
		if err != nil {
			skipped.Add(file, err)
			continue
		}
		for _, entry := range fileEntries {
			if projectFilter != "" && entry.Project != projectFilter && entry.ProjectPath != projectFilter {
				continue
			}
			entries = append(entries, entry)
		}
	}
	return entries, skipped.Err()
}

func UsageFiles(paths []string) []string {
	files := make([]string, 0)
	for _, path := range paths {
		collectJSONLFiles(filepath.Join(path, "sessions"), &files)
		collectJSONLFiles(filepath.Join(path, "archived_sessions"), &files)
	}
	sort.Strings(files)
	return files
}

func ReadUsageFile(path string) ([]usage.Entry, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	state := fileState{
		sessionID: sessionIDFromFilename(path),
	}
	entries := make([]usage.Entry, 0)
	reader := bufio.NewReader(file)
	lineNumber := 0
	offset := int64(0)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			lineNumber++
			start := offset
			offset += int64(len(line))
			line = bytes.TrimRight(line, "\r\n")
			for _, entry := range parseLine(line, &state) {
				entry.SourceFile = path
				entry.SourceLine = lineNumber
				entry.SourceStart = start
				entry.SourceEnd = offset
				entries = append(entries, entry)
			}
		}
		if readErr == nil {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		return nil, readErr
	}
	// A record still waiting at the end of the file is normally about to be
	// followed by its token_count. Once it has waited past recordSettle
	// nothing is coming: the process was killed mid-turn.
	if state.record != nil && now().Sub(state.record.timestamp) >= recordSettle {
		for _, entry := range state.flushRecord() {
			entry.SourceFile = path
			entry.SourceLine = lineNumber
			entry.SourceStart = offset
			entry.SourceEnd = offset
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// awaitsRecord reports whether an unchanged file must be read again: it was
// written recently and its tail holds a token_usage_record with no
// token_count or turn boundary after it. Only the tail is looked at, so the
// check costs nothing next to parsing the file.
func awaitsRecord(path string) bool {
	info, err := os.Stat(path)
	if err != nil || now().Sub(info.ModTime()) >= recordRecheck {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	const tailSize = 256 << 10
	if info.Size() > tailSize {
		if _, err := file.Seek(-tailSize, io.SeekEnd); err != nil {
			return false
		}
	}
	tail, err := io.ReadAll(file)
	if err != nil {
		return false
	}
	record := bytes.LastIndex(tail, []byte(`"type":"token_usage_record"`))
	if record < 0 {
		return false
	}
	for _, settled := range []string{`"type":"token_count"`, `"type":"task_started"`, `"type":"task_complete"`, `"type":"turn_aborted"`} {
		if bytes.LastIndex(tail, []byte(settled)) > record {
			return false
		}
	}
	return true
}

type fileState struct {
	sessionID   string
	projectPath string
	model       string
	// effort is the reasoning level of the turn in progress: each turn opens
	// with a turn_context that says it, and the calls after it are made at it.
	effort   string
	language string
	client   string
	// version is the codex build that wrote the rollout (cli_version).
	version string
	// awaiting holds parsed patches keyed by call_id until their tool output
	// confirms the patch actually applied; pending holds confirmed patches
	// waiting to be folded into the next token_count entry.
	awaiting map[string][]patchFile
	pending  []patchFile
	// prevTotal is the last seen cumulative token counter. A token_count
	// that leaves it unchanged is a replay and is skipped.
	prevTotal *tokenUsagePayload
	// toolCalls maps each call id this file has invoked to the tool's name:
	// the name decides how its output is read, and the id says whether an
	// item_completed is the outcome of a call already seen or a call of its
	// own.
	toolCalls map[string]string
	// turns holds the turn ids this file has started, so an end is only
	// emitted for a turn whose start is known.
	turns map[string]bool
	// subagent is set for a thread another thread spawned, whose rollout
	// opens with a copy of its parent's turns: it emits no prompts.
	subagent bool
	// record is the last token_usage_record no token_count has billed yet.
	record *usageRecord
}

type patchFile struct {
	path    string
	added   uint64
	removed uint64
}

// parseLine turns one rollout line into its entries: a token_count's api_call,
// or the tool_call and tool_result halves a tool line carries.
func parseLine(line []byte, state *fileState) []usage.Entry {
	if !bytes.Contains(line, []byte(`"type"`)) {
		return nil
	}

	var envelope codexLine
	if err := json.Unmarshal(line, &envelope); err != nil {
		return nil
	}

	if language := languageFromPayload(envelope.Payload); language != langdetect.Unknown {
		state.language = language
	}

	switch envelope.Type {
	case "response_item":
		handleResponseItem(envelope.Payload, state)
		return toolEntriesFromResponseItem(envelope, state)
	case "session_meta":
		var payload sessionMetaPayload
		if err := json.Unmarshal(envelope.Payload, &payload); err != nil {
			return nil
		}
		if strings.TrimSpace(payload.ID) != "" {
			state.sessionID = payload.ID
		}
		if strings.TrimSpace(payload.CWD) != "" {
			state.projectPath = payload.CWD
		}
		if client := usage.NormalizeClient(payload.Originator); client != "" {
			state.client = client
		}
		if version := strings.TrimSpace(payload.CLIVersion); version != "" {
			state.version = version
		}
		var source struct {
			Subagent json.RawMessage `json:"subagent"`
		}
		if json.Unmarshal(payload.Source, &source) == nil && len(source.Subagent) > 0 {
			state.subagent = true
		}
		return nil
	case "turn_context":
		var payload turnContextPayload
		if err := json.Unmarshal(envelope.Payload, &payload); err != nil {
			return nil
		}
		if strings.TrimSpace(payload.CWD) != "" {
			state.projectPath = payload.CWD
		}
		if strings.TrimSpace(payload.Model) != "" {
			state.model = payload.Model
		}
		// A turn_context without the field says nothing about this turn, and
		// the previous turn's level is not this one's.
		state.effort = ""
		if payload.Effort != nil {
			state.effort = usage.NormalizeEffort(*payload.Effort)
		}
		return nil
	case "token_usage_record":
		var payload usageRecordPayload
		if err := json.Unmarshal(envelope.Payload, &payload); err != nil || payload.Usage == nil {
			return nil
		}
		timestamp, err := time.Parse(time.RFC3339Nano, envelope.Timestamp)
		if err != nil {
			return nil
		}
		// A second record while one still waits means no token_count came
		// for the first: it is billed from the record itself.
		entries := state.flushRecord()
		state.record = &usageRecord{timestamp: timestamp, responseID: payload.ResponseID, usage: *payload.Usage, effort: state.effort}
		return entries
	case "event_msg":
		var payload eventPayload
		if err := json.Unmarshal(envelope.Payload, &payload); err != nil {
			return nil
		}
		// A turn boundary settles a waiting record: its token_count would
		// have come before the turn ended or the next one began.
		switch payload.Type {
		case "task_started", "task_complete", "turn_aborted":
			return append(state.flushRecord(), state.turnBoundary(envelope.Timestamp, payload)...)
		}
		// Newer codex confirms patches with a dedicated event instead of a
		// tool output; either resolves the same awaiting call_id.
		if payload.Type == "patch_apply_end" {
			if patches, ok := state.awaiting[payload.CallID]; ok {
				delete(state.awaiting, payload.CallID)
				if payload.Success != nil && *payload.Success {
					state.pending = append(state.pending, patches...)
				}
			}
			if payload.Success == nil {
				return nil
			}
			return state.toolResult(envelope.Timestamp, payload.CallID, statusOf(*payload.Success))
		}
		if payload.Type == "item_completed" {
			return toolEntriesFromItem(envelope.Timestamp, payload.Item, state)
		}
		if payload.Type != "token_count" || payload.Info.LastTokenUsage == nil {
			return nil
		}
		timestamp, err := time.Parse(time.RFC3339Nano, envelope.Timestamp)
		if err != nil {
			return nil
		}
		last := *payload.Info.LastTokenUsage

		// last_token_usage is what this turn cost, and it is what gets
		// billed. The cumulative counter is used for one thing only: a
		// token_count whose counter did not move since the previous one is
		// a replay of the same turn (codex re-emits on retries and
		// duplicate events), and is skipped.
		//
		// The counter is deliberately NOT billed as a delta. It is not per
		// file: a forked session starts at its parent's total, and a
		// subagent thread shares its parent's counter, so the counter jumps
		// by millions of tokens at a point where the turn itself cost a few
		// thousand. Measured on real rollouts, delta billing agreed with
		// last_token_usage on 22,716 of 22,734 turns and put 87 million
		// phantom tokens on the other 18.
		if total := payload.Info.TotalTokenUsage; total != nil {
			if state.prevTotal != nil && *total == *state.prevTotal {
				return nil
			}
			state.prevTotal = total
		}
		// This token_count is the bill for the record that preceded it.
		var settled *usageRecord
		if state.record != nil && state.record.usage == last {
			// A token_count this late may come after a scan already billed
			// the record on its own; it takes the record's ID so the two
			// are one event.
			if timestamp.Sub(state.record.timestamp) >= recordSettle {
				settled = state.record
			}
			state.record = nil
		}
		// A turn that cost nothing is not a request.
		if last == (tokenUsagePayload{}) {
			return nil
		}

		entry := state.callEntry(timestamp, last, payload.Info.IncludesReasoning)
		entry.ID = callID(entry, last)
		if settled != nil {
			entry.ID = state.recordEntry(settled).ID
		}
		applyPatches(&entry, state.pending)
		state.pending = nil
		return []usage.Entry{entry}
	default:
		return nil
	}
}

// turnBoundary emits the prompt half a task_started, task_complete or
// turn_aborted event carries.
func (state *fileState) turnBoundary(timestamp string, payload eventPayload) []usage.Entry {
	if payload.Type == "task_started" {
		return state.promptStart(timestamp, payload.TurnID)
	}
	return state.promptEnd(timestamp, payload)
}

// callEntry builds the api_call entry for one response's usage.
func (state *fileState) callEntry(timestamp time.Time, tokens tokenUsagePayload, includesReasoning *bool) usage.Entry {
	return usage.Entry{
		Provider:        usage.ProviderCodex,
		Timestamp:       timestamp,
		Date:            timestamp.In(time.Local).Format("2006-01-02"),
		Project:         projectName(state.projectPath),
		ProjectPath:     state.projectPath,
		SessionID:       state.sessionID,
		Model:           state.model,
		ReasoningEffort: state.effort,
		Language:        stateLanguage(state),
		OS:              usage.NormalizeOS(runtime.GOOS),
		Client:          state.client,
		ProviderVersion: state.version,
		Usage:           accountUsage(tokens, includesReasoning),
	}
}

// flushRecord bills a token_usage_record that no token_count followed: a
// response the turn was aborted on, or a compaction request. It is keyed on
// the response id, which is the API's own and survives the session being
// copied into another file.
func (state *fileState) flushRecord() []usage.Entry {
	record := state.record
	state.record = nil
	if record == nil || record.usage == (tokenUsagePayload{}) {
		return nil
	}
	return []usage.Entry{state.recordEntry(record)}
}

// recordEntry builds the api_call a token_usage_record is billed as.
func (state *fileState) recordEntry(record *usageRecord) usage.Entry {
	entry := state.callEntry(record.timestamp, record.usage, nil)
	entry.ReasoningEffort = record.effort
	if record.responseID != "" {
		entry.ID = usage.StableID(string(usage.ProviderCodex), "response", record.responseID)
	} else {
		entry.ID = callID(entry, record.usage)
	}
	return entry
}

func stateLanguage(state *fileState) string {
	return usage.NormalizeLanguage(state.language)
}

// accountUsage maps a raw codex token payload to our accounting, whose buckets
// are disjoint and add up to codex's own total_tokens:
//
//   - input_tokens is the FULL prompt, so the cached portion (cache read) and
//     the portion written to the cache (cache creation) are taken out of it.
//     Matches ccusage.
//   - output_tokens already counts the reasoning tokens — total_tokens is
//     input + output, with reasoning never added on top — so reasoning is
//     taken out of output. Sending both whole bills every reasoning token
//     twice, since reasoning is priced at the output rate.
func accountUsage(tokens tokenUsagePayload, includesReasoning *bool) usage.TokenUsage {
	cacheRead := min(tokens.CachedInputTokens, tokens.InputTokens)
	cacheWrite := min(tokens.CacheWriteInputTokens, tokens.InputTokens-cacheRead)
	output := tokens.OutputTokens
	if reasoningInsideOutput(tokens, includesReasoning) {
		output -= min(tokens.ReasoningOutputTokens, output)
	}
	return usage.TokenUsage{
		InputTokens:              tokens.InputTokens - cacheRead - cacheWrite,
		CacheReadInputTokens:     cacheRead,
		CacheCreationInputTokens: cacheWrite,
		OutputTokens:             output,
		ReasoningOutputTokens:    tokens.ReasoningOutputTokens,
		TotalTokens:              tokens.TotalTokens,
	}
}

// reasoningInsideOutput reports whether output_tokens already counts the
// reasoning tokens. Codex says so itself in newer rollouts. Where it does
// not, it is the rule — except for a record whose own total proves the
// opposite by adding reasoning on top of input and output.
func reasoningInsideOutput(tokens tokenUsagePayload, includesReasoning *bool) bool {
	if includesReasoning != nil {
		return *includesReasoning
	}
	disjoint := tokens.ReasoningOutputTokens > 0 &&
		tokens.TotalTokens == tokens.InputTokens+tokens.OutputTokens+tokens.ReasoningOutputTokens
	return !disjoint
}

// handleResponseItem tracks file-modifying tool calls. A patch is parsed from
// the call, held until its output confirms success, then folded into the next
// token_count entry — the token event for the turn follows its tool calls.
func handleResponseItem(raw json.RawMessage, state *fileState) {
	var item struct {
		Type      string          `json:"type"`
		CallID    string          `json:"call_id"`
		Name      string          `json:"name"`
		Input     string          `json:"input"`
		Arguments string          `json:"arguments"`
		Output    json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(raw, &item); err != nil || item.CallID == "" {
		return
	}

	switch item.Type {
	case "custom_tool_call", "function_call":
		patches := patchesFromCall(item.Input, item.Arguments, state.projectPath)
		if len(patches) > 0 {
			if state.awaiting == nil {
				state.awaiting = make(map[string][]patchFile)
			}
			state.awaiting[item.CallID] = patches
		}
	case "custom_tool_call_output", "function_call_output":
		patches, ok := state.awaiting[item.CallID]
		if !ok {
			return
		}
		delete(state.awaiting, item.CallID)
		if outputSucceeded(item.Output) {
			state.pending = append(state.pending, patches...)
		}
	}
}

// patchesFromCall finds the apply_patch envelope in a tool call: directly in
// input, escaped inside a JSON-encoded input, or inside a shell heredoc in
// the JSON-encoded arguments.
func patchesFromCall(input, arguments, cwd string) []patchFile {
	if strings.Contains(input, patchBegin) {
		if patches := parsePatchEnvelope(input, cwd); len(patches) > 0 {
			return patches
		}
		var decoded any
		if err := json.Unmarshal([]byte(input), &decoded); err == nil {
			if text := findPatchString(decoded); text != "" {
				return parsePatchEnvelope(text, cwd)
			}
		}
		return nil
	}
	if !strings.Contains(arguments, patchBegin) {
		return nil
	}
	var decoded any
	if err := json.Unmarshal([]byte(arguments), &decoded); err != nil {
		return nil
	}
	if text := findPatchString(decoded); text != "" {
		return parsePatchEnvelope(text, cwd)
	}
	return nil
}

func findPatchString(value any) string {
	switch typed := value.(type) {
	case string:
		if strings.Contains(typed, patchBegin) {
			return typed
		}
	case []any:
		for _, child := range typed {
			if text := findPatchString(child); text != "" {
				return text
			}
		}
	case map[string]any:
		for _, child := range typed {
			if text := findPatchString(child); text != "" {
				return text
			}
		}
	}
	return ""
}

const patchBegin = "*** Begin Patch"

// parsePatchEnvelope counts added and removed lines per file in codex's
// apply_patch format: "*** Add File: p", "*** Update File: p" and
// "*** Delete File: p" sections whose body lines carry +/- prefixes.
// Relative paths resolve against cwd; "*** Move to:" renames the section's
// file so the change lands on the destination path.
func parsePatchEnvelope(text, cwd string) []patchFile {
	start := strings.Index(text, patchBegin)
	if start < 0 {
		return nil
	}
	files := make([]patchFile, 0)
	var current *patchFile
	for _, line := range strings.Split(text[start:], "\n") {
		switch {
		case strings.HasPrefix(line, "*** Add File: "),
			strings.HasPrefix(line, "*** Update File: "),
			strings.HasPrefix(line, "*** Delete File: "):
			path := resolvePatchPath(cwd, line[strings.Index(line, ": ")+2:])
			if path == "" {
				current = nil
				continue
			}
			files = append(files, patchFile{path: path})
			current = &files[len(files)-1]
		case strings.HasPrefix(line, "*** Move to: "):
			if current != nil {
				if moved := resolvePatchPath(cwd, strings.TrimPrefix(line, "*** Move to: ")); moved != "" {
					current.path = moved
				}
			}
		case strings.HasPrefix(line, "*** End Patch"):
			current = nil
		case strings.HasPrefix(line, "***"):
			// Other directives keep the current file.
		case current == nil:
		case strings.HasPrefix(line, "+"):
			current.added++
		case strings.HasPrefix(line, "-"):
			current.removed++
		}
	}
	return files
}

func resolvePatchPath(cwd, path string) string {
	path = strings.TrimSpace(path)
	if path == "" || usage.IsAbs(path) || strings.TrimSpace(cwd) == "" {
		return path
	}
	return usage.ResolvePath(cwd, path)
}

// outputSucceeded reports whether a tool output confirms the patch applied.
// apply_patch prints "Success." and shell wrappers prepend "Exit code: 0".
func outputSucceeded(raw json.RawMessage) bool {
	text, exitCode, ok := outputText(raw)
	if !ok {
		return false
	}
	if exitCode != nil {
		return *exitCode == 0
	}
	return patchOutputOK(text)
}

// outputText reads a tool output in any of the shapes codex has written it:
// a plain string, a list of text items, or an object with output and
// metadata.exit_code. exitCode is set only by the last.
func outputText(raw json.RawMessage) (text string, exitCode *int, ok bool) {
	if len(raw) == 0 {
		return "", nil, false
	}
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, nil, true
	}
	var items []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &items); err == nil {
		var joined strings.Builder
		for _, item := range items {
			joined.WriteString(item.Text)
			joined.WriteByte('\n')
		}
		return joined.String(), nil, true
	}
	var structured struct {
		Output   string `json:"output"`
		Metadata struct {
			ExitCode *int `json:"exit_code"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &structured); err != nil {
		return "", nil, false
	}
	return structured.Output, structured.Metadata.ExitCode, true
}

func patchOutputOK(text string) bool {
	return strings.Contains(text, "Success.") || strings.HasPrefix(text, "Exit code: 0")
}

// applyPatches folds confirmed patches into the entry: totals, per-file
// breakdown, and the entity as the most-changed file.
func applyPatches(entry *usage.Entry, patches []patchFile) {
	if len(patches) == 0 {
		return
	}
	isWrite := true
	entry.IsWrite = &isWrite
	for _, patch := range patches {
		entry.LinesAdded += patch.added
		entry.LinesRemoved += patch.removed
		index := -1
		for i := range entry.Files {
			if entry.Files[i].Path == patch.path {
				index = i
				break
			}
		}
		if index < 0 {
			entry.Files = append(entry.Files, usage.FileChange{Path: patch.path})
			index = len(entry.Files) - 1
		}
		entry.Files[index].LinesAdded += patch.added
		entry.Files[index].LinesRemoved += patch.removed
	}
	best := 0
	for i := range entry.Files {
		if entry.Files[i].LinesAdded+entry.Files[i].LinesRemoved > entry.Files[best].LinesAdded+entry.Files[best].LinesRemoved {
			best = i
		}
	}
	entry.Entity = entry.Files[best].Path
	entry.EntityType = "file"
}

func languageFromPayload(raw json.RawMessage) string {
	if len(raw) == 0 {
		return langdetect.Unknown
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return langdetect.Unknown
	}
	candidates := candidatesFromGenericValue(payload, 1)

	if arguments, ok := payload["arguments"].(string); ok {
		var parsed any
		if err := json.Unmarshal([]byte(arguments), &parsed); err == nil {
			candidates = append(candidates, candidatesFromGenericValue(parsed, 3)...)
		} else {
			candidates = append(candidates, candidatesFromText(arguments, 1)...)
		}
	}

	if input, ok := payload["input"].(string); ok {
		var parsed any
		if err := json.Unmarshal([]byte(input), &parsed); err == nil {
			candidates = append(candidates, candidatesFromGenericValue(parsed, 3)...)
		} else {
			candidates = append(candidates, candidatesFromText(input, 1)...)
		}
	}

	return langdetect.Dominant(candidates)
}

func candidatesFromGenericValue(value any, weight int) []langdetect.Candidate {
	candidates := make([]langdetect.Candidate, 0)
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if langdetect.FromPath(key) != langdetect.Unknown {
				candidates = append(candidates, langdetect.Candidate{Path: key, Weight: weight})
			}

			lowerKey := strings.ToLower(key)
			switch {
			case strings.Contains(lowerKey, "file") || strings.Contains(lowerKey, "path"):
				candidates = append(candidates, candidatesFromPathValue(child, weight+2)...)
			case strings.Contains(lowerKey, "command") || lowerKey == "cmd" || strings.Contains(lowerKey, "query") || strings.Contains(lowerKey, "content"):
				candidates = append(candidates, candidatesFromTextValue(child, weight)...)
			default:
				candidates = append(candidates, candidatesFromGenericValue(child, weight)...)
			}
		}
	case []any:
		for _, child := range typed {
			candidates = append(candidates, candidatesFromGenericValue(child, weight)...)
		}
	case string:
		if langdetect.FromPath(typed) != langdetect.Unknown {
			candidates = append(candidates, langdetect.Candidate{Path: typed, Weight: weight})
		}
	}
	return candidates
}

func candidatesFromPathValue(value any, weight int) []langdetect.Candidate {
	switch typed := value.(type) {
	case string:
		if langdetect.FromPath(typed) != langdetect.Unknown {
			return []langdetect.Candidate{{Path: typed, Weight: weight}}
		}
		return candidatesFromText(typed, 1)
	case []any:
		candidates := make([]langdetect.Candidate, 0, len(typed))
		for _, child := range typed {
			candidates = append(candidates, candidatesFromPathValue(child, weight)...)
		}
		return candidates
	default:
		return candidatesFromGenericValue(value, weight)
	}
}

func candidatesFromTextValue(value any, weight int) []langdetect.Candidate {
	text, ok := value.(string)
	if !ok {
		return nil
	}
	return candidatesFromText(text, weight)
}

func candidatesFromText(text string, weight int) []langdetect.Candidate {
	paths := langdetect.PathsFromText(text)
	candidates := make([]langdetect.Candidate, 0, len(paths))
	for _, path := range paths {
		candidates = append(candidates, langdetect.Candidate{Path: path, Weight: weight})
	}
	return candidates
}

// StableEntryID computes the deterministic id of a codex usage entry from the
// event itself — session, time, model and token counts — never from where the
// event is stored. Storage details (path, filename, line number) change when
// codex archives or rewrites a rollout file, and every id built on them
// eventually double-counts. Two token events in one session sharing the same
// millisecond and identical counts are the same event; collapsing them is
// correct.
// callID keys a call on its session, its moment, its model and the token
// counts codex recorded for it.
//
// This composition is frozen: the server dedupes on the ID alone. The token
// fields are therefore taken from the raw record, spelled exactly as they were
// when the first events were uploaded — input less cached, a zero where a
// cached count was never set, output whole — and not from entry.Usage, whose
// split between buckets has changed since and may change again.
func callID(entry usage.Entry, raw tokenUsagePayload) string {
	nonCached := uint64(0)
	if raw.CachedInputTokens <= raw.InputTokens {
		nonCached = raw.InputTokens - raw.CachedInputTokens
	}
	return usage.StableID(
		string(usage.ProviderCodex),
		entry.SessionID,
		entry.Timestamp.Format(time.RFC3339Nano),
		entry.Model,
		strconv.FormatUint(nonCached, 10),
		"0",
		strconv.FormatUint(raw.OutputTokens, 10),
		strconv.FormatUint(raw.ReasoningOutputTokens, 10),
		strconv.FormatUint(raw.TotalTokens, 10),
	)
}

// StableEntryID computes the same key as callID from a stored entry.
//
// It is only right for an entry stored before reasoning and cache writes were
// split out of output and input, when entry.Usage still mirrored the raw
// record. That is the one caller it has: the store's one-time rekey of events
// written by binaries older than the split (usagedb.rekeyCodexEvents).
func StableEntryID(entry usage.Entry) string {
	return usage.StableID(
		string(usage.ProviderCodex),
		entry.SessionID,
		entry.Timestamp.Format(time.RFC3339Nano),
		entry.Model,
		strconv.FormatUint(entry.Usage.InputTokens, 10),
		strconv.FormatUint(entry.Usage.CachedInputTokens, 10),
		strconv.FormatUint(entry.Usage.OutputTokens, 10),
		strconv.FormatUint(entry.Usage.ReasoningOutputTokens, 10),
		strconv.FormatUint(entry.Usage.TotalTokens, 10),
	)
}

func projectName(path string) string {
	clean := strings.TrimSpace(path)
	if clean == "" {
		return usage.UnknownProject
	}
	base := filepath.Base(filepath.Clean(clean))
	if base == "." || base == string(filepath.Separator) || base == "" {
		return usage.UnknownProject
	}
	return base
}

func sessionIDFromFilename(path string) string {
	base := filepath.Base(path)
	sessionID := strings.TrimSuffix(base, filepath.Ext(base))
	sessionID = strings.TrimPrefix(sessionID, "rollout-")
	if strings.TrimSpace(sessionID) == "" {
		return "unknown"
	}
	return sessionID
}

func collectJSONLFiles(dir string, files *[]string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			collectJSONLFiles(path, files)
			continue
		}
		if strings.EqualFold(filepath.Ext(path), ".jsonl") {
			*files = append(*files, path)
		}
	}
}
