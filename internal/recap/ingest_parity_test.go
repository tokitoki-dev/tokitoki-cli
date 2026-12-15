package recap

import (
	"encoding/json"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
)

// TestIngestParity compares the Collector's reading of a local queue with
// the server's: the same queue normalized by the server's normalizeEvent
// (dumped by tokitoki-nextjs). RECAP_INGEST_DB is the queue,
// RECAP_INGEST_DUMP the server's reading of it.
func TestIngestParity(t *testing.T) {
	dbPath, dumpPath := os.Getenv("RECAP_INGEST_DB"), os.Getenv("RECAP_INGEST_DUMP")
	if dbPath == "" || dumpPath == "" {
		t.Skip("RECAP_INGEST_DB or RECAP_INGEST_DUMP is not set")
	}
	db, err := usagedb.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := NewCollector()
	if err := db.EachPayload(func(p []byte) error { c.Add(p); return nil }); err != nil {
		t.Fatal(err)
	}
	mine := c.Events()

	var dump struct {
		Events []struct {
			At           time.Time `json:"at"`
			Project      string    `json:"project"`
			Language     string    `json:"language"`
			Provider     string    `json:"provider"`
			SourceType   string    `json:"source_type"`
			Client       string    `json:"client"`
			Model        string    `json:"model"`
			Session      string    `json:"session"`
			TotalTokens  int64     `json:"total_tokens"`
			LinesAdded   int64     `json:"lines_added"`
			LinesRemoved int64     `json:"lines_removed"`
		} `json:"events"`
		Prompts   []time.Time          `json:"prompts"`
		ToolCalls []ToolCall           `json:"tool_calls"`
		FirstSeen map[string]time.Time `json:"first_seen"`
	}
	raw, err := os.ReadFile(dumpPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &dump); err != nil {
		t.Fatal(err)
	}
	if len(mine.Events) != len(dump.Events) {
		t.Fatalf("events: %d here, %d by the server", len(mine.Events), len(dump.Events))
	}
	for i, e := range dump.Events {
		want := Event{At: e.At, Project: e.Project, Language: e.Language, Provider: e.Provider, SourceType: e.SourceType,
			Client: e.Client, Model: e.Model, Session: e.Session, TotalTokens: e.TotalTokens, LinesAdded: e.LinesAdded, LinesRemoved: e.LinesRemoved}
		if got := mine.Events[i]; !got.At.Equal(want.At) || got.Project != want.Project || got.Language != want.Language ||
			got.Provider != want.Provider || got.SourceType != want.SourceType || got.Client != want.Client || got.Model != want.Model ||
			got.Session != want.Session || got.TotalTokens != want.TotalTokens || got.LinesAdded != want.LinesAdded || got.LinesRemoved != want.LinesRemoved {
			t.Fatalf("event %d:\n here   %+v\n server %+v", i, got, want)
		}
	}
	if len(mine.Prompts) != len(dump.Prompts) || len(mine.ToolCalls) != len(dump.ToolCalls) {
		t.Fatalf("prompts %d/%d, tool calls %d/%d", len(mine.Prompts), len(dump.Prompts), len(mine.ToolCalls), len(dump.ToolCalls))
	}
	key := func(c ToolCall) string { return c.At.UTC().Format(time.RFC3339Nano) + c.Tool }
	a, b := []string{}, []string{}
	for i := range mine.ToolCalls {
		a, b = append(a, key(mine.ToolCalls[i])), append(b, key(dump.ToolCalls[i]))
	}
	sort.Strings(a)
	sort.Strings(b)
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("tool call %d: %s here, %s by the server", i, a[i], b[i])
		}
	}
	for name, at := range dump.FirstSeen {
		if !mine.FirstSeen[name].Equal(at) {
			t.Fatalf("first seen %s: %v here, %v by the server", name, mine.FirstSeen[name], at)
		}
	}
	t.Logf("%d events, %d prompts, %d tool calls, %d projects: the same", len(mine.Events), len(mine.Prompts), len(mine.ToolCalls), len(mine.FirstSeen))
}
