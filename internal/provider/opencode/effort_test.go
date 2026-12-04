package opencode

import (
	"path/filepath"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

func callLevels(t *testing.T, entries []usage.Entry, model string) []string {
	t.Helper()
	usageprovider.SortEntries(entries)
	levels := make([]string, 0)
	for _, entry := range entries {
		if entry.EventKind != usage.EventKindAPICall && entry.EventKind != "" {
			if entry.ReasoningEffort != "" {
				t.Fatalf("%s event carries level %q, want none", entry.EventKind, entry.ReasoningEffort)
			}
			continue
		}
		if entry.Model != model {
			t.Fatalf("model = %q, want %q as written", entry.Model, model)
		}
		levels = append(levels, entry.ReasoningEffort)
	}
	return levels
}

// TestMessageCarriesItsVariant: OpenCode's word for the reasoning level is the
// model's variant. A 1.x assistant message carries it flat (1.19.6); one sent
// without a variant has none.
func TestMessageCarriesItsVariant(t *testing.T) {
	path := writeOpenCodeDB(t,
		[]openCodeRow{{id: "ses-1", sessionID: "/repo/demo"}},
		[]openCodeRow{
			{id: "msg-0", sessionID: "ses-1", created: 500, data: `{"role":"user","model":{"providerID":"anthropic","modelID":"claude-haiku-5-5","variant":"high"}}`},
			{id: "msg-1", sessionID: "ses-1", created: 1000, data: `{"role":"assistant","modelID":"claude-haiku-5-5","variant":"High","tokens":{"total":110,"input":100,"output":10,"reasoning":0,"cache":{"write":0,"read":0}},"finish":"stop"}`},
			{id: "msg-2", sessionID: "ses-1", created: 2000, data: `{"role":"assistant","modelID":"claude-haiku-5-5","tokens":{"total":220,"input":200,"output":20,"reasoning":0,"cache":{"write":0,"read":0}},"finish":"stop"}`},
		}, nil)
	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := callLevels(t, entries, "claude-haiku-5-5")
	if len(got) != 2 || got[0] != "high" || got[1] != "" {
		t.Fatalf("levels = %q, want [high, none]", got)
	}
}

// TestV2MessageCarriesItsVariant: OpenCode 2 nests the variant under the
// message's model (2.4.4), and writes "default" when none was chosen — which
// is no level.
func TestV2MessageCarriesItsVariant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.db")
	writeOpenCodeV2(t, path,
		[][4]string{{"ses-v2", "/repo/demo", "", ""}},
		[][5]any{
			{"msg-1", "ses-v2", "assistant", 5, `{"time":{"created":1796355374000},"model":{"id":"claude-haiku-5-5","providerID":"anthropic","variant":"high"},"tokens":{"input":100,"output":10,"reasoning":0,"cache":{"write":0,"read":0}}}`},
			{"msg-2", "ses-v2", "assistant", 17, `{"time":{"created":1796355375000},"model":{"id":"claude-haiku-5-5","providerID":"anthropic","variant":"default"},"tokens":{"input":200,"output":20,"reasoning":0,"cache":{"write":0,"read":0}}}`},
		})
	entries, err := loadDatabase(OpenCode, path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := callLevels(t, entries, "claude-haiku-5-5")
	if len(got) != 2 || got[0] != "high" || got[1] != "" {
		t.Fatalf("levels = %q, want [high, none]", got)
	}
}
