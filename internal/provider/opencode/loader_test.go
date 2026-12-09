package opencode

import (
	"path/filepath"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/providertest"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

// openCodeDB builds a database shaped like the one OpenCode writes: a session
// row, message rows carrying the token block, and part rows carrying the tool
// calls that touched files.
type openCodeRow struct {
	id        string
	sessionID string
	created   int64
	data      string
}

func writeOpenCodeDB(t *testing.T, sessions, messages, parts []openCodeRow) string {
	t.Helper()
	return writeOpenCodeDBAt(t, filepath.Join(t.TempDir(), "opencode.db"), sessions, messages, parts)
}

func writeOpenCodeDBAt(t *testing.T, path string, sessions, messages, parts []openCodeRow) string {
	t.Helper()
	db := providertest.OpenTestSQLite(t, path)
	defer db.Close()

	schema := []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, version TEXT, model TEXT)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`,
	}
	for _, statement := range schema {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range sessions {
		if _, err := db.Exec(`INSERT INTO session (id, directory, model) VALUES (?, ?, ?)`, row.id, row.sessionID, row.data); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range messages {
		if _, err := db.Exec(`INSERT INTO message (id, session_id, time_created, data) VALUES (?, ?, ?, ?)`,
			row.id, row.sessionID, row.created, row.data); err != nil {
			t.Fatal(err)
		}
	}
	for i, row := range parts {
		if _, err := db.Exec(`INSERT INTO part (id, message_id, session_id, time_created, data) VALUES (?, ?, ?, ?, ?)`,
			row.id, row.sessionID, "ses-1", int64(i), row.data); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// TestOpenCodeBillsEachMessageAsReported pins down the token semantics with a
// real three-step session (OpenCode 1.19.6): every message's block is that
// request's own cost. The session row OpenCode keeps for the same session
// reads input 21746, cache read 16128, output 248, reasoning 8 — the sum of
// the three blocks. Billing only the growth of input and cache.read between
// messages reported 25669 tokens for this session instead of 38130.
func TestOpenCodeBillsEachMessageAsReported(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-1", sessionID: "ses-1", created: 1000, data: `{"role":"assistant","modelID":"deepseek-v4.1-flash-free","tokens":{"total":12520,"input":10669,"output":51,"reasoning":8,"cache":{"write":0,"read":1792}},"finish":"tool-calls"}`},
			{id: "msg-2", sessionID: "ses-1", created: 2000, data: `{"role":"assistant","modelID":"deepseek-v4.1-flash-free","tokens":{"total":12790,"input":10805,"output":193,"reasoning":0,"cache":{"write":0,"read":1792}},"finish":"tool-calls"}`},
			{id: "msg-3", sessionID: "ses-1", created: 3000, data: `{"role":"assistant","modelID":"deepseek-v4.1-flash-free","tokens":{"total":12820,"input":272,"output":4,"reasoning":0,"cache":{"write":0,"read":12544}},"finish":"stop"}`},
		}, nil)

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(entries))
	}
	usageprovider.SortEntries(entries)

	want := []usage.TokenUsage{
		{InputTokens: 10669, CacheReadInputTokens: 1792, OutputTokens: 51, ReasoningOutputTokens: 8, TotalTokens: 12520},
		{InputTokens: 10805, CacheReadInputTokens: 1792, OutputTokens: 193, TotalTokens: 12790},
		{InputTokens: 272, CacheReadInputTokens: 12544, OutputTokens: 4, TotalTokens: 12820},
	}
	var sum usage.TokenUsage
	for i, entry := range entries {
		if entry.Usage != want[i] {
			t.Fatalf("entry %d usage = %+v, want %+v", i, entry.Usage, want[i])
		}
		sum.InputTokens += entry.Usage.InputTokens
		sum.CacheReadInputTokens += entry.Usage.CacheReadInputTokens
		sum.TotalTokens += entry.Usage.TotalTokens
	}
	if sum.InputTokens != 21746 || sum.CacheReadInputTokens != 16128 || sum.TotalTokens != 38130 {
		t.Fatalf("session sum = %+v, want OpenCode's own session row", sum)
	}
}

// TestOpenCodeIgnoresZeroTokenMessages: a user turn carries an all-zero token
// block and is not a call; the assistant messages around it are billed as
// they report.
func TestOpenCodeIgnoresZeroTokenMessages(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-1", sessionID: "ses-1", created: 1000, data: `{"role":"assistant","modelID":"gpt-5","tokens":{"input":1000,"output":50}}`},
			{id: "msg-2", sessionID: "ses-1", created: 2000, data: `{"role":"user","tokens":{"input":0,"output":0,"cache":{"read":0,"write":0}}}`},
			{id: "msg-3", sessionID: "ses-1", created: 3000, data: `{"role":"assistant","modelID":"gpt-5","tokens":{"input":1200,"output":20}}`},
		}, nil)

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	entries = calls(entries)
	if len(entries) != 2 {
		t.Fatalf("len(entries) = %d, want 2 (the user turn bills nothing)", len(entries))
	}
	usageprovider.SortEntries(entries)
	if got := entries[1].Usage.InputTokens; got != 1200 {
		t.Fatalf("input after a user turn = %d, want 1200 as reported", got)
	}
}

// TestOpenCodeRestartsBillingAfterCompaction covers a shrinking counter: the
// context was compacted, so the smaller value is a fresh baseline, not a refund.
func TestOpenCodeRestartsBillingAfterCompaction(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-1", sessionID: "ses-1", created: 1000, data: `{"role":"assistant","modelID":"gpt-5","tokens":{"input":9000,"output":10}}`},
			{id: "msg-2", sessionID: "ses-1", created: 2000, data: `{"role":"assistant","modelID":"gpt-5","tokens":{"input":300,"output":10}}`},
		}, nil)

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	usageprovider.SortEntries(entries)
	if len(entries) != 2 {
		t.Fatalf("len(entries) = %d, want 2", len(entries))
	}
	if got := entries[1].Usage.InputTokens; got != 300 {
		t.Fatalf("input after compaction = %d, want 300 (the whole new context)", got)
	}
}

// TestOpenCodeProjectComesFromMessageCwd pins the project to the directory the
// agent actually ran in, falling back to the session's directory.
func TestOpenCodeProjectComesFromMessageCwd(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/session-dir"}},
		[]openCodeRow{
			{id: "msg-1", sessionID: "ses-1", created: 1000, data: `{"role":"assistant","modelID":"gpt-5","path":{"cwd":"/repo/message-dir"},"tokens":{"input":10,"output":5}}`},
			{id: "msg-2", sessionID: "ses-1", created: 2000, data: `{"role":"assistant","modelID":"gpt-5","tokens":{"input":20,"output":5}}`},
			{id: "msg-3", sessionID: "ses-2", created: 3000, data: `{"role":"assistant","modelID":"gpt-5","tokens":{"input":30,"output":5}}`},
		}, nil)

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	usageprovider.SortEntries(entries)
	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(entries))
	}
	if entries[0].Project != "message-dir" || entries[0].ProjectPath != "/repo/message-dir" {
		t.Fatalf("message cwd project = %q (%q), want message-dir", entries[0].Project, entries[0].ProjectPath)
	}
	if entries[1].Project != "session-dir" {
		t.Fatalf("session fallback project = %q, want session-dir", entries[1].Project)
	}
	// A session row that does not exist leaves nothing to name the project with.
	if entries[2].Project != usage.UnknownProject {
		t.Fatalf("unknown session project = %q, want %q", entries[2].Project, usage.UnknownProject)
	}
}

// TestOpenCodeCollectsFileChangesFromTools covers all three editing tools in one
// turn, including the per-file breakdown and which file becomes the entity.
func TestOpenCodeCollectsFileChangesFromTools(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-1", sessionID: "ses-1", created: 1000, data: `{"role":"assistant","modelID":"gpt-5","path":{"cwd":"/repo/demo"},"tokens":{"input":10,"output":5}}`},
		},
		[]openCodeRow{
			// edit: the recorded diff wins over the raw strings.
			{id: "prt-1", sessionID: "msg-1", data: `{"type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"small.go","oldString":"a","newString":"b"},"metadata":{"filediff":{"filePath":"small.go","additions":3,"deletions":1}}}}`},
			// write: a relative path resolves against the cwd, content is all additions.
			{id: "prt-2", sessionID: "msg-1", data: `{"type":"tool","tool":"write","state":{"status":"completed","input":{"filePath":"big.go","content":"1\n2\n3\n4\n5"},"metadata":{"exists":false}}}`},
			// apply_patch: the per-file summary is used verbatim.
			{id: "prt-3", sessionID: "msg-1", data: `{"type":"tool","tool":"apply_patch","state":{"status":"completed","metadata":{"files":[{"filePath":"/abs/other.go","additions":2,"deletions":2}]}}}`},
		})

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("len(entries) = %d, want 1", len(entries))
	}
	entry := entries[0]

	if entry.LinesAdded != 3+5+2 || entry.LinesRemoved != 1+0+2 {
		t.Fatalf("totals = +%d/-%d, want +10/-3", entry.LinesAdded, entry.LinesRemoved)
	}
	if entry.IsWrite == nil || !*entry.IsWrite {
		t.Fatal("IsWrite = false, want true when files changed")
	}
	// big.go changed 5 lines, more than small.go's 4 and other.go's 4.
	if entry.Entity != "/repo/demo/big.go" {
		t.Fatalf("entity = %q, want the most-changed file", entry.Entity)
	}
	if entry.EntityType != "file" {
		t.Fatalf("entity type = %q, want file", entry.EntityType)
	}

	want := map[string]usage.FileChange{
		"/repo/demo/small.go": {Path: "/repo/demo/small.go", LinesAdded: 3, LinesRemoved: 1},
		"/repo/demo/big.go":   {Path: "/repo/demo/big.go", LinesAdded: 5},
		"/abs/other.go":       {Path: "/abs/other.go", LinesAdded: 2, LinesRemoved: 2},
	}
	if len(entry.Files) != len(want) {
		t.Fatalf("files = %+v, want %d entries", entry.Files, len(want))
	}
	for _, got := range entry.Files {
		expected, ok := want[got.Path]
		if !ok {
			t.Fatalf("unexpected file %q", got.Path)
		}
		if got != expected {
			t.Fatalf("file %q = %+v, want %+v", got.Path, got, expected)
		}
	}
}

// TestOpenCodeIgnoresSnapshotPatchParts guards against counting git snapshots as
// agent edits. A "patch" part lists whatever the worktree snapshot covered —
// build output, .DS_Store — and records no line counts at all.
func TestOpenCodeIgnoresSnapshotPatchParts(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-1", sessionID: "ses-1", created: 1000, data: `{"role":"assistant","modelID":"gpt-5","tokens":{"input":10,"output":5}}`},
		},
		[]openCodeRow{
			{id: "prt-1", sessionID: "msg-1", data: `{"type":"patch","hash":"deadbeef","files":["/repo/demo/.DS_Store"]}`},
		})

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("len(entries) = %d, want 1", len(entries))
	}
	if len(entries[0].Files) != 0 || entries[0].IsWrite != nil {
		t.Fatalf("snapshot part produced files %+v / IsWrite %v, want none",
			entries[0].Files, entries[0].IsWrite)
	}
}

// TestOpenCodeSkipsIncompleteToolCalls keeps a tool that errored or is still
// running out of the line counts.
func TestOpenCodeSkipsIncompleteToolCalls(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-1", sessionID: "ses-1", created: 1000, data: `{"role":"assistant","modelID":"gpt-5","tokens":{"input":10,"output":5}}`},
		},
		[]openCodeRow{
			{id: "prt-1", sessionID: "msg-1", data: `{"type":"tool","tool":"write","state":{"status":"error","input":{"filePath":"/repo/demo/a.go","content":"x"}}}`},
			{id: "prt-2", sessionID: "msg-1", data: `{"type":"tool","tool":"read","state":{"status":"completed","input":{"filePath":"/repo/demo/b.go"}}}`},
		})

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries[0].Files) != 0 {
		t.Fatalf("files = %+v, want none from a failed write and a read", entries[0].Files)
	}
}

// TestOpenCodeParsesPatchEnvelope covers apply_patch without a per-file summary,
// where the raw envelope is the only record of what changed. One envelope can
// carry several files, and a rename keeps the diff under the new name.
func TestOpenCodeParsesPatchEnvelope(t *testing.T) {
	patch := "*** Begin Patch\\n" +
		"*** Add File: new.go\\n" +
		"+package main\\n" +
		"+func main() {}\\n" +
		"*** Update File: old.go\\n" +
		"-was here\\n" +
		"+is here\\n" +
		"*** Move to: renamed.go\\n" +
		"*** End Patch"

	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-1", sessionID: "ses-1", created: 1000, data: `{"role":"assistant","modelID":"gpt-5","path":{"cwd":"/repo/demo"},"tokens":{"input":10,"output":5}}`},
		},
		[]openCodeRow{
			{id: "prt-1", sessionID: "msg-1", data: `{"type":"tool","tool":"apply_patch","state":{"status":"completed","input":{"patchText":"` + patch + `"}}}`},
		})

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	if entry.LinesAdded != 3 || entry.LinesRemoved != 1 {
		t.Fatalf("totals = +%d/-%d, want +3/-1", entry.LinesAdded, entry.LinesRemoved)
	}

	got := make(map[string]usage.FileChange, len(entry.Files))
	for _, file := range entry.Files {
		got[file.Path] = file
	}
	if change := got["/repo/demo/new.go"]; change.LinesAdded != 2 || change.LinesRemoved != 0 {
		t.Fatalf("new.go = %+v, want +2/-0", change)
	}
	// The rename carries old.go's diff over to its new name.
	if change := got["/repo/demo/renamed.go"]; change.LinesAdded != 1 || change.LinesRemoved != 1 {
		t.Fatalf("renamed.go = %+v, want +1/-1", change)
	}
	if _, ok := got["/repo/demo/old.go"]; ok {
		t.Fatal("old.go still present, want it recorded under the new name")
	}
}

// TestOpenCodeEntryIDSurvivesRelocation keys entries to the message id OpenCode
// assigned, so the same message read from another database file or from the
// legacy JSON layout is recognised as one event rather than counted twice.
func TestOpenCodeEntryIDSurvivesRelocation(t *testing.T) {
	message := `{"role":"assistant","modelID":"gpt-5","path":{"cwd":"/repo/demo"},"tokens":{"input":10,"output":5}}`
	first := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{{id: "msg-1", sessionID: "ses-1", created: 1000, data: message}}, nil)
	second := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/elsewhere/demo"}},
		[]openCodeRow{{id: "msg-1", sessionID: "ses-1", created: 1000, data: message}}, nil)

	a, err := loadDatabase(OpenCode, first, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := loadDatabase(OpenCode, second, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a[0].ID != b[0].ID {
		t.Fatalf("ids differ across databases: %q vs %q", a[0].ID, b[0].ID)
	}
	if a[0].ID != stableMessageID(OpenCode, "msg-1") {
		t.Fatalf("id = %q, want the message-keyed id", a[0].ID)
	}
}

// TestOpenCodeReadsEveryChannelDatabase covers OpenCode's release channels,
// which sit side by side in the data root as separate databases.
func TestOpenCodeReadsEveryChannelDatabase(t *testing.T) {
	root := t.TempDir()
	for _, channel := range []string{"opencode.db", "opencode-nightly.db"} {
		writeOpenCodeDBAt(t, filepath.Join(root, channel),
			[]openCodeRow{{id: "ses-" + channel, sessionID: "/repo/demo"}},
			[]openCodeRow{{
				id:        "msg-" + channel,
				sessionID: "ses-" + channel,
				created:   1000,
				data:      `{"role":"assistant","modelID":"gpt-5","tokens":{"input":10,"output":5}}`,
			}}, nil)
	}

	entries, err := loadRoot(OpenCode, root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("len(entries) = %d, want one per channel database", len(entries))
	}
}

// TestDetectsLanguageFromTouchedFiles covers the language signal: a turn is
// spent on whatever it edited, then on what it read, and only weakly on what a
// shell command happened to name.
func TestDetectsLanguageFromTouchedFiles(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-1", sessionID: "ses-1", created: 1000, data: `{"role":"assistant","modelID":"gpt-5","path":{"cwd":"/repo/demo"},"tokens":{"input":10,"output":5}}`},
			{id: "msg-2", sessionID: "ses-1", created: 2000, data: `{"role":"assistant","modelID":"gpt-5","path":{"cwd":"/repo/demo"},"tokens":{"input":20,"output":5}}`},
			{id: "msg-3", sessionID: "ses-1", created: 3000, data: `{"role":"assistant","modelID":"gpt-5","path":{"cwd":"/repo/demo"},"tokens":{"input":30,"output":5}}`},
		},
		[]openCodeRow{
			// A single write outweighs the two reads of another language.
			{id: "prt-1", sessionID: "msg-1", data: `{"type":"tool","tool":"write","state":{"status":"completed","input":{"filePath":"main.go","content":"package main"}}}`},
			{id: "prt-2", sessionID: "msg-1", data: `{"type":"tool","tool":"read","state":{"status":"completed","input":{"filePath":"a.py"}}}`},
			{id: "prt-3", sessionID: "msg-1", data: `{"type":"tool","tool":"read","state":{"status":"completed","input":{"filePath":"b.py"}}}`},
			// Reads alone still name the language.
			{id: "prt-4", sessionID: "msg-2", data: `{"type":"tool","tool":"read","state":{"status":"completed","input":{"filePath":"lib.rs"}}}`},
			// A turn that touched nothing has no language to report.
			{id: "prt-5", sessionID: "msg-3", data: `{"type":"tool","tool":"bash","state":{"status":"completed","input":{"command":"echo hello"}}}`},
		})

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	usageprovider.SortEntries(entries)
	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(entries))
	}
	if entries[0].Language != "Go" {
		t.Fatalf("language = %q, want Go (the written file outweighs the read ones)", entries[0].Language)
	}
	if entries[1].Language != "Rust" {
		t.Fatalf("language = %q, want Rust (from the read file)", entries[1].Language)
	}
	if entries[2].Language != usage.UnknownLanguage {
		t.Fatalf("language = %q, want %q for a turn that touched no file",
			entries[2].Language, usage.UnknownLanguage)
	}
}

// TestOpenCodeReadsSessionsWithoutModelColumn covers databases written by an
// OpenCode release from before the session gained a model column. Asking for a
// column that does not exist fails the whole query, and losing the session row
// would take the project directory down with it.
func TestOpenCodeReadsSessionsWithoutModelColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.db")
	db := providertest.OpenTestSQLite(t, path)
	for _, statement := range []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, version TEXT)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`,
		`INSERT INTO session (id, directory) VALUES ('ses-1', '/repo/legacy')`,
		`INSERT INTO message (id, session_id, time_created, data) VALUES ('msg-1', 'ses-1', 1000,
			'{"role":"assistant","modelID":"gpt-5","tokens":{"input":10,"output":5}}')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("len(entries) = %d, want 1", len(entries))
	}
	if entries[0].Project != "legacy" {
		t.Fatalf("project = %q, want legacy (the session row must survive)", entries[0].Project)
	}
	if entries[0].Model != "gpt-5" {
		t.Fatalf("model = %q, want gpt-5", entries[0].Model)
	}
}

// TestOpenCodeFallsBackToSessionModel covers a turn whose message does not name
// the model. The tokens must still be billed — losing a turn's usage is worse
// than not knowing which model produced it.
func TestOpenCodeFallsBackToSessionModel(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo",
			data: `{"id":"claude-sonnet-4","providerID":"anthropic","variant":"default"}`}},
		[]openCodeRow{
			// No modelID anywhere on the message.
			{id: "msg-1", sessionID: "ses-1", created: 1000, data: `{"role":"assistant","tokens":{"input":10,"output":5}}`},
			// The nested form user messages use.
			{id: "msg-2", sessionID: "ses-1", created: 2000, data: `{"role":"assistant","model":{"modelID":"gpt-5","providerID":"openai"},"tokens":{"input":20,"output":5}}`},
		}, nil)

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("len(entries) = %d, want 2 (a missing model must not drop the tokens)", len(entries))
	}
	usageprovider.SortEntries(entries)
	if entries[0].Model != "claude-sonnet-4" {
		t.Fatalf("model = %q, want the session's model", entries[0].Model)
	}
	if entries[1].Model != "gpt-5" {
		t.Fatalf("model = %q, want the nested modelID", entries[1].Model)
	}
}

// writeOpenCodeV2 adds OpenCode 2's tables to a database and fills them.
// Each session row is {id, directory, fork_session_id, fork_boundary}; each
// message row is {id, session_id, type, seq, data}.
func writeOpenCodeV2(t *testing.T, path string, sessions [][4]string, messages [][5]any) {
	t.Helper()
	db := providertest.OpenTestSQLite(t, path)
	defer db.Close()
	for _, statement := range []string{
		`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, directory TEXT, version TEXT, model TEXT, fork_session_id TEXT, fork_boundary TEXT)`,
		`CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, seq INTEGER, time_created INTEGER, time_updated INTEGER, data TEXT)`,
		`CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INTEGER, type TEXT, call_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range sessions {
		var fork, boundary any
		if row[2] != "" {
			fork, boundary = row[2], row[3]
		}
		if _, err := db.Exec(`INSERT INTO session_v2 (id, directory, version, model, fork_session_id, fork_boundary) VALUES (?, ?, '2.4.4', '{"id":"deepseek-v4.1-flash-free","providerID":"opencode"}', ?, ?)`,
			row[0], row[1], fork, boundary); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range messages {
		if _, err := db.Exec(`INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data) VALUES (?, ?, ?, ?, 1796355374000, 1796355374000, ?)`,
			row[0], row[1], row[2], row[3], row[4]); err != nil {
			t.Fatal(err)
		}
	}
}

const (
	v2Step1 = `{"time":{"created":1796355374530},"agent":"build","model":{"id":"deepseek-v4.1-flash-free","providerID":"opencode"},"finish":"tool-calls","tokens":{"input":6865,"output":57,"reasoning":1,"cache":{"read":3072,"write":0}}}`
	v2Step2 = `{"time":{"created":1796355375928},"agent":"build","model":{"id":"deepseek-v4.1-flash-free","providerID":"opencode"},"finish":"tool-calls","tokens":{"input":322,"output":192,"reasoning":7,"cache":{"read":9728,"write":0}}}`
	v2Step3 = `{"time":{"created":1796355378254},"agent":"build","model":{"id":"deepseek-v4.1-flash-free","providerID":"opencode"},"finish":"stop","tokens":{"input":7418,"output":4,"reasoning":0,"cache":{"read":2816,"write":0}}}`
	v2Own   = `{"time":{"created":1796355854000},"agent":"build","model":{"id":"deepseek-v4.1-flash-free","providerID":"opencode"},"finish":"stop","tokens":{"input":364,"output":5,"reasoning":0,"cache":{"read":10112,"write":0}}}`
)

// calls keeps the API calls: the events that carry tokens.
func calls(entries []usage.Entry) []usage.Entry {
	kept := make([]usage.Entry, 0, len(entries))
	for _, entry := range entries {
		if entry.EventKind == usage.EventKindAPICall {
			kept = append(kept, entry)
		}
	}
	return kept
}

func sumBySession(entries []usage.Entry) map[string]usage.TokenUsage {
	sums := make(map[string]usage.TokenUsage)
	for _, entry := range entries {
		sum := sums[entry.SessionID]
		sum.InputTokens += entry.Usage.InputTokens
		sum.CacheReadInputTokens += entry.Usage.CacheReadInputTokens
		sum.OutputTokens += entry.Usage.OutputTokens
		sum.ReasoningOutputTokens += entry.Usage.ReasoningOutputTokens
		sum.TotalTokens += entry.Usage.TotalTokens
		sums[entry.SessionID] = sum
	}
	return sums
}

// A session created by OpenCode 2 exists only in session_v2 and
// session_message. Rows taken from a real 2.4.4 database: three steps of one
// turn, then a fork of that session with one message of its own. The fork
// holds copies of the parent's three steps under new ids; they are the
// parent's calls, and the fork is billed for its own message alone — which is
// what OpenCode's row for the fork says too (input 364, cache read 10112).
func TestOpenCodeReadsV2SessionsAndSkipsForkCopies(t *testing.T) {
	path := writeOpenCodeDB(t, nil, nil, nil)
	writeOpenCodeV2(t, path,
		[][4]string{
			{"ses-parent", "/repo/demo", "", ""},
			{"ses-fork", "/repo/demo", "ses-parent", `{"type":"through","messageID":"msg-idle"}`},
		},
		[][5]any{
			{"msg-user", "ses-parent", "user", 4, `{"time":{"created":1796355374530},"text":"hi"}`},
			{"msg-1", "ses-parent", "assistant", 5, v2Step1},
			{"msg-2", "ses-parent", "assistant", 17, v2Step2},
			{"msg-3", "ses-parent", "assistant", 31, v2Step3},
			{"msg-idle", "ses-parent", "idle", 37, `{"time":{"created":1796355380403},"outcome":"succeeded"}`},
			{"fork_5", "ses-fork", "assistant", 5, v2Step1},
			{"fork_17", "ses-fork", "assistant", 17, v2Step2},
			{"fork_31", "ses-fork", "assistant", 31, v2Step3},
			{"fork_37", "ses-fork", "idle", 37, `{"time":{"created":1796355380403},"outcome":"succeeded"}`},
			{"fork-marker", "ses-fork", "synthetic", 41, `{"time":{"created":1796355853000},"text":"fork"}`},
			{"msg-own", "ses-fork", "assistant", 43, v2Own},
		})

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	entries = calls(entries)
	if len(entries) != 4 {
		t.Fatalf("len(entries) = %d, want 4 (three parent steps and the fork's own message)", len(entries))
	}
	sums := sumBySession(entries)
	wantParent := usage.TokenUsage{InputTokens: 14605, CacheReadInputTokens: 15616, OutputTokens: 253, ReasoningOutputTokens: 8, TotalTokens: 30482}
	if sums["ses-parent"] != wantParent {
		t.Fatalf("parent = %+v, want %+v", sums["ses-parent"], wantParent)
	}
	wantFork := usage.TokenUsage{InputTokens: 364, CacheReadInputTokens: 10112, OutputTokens: 5, TotalTokens: 10481}
	if sums["ses-fork"] != wantFork {
		t.Fatalf("fork = %+v, want %+v", sums["ses-fork"], wantFork)
	}
	for _, entry := range entries {
		if entry.Model != "deepseek-v4.1-flash-free" || entry.ProjectPath != "/repo/demo" {
			t.Fatalf("entry model/project = %q/%q, want them read from the v2 row and session", entry.Model, entry.ProjectPath)
		}
	}
}

// When the parent of a fork has been deleted its boundary message cannot be
// looked up; the marker row the fork writes after the copies is the boundary.
func TestOpenCodeSkipsForkCopiesWhenParentIsGone(t *testing.T) {
	path := writeOpenCodeDB(t, nil, nil, nil)
	writeOpenCodeV2(t, path,
		[][4]string{{"ses-fork", "/repo/demo", "ses-parent", `{"type":"through","messageID":"msg-idle"}`}},
		[][5]any{
			{"fork_5", "ses-fork", "assistant", 5, v2Step1},
			{"fork-marker", "ses-fork", "synthetic", 41, `{"time":{"created":1796355853000},"text":"fork"}`},
			{"msg-own", "ses-fork", "assistant", 43, v2Own},
		})

	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Usage.InputTokens != 364 {
		t.Fatalf("entries = %+v, want only the fork's own message", entries)
	}
}

// A database upgraded from 1.x holds an old session in both sets of tables
// under the same message ids, so it is billed once. The 1.x compaction
// message is the exception that makes reading both necessary: the upgrade
// turns it into a compaction row with no tokens, and only the old table still
// has what it cost (real values: input 1190, output 508, reasoning 301). A
// compaction made by 2.x carries its tokens on the compaction row itself.
func TestOpenCodeMergesMigratedSessionsAndBillsCompaction(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-old", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-a", sessionID: "ses-old", created: 1000, data: `{"role":"assistant","modelID":"deepseek-v4.1-flash-free","tokens":{"total":12438,"input":10644,"output":2,"reasoning":0,"cache":{"write":0,"read":1792}}}`},
			{id: "msg-compact", sessionID: "ses-old", created: 2000, data: `{"role":"assistant","mode":"compaction","summary":true,"modelID":"deepseek-v4.1-flash-free","tokens":{"total":1999,"input":1190,"output":508,"reasoning":301,"cache":{"write":0,"read":0}}}`},
		}, nil)
	writeOpenCodeV2(t, path,
		[][4]string{{"ses-old", "/repo/demo", "", ""}, {"ses-new", "/repo/demo", "", ""}},
		[][5]any{
			{"msg-a", "ses-old", "assistant", 1, `{"agent":"build","model":{"id":"deepseek-v4.1-flash-free","providerID":"opencode"},"tokens":{"input":10644,"output":2,"reasoning":0,"cache":{"read":1792,"write":0}}}`},
			{"msg-compact-user", "ses-old", "compaction", 5, `{"status":"completed","summary":"...","time":{"created":2000}}`},
			{"msg-new-compact", "ses-new", "compaction", 52, `{"status":"completed","model":{"id":"deepseek-v4.1-flash-free","providerID":"opencode"},"summary":"...","tokens":{"input":1024,"output":323,"reasoning":0,"cache":{"read":10240,"write":0}}}`},
		})

	entries, err := loadEntries(OpenCode, []string{path}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3: %+v", len(entries), entries)
	}
	sums := sumBySession(entries)
	wantOld := usage.TokenUsage{InputTokens: 11834, CacheReadInputTokens: 1792, OutputTokens: 510, ReasoningOutputTokens: 301, TotalTokens: 14437}
	if sums["ses-old"] != wantOld {
		t.Fatalf("migrated session = %+v, want %+v", sums["ses-old"], wantOld)
	}
	wantNew := usage.TokenUsage{InputTokens: 1024, CacheReadInputTokens: 10240, OutputTokens: 323, TotalTokens: 11587}
	if sums["ses-new"] != wantNew {
		t.Fatalf("2.x compaction = %+v, want %+v", sums["ses-new"], wantNew)
	}
}
