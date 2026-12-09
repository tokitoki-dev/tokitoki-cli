package copilot

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/providertest"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

func scan(t *testing.T, state *providertest.ScanState, dir string) []usage.Entry {
	t.Helper()
	provider := Provider{}.WithPaths([]string{dir}).(Provider).
		WithFileFilter(state.Changed).(Provider).
		WithRowCursors(state)
	entries, err := provider.Entries()
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

const secondSession = "c1f3958d-0000-4000-8000-000000000002"

func secondTranscript() string {
	return `{"type":"session.start","data":{"sessionId":"` + secondSession + `","copilotVersion":"1.0.121","context":{"cwd":"/home/dev/gadget"}},"id":"s1","timestamp":"2026-12-04T07:00:00.000Z"}` + "\n" +
		`{"type":"user.message","data":{"content":"hello","messageId":"second-prompt"},"id":"s2","timestamp":"2026-12-04T07:00:01.000Z"}` + "\n" +
		`{"type":"session.usage_record","data":{"usage":{"accounting":{"sourceSessionId":"` + secondSession + `","sequence":1,"usageId":"msg_9"},"model":"claude-haiku-5-5","inputTokens":500,"outputTokens":20,"cacheReadTokens":0,"cacheWriteTokens":0,"reasoningTokens":0}},"id":"s3","timestamp":"2026-12-04T07:00:02.000Z"}` + "\n"
}

func addStoreRow(t *testing.T, dir, sessionID, createdAt string, input int) {
	t.Helper()
	db := providertest.OpenTestSQLite(t, filepath.Join(dir, "session-store.db"))
	defer db.Close()
	providertest.ExecSQL(t, db, `INSERT OR IGNORE INTO sessions (id, cwd) VALUES (?, '/home/dev/gadget')`, sessionID)
	providertest.ExecSQL(t, db, `INSERT INTO assistant_usage_events (session_id, turn_index, model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, initiator, created_at)
		VALUES (?, 0, 'claude-haiku-5-5', ?, 20, 0, 0, 0, 'user', ?)`, sessionID, input, createdAt)
	providertest.Touch(t, filepath.Join(dir, "session-store.db"))
}

// TestStoreIsReadFromItsCursor follows the store through a run of scans: the
// first reads every row, a scan with nothing written reads none, and a scan
// after one more call reads that call alone — with what the session's
// transcript says about it, though the transcript itself was not written to.
func TestStoreIsReadFromItsCursor(t *testing.T) {
	dir := t.TempDir()
	writeTranscriptStore(t, dir)
	writeTranscript(t, dir, transcriptSession, transcriptLines())
	writeTranscript(t, dir, secondSession, secondTranscript())
	state := providertest.NewScanState()

	first := apiCalls(scan(t, state, dir))
	// Four from the store, and the second session's one call, which only its
	// transcript holds so far.
	if len(first) != 5 {
		t.Fatalf("first scan: %d calls, want 5", len(first))
	}
	key := agentdb.CursorKey(filepath.Join(dir, "session-store.db"), usageTable)
	if cursor := state.Cursors[key]; cursor.Position != 4 || cursor.Mark == "" {
		t.Fatalf("cursor after first scan = %+v, want row 4, marked", cursor)
	}

	if entries := scan(t, state, dir); len(entries) != 0 {
		t.Fatalf("scan with nothing written: %d entries, want 0", len(entries))
	}

	// The second session makes another call. The store has it; nothing is
	// written to either transcript.
	addStoreRow(t, dir, secondSession, "2026-12-04T07:05:00.000Z", 900)
	entries := scan(t, state, dir)
	// The session's transcript is read again for the new row's sake, so the
	// call it alone holds comes back too, under the id it already has.
	known := make(map[string]bool)
	for _, entry := range first {
		known[entry.ID] = true
	}
	calls := make([]usage.Entry, 0)
	for _, entry := range apiCalls(entries) {
		if !known[entry.ID] {
			calls = append(calls, entry)
		}
	}
	if len(calls) != 1 {
		t.Fatalf("scan after one new row: %d new calls, want that row alone", len(calls))
	}
	call := calls[0]
	if call.SessionID != secondSession || call.Usage.InputTokens != 900 {
		t.Fatalf("new call = session %q input %d, want the second session's 900", call.SessionID, call.Usage.InputTokens)
	}
	if call.ProviderVersion != "1.0.121" {
		t.Fatalf("new call version = %q, want the one its unchanged transcript names", call.ProviderVersion)
	}
	for _, entry := range entries {
		if entry.SessionID == transcriptSession {
			t.Fatalf("a session with nothing new was read again: %s %s", entry.EventKind, entry.ID)
		}
	}
	if cursor := state.Cursors[key]; cursor.Position != 5 {
		t.Fatalf("cursor after the new row = %+v, want row 5", cursor)
	}
}

// TestStoreBuiltAgainIsReadFromTheStart proves a cursor is not trusted across
// databases: a store deleted and created again starts its ids over, and every
// row in it is new whatever number the cursor holds.
func TestStoreBuiltAgainIsReadFromTheStart(t *testing.T) {
	dir := t.TempDir()
	writeTranscriptStore(t, dir)
	state := providertest.NewScanState()
	if got := len(apiCalls(scan(t, state, dir))); got != 4 {
		t.Fatalf("first scan: %d calls, want 4", got)
	}

	dbPath := filepath.Join(dir, "session-store.db")
	if err := os.Remove(dbPath); err != nil {
		t.Fatal(err)
	}
	db := providertest.OpenTestSQLite(t, dbPath)
	providertest.ExecSQL(t, db, `CREATE TABLE sessions (id TEXT PRIMARY KEY, cwd TEXT)`)
	providertest.ExecSQL(t, db, `CREATE TABLE assistant_usage_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, turn_index INTEGER, agent_id TEXT,
		model TEXT NOT NULL, input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER,
		cache_write_tokens INTEGER, reasoning_tokens INTEGER, token_details_json TEXT, initiator TEXT, created_at TEXT)`)
	db.Close()
	for i, at := range []string{"08:00:00", "08:00:10", "08:00:20", "08:00:30", "08:00:40"} {
		addStoreRow(t, dir, secondSession, "2026-12-04T"+at+".000Z", 1000+i)
	}

	calls := apiCalls(scan(t, state, dir))
	if len(calls) != 5 {
		t.Fatalf("scan of the rebuilt store: %d calls, want all 5", len(calls))
	}
}

// TestOldEditStaysWithTheCallThatMadeIt proves a session read again for a new
// row does not hand that row what the transcript recorded under earlier
// calls: an edit already counted on the call that made it must not be counted
// again on the next one.
func TestOldEditStaysWithTheCallThatMadeIt(t *testing.T) {
	dir := t.TempDir()
	dbPath := writeStoreFixture(t, dir)
	providertest.WriteFile(t, filepath.Join(dir, "session-state", "session-1", "events.jsonl"),
		`{"type":"session.start","data":{"sessionId":"session-1","copilotVersion":"1.0.73","context":{"cwd":"/home/dev/widget"}},"timestamp":"2026-08-04T01:19:38.035Z"}`+"\n"+
			`{"type":"tool.execution_start","data":{"toolCallId":"call-1","toolName":"edit","arguments":{"path":"/home/dev/widget/main.go"}},"timestamp":"2026-08-04T01:19:50.000Z"}`+"\n"+
			`{"type":"tool.execution_complete","data":{"toolCallId":"call-1","toolName":"edit","success":true,"toolTelemetry":{"properties":{},"restrictedProperties":{"filePaths":"[\"/home/dev/widget/main.go\"]"},"metrics":{"linesAdded":12,"linesRemoved":3}}},"timestamp":"2026-08-04T01:19:51.000Z"}`+"\n")
	state := providertest.NewScanState()

	first := apiCalls(scan(t, state, dir))
	if len(first) != 1 || first[0].LinesAdded != 12 {
		t.Fatalf("first scan: %d calls, +%d lines; want the one call with its 12 lines", len(first), first[0].LinesAdded)
	}

	db := providertest.OpenTestSQLite(t, dbPath)
	providertest.ExecSQL(t, db, `INSERT INTO assistant_usage_events (session_id, turn_index, model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, created_at)
		VALUES ('session-1', 1, 'mai-code-1-flash', 400, 9, 0, 0, 0, '2026-08-04T01:25:00.000Z')`)
	db.Close()
	providertest.Touch(t, dbPath)

	var added, lines uint64
	for _, call := range apiCalls(scan(t, state, dir)) {
		if call.ID == first[0].ID {
			if call.LinesAdded != 12 {
				t.Fatalf("the old call came back with +%d lines, want its 12", call.LinesAdded)
			}
			continue
		}
		added++
		lines += call.LinesAdded
	}
	if added != 1 || lines != 0 {
		t.Fatalf("second scan: %d new calls carrying +%d lines; want one new call and no lines", added, lines)
	}
}
