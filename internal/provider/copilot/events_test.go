package copilot

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/providertest"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

func apiCalls(entries []usage.Entry) []usage.Entry {
	return ofKind(entries, usage.EventKindAPICall)
}

func ofKind(entries []usage.Entry, kind string) []usage.Entry {
	kept := make([]usage.Entry, 0)
	for _, entry := range entries {
		if entry.EventKind == kind {
			kept = append(kept, entry)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].Timestamp.Before(kept[j].Timestamp) })
	return kept
}

// A session as CLI 1.0.120 writes it: one prompt that launches a subagent, a
// /compact, a prompt the user interrupts, a prompt the provider refuses and a
// prompt cut off by the process dying. Numbers are the ones a real session
// recorded.
const transcriptSession = "b0e2847c-0000-4000-8000-000000000001"

func transcriptLines() string {
	return strings.Join([]string{
		`{"type":"session.start","data":{"sessionId":"` + transcriptSession + `","copilotVersion":"1.0.120","context":{"cwd":"/home/dev/widget"}},"id":"e1","timestamp":"2026-12-04T06:25:20.439Z"}`,
		`{"type":"user.message","data":{"content":"secret words","messageId":"prompt-1","interactionId":"i1","turnId":"0"},"id":"e2","timestamp":"2026-12-04T06:25:37.117Z"}`,
		`{"type":"assistant.turn_start","data":{"turnId":"0","interactionId":"i1"},"id":"e3","timestamp":"2026-12-04T06:25:37.128Z"}`,
		`{"type":"session.usage_record","data":{"usage":{"accounting":{"sourceSessionId":"` + transcriptSession + `","sequence":1,"usageId":"msg_1"},"model":"claude-haiku-5-5","initiator":"user","duration":2630,"inputTokens":27343,"outputTokens":408,"cacheReadTokens":0,"cacheWriteTokens":27339,"reasoningTokens":112,"timeToFirstTokenMs":1810.5178}},"id":"e4","timestamp":"2026-12-04T06:25:39.770Z"}`,
		`{"type":"assistant.message","data":{"messageId":"m1","toolRequests":[{"toolCallId":"toolu_task","name":"task"}],"outputTokens":408},"id":"e5","timestamp":"2026-12-04T06:25:39.771Z"}`,
		`{"type":"tool.execution_start","data":{"toolCallId":"toolu_task","toolName":"task","arguments":{"name":"count"},"model":"claude-haiku-5-5"},"id":"e6","timestamp":"2026-12-04T06:25:39.771Z"}`,
		`{"type":"user.message","agentId":"agent-1","data":{"content":"task text","source":"agent-` + transcriptSession + `","messageId":"sub-prompt"},"id":"e7","timestamp":"2026-12-04T06:25:39.821Z"}`,
		`{"type":"assistant.turn_start","agentId":"agent-1","data":{"turnId":"0","parentToolCallId":"toolu_task"},"id":"e8","timestamp":"2026-12-04T06:25:39.822Z"}`,
		`{"type":"session.usage_record","agentId":"agent-1","data":{"usage":{"accounting":{"sourceSessionId":"527280f0-sub","sequence":1,"usageId":"msg_2"},"model":"claude-haiku-5-5","initiator":"sub-agent","inputTokens":6726,"outputTokens":212,"cacheReadTokens":0,"cacheWriteTokens":6722,"reasoningTokens":0,"timeToFirstTokenMs":514.3}},"id":"e9","timestamp":"2026-12-04T06:25:40.939Z"}`,
		`{"type":"assistant.message","agentId":"agent-1","data":{"messageId":"m2","toolRequests":[{"toolCallId":"toolu_shell","name":"powershell"}]},"id":"e10","timestamp":"2026-12-04T06:25:40.939Z"}`,
		`{"type":"tool.execution_start","agentId":"agent-1","data":{"toolCallId":"toolu_shell","toolName":"powershell","arguments":{"command":"python test_calc.py --token=abc"},"model":"claude-haiku-5-5"},"id":"e11","timestamp":"2026-12-04T06:25:40.940Z"}`,
		`{"type":"tool.execution_complete","agentId":"agent-1","data":{"toolCallId":"toolu_shell","success":true,"shellExecution":{"exitCode":3}},"id":"e12","timestamp":"2026-12-04T06:25:41.005Z"}`,
		`{"type":"assistant.message","agentId":"agent-1","data":{"messageId":"m3","toolRequests":[]},"id":"e13","timestamp":"2026-12-04T06:25:42.644Z"}`,
		`{"type":"assistant.turn_end","agentId":"agent-1","data":{"turnId":"1"},"id":"e14","timestamp":"2026-12-04T06:25:42.645Z"}`,
		`{"type":"tool.execution_complete","data":{"toolCallId":"toolu_task","success":true},"id":"e15","timestamp":"2026-12-04T06:25:42.647Z"}`,
		`{"type":"assistant.turn_end","data":{"turnId":"0"},"id":"e16","timestamp":"2026-12-04T06:25:42.649Z"}`,
		`{"type":"session.usage_record","data":{"usage":{"accounting":{"sourceSessionId":"` + transcriptSession + `","sequence":2,"usageId":"msg_3"},"model":"claude-haiku-5-5","initiator":"agent","inputTokens":27847,"outputTokens":59,"cacheReadTokens":27339,"cacheWriteTokens":506,"reasoningTokens":0,"timeToFirstTokenMs":480.8}},"id":"e17","timestamp":"2026-12-04T06:25:43.343Z"}`,
		`{"type":"assistant.message","data":{"messageId":"m4","toolRequests":[]},"id":"e18","timestamp":"2026-12-04T06:25:43.344Z"}`,
		`{"type":"assistant.turn_end","data":{"turnId":"1"},"id":"e19","timestamp":"2026-12-04T06:25:43.344Z"}`,
		`{"type":"session.compaction_complete","data":{"success":true,"compactionTokensUsed":{"requestCount":1,"inputTokens":29579,"outputTokens":809,"cacheReadTokens":27845,"cacheWriteTokens":1730,"duration":3838,"model":"claude-haiku-5-5"}},"id":"e20","timestamp":"2026-12-04T06:27:22.324Z"}`,
		`{"type":"user.message","data":{"content":"essay","messageId":"prompt-2"},"id":"e21","timestamp":"2026-12-04T06:27:44.468Z"}`,
		`{"type":"assistant.turn_start","data":{"turnId":"0"},"id":"e22","timestamp":"2026-12-04T06:27:44.469Z"}`,
		`{"type":"abort","data":{"reason":"user_initiated"},"id":"e23","timestamp":"2026-12-04T06:28:01.379Z"}`,
		`{"type":"assistant.turn_end","data":{"turnId":"0"},"id":"e24","timestamp":"2026-12-04T06:28:01.380Z"}`,
		`{"type":"user.message","data":{"content":"again","messageId":"prompt-3"},"id":"e25","timestamp":"2026-12-04T06:33:22.091Z"}`,
		`{"type":"assistant.turn_start","data":{"turnId":"0"},"id":"e26","timestamp":"2026-12-04T06:33:22.101Z"}`,
		`{"type":"assistant.turn_end","data":{"turnId":"0"},"id":"e27","timestamp":"2026-12-04T06:33:22.316Z"}`,
		`{"type":"session.error","data":{"errorType":"authentication","statusCode":401},"id":"e28","timestamp":"2026-12-04T06:33:22.316Z"}`,
		`{"type":"user.message","data":{"content":"last","messageId":"prompt-4"},"id":"e29","timestamp":"2026-12-04T06:34:00.000Z"}`,
		`{"type":"assistant.turn_start","data":{"turnId":"0"},"id":"e30","timestamp":"2026-12-04T06:34:00.002Z"}`,
	}, "\n") + "\n"
}

// The same session's rows in the usage database.
func writeTranscriptStore(t *testing.T, dir string) {
	t.Helper()
	db := providertest.OpenTestSQLite(t, filepath.Join(dir, "session-store.db"))
	defer db.Close()
	for _, statement := range []string{
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, cwd TEXT)`,
		`CREATE TABLE assistant_usage_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, turn_index INTEGER, agent_id TEXT,
			model TEXT NOT NULL, input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER,
			cache_write_tokens INTEGER, reasoning_tokens INTEGER, token_details_json TEXT, initiator TEXT, created_at TEXT)`,
		`INSERT INTO sessions (id, cwd) VALUES ('` + transcriptSession + `', '/home/dev/widget')`,
		`INSERT INTO assistant_usage_events (session_id, turn_index, agent_id, model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, initiator, created_at) VALUES
			('` + transcriptSession + `', 0, NULL, 'claude-haiku-5-5', 27343, 408, 0, 27339, 112, 'user', '2026-12-04T06:25:39.770Z'),
			('` + transcriptSession + `', 0, 'agent-1', 'claude-haiku-5-5', 6726, 212, 0, 6722, 0, 'sub-agent', '2026-12-04T06:25:40.939Z'),
			('` + transcriptSession + `', 0, NULL, 'claude-haiku-5-5', 27847, 59, 27339, 506, 0, 'agent', '2026-12-04T06:25:43.343Z'),
			('` + transcriptSession + `', 0, NULL, 'claude-haiku-5-5', 29579, 809, 27845, 1730, NULL, 'compaction', '2026-12-04T06:27:22.324Z')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
}

func writeTranscript(t *testing.T, dir, sessionID, lines string) {
	t.Helper()
	providertest.WriteFile(t, filepath.Join(dir, "session-state", sessionID, "events.jsonl"), lines)
}

func ids(entries []usage.Entry) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.ID)
	}
	sort.Strings(out)
	return out
}

// TestTranscriptAndStoreCountEachCallOnce proves a session recorded in both
// the database and its transcript is counted from the database alone, and
// that a session only its transcript recorded yields the same calls under
// the same ids — the subagent's and the compaction's included.
func TestTranscriptAndStoreCountEachCallOnce(t *testing.T) {
	both := t.TempDir()
	writeTranscriptStore(t, both)
	writeTranscript(t, both, transcriptSession, transcriptLines())
	withStore, err := Provider{}.WithPaths([]string{both}).Entries()
	if err != nil {
		t.Fatal(err)
	}

	alone := t.TempDir()
	writeTranscript(t, alone, transcriptSession, transcriptLines())
	transcriptOnly, err := Provider{}.WithPaths([]string{alone}).Entries()
	if err != nil {
		t.Fatal(err)
	}

	calls := apiCalls(withStore)
	if len(calls) != 4 {
		t.Fatalf("api calls with a store = %d, want 4", len(calls))
	}
	if got, want := strings.Join(ids(apiCalls(transcriptOnly)), ","), strings.Join(ids(calls), ","); got != want {
		t.Fatalf("transcript-only ids differ from the store's:\n got %s\nwant %s", got, want)
	}

	want := []usage.TokenUsage{
		{InputTokens: 4, OutputTokens: 296, CacheCreationInputTokens: 27339, ReasoningOutputTokens: 112, TotalTokens: 27751},
		{InputTokens: 4, OutputTokens: 212, CacheCreationInputTokens: 6722, TotalTokens: 6938},
		{InputTokens: 2, OutputTokens: 59, CacheCreationInputTokens: 506, CacheReadInputTokens: 27339, TotalTokens: 27906},
		{InputTokens: 4, OutputTokens: 809, CacheCreationInputTokens: 1730, CacheReadInputTokens: 27845, TotalTokens: 30388},
	}
	for i, call := range apiCalls(transcriptOnly) {
		if call.Usage != want[i] {
			t.Fatalf("call %d usage = %+v, want %+v", i, call.Usage, want[i])
		}
		if call.SessionID != transcriptSession || call.Model != "claude-haiku-5-5" || call.Project != "widget" {
			t.Fatalf("call %d = session %q model %q project %q", i, call.SessionID, call.Model, call.Project)
		}
		if call.ProviderVersion != "1.0.120" {
			t.Fatalf("call %d version = %q, want 1.0.120", i, call.ProviderVersion)
		}
	}
}

// TestTranscriptToolsAndPrompts proves the transcript's tools and prompts
// become events: a subagent's tools under the session that launched it, a
// shell command that exited non-zero as an error, and each prompt ending the
// way the transcript says — or not at all when nothing says.
func TestTranscriptToolsAndPrompts(t *testing.T) {
	dir := t.TempDir()
	writeTranscriptStore(t, dir)
	writeTranscript(t, dir, transcriptSession, transcriptLines())
	entries, err := Provider{}.WithPaths([]string{dir}).Entries()
	if err != nil {
		t.Fatal(err)
	}

	tools := ofKind(entries, usage.EventKindToolCall)
	if len(tools) != 2 || tools[0].Tool.Name != "task" || tools[1].Tool.Name != "powershell" {
		t.Fatalf("tool calls = %+v", tools)
	}
	if got := strings.Join(tools[1].Tool.Programs, ","); got != "python" {
		t.Fatalf("programs = %q, want python and none of its arguments", got)
	}
	results := map[string]string{}
	for _, result := range ofKind(entries, usage.EventKindToolResult) {
		results[result.Tool.CallID] = result.Tool.Status
	}
	if results["toolu_task"] != usage.ToolStatusOK || results["toolu_shell"] != usage.ToolStatusError || len(results) != 2 {
		t.Fatalf("tool results = %v", results)
	}

	prompts := ofKind(entries, usage.EventKindPrompt)
	if len(prompts) != 4 {
		t.Fatalf("prompts = %d, want 4 (the subagent's task is not one)", len(prompts))
	}
	ends := map[string]*usage.PromptTurn{}
	for _, end := range ofKind(entries, usage.EventKindPromptEnd) {
		ends[end.Prompt.PromptID] = end.Prompt
	}
	if len(ends) != 3 || ends["prompt-4"] != nil {
		t.Fatalf("prompt ends = %v, want three: the last prompt's process died", ends)
	}
	first := ends["prompt-1"]
	if first.Outcome != usage.PromptCompleted || first.DurationMS == nil || *first.DurationMS != 6227 {
		t.Fatalf("prompt-1 end = %+v", first)
	}
	// 11 ms before the agent took the prompt up, 1810 ms for the first token.
	if first.FirstTokenMS == nil || *first.FirstTokenMS != 1821 {
		t.Fatalf("prompt-1 first token = %v, want 1821", first.FirstTokenMS)
	}
	if ends["prompt-2"].Outcome != usage.PromptAborted || ends["prompt-3"].Outcome != usage.PromptFailed {
		t.Fatalf("outcomes = %q, %q", ends["prompt-2"].Outcome, ends["prompt-3"].Outcome)
	}

	for _, entry := range entries {
		if entry.EventKind == usage.EventKindAPICall {
			continue
		}
		if entry.Usage != (usage.TokenUsage{}) || entry.ProviderVersion != "1.0.120" || entry.SessionID != transcriptSession {
			t.Fatalf("event %+v carries tokens, or lacks its version or session", entry)
		}
	}
}

// TestCopiedTranscriptRecordsAreCountedWhereTheyWereMade proves a transcript
// that carries another session's usage records does not count them again.
func TestCopiedTranscriptRecordsAreCountedWhereTheyWereMade(t *testing.T) {
	dir := t.TempDir()
	record := `{"type":"session.usage_record","data":{"usage":{"accounting":{"sourceSessionId":"parent","sequence":1},"model":"m","inputTokens":100,"outputTokens":10}},"id":"r1","timestamp":"2026-12-04T06:00:00.000Z"}` + "\n"
	own := `{"type":"session.usage_record","data":{"usage":{"accounting":{"sourceSessionId":"child","sequence":1},"model":"m","inputTokens":200,"outputTokens":20}},"id":"r2","timestamp":"2026-12-04T07:00:00.000Z"}` + "\n"
	writeTranscript(t, dir, "parent", record)
	writeTranscript(t, dir, "child", record+own)

	entries, err := Provider{}.WithPaths([]string{dir}).Entries()
	if err != nil {
		t.Fatal(err)
	}
	calls := apiCalls(entries)
	if len(calls) != 2 || calls[0].SessionID != "parent" || calls[1].SessionID != "child" {
		t.Fatalf("calls = %+v, want one in each session", calls)
	}
}

// TestOTelSpanKeepsItsIDWhenItsCountsAreCorrected proves the corrected token
// split did not re-key spans already uploaded under the old one.
func TestOTelSpanKeepsItsIDWhenItsCountsAreCorrected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "copilot.jsonl")
	providertest.WriteFile(t, path, `{"type":"span","traceId":"trace-1","spanId":"span-1","name":"chat claude-sonnet-4","endTime":[1775934264,967317833],"resource":{"attributes":{"service.version":"1.0.120"}},"attributes":{"gen_ai.operation.name":"chat","gen_ai.response.model":"claude-sonnet-4","gen_ai.conversation.id":"conv-1","gen_ai.usage.input_tokens":19452,"gen_ai.usage.output_tokens":281,"gen_ai.usage.cache_read.input_tokens":123,"gen_ai.usage.cache_creation.input_tokens":25,"gen_ai.usage.reasoning.output_tokens":128}}`+"\n")
	entries, err := Provider{}.WithPaths([]string{dir}).Entries()
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %d, err = %v", len(entries), err)
	}
	entry := entries[0]
	if entry.ProviderVersion != "1.0.120" {
		t.Fatalf("version = %q, want 1.0.120", entry.ProviderVersion)
	}

	// The entry as this parser first built it.
	old := entry
	old.Usage = usage.TokenUsage{InputTokens: 19329, OutputTokens: 281, CacheCreationInputTokens: 25, CacheReadInputTokens: 123, ReasoningOutputTokens: 128, TotalTokens: 19886}
	if want := usageprovider.StableEntryID(old, "trace-1:span-1"); entry.ID != want {
		t.Fatalf("id = %s, want the one minted from the old counts %s", entry.ID, want)
	}
}

// TestStoreIsASessionsRecordOnceItBegins proves a call the transcript has and
// the store does not yet is left for the store, once the store has rows for
// the session; a call from before the store's first row is still counted.
func TestStoreIsASessionsRecordOnceItBegins(t *testing.T) {
	dir := t.TempDir()
	db := providertest.OpenTestSQLite(t, filepath.Join(dir, "session-store.db"))
	for _, statement := range []string{
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, cwd TEXT)`,
		`CREATE TABLE assistant_usage_events (id INTEGER PRIMARY KEY, session_id TEXT, turn_index INTEGER, model TEXT, input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER, cache_write_tokens INTEGER, reasoning_tokens INTEGER, token_details_json TEXT, created_at TEXT)`,
		// One millisecond after the transcript's record of the same call.
		`INSERT INTO assistant_usage_events (session_id, turn_index, model, input_tokens, output_tokens, created_at) VALUES ('s', 1, 'm', 200, 20, '2026-12-04T07:00:00.001Z')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	record := func(input, at string) string {
		return `{"type":"session.usage_record","data":{"usage":{"model":"m","inputTokens":` + input + `,"outputTokens":20}},"timestamp":"` + at + `"}` + "\n"
	}
	writeTranscript(t, dir, "s", record("100", "2026-12-04T06:00:00.000Z")+record("200", "2026-12-04T07:00:00.000Z")+record("300", "2026-12-04T08:00:00.000Z"))

	entries, err := Provider{}.WithPaths([]string{dir}).Entries()
	if err != nil {
		t.Fatal(err)
	}
	calls := apiCalls(entries)
	if len(calls) != 2 || calls[0].Usage.InputTokens != 100 || calls[1].Usage.InputTokens != 200 {
		t.Fatalf("calls = %+v, want the one before the store began and the one the store holds", calls)
	}
}
