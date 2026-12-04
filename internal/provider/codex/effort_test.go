package codex

import (
	"path/filepath"
	"testing"
)

// TestCallCarriesItsTurnsLevel: each turn opens with a turn_context naming
// the reasoning level its requests are made at (codex 0.173.0, "effort"). A
// call carries the level of its own turn, beside a model left as written; a
// turn whose context names none carries none, not the turn before's.
func TestCallCarriesItsTurnsLevel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions", "2026", "12", "04", "rollout-session-e.jsonl")
	mkdirAll(t, filepath.Dir(path))
	writeFile(t, path, `
{"timestamp":"2026-12-04T01:02:03Z","type":"session_meta","payload":{"id":"session-e","cwd":"/repo"}}
{"timestamp":"2026-12-04T01:02:04Z","type":"turn_context","payload":{"cwd":"/repo","model":"gpt-5.5","effort":"low","collaboration_mode":{"settings":{"reasoning_effort":null}}}}
{"timestamp":"2026-12-04T01:02:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110},"last_token_usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":10,"total_tokens":110}}}}
{"timestamp":"2026-12-04T01:03:04Z","type":"turn_context","payload":{"cwd":"/repo","model":"gpt-5.5","effort":"XHigh"}}
{"timestamp":"2026-12-04T01:03:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":300,"cached_input_tokens":0,"output_tokens":30,"total_tokens":330},"last_token_usage":{"input_tokens":200,"cached_input_tokens":0,"output_tokens":20,"total_tokens":220}}}}
{"timestamp":"2026-12-04T01:04:04Z","type":"turn_context","payload":{"cwd":"/repo","model":"gpt-5.5"}}
{"timestamp":"2026-12-04T01:04:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":600,"cached_input_tokens":0,"output_tokens":60,"total_tokens":660},"last_token_usage":{"input_tokens":300,"cached_input_tokens":0,"output_tokens":30,"total_tokens":330}}}}
`)
	entries, err := ReadUsageFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(entries))
	}
	for i, want := range []string{"low", "xhigh", ""} {
		if entries[i].ReasoningEffort != want {
			t.Fatalf("call %d level = %q, want %q", i, entries[i].ReasoningEffort, want)
		}
		if entries[i].Model != "gpt-5.5" {
			t.Fatalf("call %d model = %q, want it as written", i, entries[i].Model)
		}
	}
}
