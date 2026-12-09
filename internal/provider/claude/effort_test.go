package claude

import (
	"path/filepath"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

// TestCallCarriesTheLevelItsLineNames: a response's line says what reasoning
// level it was asked for (Claude Code 2.1.334: "effort", and "perTurnEffort"
// beside it). The call carries it beside the model, which stays as written; a
// line that names none leaves it empty, and nothing but a call carries one.
func TestCallCarriesTheLevelItsLineNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projects", "p", "s.jsonl")
	mkdirAll(t, filepath.Dir(path))
	writeFile(t, path, `{"timestamp":"2026-12-04T02:25:01.297Z","type":"assistant","cwd":"/repo","sessionId":"e8d59191-dc5f-452d-bd82-c5ec3645ccac","requestId":"req_1","effort":"High","perTurnEffort":"high","message":{"id":"msg-1","model":"claude-opus-5-5","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"/repo/a.go"}}],"usage":{"input_tokens":2,"cache_read_input_tokens":17643,"output_tokens":50}}}
{"timestamp":"2026-12-04T02:25:06.689Z","type":"assistant","cwd":"/repo","sessionId":"e8d59191-dc5f-452d-bd82-c5ec3645ccac","requestId":"req_2","perTurnEffort":"low","message":{"id":"msg-2","model":"claude-opus-5-5","usage":{"input_tokens":4,"cache_read_input_tokens":31790,"output_tokens":6}}}
{"timestamp":"2026-12-04T02:25:09.689Z","type":"assistant","cwd":"/repo","sessionId":"e8d59191-dc5f-452d-bd82-c5ec3645ccac","requestId":"req_3","message":{"id":"msg-3","model":"claude-opus-5-5","usage":{"input_tokens":4,"cache_read_input_tokens":31790,"output_tokens":6}}}
`)
	entries, err := UsageEntriesFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, entry := range entries {
		if entry.EventKind != usage.EventKindAPICall {
			if entry.ReasoningEffort != "" {
				t.Fatalf("%s event carries level %q, want none", entry.EventKind, entry.ReasoningEffort)
			}
			continue
		}
		calls++
		if entry.Model != "claude-opus-5-5" {
			t.Fatalf("model = %q, want it as written", entry.Model)
		}
	}
	if calls != 3 || len(entries) <= calls {
		t.Fatalf("calls = %d of %d events, want 3 calls and the tool call beside them", calls, len(entries))
	}
	levels := map[string]int{}
	for _, entry := range entries {
		if entry.EventKind == usage.EventKindAPICall {
			levels[entry.ReasoningEffort]++
		}
	}
	if levels["high"] != 1 || levels["low"] != 1 || levels[""] != 1 {
		t.Fatalf("levels = %v, want one each of high, low and none", levels)
	}
}
