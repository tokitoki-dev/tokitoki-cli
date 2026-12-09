package opencode

import (
	"path/filepath"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/providertest"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

func scan(t *testing.T, state *providertest.ScanState, path string) []usage.Entry {
	t.Helper()
	provider := Provider{}.WithPaths([]string{path}).(Provider).
		WithFileFilter(state.Changed).(Provider).
		WithRowCursors(state)
	entries, err := provider.Entries()
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func sessionsOf(entries []usage.Entry) map[string]int {
	found := make(map[string]int)
	for _, entry := range entries {
		found[entry.SessionID]++
	}
	return found
}

// TestOnlySessionsWrittenToAreReadAgain follows a database through a run of
// scans. Two sessions, one a fork of the other: the first scan reads both, a
// scan with nothing written reads neither, and from then on a session is read
// exactly when one of its rows was written — a new row, or an old one
// completed in place, which is how a reply's tokens arrive.
func TestOnlySessionsWrittenToAreReadAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.db")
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
	state := providertest.NewScanState()
	write := func(statement string, args ...any) {
		t.Helper()
		db := providertest.OpenTestSQLite(t, path)
		defer db.Close()
		providertest.ExecSQL(t, db, statement, args...)
		providertest.Touch(t, path)
	}
	// The fork was made, and last written, after its parent.
	write(`UPDATE session_message SET time_updated = 1796355854000 WHERE session_id = 'ses-fork'`)

	first := calls(scan(t, state, path))
	if len(first) != 4 {
		t.Fatalf("first scan: %d calls, want the parent's three and the fork's one", len(first))
	}
	known := make(map[string]bool)
	for _, entry := range first {
		known[entry.ID] = true
	}
	fresh := func(entries []usage.Entry) []usage.Entry {
		kept := make([]usage.Entry, 0)
		for _, entry := range calls(entries) {
			if !known[entry.ID] {
				kept = append(kept, entry)
				known[entry.ID] = true
			}
		}
		return kept
	}

	if entries := scan(t, state, path); len(entries) != 0 {
		t.Fatalf("scan with nothing written: %d entries, want 0", len(entries))
	}

	// The fork takes another reply. Its parent is not read, and is still
	// where the fork's copies end: they stay out.
	write(`INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data) VALUES ('msg-own-2', 'ses-fork', 'assistant', 47, 1796355900000, 1796355900000, ?)`,
		`{"time":{"created":1796355900000},"agent":"build","model":{"id":"deepseek-v4.1-flash-free","providerID":"opencode"},"finish":"stop","tokens":{"input":11,"output":3,"reasoning":0,"cache":{"read":0,"write":0}}}`)
	entries := scan(t, state, path)
	if found := sessionsOf(entries); len(found) != 1 || found["ses-fork"] == 0 {
		t.Fatalf("after the fork's reply: sessions read = %v, want the fork alone", found)
	}
	if got := calls(entries); len(got) != 2 {
		t.Fatalf("after the fork's reply: %d calls from the fork, want its own two and none of the copies", len(got))
	}
	if added := fresh(entries); len(added) != 1 || added[0].Usage.InputTokens != 11 {
		t.Fatalf("after the fork's reply: new calls = %+v, want the one reply", added)
	}

	// The parent starts a reply: a row with no tokens yet.
	write(`INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data) VALUES ('msg-4', 'ses-parent', 'assistant', 53, 1796356000000, 1796356000000, ?)`,
		`{"time":{"created":1796356000000},"agent":"build","model":{"id":"deepseek-v4.1-flash-free","providerID":"opencode"}}`)
	entries = scan(t, state, path)
	// The fork comes along once more: its last write is the stamp the cursor
	// stands on, and a cursor reads from its stamp inclusive.
	if found := sessionsOf(entries); found["ses-parent"] == 0 {
		t.Fatalf("after the parent's row: sessions read = %v, want the parent among them", found)
	}
	if added := fresh(entries); len(added) != 0 {
		t.Fatalf("a reply with no tokens yet was counted: %+v", added)
	}

	// The reply completes on the same row.
	write(`UPDATE session_message SET time_updated = 1796356004000, data = ? WHERE id = 'msg-4'`,
		`{"time":{"created":1796356000000},"agent":"build","model":{"id":"deepseek-v4.1-flash-free","providerID":"opencode"},"finish":"stop","tokens":{"input":21,"output":8,"reasoning":0,"cache":{"read":0,"write":0}}}`)
	entries = scan(t, state, path)
	if found := sessionsOf(entries); len(found) != 1 || found["ses-parent"] == 0 {
		t.Fatalf("after the reply completed: sessions read = %v, want the parent alone", found)
	}
	if added := fresh(entries); len(added) != 1 || added[0].SessionID != "ses-parent" || added[0].Usage.InputTokens != 21 {
		t.Fatalf("after the reply completed: new calls = %+v, want the parent's one", added)
	}
}

// TestDatabaseWithoutUpdateTimesIsReadWhole proves an OpenCode too old to
// stamp its writes is still read in full on every change, as it was before
// there were cursors.
func TestDatabaseWithoutUpdateTimesIsReadWhole(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-a1", sessionID: "ses-1", created: 1796354811000, data: `{"role":"assistant","modelID":"big-pickle","finish":"stop","time":{"created":1796354811000,"completed":1796354813000},"tokens":{"input":100,"output":10,"reasoning":0,"cache":{"read":0,"write":0}}}`},
		}, nil)
	state := providertest.NewScanState()
	if got := len(calls(scan(t, state, path))); got != 1 {
		t.Fatalf("first scan: %d calls, want 1", got)
	}
	providertest.Touch(t, path)
	if got := len(calls(scan(t, state, path))); got != 1 {
		t.Fatalf("scan after a change: %d calls, want the whole database again", got)
	}
}
