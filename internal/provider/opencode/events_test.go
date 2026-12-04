package opencode

import (
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/providertest"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

func byKind(entries []usage.Entry, kind string) []usage.Entry {
	kept := make([]usage.Entry, 0)
	for _, entry := range entries {
		if entry.EventKind == kind {
			kept = append(kept, entry)
		}
	}
	return kept
}

func tools(entries []usage.Entry, kind string) map[string]usage.ToolCall {
	found := make(map[string]usage.ToolCall)
	for _, entry := range byKind(entries, kind) {
		found[entry.Tool.CallID] = *entry.Tool
	}
	return found
}

func prompts(entries []usage.Entry, kind string) map[string]usage.PromptTurn {
	found := make(map[string]usage.PromptTurn)
	for _, entry := range byKind(entries, kind) {
		found[entry.Prompt.PromptID] = *entry.Prompt
	}
	return found
}

func addV2Parts(t *testing.T, path string, parts [][3]any) {
	t.Helper()
	db := providertest.OpenTestSQLite(t, path)
	defer db.Close()
	for _, row := range parts {
		if _, err := db.Exec(`INSERT INTO session_part (message_id, session_id, ordinal, type, data) VALUES (?, 'ses', ?, 'tool', ?)`, row[0], row[1], row[2]); err != nil {
			t.Fatal(err)
		}
	}
}

// Rows shaped like a 1.19.6 database: one prompt answered in two steps with
// four tool calls, a prompt the user interrupted, and a /compact.
func TestOpenCodeV1ToolsAndPrompts(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-u1", sessionID: "ses-1", created: 1796354810000, data: `{"role":"user","time":{"created":1796354810000},"agent":"build","model":{"providerID":"opencode","modelID":"big-pickle"}}`},
			{id: "msg-a1", sessionID: "ses-1", created: 1796354811000, data: `{"role":"assistant","parentID":"msg-u1","modelID":"big-pickle","finish":"tool-calls","path":{"cwd":"/repo/demo"},"time":{"created":1796354811000,"completed":1796354813000},"tokens":{"input":100,"output":10,"reasoning":0,"cache":{"read":0,"write":0}}}`},
			{id: "msg-a2", sessionID: "ses-1", created: 1796354814000, data: `{"role":"assistant","parentID":"msg-u1","modelID":"big-pickle","finish":"stop","path":{"cwd":"/repo/demo"},"time":{"created":1796354814000,"completed":1796354816500},"tokens":{"input":120,"output":5,"reasoning":0,"cache":{"read":0,"write":0}}}`},
			{id: "msg-u2", sessionID: "ses-1", created: 1796354820000, data: `{"role":"user","time":{"created":1796354820000}}`},
			{id: "msg-a3", sessionID: "ses-1", created: 1796354820500, data: `{"role":"assistant","parentID":"msg-u2","modelID":"big-pickle","path":{"cwd":"/repo/demo"},"time":{"created":1796354820500,"completed":1796354826000},"tokens":{"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},"error":{"name":"MessageAbortedError","data":{"message":"Aborted"}}}`},
			{id: "msg-u3", sessionID: "ses-1", created: 1796354830000, data: `{"role":"user","time":{"created":1796354830000}}`},
			{id: "msg-a4", sessionID: "ses-1", created: 1796354830500, data: `{"role":"assistant","parentID":"msg-u3","modelID":"big-pickle","summary":true,"finish":"stop","time":{"created":1796354830500,"completed":1796354835000},"tokens":{"input":50,"output":40,"reasoning":0,"cache":{"read":0,"write":0}}}`},
			{id: "msg-u4", sessionID: "ses-1", created: 1796354840000, data: `{"role":"user","time":{"created":1796354840000}}`},
			{id: "msg-a5", sessionID: "ses-1", created: 1796354840500, data: `{"role":"assistant","parentID":"msg-u4","modelID":"big-pickle","finish":"tool-calls","time":{"created":1796354840500,"completed":1796354841000},"tokens":{"input":60,"output":4,"reasoning":0,"cache":{"read":0,"write":0}}}`},
		},
		[]openCodeRow{
			{id: "p1", sessionID: "msg-a1", data: `{"type":"tool","tool":"read","callID":"call_read","state":{"status":"completed","input":{"filePath":"/repo/demo/calc.py"},"time":{"start":1796354812493,"end":1796354812500}}}`},
			{id: "p2", sessionID: "msg-a1", data: `{"type":"tool","tool":"bash","callID":"call_bash","state":{"status":"completed","input":{"command":"go test ./... | tail -3"},"metadata":{"exit":1},"time":{"start":1796354812600,"end":1796354812900}}}`},
			{id: "p3", sessionID: "msg-a1", data: `{"type":"tool","tool":"glob","callID":"call_glob","state":{"status":"error","input":{"pattern":"**/calc.py"},"error":"boom","time":{"start":1796354812910,"end":1796354812920}}}`},
			{id: "p4", sessionID: "msg-a1", data: `{"type":"tool","tool":"edit","callID":"call_edit","state":{"status":"running","input":{"filePath":"/repo/demo/calc.py"}}}`},
			{id: "p5", sessionID: "msg-a1", data: `{"type":"text","text":"done"}`},
			{id: "p6", sessionID: "msg-u3", data: `{"type":"compaction","auto":false}`},
		})

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(calls(entries)); got != 4 {
		t.Fatalf("calls = %d, want 4", got)
	}

	invoked := tools(entries, usage.EventKindToolCall)
	if len(invoked) != 4 {
		t.Fatalf("tool calls = %d, want 4: %+v", len(invoked), invoked)
	}
	if got := invoked["call_bash"]; got.Name != "bash" || len(got.Programs) != 2 || got.Programs[0] != "go" || got.Programs[1] != "tail" {
		t.Fatalf("bash call = %+v, want its programs and no arguments", got)
	}
	outcomes := tools(entries, usage.EventKindToolResult)
	want := map[string]string{"call_read": usage.ToolStatusOK, "call_bash": usage.ToolStatusError, "call_glob": usage.ToolStatusError}
	if len(outcomes) != len(want) {
		t.Fatalf("tool results = %+v, want one per finished call and none for the running edit", outcomes)
	}
	for id, status := range want {
		if outcomes[id].Status != status {
			t.Fatalf("%s status = %q, want %q", id, outcomes[id].Status, status)
		}
	}
	for _, entry := range byKind(entries, usage.EventKindToolCall) {
		if entry.Tool.CallID == "call_read" {
			if entry.Timestamp.UnixMilli() != 1796354812493 || entry.Model != "big-pickle" || entry.ProjectPath != "/repo/demo" || entry.SessionID != "ses-1" {
				t.Fatalf("read call = %+v, want the part's start time and the message's model and project", entry)
			}
			if entry.Usage != (usage.TokenUsage{}) || len(entry.Files) != 0 {
				t.Fatalf("a tool event carries no tokens or files: %+v", entry)
			}
		}
	}

	started := prompts(entries, usage.EventKindPrompt)
	if len(started) != 3 {
		t.Fatalf("prompts = %+v, want msg-u1, msg-u2, msg-u4 (the /compact is not one)", started)
	}
	ended := prompts(entries, usage.EventKindPromptEnd)
	if len(ended) != 2 {
		t.Fatalf("prompt ends = %+v, want two: the last one stopped on a tool call and never ended", ended)
	}
	if got := ended["msg-u1"]; got.Outcome != usage.PromptCompleted || got.DurationMS == nil || *got.DurationMS != 6500 || got.FirstTokenMS != nil {
		t.Fatalf("first prompt end = %+v, want completed after 6500ms and no first-token time", got)
	}
	if got := ended["msg-u2"]; got.Outcome != usage.PromptAborted {
		t.Fatalf("interrupted prompt end = %+v, want aborted", got)
	}
}

// Rows shaped like a 2.4.4 database: a prompt with tool calls, a subagent's
// result waking the session, and an interrupted prompt.
func TestOpenCodeV2ToolsPromptsAndFileChanges(t *testing.T) {
	path := writeOpenCodeDB(t, nil, nil, nil)
	const model = `"model":{"id":"claude-haiku-5-5","providerID":"anthropic","variant":"default"}`
	writeOpenCodeV2(t, path,
		[][4]string{{"ses", "/repo/demo", "", ""}},
		[][5]any{
			{"msg-u1", "ses", "user", 4, `{"text":"secret words","time":{"created":1796355374530}}`},
			{"msg-a1", "ses", "assistant", 5, `{"time":{"created":1796355374548,"firstToken":1796355375703,"completed":1796355375900},` + model + `,"finish":"tool-calls","tokens":{"input":4,"output":74,"reasoning":0,"cache":{"read":0,"write":14444}}}`},
			{"msg-a2", "ses", "assistant", 17, `{"time":{"created":1796355375928,"firstToken":1796355377237,"completed":1796355380340},` + model + `,"finish":"stop","tokens":{"input":2,"output":4,"reasoning":108,"cache":{"read":14444,"write":161}}}`},
			{"msg-i1", "ses", "idle", 23, `{"time":{"created":1796355380403},"outcome":"succeeded"}`},
			{"msg-s1", "ses", "synthetic", 27, `{"metadata":{"source":"subagent","childID":"ses-child","state":"completed"},"time":{"created":1796355539329},"text":"<background-result>3</background-result>"}`},
			{"msg-a3", "ses", "assistant", 28, `{"time":{"created":1796355539335,"firstToken":1796355540616,"completed":1796355540660},` + model + `,"finish":"stop","tokens":{"input":2,"output":3,"reasoning":0,"cache":{"read":14605,"write":0}}}`},
			{"msg-i2", "ses", "idle", 34, `{"time":{"created":1796355540669},"outcome":"succeeded"}`},
			{"msg-u2", "ses", "user", 38, `{"text":"write an essay","time":{"created":1796355582450}}`},
			{"msg-a4", "ses", "assistant", 39, `{"time":{"created":1796355582456,"firstToken":1796355583821,"completed":1796355589516},` + model + `,"finish":"error","error":{"type":"aborted","message":"Step interrupted"}}`},
			{"msg-i3", "ses", "idle", 47, `{"time":{"created":1796355589517},"outcome":"interrupted"}`},
			{"msg-c1", "ses", "compaction", 52, `{"status":"completed","time":{"created":1796355595492}}`},
			{"msg-i4", "ses", "idle", 55, `{"time":{"created":1796355600262},"outcome":"succeeded"}`},
		})
	addV2Parts(t, path, [][3]any{
		{"msg-a1", 0, `{"type":"tool","id":"toolu_read","name":"read","state":{"status":"completed","input":{"path":"/repo/demo/calc.py"}},"time":{"created":1796355375705,"ran":1796355375862,"completed":1796355375867}}`},
		{"msg-a1", 1, `{"type":"tool","id":"toolu_edit","name":"edit","state":{"status":"completed","input":{"path":"/repo/demo/calc.py","oldString":"a","newString":"b"},"metadata":{"files":[{"file":"calc.py","status":"modified","additions":4,"deletions":1}]}},"time":{"created":1796355377950,"ran":1796355377965,"completed":1796355377974}}`},
		{"msg-a1", 2, `{"type":"tool","id":"toolu_write","name":"write","state":{"status":"completed","input":{"path":"/repo/demo/test_calc.py","content":"from calc import mul\n\nassert mul(3, 4) == 12\n"},"metadata":{"truncated":false}},"time":{"created":1796355377958,"ran":1796355377966,"completed":1796355377972}}`},
		{"msg-a1", 3, `{"type":"tool","id":"toolu_shell","name":"shell","state":{"status":"completed","input":{"command":"wc -l calc.py","workdir":"/repo/demo"},"metadata":{"status":"completed","exit":0}},"time":{"created":1796355537365,"ran":1796355537792,"completed":1796355538143}}`},
	})

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	api := calls(entries)
	if len(api) != 3 {
		t.Fatalf("calls = %d, want 3", len(api))
	}
	var edited usage.Entry
	for _, entry := range api {
		if len(entry.Files) > 0 {
			edited = entry
		}
	}
	if len(edited.Files) != 2 || edited.LinesAdded != 7 || edited.LinesRemoved != 1 || edited.Language != "Python" {
		t.Fatalf("file changes = %+v (+%d -%d, %s), want calc.py +4 -1 and test_calc.py +3, in Python", edited.Files, edited.LinesAdded, edited.LinesRemoved, edited.Language)
	}
	for _, file := range edited.Files {
		if file.Path != "/repo/demo/calc.py" && file.Path != "/repo/demo/test_calc.py" {
			t.Fatalf("file path = %q, want it absolute", file.Path)
		}
	}

	invoked := tools(entries, usage.EventKindToolCall)
	outcomes := tools(entries, usage.EventKindToolResult)
	if len(invoked) != 4 || len(outcomes) != 4 {
		t.Fatalf("tool calls / results = %d / %d, want 4 / 4", len(invoked), len(outcomes))
	}
	if got := invoked["toolu_shell"]; got.Name != "shell" || len(got.Programs) != 1 || got.Programs[0] != "wc" {
		t.Fatalf("shell call = %+v", got)
	}
	if outcomes["toolu_edit"].Status != usage.ToolStatusOK {
		t.Fatalf("edit result = %+v", outcomes["toolu_edit"])
	}

	started := prompts(entries, usage.EventKindPrompt)
	if len(started) != 3 || started["msg-u1"].Origin != "" || started["msg-s1"].Origin != "task_notification" {
		t.Fatalf("prompts = %+v, want two typed and the subagent's result", started)
	}
	ended := prompts(entries, usage.EventKindPromptEnd)
	if len(ended) != 3 {
		t.Fatalf("prompt ends = %+v, want three (the idle after /compact ends nothing)", ended)
	}
	first := ended["msg-u1"]
	if first.Outcome != usage.PromptCompleted || first.DurationMS == nil || *first.DurationMS != 5873 || first.FirstTokenMS == nil || *first.FirstTokenMS != 1173 {
		t.Fatalf("first prompt end = %+v, want completed, 5873ms, first token at 1173ms", first)
	}
	if got := ended["msg-u2"]; got.Outcome != usage.PromptAborted || got.FirstTokenMS == nil || *got.FirstTokenMS != 1371 {
		t.Fatalf("interrupted prompt end = %+v", got)
	}
	for _, entry := range entries {
		if entry.EventKind != usage.EventKindAPICall && (entry.Usage != (usage.TokenUsage{}) || len(entry.Files) != 0 || entry.LinesAdded != 0) {
			t.Fatalf("%s event carries tokens or lines: %+v", entry.EventKind, entry)
		}
	}
}

// A subagent's session opens with the task its parent gave it. That is not a
// prompt; its tools are still its own.
func TestOpenCodeSubagentSessionEmitsNoPrompts(t *testing.T) {
	path := writeOpenCodeDB(t, nil, nil, nil)
	writeOpenCodeV2(t, path,
		[][4]string{{"ses", "/repo/demo", "", ""}},
		[][5]any{
			{"msg-u1", "ses", "user", 4, `{"text":"You are a subagent","time":{"created":1796355534319}}`},
			{"msg-a1", "ses", "assistant", 5, `{"time":{"created":1796355534325,"firstToken":1796355535610},"model":{"id":"m","providerID":"p"},"finish":"stop","tokens":{"input":5,"output":1,"reasoning":0,"cache":{"read":0,"write":0}}}`},
			{"msg-i1", "ses", "idle", 27, `{"time":{"created":1796355539320},"outcome":"succeeded"}`},
		})
	addV2Parts(t, path, [][3]any{
		{"msg-a1", 0, `{"type":"tool","id":"call_glob","name":"glob","state":{"status":"completed","input":{"pattern":"**/calc.py"}},"time":{"created":1796355535611,"completed":1796355536395}}`},
	})
	db := providertest.OpenTestSQLite(t, path)
	if _, err := db.Exec(`ALTER TABLE session_v2 ADD COLUMN parent_id TEXT`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE session_v2 SET parent_id = 'ses-parent'`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(byKind(entries, usage.EventKindPrompt)) + len(byKind(entries, usage.EventKindPromptEnd)); got != 0 {
		t.Fatalf("prompt events = %d, want none in a subagent's session", got)
	}
	if len(calls(entries)) != 1 || len(byKind(entries, usage.EventKindToolCall)) != 1 {
		t.Fatalf("want the subagent's call and its tool: %+v", entries)
	}
}

// A session upgraded from 1.x is in both sets of tables under the same ids.
// Its prompts and tools come out once.
func TestOpenCodeMigratedSessionEmitsEventsOnce(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-u1", sessionID: "ses", created: 1796354810000, data: `{"role":"user","time":{"created":1796354810000}}`},
			{id: "msg-a1", sessionID: "ses", created: 1796354811000, data: `{"role":"assistant","parentID":"msg-u1","modelID":"m","finish":"stop","time":{"created":1796354811000,"completed":1796354813000},"tokens":{"input":100,"output":10,"reasoning":0,"cache":{"read":0,"write":0}}}`},
		},
		[]openCodeRow{
			{id: "p1", sessionID: "msg-a1", data: `{"type":"tool","tool":"read","callID":"call_read","state":{"status":"completed","input":{"filePath":"/repo/demo/a.go"},"time":{"start":1796354812493,"end":1796354812500}}}`},
		})
	writeOpenCodeV2(t, path,
		[][4]string{{"ses", "/repo/demo", "", ""}},
		[][5]any{
			{"msg-u1", "ses", "user", 0, `{"text":"hi","time":{"created":1796354810000}}`},
			{"msg-a1", "ses", "assistant", 1, `{"time":{"created":1796354811000,"completed":1796354813000},"model":{"id":"m","providerID":"p"},"finish":"stop","content":[{"type":"tool","id":"call_read","name":"read","state":{"status":"completed","input":{"path":"/repo/demo/a.go"}}}],"tokens":{"input":100,"output":10,"reasoning":0,"cache":{"read":0,"write":0}}}`},
		})

	entries, err := loadEntries(OpenCode, []string{path}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int)
	for _, entry := range entries {
		counts[entry.EventKind]++
		// The session row's build, on calls, tools and prompts alike.
		if entry.ProviderVersion != "2.4.4" {
			t.Fatalf("%s version = %q, want 2.4.4", entry.EventKind, entry.ProviderVersion)
		}
	}
	want := map[string]int{usage.EventKindAPICall: 1, usage.EventKindToolCall: 1, usage.EventKindToolResult: 1, usage.EventKindPrompt: 1, usage.EventKindPromptEnd: 1}
	for kind, n := range want {
		if counts[kind] != n {
			t.Fatalf("%s = %d, want %d (all: %v)", kind, counts[kind], n, counts)
		}
	}
}
