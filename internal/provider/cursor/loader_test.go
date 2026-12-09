package cursor

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/providertest"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

// The fixtures are laid out the way Grok Build 3.32.25 — the Cursor desktop
// app under its new name — writes state.vscdb.

const day = "2026-12-04T"

func at(clock string) time.Time {
	parsed, err := time.Parse(time.RFC3339Nano, day+clock+"Z")
	if err != nil {
		panic(err)
	}
	return parsed
}

type store struct {
	t    *testing.T
	path string
	db   *sql.DB
}

func newStore(t *testing.T) *store {
	t.Helper()
	path := filepath.Join(t.TempDir(), databaseFile)
	db := providertest.OpenTestSQLite(t, path)
	providertest.ExecSQL(t, db, `CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`)
	providertest.ExecSQL(t, db, `CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`)
	providertest.ExecSQL(t, db, `INSERT INTO ItemTable VALUES ('storage.serviceMachineId', 'machine-1')`)
	return &store{t: t, path: path, db: db}
}

func (s *store) put(key string, value any) {
	s.t.Helper()
	text, ok := value.(string)
	if !ok {
		encoded, err := json.Marshal(value)
		if err != nil {
			s.t.Fatal(err)
		}
		text = string(encoded)
	}
	providertest.ExecSQL(s.t, s.db, `INSERT INTO cursorDiskKV VALUES (?, ?)`, key, text)
}

type object = map[string]any

// composer writes a conversation's row: created at clock, working in folder
// ("" for none), on grok-4.7 at medium.
func (s *store) composer(id, clock, folder string) {
	workspace := object{"id": "empty-window"}
	if folder != "" {
		workspace = object{"id": "ws", "uri": object{"scheme": "file", "path": folder, "fsPath": folder}}
	}
	s.put("composerData:"+id, object{
		"composerId": id, "createdAt": at(clock).UnixMilli(), "workspaceIdentifier": workspace,
		"modelConfig": object{"modelName": "grok-4.7", "selectedModels": []object{{
			"modelId":    "grok-4.7",
			"parameters": []object{{"id": "context", "value": "256k"}, {"id": "reasoning_effort", "value": "Medium"}},
		}}},
	})
}

func (s *store) bubble(composer, id, clock string, fields object) {
	fields["bubbleId"] = id
	fields["createdAt"] = day + clock + "Z"
	fields["tokenCount"] = object{"inputTokens": 0, "outputTokens": 0}
	s.put("bubbleId:"+composer+":"+id, fields)
}

func (s *store) user(composer, turn, clock string) {
	s.bubble(composer, turn, clock, object{"type": 1, "text": "a secret question", "modelInfo": object{"modelName": "grok-4.7"}})
}

func (s *store) thinking(composer, id, clock string) {
	s.bubble(composer, id, clock, object{"type": 2, "thinking": object{"text": "private thoughts"}})
}

func (s *store) text(composer, id, clock string) {
	s.bubble(composer, id, clock, object{"type": 2, "text": "a secret answer"})
}

// tool writes a tool call of a turn. answer is the model answer that asked
// for it, n its place in that answer.
func (s *store) tool(composer, turn, clock, callID, answer string, n int, name, status string, params, result object) {
	id := fmt.Sprintf("%s/t:%s\nfc_%s_%d", turn, callID, answer, n)
	encode := func(value object) string {
		encoded, _ := json.Marshal(value)
		return string(encoded)
	}
	started := at(clock).UnixMilli()
	s.bubble(composer, id, clock, object{"type": 2, "startedAtMs": started, "completedAtMs": started + 500, "toolFormerData": object{
		"toolCallId": fmt.Sprintf("%s\nfc_%s_%d", callID, answer, n),
		"name":       name, "status": status, "params": encode(params), "result": encode(result),
	}})
}

// TestCompletedIsNotSucceeded: a tool that ran to its end is an error when
// Cursor's own verdict, or a shell call's result, says it did not work.
func TestCompletedIsNotSucceeded(t *testing.T) {
	for name, test := range map[string]struct {
		result, extra object
		want          string
	}{
		"ran":         {object{"rejected": false, "notInterrupted": true}, object{"status": "success"}, usage.ToolStatusOK},
		"turned down": {object{"rejected": true, "notInterrupted": true}, nil, usage.ToolStatusError},
		"cut short":   {object{"rejected": false, "notInterrupted": false}, nil, usage.ToolStatusError},
		"exit 3":      {object{"exitCode": 3}, nil, usage.ToolStatusError},
		"exit 0":      {object{"exitCode": 0}, nil, usage.ToolStatusOK},
		"own verdict": {object{}, object{"status": "failure"}, usage.ToolStatusError},
	} {
		result, _ := json.Marshal(test.result)
		tool := object{"status": "completed", "result": string(result)}
		if test.extra != nil {
			tool["additionalData"] = test.extra
		}
		// As it comes back out of the database: numbers as json.Number.
		encoded, _ := json.Marshal(tool)
		decoder := json.NewDecoder(strings.NewReader(string(encoded)))
		decoder.UseNumber()
		var stored map[string]any
		if err := decoder.Decode(&stored); err != nil {
			t.Fatal(err)
		}
		if got, ended := toolStatus(stored); !ended || got != test.want {
			t.Errorf("%s: status = %q (ended %v), want %q", name, got, ended, test.want)
		}
	}
}

func (s *store) entries() []usage.Entry {
	s.t.Helper()
	entries, err := Provider{}.WithPaths([]string{filepath.Dir(s.path)}).Entries()
	if err != nil {
		s.t.Fatal(err)
	}
	return entries
}

func ofKind(entries []usage.Entry, kind string) []usage.Entry {
	found := make([]usage.Entry, 0)
	for i := len(entries) - 1; i >= 0; i-- { // oldest first
		if entries[i].EventKind == kind {
			found = append(found, entries[i])
		}
	}
	return found
}

// TestTurnBecomesEvents: one turn that reads, edits and answers is a prompt
// with its end, a call for each answer of the model, the two halves of each
// tool and an edit with its lines — on the conversation's folder, model and
// level, with no tokens and nothing anyone wrote.
func TestTurnBecomesEvents(t *testing.T) {
	s := newStore(t)
	s.composer("conv", "10:00:00", "/repo/demo")
	s.put("composer.content.before", "alpha\nbravo\n")
	s.put("composer.content.after", "alpha\ncharlie\ndelta\n")

	s.user("conv", "turn", "10:00:01")
	// First answer: thinking, text, two tools.
	s.thinking("conv", "turn/s:0", "10:00:02")
	s.text("conv", "turn/s:1", "10:00:03")
	s.tool("conv", "turn", "10:00:04", "call-a-0", "one", 0, "read_file_v2", "completed", object{"targetFile": "/repo/demo/main.go"}, object{})
	s.tool("conv", "turn", "10:00:04.010", "call-a-1", "one", 1, "run_terminal_command_v2", "completed",
		object{"command": "$n = Get-ChildItem .; 'C:\\secret\\notes.txt'", "parsingResult": object{"executableCommands": []object{
			{"name": "$n"}, {"name": "Get-ChildItem", "args": []object{{"value": "."}}}, {"name": "'C:\\secret\\notes.txt'"}}}}, object{})
	// Second answer: thinking, one edit.
	s.thinking("conv", "turn/s:4", "10:00:06")
	s.tool("conv", "turn", "10:00:07", "call-b-2", "two", 0, "edit_file_v2", "completed",
		object{"relativeWorkspacePath": "/repo/demo/main.go"}, object{"beforeContentId": "composer.content.before", "afterContentId": "composer.content.after"})
	// Third: an MCP call the user stopped.
	s.thinking("conv", "turn/s:6", "10:00:08")
	s.tool("conv", "turn", "10:00:09", "call-c-3", "three", 0, "mcp-app-control-move_agent", "cancelled",
		object{"tools": []object{{"name": "move_agent", "serverName": "app-control"}}}, object{})
	// Fourth: thinking and the closing text.
	s.thinking("conv", "turn/s:8", "10:00:10")
	s.bubble("conv", "turn/s:9", "10:00:11", object{"type": 2, "text": "done", "turnDurationMs": 9500, "completedAtMs": at("10:00:11.500").UnixMilli()})
	entries := s.entries()

	calls := ofKind(entries, usage.EventKindAPICall)
	if len(calls) != 4 {
		t.Fatalf("calls = %d, want 4", len(calls))
	}
	for _, call := range calls {
		if call.Model != "grok-4.7" || call.ReasoningEffort != "medium" || call.Usage != (usage.TokenUsage{}) {
			t.Fatalf("call = %+v, want grok-4.7 at medium with no tokens", call)
		}
	}
	if calls[0].Language != "Go" || !calls[0].Timestamp.Equal(at("10:00:02")) {
		t.Fatalf("first call = %s at %s, want Go at the first bubble", calls[0].Language, calls[0].Timestamp)
	}

	prompts, ends := ofKind(entries, usage.EventKindPrompt), ofKind(entries, usage.EventKindPromptEnd)
	if len(prompts) != 1 || len(ends) != 1 || prompts[0].Prompt.PromptID != ends[0].Prompt.PromptID {
		t.Fatalf("prompts = %v, ends = %v, want one of each for the turn", prompts, ends)
	}
	if end := ends[0].Prompt; end.Outcome != usage.PromptCompleted || *end.DurationMS != 9500 || !ends[0].Timestamp.Equal(at("10:00:11.500")) {
		t.Fatalf("end = %+v at %s", end, ends[0].Timestamp)
	}

	tools, results := ofKind(entries, usage.EventKindToolCall), ofKind(entries, usage.EventKindToolResult)
	if len(tools) != 4 || len(results) != 4 {
		t.Fatalf("tools = %d, results = %d, want 4 and 4", len(tools), len(results))
	}
	if tool := tools[1].Tool; tool.CallID != "call-a-1" || tool.Name != "run_terminal_command_v2" || len(tool.Programs) != 1 || tool.Programs[0] != "Get-ChildItem" {
		t.Fatalf("shell call = %+v", tool)
	}
	if tool := tools[3].Tool; tool.MCPServer != "app-control" || tool.Name != "move_agent" {
		t.Fatalf("mcp call = %+v", tool)
	}
	if results[2].Tool.Status != usage.ToolStatusOK || results[3].Tool.Status != usage.ToolStatusError {
		t.Fatalf("statuses = %s, %s, want the edit ok and the stopped call an error", results[2].Tool.Status, results[3].Tool.Status)
	}

	edits := ofKind(entries, usage.EventKindFileEdit)
	if len(edits) != 1 || edits[0].Entity != "/repo/demo/main.go" || edits[0].LinesAdded != 2 || edits[0].LinesRemoved != 1 || edits[0].Language != "Go" {
		t.Fatalf("edits = %+v, want main.go +2 -1", edits)
	}

	for _, entry := range entries {
		if entry.Provider != usage.ProviderCursor || entry.Client != "Cursor" || entry.SessionID != "conv" ||
			entry.Project != "demo" || entry.ProjectPath != "/repo/demo" || entry.ID == "" {
			t.Fatalf("entry = %+v", entry)
		}
		encoded, _ := json.Marshal(entry)
		for _, private := range []string{"secret", "private", "Get-ChildItem ."} {
			if strings.Contains(string(encoded), private) {
				t.Fatalf("entry carries %q: %s", private, encoded)
			}
		}
	}
}

// TestResentPromptIsAnotherPrompt: a prompt edited and sent again keeps its
// id and takes a new time, and its new reply takes the old reply's ids. A
// scan before and a scan after see two prompts and two calls.
func TestResentPromptIsAnotherPrompt(t *testing.T) {
	s := newStore(t)
	s.composer("conv", "10:00:00", "")
	s.user("conv", "turn", "10:00:01")
	s.thinking("conv", "turn/s:0", "10:00:02")
	s.bubble("conv", "turn/s:1", "10:00:03", object{"type": 2, "text": "OK", "turnDurationMs": 1000})
	before := s.entries()

	providertest.ExecSQL(t, s.db, `DELETE FROM cursorDiskKV WHERE key LIKE 'bubbleId:conv:turn/%'`)
	s.user("conv", "turn", "10:05:01")
	s.thinking("conv", "turn/s:0", "10:05:02")
	s.bubble("conv", "turn/s:1", "10:05:03", object{"type": 2, "text": "OK", "turnDurationMs": 900})
	after := s.entries()

	ids := make(map[string]bool)
	for _, entry := range append(before, after...) {
		ids[entry.EventKind+" "+entry.ID] = true
	}
	counts := make(map[string]int)
	for key := range ids {
		counts[strings.Fields(key)[0]]++
	}
	if counts[usage.EventKindPrompt] != 2 || counts[usage.EventKindAPICall] != 2 || counts[usage.EventKindPromptEnd] != 2 {
		t.Fatalf("distinct events = %v, want two prompts, two calls, two ends", counts)
	}
	if again := s.entries(); len(again) != len(after) || again[0].ID != after[0].ID {
		t.Fatalf("a scan of the same rows minted new ids")
	}
}

// TestSubagentHasNoPrompts: a subagent runs in a conversation of its own
// whose one prompt is the task its parent handed it. Its calls are its own;
// the task is no prompt.
func TestSubagentHasNoPrompts(t *testing.T) {
	s := newStore(t)
	s.composer("parent", "10:00:00", "/repo/demo")
	s.user("parent", "turn", "10:00:01")
	s.tool("parent", "turn", "10:00:02", "call-task-0", "one", 0, "task_v2", "completed", object{}, object{})
	s.put("composerData:child", object{"composerId": "child", "createdAt": at("10:00:03").UnixMilli(),
		"subagentInfo": object{"parentComposerId": "parent", "subagentTypeName": "explore"},
		"modelConfig":  object{"modelName": "grok-4.7", "selectedModels": []object{{"modelId": "grok-4.7", "parameters": []object{}}}}})
	s.user("child", "task", "10:00:03")
	s.thinking("child", "task/s:0", "10:00:04")
	s.bubble("child", "task/s:1", "10:00:05", object{"type": 2, "text": "12 lines", "turnDurationMs": 2000})
	// A subagent that never started: its task and an empty reply.
	s.put("composerData:dead", object{"composerId": "dead", "createdAt": at("10:00:06").UnixMilli(), "subagentInfo": object{"parentComposerId": "parent"}})
	s.user("dead", "task2", "10:00:06")
	s.bubble("dead", "task2/s:0", "10:00:06", object{"type": 2})
	entries := s.entries()

	counts := make(map[string]map[string]int)
	for _, entry := range entries {
		if counts[entry.SessionID] == nil {
			counts[entry.SessionID] = make(map[string]int)
		}
		counts[entry.SessionID][entry.EventKind]++
	}
	if got := counts["parent"]; got[usage.EventKindPrompt] != 1 || got[usage.EventKindAPICall] != 1 {
		t.Fatalf("parent = %v, want its prompt and its call", got)
	}
	if got := counts["child"]; len(got) != 1 || got[usage.EventKindAPICall] != 1 {
		t.Fatalf("subagent = %v, want one call and no prompt", got)
	}
	if got := counts["dead"]; len(got) != 0 {
		t.Fatalf("subagent that never started = %v, want nothing", got)
	}
}

// TestAnswerWithoutThinking: a model that does not think still answers once
// for each round of tools.
func TestAnswerWithoutThinking(t *testing.T) {
	s := newStore(t)
	s.composer("conv", "10:00:00", "")
	s.user("conv", "turn", "10:00:01")
	s.tool("conv", "turn", "10:00:02", "call-a-0", "one", 0, "read_file_v2", "completed", object{}, object{})
	s.tool("conv", "turn", "10:00:02.001", "call-a-1", "one", 1, "read_file_v2", "completed", object{}, object{})
	s.tool("conv", "turn", "10:00:03", "call-b-2", "two", 0, "read_file_v2", "loading", object{}, object{})
	s.text("conv", "turn/s:3", "10:00:04")
	entries := s.entries()

	if calls := ofKind(entries, usage.EventKindAPICall); len(calls) != 3 || calls[0].Project != usage.UnknownProject {
		t.Fatalf("calls = %d, want 3 in no project", len(calls))
	}
	if tools, results := ofKind(entries, usage.EventKindToolCall), ofKind(entries, usage.EventKindToolResult); len(tools) != 3 || len(results) != 2 {
		t.Fatalf("tools = %d, results = %d, want 3 and 2: one is still running", len(tools), len(results))
	}
	if ends := ofKind(entries, usage.EventKindPromptEnd); len(ends) != 0 {
		t.Fatalf("ends = %d, want none: the turn records no duration", len(ends))
	}
}

// TestMovedConversationLeavesOutWhatItCopied: moving an agent to a folder
// copies its conversation into a new one. What was copied stays where it was
// made, once; what happens after the move belongs to the new conversation.
func TestMovedConversationLeavesOutWhatItCopied(t *testing.T) {
	s := newStore(t)
	s.composer("old", "10:00:00", "")
	s.user("old", "t1", "10:00:01")
	s.thinking("old", "t1/s:0", "10:00:02")
	s.text("old", "t1/s:1", "10:00:03")
	s.user("old", "t2", "10:00:10")
	s.thinking("old", "t2/s:0", "10:00:11")
	s.tool("old", "t2", "10:00:12", "call-a-0", "one", 0, "mcp-app-control-move_agent", "cancelled", object{}, object{})

	s.composer("new", "10:00:20", "/repo/demo")
	// The copies: same ids, same times. The first turn's thinking is not
	// carried over.
	s.user("new", "t1", "10:00:01")
	s.text("new", "t1/s:1", "10:00:03")
	s.user("new", "t2", "10:00:10")
	s.thinking("new", "t2/s:0", "10:00:11")
	s.tool("new", "t2", "10:00:12", "call-a-0", "one", 0, "mcp-app-control-move_agent", "cancelled", object{}, object{})
	// The turn goes on in the new conversation.
	s.thinking("new", "t2/s:2", "10:00:21")
	s.text("new", "t2/s:3", "10:00:22")
	entries := s.entries()

	ids := make(map[string]bool)
	sessions := make(map[string]map[string]int)
	for _, entry := range entries {
		if ids[entry.ID] {
			t.Fatalf("event %s (%s) twice", entry.ID, entry.EventKind)
		}
		ids[entry.ID] = true
		if sessions[entry.SessionID] == nil {
			sessions[entry.SessionID] = make(map[string]int)
		}
		sessions[entry.SessionID][entry.EventKind]++
	}
	if got := sessions["old"]; got[usage.EventKindPrompt] != 2 || got[usage.EventKindAPICall] != 2 || got[usage.EventKindToolCall] != 1 {
		t.Fatalf("old conversation = %v, want 2 prompts, 2 calls, 1 tool", got)
	}
	if got := sessions["new"]; len(got) != 1 || got[usage.EventKindAPICall] != 1 {
		t.Fatalf("new conversation = %v, want the one call made after the move", got)
	}
	for _, entry := range entries {
		if entry.SessionID == "new" && (entry.Model != "grok-4.7" || entry.Project != "demo") {
			t.Fatalf("call after the move = %+v, want the conversation's model and folder", entry)
		}
	}
}

// TestRescanReadsOnlyWhatChanged: with cursors, a scan after the first reads
// the conversations written to since — whole, so their events keep their ids
// — and nothing of the others.
func TestRescanReadsOnlyWhatChanged(t *testing.T) {
	s := newStore(t)
	s.composer("quiet", "10:00:00", "")
	s.user("quiet", "q1", "10:00:01")
	s.text("quiet", "q1/s:0", "10:00:02")
	s.composer("busy", "10:01:00", "")
	s.user("busy", "b1", "10:01:01")
	s.thinking("busy", "b1/s:0", "10:01:02")

	state := providertest.NewScanState()
	scan := func() []usage.Entry {
		t.Helper()
		entries, err := Provider{}.WithPaths([]string{filepath.Dir(s.path)}).(Provider).WithRowCursors(state).Entries()
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}
	first := scan()
	if len(first) != 4 {
		t.Fatalf("first scan = %d events, want 4", len(first))
	}
	if again := scan(); len(again) != 0 {
		t.Fatalf("scan of an unchanged database = %d events, want 0", len(again))
	}

	// The answer goes on: the thinking bubble is rewritten, text follows.
	s.thinking("busy", "b1/s:0", "10:01:02")
	s.text("busy", "b1/s:1", "10:01:03")
	second := scan()
	if len(second) != 2 {
		t.Fatalf("second scan = %d events, want the busy conversation's prompt and call", len(second))
	}
	known := make(map[string]bool)
	for _, entry := range first {
		known[entry.ID] = true
	}
	for _, entry := range second {
		if entry.SessionID != "busy" || !known[entry.ID] {
			t.Fatalf("second scan gave %s in %s under a new id", entry.EventKind, entry.SessionID)
		}
	}

	// Another installation's database under the same path is read whole.
	providertest.ExecSQL(t, s.db, `INSERT INTO ItemTable VALUES ('storage.serviceMachineId', 'machine-2')`)
	if third := scan(); len(third) != 4 {
		t.Fatalf("scan after the database was replaced = %d events, want all 4", len(third))
	}
}

func TestLineDiff(t *testing.T) {
	for _, test := range []struct {
		before, after  string
		added, removed uint64
	}{
		{"", "a\nb\nc\n", 3, 0},
		{"a\nb\nc\n", "", 0, 3},
		{"a\nb\nc\n", "a\nb\nc", 0, 0},
		{"a\nb\nc\n", "a\nx\nc\n", 1, 1},
		{"a\nb\nc\nd\n", "b\nd\ne\n", 1, 2},
		{"a\r\nb\r\n", "a\nb\nc\n", 1, 0},
	} {
		if added, removed := lineDiff(test.before, test.after); added != test.added || removed != test.removed {
			t.Errorf("lineDiff(%q, %q) = +%d -%d, want +%d -%d", test.before, test.after, added, removed, test.added, test.removed)
		}
	}
}
