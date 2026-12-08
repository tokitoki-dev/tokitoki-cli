package antigravity

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/providertest"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

// The fixtures below are built field by field the way real conversations were
// found to be laid out; pb writes the wire format proto.go reads.

type pb []byte

func (b pb) raw(v uint64) pb {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func (b pb) num(field, v uint64) pb { return b.raw(field << 3).raw(v) }

func (b pb) msg(field uint64, data []byte) pb {
	return append(b.raw(field<<3|2).raw(uint64(len(data))), data...)
}

func (b pb) str(field uint64, s string) pb { return b.msg(field, []byte(s)) }

func (b pb) at(field uint64, t time.Time) pb {
	if t.IsZero() {
		return b
	}
	return b.msg(field, pb{}.num(1, uint64(t.Unix())).num(2, uint64(t.Nanosecond())))
}

var t0 = time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)

func sec(n float64) time.Time { return t0.Add(time.Duration(n * float64(time.Second))) }

// spent is a usage message.
func spent(id string, input, output, reasoning, cacheRead uint64) pb {
	b := pb{}.num(1, 1532).num(2, input).num(3, output)
	if cacheRead > 0 {
		b = b.num(5, cacheRead)
	}
	if id != "" {
		b = b.str(7, id).str(11, id).str(12, id)
	}
	if reasoning > 0 {
		b = b.num(9, reasoning)
	}
	return b.num(10, output-reasoning)
}

type fixture struct {
	t    *testing.T
	path string
	db   *sql.DB
}

// newConversation creates an empty conversation database for a product under
// root, the way ~/.gemini holds them.
func newConversation(t *testing.T, root, product, id, workspace, parent string) *fixture {
	t.Helper()
	dir := filepath.Join(root, product, "conversations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f := &fixture{t: t, path: path, db: db}
	f.exec(`CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, status INTEGER, has_subtrajectory INTEGER, metadata BLOB, error_details BLOB, permissions BLOB, task_details BLOB, render_info BLOB, step_payload BLOB, step_format INTEGER)`)
	f.exec(`CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB, size INTEGER)`)
	f.exec(`CREATE TABLE trajectory_meta (trajectory_id TEXT, cascade_id TEXT, trajectory_type INTEGER, source INTEGER)`)
	f.exec(`CREATE TABLE trajectory_metadata_blob (id INTEGER PRIMARY KEY, data BLOB)`)
	f.exec(`INSERT INTO trajectory_meta VALUES ('trajectory', ?, 4, 17)`, id)
	if parent == "" {
		parent = id
	}
	blob := pb{}.msg(1, pb{}.str(1, workspace)).at(2, t0).str(6, parent).str(7, workspace)
	f.exec(`INSERT INTO trajectory_metadata_blob VALUES (1, ?)`, []byte(blob))
	return f
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Exec(query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) step(index int, kind, status uint64, metadata, payload pb) {
	f.t.Helper()
	f.exec(`INSERT OR REPLACE INTO steps (idx, step_type, status, metadata, step_payload) VALUES (?, ?, ?, ?, ?)`,
		index, kind, status, []byte(metadata), []byte(payload))
}

func (f *fixture) prompt(index int, turn string, at time.Time) {
	f.step(index, stepPrompt, statusDone, pb{}.at(1, at).str(12, turn), pb{}.msg(19, pb{}.str(2, "the prompt's text")))
}

// reply is a reply step; calls are the ids of the tool calls it ends with.
func (f *fixture) reply(index int, status uint64, turn string, created, started, finished time.Time, used pb, calls ...string) {
	meta := pb{}.at(1, created).at(6, started).at(8, finished).num(11, 1532).str(12, turn)
	if used != nil {
		meta = meta.msg(9, used)
	}
	body := pb{}.str(6, "response")
	for _, call := range calls {
		body = body.msg(7, pb{}.str(1, call).str(2, "tool"))
	}
	f.step(index, stepResponse, status, meta, pb{}.msg(20, body))
}

// tool is a tool step; result is the packed outcome, or nil for none.
func (f *fixture) tool(index int, status uint64, turn, callID, name, arguments string, created, finished time.Time, resultType string, result pb) {
	meta := pb{}.at(1, created).at(8, finished).num(11, 1532).str(12, turn).
		msg(4, pb{}.str(1, callID).str(2, name).str(3, arguments))
	outcome := pb{}.str(1, "output")
	if resultType != "" {
		outcome = outcome.msg(6, pb{}.str(1, "type.googleapis.com/"+resultType).msg(2, result))
	}
	f.step(index, stepTool, status, meta, pb{}.msg(140, pb{}.msg(2, outcome)))
}

func (f *fixture) request(index int, model, shown string, used pb, steps ...uint64) {
	chat := pb{}.num(3, 1532)
	if used != nil {
		chat = chat.msg(4, used)
	}
	if model != "" {
		chat = chat.str(19, model)
	}
	chat = chat.str(21, shown)
	packed := pb{}
	for _, s := range steps {
		packed = packed.raw(s)
	}
	f.exec(`INSERT OR REPLACE INTO gen_metadata (idx, data) VALUES (?, ?)`, index, []byte(pb{}.msg(1, chat).msg(2, packed)))
}

func load(t *testing.T, root string) []usage.Entry {
	t.Helper()
	entries, err := Provider{}.WithPaths([]string{root}).Entries()
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func ofKind(entries []usage.Entry, kind string) []usage.Entry {
	matched := make([]usage.Entry, 0)
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].EventKind == kind {
			matched = append(matched, entries[i])
		}
	}
	return matched
}

func workspaceFixture(t *testing.T) (dir, uri string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "app")
	return dir, "file://" + filepath.ToSlash(dir)
}

func TestConversationYieldsCallsToolsEditsAndPrompts(t *testing.T) {
	root := t.TempDir()
	dir, uri := workspaceFixture(t)
	f := newConversation(t, root, "antigravity-cli", "conv-1", uri, "")
	edited := filepath.Join(dir, "calc.py")

	f.prompt(0, "turn-1", sec(0))
	f.reply(1, statusDone, "turn-1", sec(0.1), sec(4), sec(5), spent("resp-1", 9000, 248, 214, 0), "call_1")
	f.tool(2, statusDone, "turn-1", "call_1", "edit_file", `{"Path":"calc.py"}`, sec(4.5), sec(6),
		resultFileEdit, pb{}.num(1, 3).str(2, edited).msg(4, pb{}.num(1, 3).num(2, 1)))
	f.reply(3, statusDone, "turn-1", sec(6.1), sec(8), sec(9), spent("resp-2", 2000, 100, 40, 7000), "call_2", "call_3")
	f.tool(4, statusDone, "turn-1", "call_2", "run_command", `{"CommandLine":"python calc.py --check"}`, sec(8.5), sec(10),
		resultRunCommand, pb{}.num(1, 1).str(6, "python calc.py --check"))
	f.tool(5, statusError, "turn-1", "call_3", "read_file", `{"Path":"missing.txt"}`, sec(8.6), sec(10.5), "", nil)
	f.reply(6, statusDone, "turn-1", sec(10.6), sec(12), sec(13), spent("resp-3", 2100, 20, 0, 7400))
	f.request(0, "gemini-4-neon", "Gemini 4 Neon (High)", spent("resp-1", 9000, 248, 214, 0), 1, 2)
	f.request(1, "gemini-4-neon", "Gemini 4 Neon (High)", spent("resp-2", 2000, 100, 40, 7000), 3, 4, 5)
	f.request(2, "gemini-4-neon", "Gemini 4 Neon (High)", spent("resp-3", 2100, 20, 0, 7400), 6)

	entries := load(t, root)

	calls := ofKind(entries, usage.EventKindAPICall)
	if len(calls) != 3 {
		t.Fatalf("api calls = %d, want 3", len(calls))
	}
	first := calls[0]
	want := usage.TokenUsage{InputTokens: 9000, OutputTokens: 34, ReasoningOutputTokens: 214, TotalTokens: 9248}
	if first.Usage != want {
		t.Errorf("first call usage = %+v, want %+v", first.Usage, want)
	}
	if got := calls[1].Usage; got.CacheReadInputTokens != 7000 || got.InputTokens != 2000 || got.OutputTokens != 60 || got.ReasoningOutputTokens != 40 {
		t.Errorf("second call usage = %+v", got)
	}
	if first.ReasoningEffort != "high" {
		t.Errorf("effort = %q, want high", first.ReasoningEffort)
	}
	for _, kind := range []string{usage.EventKindToolCall, usage.EventKindPrompt, usage.EventKindFileEdit} {
		for _, entry := range ofKind(entries, kind) {
			if entry.ReasoningEffort != "" {
				t.Errorf("%s carries effort %q; only a request has one", kind, entry.ReasoningEffort)
			}
		}
	}
	if first.Model != "gemini-4-neon" || first.SessionID != "conv-1" || first.Client != "Antigravity CLI" {
		t.Errorf("first call = model %q session %q client %q", first.Model, first.SessionID, first.Client)
	}
	if first.Project != "app" || first.ProjectPath != dir {
		t.Errorf("project = %q at %q, want app at %q", first.Project, first.ProjectPath, dir)
	}
	if !first.Timestamp.Equal(sec(5)) {
		t.Errorf("first call at %s, want when the reply ended", first.Timestamp)
	}

	tools := ofKind(entries, usage.EventKindToolCall)
	if len(tools) != 3 {
		t.Fatalf("tool calls = %d, want 3", len(tools))
	}
	if got := tools[1].Tool; got.Name != "run_command" || len(got.Programs) != 1 || got.Programs[0] != "python" {
		t.Errorf("command tool = %+v", got)
	}
	statuses := map[string]string{}
	for _, result := range ofKind(entries, usage.EventKindToolResult) {
		statuses[result.Tool.CallID] = result.Tool.Status
	}
	for id, status := range map[string]string{"call_1": usage.ToolStatusOK, "call_2": usage.ToolStatusError, "call_3": usage.ToolStatusError} {
		if statuses[id] != status {
			t.Errorf("result of %s = %q, want %q", id, statuses[id], status)
		}
	}

	edits := ofKind(entries, usage.EventKindFileEdit)
	if len(edits) != 1 {
		t.Fatalf("file edits = %d, want 1", len(edits))
	}
	if e := edits[0]; e.Entity != edited || e.LinesAdded != 3 || e.LinesRemoved != 1 || e.Language != "Python" || e.Usage.TotalTokens != 0 {
		t.Errorf("edit = %q +%d -%d %s tokens %d", e.Entity, e.LinesAdded, e.LinesRemoved, e.Language, e.Usage.TotalTokens)
	}

	starts, ends := ofKind(entries, usage.EventKindPrompt), ofKind(entries, usage.EventKindPromptEnd)
	if len(starts) != 1 || len(ends) != 1 {
		t.Fatalf("prompts = %d started, %d ended, want 1 and 1", len(starts), len(ends))
	}
	end := ends[0].Prompt
	if starts[0].Prompt.PromptID != "turn-1" || end.Outcome != usage.PromptCompleted {
		t.Errorf("prompt = %+v, end = %+v", starts[0].Prompt, end)
	}
	if end.DurationMS == nil || *end.DurationMS != 13000 || end.FirstTokenMS == nil || *end.FirstTokenMS != 4000 {
		t.Errorf("prompt end timings = %v, %v; want 13000 and 4000", end.DurationMS, end.FirstTokenMS)
	}
	for _, entry := range entries {
		if strings.Contains(entry.ID, "prompt's text") || entry.ID == "" {
			t.Errorf("event %s has id %q", entry.EventKind, entry.ID)
		}
	}
}

// diffLine is one line of a file edit's diff.
func diffLine(text string, kind uint64) pb { return pb{}.str(1, text).num(2, kind) }

func TestEditedLinesAreCountedFromTheDiff(t *testing.T) {
	root := t.TempDir()
	dir, uri := workspaceFixture(t)
	f := newConversation(t, root, "antigravity-cli", "conv-1", uri, "")
	f.prompt(0, "turn-1", sec(0))
	f.reply(1, statusDone, "turn-1", sec(0.1), sec(1), sec(2), spent("resp-1", 100, 10, 0, 0), "call_1", "call_2")
	// A new file "fixed\n": Antigravity counts two lines, the second being
	// the nothing after the newline.
	created := pb{}.msg(3, pb{}.msg(3, diffLine("fixed", 1)).msg(3, pb{}.num(2, 1)))
	f.tool(2, statusDone, "turn-1", "call_1", "write_file", `{}`, sec(1.5), sec(3),
		resultFileEdit, pb{}.num(1, 1).str(2, filepath.Join(dir, "notes.md")).msg(3, created).msg(4, pb{}.num(1, 2)))
	// One line replaced in a file whose other lines are listed unchanged.
	replaced := pb{}.num(2, 4).msg(3, pb{}.msg(3, diffLine("def add(a, b):", 3)).
		msg(3, diffLine("    return a - b", 2)).msg(3, diffLine("    return a + b", 1)).msg(3, pb{}.num(2, 3)))
	f.tool(3, statusDone, "turn-1", "call_2", "edit_file", `{}`, sec(1.6), sec(4),
		resultFileEdit, pb{}.num(1, 3).str(2, filepath.Join(dir, "calc.py")).msg(3, replaced).msg(4, pb{}.num(1, 1).num(2, 1)))

	edits := ofKind(load(t, root), usage.EventKindFileEdit)
	if len(edits) != 2 {
		t.Fatalf("file edits = %d, want 2", len(edits))
	}
	if e := edits[0]; e.LinesAdded != 1 || e.LinesRemoved != 0 || e.Language != "Markdown" {
		t.Errorf("created file = +%d -%d %s, want +1 -0 Markdown", e.LinesAdded, e.LinesRemoved, e.Language)
	}
	if e := edits[1]; e.LinesAdded != 1 || e.LinesRemoved != 1 {
		t.Errorf("replaced line = +%d -%d, want +1 -1", e.LinesAdded, e.LinesRemoved)
	}
}

func TestAStepStillBeingWrittenWaits(t *testing.T) {
	root := t.TempDir()
	_, uri := workspaceFixture(t)
	f := newConversation(t, root, "antigravity-cli", "conv-1", uri, "")
	f.prompt(0, "turn-1", sec(0))
	f.reply(1, 2, "turn-1", sec(0.1), sec(4), time.Time{}, spent("resp-1", 9000, 10, 0, 0))
	f.tool(2, 2, "turn-1", "call_1", "run_command", `{"CommandLine":"sleep 60"}`, sec(4.5), time.Time{}, "", nil)

	entries := load(t, root)
	if got := len(ofKind(entries, usage.EventKindAPICall)); got != 0 {
		t.Errorf("api calls of a reply in progress = %d, want 0", got)
	}
	if got := len(ofKind(entries, usage.EventKindToolCall)); got != 1 {
		t.Errorf("tool calls = %d, want the one that started", got)
	}
	if got := len(ofKind(entries, usage.EventKindToolResult)) + len(ofKind(entries, usage.EventKindPromptEnd)); got != 0 {
		t.Errorf("results and prompt ends before anything ended = %d, want 0", got)
	}

	f.reply(1, statusDone, "turn-1", sec(0.1), sec(4), sec(5), spent("resp-1", 9000, 60, 0, 0), "call_1")
	f.tool(2, statusDone, "turn-1", "call_1", "run_command", `{"CommandLine":"sleep 60"}`, sec(4.5), sec(70), resultRunCommand, pb{}.str(6, "sleep 60"))
	f.reply(3, statusError, "turn-1", sec(70.1), time.Time{}, sec(71), nil)

	entries = load(t, root)
	calls := ofKind(entries, usage.EventKindAPICall)
	if len(calls) != 1 || calls[0].Usage.OutputTokens != 60 {
		t.Fatalf("api calls once the reply ended = %+v", calls)
	}
	if got := ofKind(entries, usage.EventKindToolResult); len(got) != 1 || got[0].Tool.Status != usage.ToolStatusOK {
		t.Errorf("tool results = %+v", got)
	}
	ends := ofKind(entries, usage.EventKindPromptEnd)
	if len(ends) != 1 || ends[0].Prompt.Outcome != usage.PromptFailed {
		t.Errorf("prompt ends = %+v, want one that failed", ends)
	}
}

func TestRetriesAndRequestsWithoutAStepAreCounted(t *testing.T) {
	root := t.TempDir()
	_, uri := workspaceFixture(t)
	f := newConversation(t, root, "antigravity", "conv-1", uri, "")
	f.prompt(0, "turn-1", sec(0))
	meta := pb{}.at(1, sec(0.1)).at(6, sec(4)).at(8, sec(5)).num(11, 1532).str(12, "turn-1").
		msg(9, spent("resp-2", 500, 20, 0, 0)).
		msg(28, pb{}.msg(2, spent("resp-1", 400, 5, 0, 0))).
		msg(28, pb{}.msg(2, spent("resp-2", 500, 20, 0, 0)))
	f.step(1, stepResponse, statusDone, meta, pb{}.msg(20, pb{}.str(6, "resp-2")))
	// Named only by the name shown for it, and listing the step counted above.
	f.request(0, "", "Gemini 3.6 Pro (High)", spent("resp-2", 500, 20, 0, 0), 1)
	// A request of the conversation's own, with no step to show for it.
	f.request(1, "", "Gemini 3.6 Pro (High)", spent("resp-3", 300, 7, 0, 0))

	calls := ofKind(load(t, root), usage.EventKindAPICall)
	if len(calls) != 3 {
		t.Fatalf("api calls = %d, want the reply, its retry and the stepless request", len(calls))
	}
	var input uint64
	for _, call := range calls {
		input += call.Usage.InputTokens
		if call.Model != "gemini-3.6-pro" {
			t.Errorf("model = %q, want gemini-3.6-pro", call.Model)
		}
		if call.Client != "Antigravity Desktop" {
			t.Errorf("client = %q", call.Client)
		}
	}
	if input != 1200 {
		t.Errorf("input over all calls = %d, want 1200", input)
	}
}

func TestSubagentBelongsToTheSessionThatLaunchedIt(t *testing.T) {
	root := t.TempDir()
	_, uri := workspaceFixture(t)
	parent := newConversation(t, root, "antigravity-cli", "parent", uri, "")
	parent.prompt(0, "turn-1", sec(0))
	parent.reply(1, statusDone, "turn-1", sec(0.1), sec(1), sec(2), spent("resp-1", 100, 10, 0, 0))

	child := newConversation(t, root, "antigravity-cli", "child", uri, "parent")
	child.step(0, stepNotice, statusDone, pb{}.at(1, sec(3)).str(12, "turn-9"), nil)
	child.reply(1, statusDone, "turn-9", sec(3.1), sec(4), sec(5), spent("resp-2", 200, 20, 0, 0))

	entries := load(t, root)
	calls := ofKind(entries, usage.EventKindAPICall)
	if len(calls) != 2 {
		t.Fatalf("api calls = %d, want 2", len(calls))
	}
	for _, call := range calls {
		if call.SessionID != "parent" {
			t.Errorf("call in session %q, want parent", call.SessionID)
		}
	}
	if got := len(ofKind(entries, usage.EventKindPrompt)); got != 1 {
		t.Errorf("prompts = %d, want only the one a person gave", got)
	}
}

func TestANoticeThatStartsATurnIsAPrompt(t *testing.T) {
	root := t.TempDir()
	_, uri := workspaceFixture(t)
	f := newConversation(t, root, "antigravity-cli", "conv-1", uri, "")
	f.prompt(0, "turn-1", sec(0))
	f.reply(1, statusDone, "turn-1", sec(0.1), sec(1), sec(2), spent("resp-1", 100, 10, 0, 0), "call_1")
	// The command runs on in the background; the model says so and stops.
	f.tool(2, statusDone, "turn-1", "call_1", "run_command", `{"CommandLine":"sleep 40"}`, sec(1.5), sec(42), resultRunCommand, pb{}.str(6, "sleep 40"))
	f.reply(3, statusDone, "turn-1", sec(12), sec(13), sec(14), spent("resp-2", 100, 10, 0, 0))
	// It ends; the system says so, and the model answers that.
	f.step(4, stepNotice, statusDone, pb{}.at(1, sec(42)).at(8, sec(42)).str(12, "turn-2"), nil)
	f.reply(5, statusDone, "turn-2", sec(42.1), sec(45), sec(46), spent("resp-3", 100, 10, 0, 0))
	// A notice inside a turn a person started is not a prompt of its own.
	f.prompt(6, "turn-3", sec(50))
	f.step(7, stepNotice, statusDone, pb{}.at(1, sec(50.1)).str(12, "turn-3"), nil)
	f.reply(8, statusDone, "turn-3", sec(50.2), sec(51), sec(52), spent("resp-4", 100, 10, 0, 0))

	entries := load(t, root)
	origins := map[string]string{}
	for _, start := range ofKind(entries, usage.EventKindPrompt) {
		origins[start.Prompt.PromptID] = start.Prompt.Origin
	}
	want := map[string]string{"turn-1": "human", "turn-2": "task_notification", "turn-3": "human"}
	if len(origins) != len(want) {
		t.Fatalf("prompts = %v, want %v", origins, want)
	}
	for turn, origin := range want {
		if origins[turn] != origin {
			t.Errorf("origin of %s = %q, want %q", turn, origins[turn], origin)
		}
	}
	ends := map[string]int64{}
	for _, end := range ofKind(entries, usage.EventKindPromptEnd) {
		ends[end.Prompt.PromptID] = *end.Prompt.DurationMS
	}
	if len(ends) != 3 || ends["turn-1"] != 14000 || ends["turn-2"] != 4000 {
		t.Errorf("prompt ends = %v, want turn-1 over at its last reply and turn-2 four seconds after the notice", ends)
	}
}

func TestACopyYieldsTheSameEvents(t *testing.T) {
	root := t.TempDir()
	_, uri := workspaceFixture(t)
	for _, product := range []string{"antigravity-ide", "antigravity-backup"} {
		f := newConversation(t, root, product, "conv-1", uri, "")
		f.prompt(0, "turn-1", sec(0))
		f.reply(1, statusDone, "turn-1", sec(0.1), sec(1), sec(2), spent("resp-1", 100, 10, 0, 0), "call_1")
		f.tool(2, statusDone, "turn-1", "call_1", "read_file", `{}`, sec(1.5), sec(3), "", nil)
	}

	ids := make(map[string]int)
	for _, entry := range load(t, root) {
		ids[entry.ID]++
	}
	if len(ids) != 4 {
		t.Errorf("distinct events = %d, want 4", len(ids))
	}
	for id, count := range ids {
		if count != 2 {
			t.Errorf("event %s read %d times, want once from each copy", id, count)
		}
	}
}

func TestAConversationNothingWroteToIsNotReadAgain(t *testing.T) {
	root := t.TempDir()
	_, uri := workspaceFixture(t)
	quiet := newConversation(t, root, "antigravity-cli", "quiet", uri, "")
	quiet.prompt(0, "turn-1", sec(0))
	quiet.reply(1, statusDone, "turn-1", sec(0.1), sec(1), sec(2), spent("resp-1", 100, 10, 0, 0))
	busy := newConversation(t, root, "antigravity-cli", "busy", uri, "")
	busy.prompt(0, "turn-2", sec(10))

	state := providertest.NewScanState()
	scan := func() []usage.Entry {
		t.Helper()
		entries, err := Provider{}.WithPaths([]string{root}).(Provider).WithFileFilter(state.Changed).Entries()
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}

	if got := len(scan()); got != 4 {
		t.Fatalf("first scan = %d events, want 4", got)
	}
	if got := len(scan()); got != 0 {
		t.Fatalf("scan with nothing written = %d events, want 0", got)
	}

	busy.reply(1, statusDone, "turn-2", sec(10.1), sec(11), sec(12), spent("resp-2", 200, 20, 0, 0))
	providertest.Touch(t, busy.path)
	for _, entry := range scan() {
		if entry.SessionID != "busy" {
			t.Errorf("read %s of session %q again; only busy was written to", entry.EventKind, entry.SessionID)
		}
	}
}

func TestOtherDatabasesAreLeftAlone(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "antigravity-cli", "conversations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE summaries (id TEXT)`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.db"), []byte("not a database"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err := Provider{}.WithPaths([]string{root}).Entries()
	if len(entries) != 0 {
		t.Errorf("events from databases that are not conversations = %d", len(entries))
	}
	// The file that is no database at all is named, so the scanner can say so
	// and read it again later; the one that is a database of another kind is
	// simply not a conversation.
	unreadable, ok := usage.AsUnreadable(err)
	if !ok {
		t.Fatalf("err = %v, want the broken file reported as unreadable", err)
	}
	var named []string
	unreadable.Each(func(path string, _ error) { named = append(named, filepath.Base(path)) })
	if len(named) != 1 || named[0] != "broken.db" {
		t.Errorf("unreadable = %v, want only broken.db", named)
	}
}

func TestDecode(t *testing.T) {
	data := pb{}.num(1, 300).str(2, "name").msg(3, pb{}.num(1, 7)).at(4, sec(1.5))
	msg, ok := decode(data)
	if !ok {
		t.Fatal("well-formed message did not decode")
	}
	if msg.uint(1) != 300 || msg.text(2) != "name" || msg.sub(3).uint(1) != 7 || !msg.time(4).Equal(sec(1.5)) {
		t.Errorf("decoded %+v", msg)
	}
	if msg.sub(9).sub(1).text(2) != "" || msg.has(9) {
		t.Error("a missing field read as present")
	}
	for name, bad := range map[string][]byte{
		"cut short":       data[:len(data)-3],
		"field zero":      {0x00, 0x01},
		"unknown wire":    {0x0b},
		"endless varint":  {0x08, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		"length past end": {0x0a, 0x7f, 0x01},
	} {
		if _, ok := decode(bad); ok {
			t.Errorf("%s: decoded", name)
		}
	}
	if got := (message{}).packedUints(2); len(got) != 0 {
		t.Errorf("packed values of an empty message = %v", got)
	}
	packed, _ := decode(pb{}.msg(2, pb{}.raw(3).raw(300)).num(2, 9))
	if got := packed.packedUints(2); len(got) != 3 || got[1] != 300 || got[2] != 9 {
		t.Errorf("packed values = %v", got)
	}
}

func TestEffortStandsBesideTheModelName(t *testing.T) {
	root := t.TempDir()
	_, uri := workspaceFixture(t)
	f := newConversation(t, root, "antigravity-cli", "conv-1", uri, "")
	f.prompt(0, "turn-1", sec(0))
	f.reply(1, statusDone, "turn-1", sec(0.1), sec(1), sec(2), spent("resp-1", 100, 10, 0, 0))
	f.prompt(2, "turn-2", sec(10))
	f.reply(3, statusDone, "turn-2", sec(10.1), sec(11), sec(12), spent("resp-2", 100, 10, 0, 0))
	f.prompt(4, "turn-3", sec(20))
	f.reply(5, statusDone, "turn-3", sec(20.1), sec(21), sec(22), spent("resp-3", 100, 10, 0, 0))
	// One family is named with its level, the other without; a model shown
	// with no level has none.
	f.request(0, "claude-sonnet-5-5-low", "Claude Sonnet 5.5 (Low)", spent("resp-1", 100, 10, 0, 0), 1)
	f.request(1, "gemini-4-neon", "Gemini 4 Neon (High)", spent("resp-2", 100, 10, 0, 0), 3)
	f.request(2, "gpt-oss-120b", "GPT-OSS 120B", spent("resp-3", 100, 10, 0, 0), 5)

	calls := ofKind(load(t, root), usage.EventKindAPICall)
	if len(calls) != 3 {
		t.Fatalf("api calls = %d, want 3", len(calls))
	}
	want := [][2]string{{"claude-sonnet-5-5-low", "low"}, {"gemini-4-neon", "high"}, {"gpt-oss-120b", ""}}
	for i, call := range calls {
		if call.Model != want[i][0] || call.ReasoningEffort != want[i][1] {
			t.Errorf("call %d = model %q effort %q, want %q and %q", i, call.Model, call.ReasoningEffort, want[i][0], want[i][1])
		}
	}
}

func TestEffortShown(t *testing.T) {
	for shown, want := range map[string]string{
		"Gemini 4 Neon (High)":       "high",
		"Claude Sonnet 5.5 (Low)":    "low",
		"Gemini 3.8 Flash ( XHigh )": "xhigh",
		"Gemini 2.5 Pro":             "",
		"Model (not a level)":        "",
		"Orchestrator (Neon)":        "",
		"Orchestrator (Carbon)":      "",
		"Broken )(":                  "",
		"":                           "",
	} {
		if got := effortShown(shown); got != want {
			t.Errorf("effortShown(%q) = %q, want %q", shown, got, want)
		}
	}
}

func TestWorkspacePath(t *testing.T) {
	for uri, want := range map[string]string{
		"file:///home/me/app":         "/home/me/app",
		"file:///W:/work/app":         "W:/work/app",
		"file:///c%3A/work/my%20app":  "C:/work/my app",
		"":                            "",
		"https://example.com/project": "",
	} {
		if got := workspacePath(uri); got != filepath.FromSlash(want) {
			t.Errorf("workspacePath(%q) = %q, want %q", uri, got, filepath.FromSlash(want))
		}
	}
}
