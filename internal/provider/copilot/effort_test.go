package copilot

import (
	"path/filepath"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/providertest"
)

const effortTranscript = `{"type":"session.start","data":{"sessionId":"ses-effort","copilotVersion":"1.0.120","reasoningEffort":"medium","context":{"cwd":"/home/dev/widget"}},"id":"e1","timestamp":"2026-12-04T06:00:00.000Z"}
{"type":"user.message","data":{"content":"hi","messageId":"p1"},"id":"e2","timestamp":"2026-12-04T06:00:01.000Z"}
{"type":"session.usage_record","data":{"usage":{"model":"claude-haiku-5-5","inputTokens":100,"outputTokens":10,"reasoningEffort":"Low"}},"id":"e3","timestamp":"2026-12-04T06:00:02.000Z"}
{"type":"session.usage_record","data":{"usage":{"model":"claude-haiku-5-5","inputTokens":200,"outputTokens":20}},"id":"e4","timestamp":"2026-12-04T06:00:03.000Z"}
{"type":"session.compaction_complete","data":{"success":true,"reasoningEffort":"high","compactionTokensUsed":{"requestCount":1,"inputTokens":300,"outputTokens":30,"model":"claude-haiku-5-5"}},"id":"e5","timestamp":"2026-12-04T06:00:04.000Z"}
`

func effortLevels(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := Provider{}.WithPaths([]string{dir}).Entries()
	if err != nil {
		t.Fatal(err)
	}
	levels := make([]string, 0)
	for _, call := range apiCalls(entries) {
		if call.Model != "claude-haiku-5-5" {
			t.Fatalf("model = %q, want it as written", call.Model)
		}
		levels = append(levels, call.ReasoningEffort)
	}
	for _, entry := range entries {
		if entry.EventKind != "api_call" && entry.ReasoningEffort != "" {
			t.Fatalf("%s event carries level %q, want none", entry.EventKind, entry.ReasoningEffort)
		}
	}
	return levels
}

func sameLevels(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("levels = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("levels = %q, want %q", got, want)
		}
	}
}

// TestTranscriptCallCarriesItsLevel: a usage record names the reasoning level
// of its own request, and a compaction's stands beside its counters. A record
// that names none carries none — the session's starting level is not it.
func TestTranscriptCallCarriesItsLevel(t *testing.T) {
	dir := t.TempDir()
	writeTranscript(t, dir, "ses-effort", effortTranscript)
	sameLevels(t, effortLevels(t, dir), []string{"low", "", "high"})
}

// TestStoreCallCarriesItsLevel: the usage database has a reasoning_effort
// column (CLI 1.0.120), and a store from before the column is still read.
func TestStoreCallCarriesItsLevel(t *testing.T) {
	const columns = `id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, turn_index INTEGER, model TEXT NOT NULL,
		input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER, cache_write_tokens INTEGER,
		reasoning_tokens INTEGER, token_details_json TEXT, created_at TEXT`
	build := func(extra, insert string) string {
		dir := t.TempDir()
		db := providertest.OpenTestSQLite(t, filepath.Join(dir, "session-store.db"))
		defer db.Close()
		for _, statement := range []string{
			`CREATE TABLE sessions (id TEXT PRIMARY KEY, cwd TEXT)`,
			`CREATE TABLE assistant_usage_events (` + columns + extra + `)`,
			`INSERT INTO sessions (id, cwd) VALUES ('ses-store', '/home/dev/widget')`,
			insert,
		} {
			if _, err := db.Exec(statement); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	with := build(`, reasoning_effort TEXT`, `INSERT INTO assistant_usage_events (session_id, turn_index, model, input_tokens, output_tokens, reasoning_effort, created_at) VALUES
		('ses-store', 0, 'claude-haiku-5-5', 100, 10, 'medium', '2026-12-04T06:00:02.000Z'),
		('ses-store', 1, 'claude-haiku-5-5', 200, 20, 'None', '2026-12-04T06:00:03.000Z'),
		('ses-store', 2, 'claude-haiku-5-5', 300, 30, NULL, '2026-12-04T06:00:04.000Z')`)
	sameLevels(t, effortLevels(t, with), []string{"medium", "none", ""})

	without := build(``, `INSERT INTO assistant_usage_events (session_id, turn_index, model, input_tokens, output_tokens, created_at) VALUES
		('ses-store', 0, 'claude-haiku-5-5', 100, 10, '2026-12-04T06:00:02.000Z')`)
	sameLevels(t, effortLevels(t, without), []string{""})
}

// TestStoreRowTakesTheLevelItsTranscriptNames: the store writes a compaction's
// row without a level (CLI 1.0.120) while the transcript's
// session.compaction_complete names it. The row is the call; the transcript's
// record of the same call fills in what the row lacks, and never overrides
// what it has.
func TestStoreRowTakesTheLevelItsTranscriptNames(t *testing.T) {
	dir := t.TempDir()
	writeTranscript(t, dir, "ses-effort", effortTranscript)
	db := providertest.OpenTestSQLite(t, filepath.Join(dir, "session-store.db"))
	defer db.Close()
	for _, statement := range []string{
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, cwd TEXT)`,
		`CREATE TABLE assistant_usage_events (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, turn_index INTEGER, model TEXT NOT NULL,
			input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER, cache_write_tokens INTEGER,
			reasoning_tokens INTEGER, token_details_json TEXT, reasoning_effort TEXT, created_at TEXT)`,
		`INSERT INTO sessions (id, cwd) VALUES ('ses-effort', '/home/dev/widget')`,
		`INSERT INTO assistant_usage_events (session_id, turn_index, model, input_tokens, output_tokens, reasoning_effort, created_at) VALUES
			('ses-effort', 0, 'claude-haiku-5-5', 100, 10, 'medium', '2026-12-04T06:00:02.001Z'),
			('ses-effort', 0, 'claude-haiku-5-5', 200, 20, NULL, '2026-12-04T06:00:03.001Z'),
			('ses-effort', 0, 'claude-haiku-5-5', 300, 30, NULL, '2026-12-04T06:00:04.001Z')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	sameLevels(t, effortLevels(t, dir), []string{"medium", "", "high"})
}
