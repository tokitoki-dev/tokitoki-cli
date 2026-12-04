package kilo

import (
	"path/filepath"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/providertest"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

// kiloSession builds a database the way Kilo CLI 7.8.40 lays it out, with the
// session's creation time, and returns everything the provider reads from it.
func kiloSession(t *testing.T, statements ...string) []usage.Entry {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kilo.db")
	db := providertest.OpenTestSQLite(t, path)
	for _, statement := range append([]string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, version TEXT, model TEXT, time_created INTEGER, time_updated INTEGER)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`,
		`CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, type TEXT, seq INTEGER, time_created INTEGER, time_updated INTEGER, data TEXT)`,
	}, statements...) {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	entries, err := Provider{}.WithPaths([]string{filepath.Dir(path)}).Entries()
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func kinds(entries []usage.Entry) map[string]int {
	counts := make(map[string]int)
	for _, entry := range entries {
		counts[entry.EventKind]++
	}
	return counts
}

// TestKiloEventsAreKilos: Kilo is read by OpenCode's reader, and everything
// it yields — calls, prompts, tools — is filed under Kilo, with ids in Kilo's
// own namespace, the version of the build that made the session, and the
// variant the message was answered at.
func TestKiloEventsAreKilos(t *testing.T) {
	entries := kiloSession(t,
		`INSERT INTO session VALUES ('ses-1', NULL, '/repo/demo', '7.8.40', '{"id":"kilo-auto/free","providerID":"kilo","variant":"default"}', 1000, 9000)`,
		`INSERT INTO message VALUES ('msg-u', 'ses-1', 2000, 2000, '{"role":"user","time":{"created":2000},"model":{"providerID":"kilo","modelID":"kilo-auto/free"}}')`,
		`INSERT INTO message VALUES ('msg-a', 'ses-1', 3000, 4000, '{"parentID":"msg-u","role":"assistant","modelID":"kilo-auto/free","providerID":"kilo","variant":"high","path":{"cwd":"/repo/demo"},"tokens":{"total":120,"input":100,"output":12,"reasoning":8,"cache":{"read":0,"write":0}},"time":{"created":3000,"completed":4000},"finish":"stop"}')`,
		`INSERT INTO part VALUES ('prt-1', 'msg-a', 'ses-1', 3100, 3200, '{"type":"tool","callID":"call-1","tool":"bash","state":{"status":"completed","input":{"command":"true"},"metadata":{"exit":0},"time":{"start":3100,"end":3200}}}')`,
	)
	got := kinds(entries)
	if got[usage.EventKindAPICall] != 1 || got[usage.EventKindPrompt] != 1 || got[usage.EventKindPromptEnd] != 1 ||
		got[usage.EventKindToolCall] != 1 || got[usage.EventKindToolResult] != 1 {
		t.Fatalf("events = %v, want one call, one prompt with its end, one tool with its result", got)
	}
	for _, entry := range entries {
		if entry.Provider != usage.ProviderKilo || entry.Client != "Kilo" || entry.ProviderVersion != "7.8.40" {
			t.Fatalf("%s event = provider %q client %q version %q, want Kilo's", entry.EventKind, entry.Provider, entry.Client, entry.ProviderVersion)
		}
		if entry.EventKind != usage.EventKindAPICall {
			continue
		}
		if entry.ID != usage.StableID("kilo", "msg-a") {
			t.Fatalf("call id = %q, want Kilo's namespace", entry.ID)
		}
		// The routed-to model is on the step, not the message; the message's
		// own word is kept.
		if entry.Model != "kilo-auto/free" || entry.ReasoningEffort != "high" {
			t.Fatalf("call = model %q level %q, want kilo-auto/free at high", entry.Model, entry.ReasoningEffort)
		}
		if entry.Usage.InputTokens != 100 || entry.Usage.OutputTokens != 12 || entry.Usage.ReasoningOutputTokens != 8 {
			t.Fatalf("usage = %+v", entry.Usage)
		}
	}
}

// TestKiloForkLeavesOutWhatItCopied: `kilo run -c --fork` copies the parent's
// messages into the new session under new ids, tokens and all, keeping the
// time each was first written (7.8.40: a fork of a 7-call session held 8
// calls, and its session row summed all 8). A message older than its session
// was made in the parent and is counted there only.
func TestKiloForkLeavesOutWhatItCopied(t *testing.T) {
	entries := kiloSession(t,
		`INSERT INTO session VALUES ('ses-parent', NULL, '/repo/demo', '7.8.40', '', 1000, 9000)`,
		`INSERT INTO session VALUES ('ses-fork', NULL, '/repo/demo', '7.8.40', '', 5000, 9000)`,
		`INSERT INTO message VALUES ('msg-u1', 'ses-parent', 2000, 2000, '{"role":"user","time":{"created":2000}}')`,
		`INSERT INTO message VALUES ('msg-a1', 'ses-parent', 3000, 4000, '{"parentID":"msg-u1","role":"assistant","modelID":"kilo-auto/free","tokens":{"input":100,"output":5,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":3000,"completed":4000},"finish":"stop"}')`,
		// The copies: new ids, the original times.
		`INSERT INTO message VALUES ('cp-u1', 'ses-fork', 2000, 5001, '{"role":"user","time":{"created":2000}}')`,
		`INSERT INTO message VALUES ('cp-a1', 'ses-fork', 3000, 5002, '{"parentID":"cp-u1","role":"assistant","modelID":"kilo-auto/free","tokens":{"input":100,"output":5,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":3000,"completed":4000},"finish":"stop"}')`,
		`INSERT INTO part VALUES ('cp-prt', 'cp-a1', 'ses-fork', 3100, 5003, '{"type":"tool","callID":"call-1","tool":"bash","state":{"status":"completed","input":{"command":"true"},"time":{"start":3100,"end":3200}}}')`,
		// The fork's own turn.
		`INSERT INTO message VALUES ('msg-u2', 'ses-fork', 6000, 6000, '{"role":"user","time":{"created":6000}}')`,
		`INSERT INTO message VALUES ('msg-a2', 'ses-fork', 7000, 8000, '{"parentID":"msg-u2","role":"assistant","modelID":"kilo-auto/free","tokens":{"input":200,"output":5,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":7000,"completed":8000},"finish":"stop"}')`,
	)
	bySession := map[string]map[string]int{}
	for _, entry := range entries {
		if bySession[entry.SessionID] == nil {
			bySession[entry.SessionID] = map[string]int{}
		}
		bySession[entry.SessionID][entry.EventKind]++
	}
	for _, sessionID := range []string{"ses-parent", "ses-fork"} {
		got := bySession[sessionID]
		if got[usage.EventKindAPICall] != 1 || got[usage.EventKindPrompt] != 1 || got[usage.EventKindPromptEnd] != 1 || got[usage.EventKindToolCall] != 0 {
			t.Fatalf("%s events = %v, want its own one call and one prompt, and none of the copies", sessionID, got)
		}
	}
	for _, entry := range entries {
		if entry.SessionID == "ses-fork" && entry.EventKind == usage.EventKindAPICall && entry.Usage.InputTokens != 200 {
			t.Fatalf("fork's call input = %d, want its own 200", entry.Usage.InputTokens)
		}
	}
}
