package recap

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"
)

// TestParity compares the data worked out here with the web app's data
// tools over the same rows (dumped by tokitoki-nextjs from its database,
// with the tools' answers beside them). The dumps are real accounts' data,
// so they live outside the repository: RECAP_PARITY_DIR names where.
func TestParity(t *testing.T) {
	dir := os.Getenv("RECAP_PARITY_DIR")
	if dir == "" {
		t.Skip("RECAP_PARITY_DIR is not set")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "parity-*.json"))
	if len(files) == 0 {
		t.Skip("no dumps")
	}
	engine, err := NewEngine(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			var dump struct {
				Timezone string  `json:"timezone"`
				Country  *string `json:"country"`
				Today    string  `json:"today"`
				UTCToday string  `json:"utcToday"`
				Window   Window  `json:"window"`
				Events   []struct {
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
				Server    map[string]any       `json:"server"`
			}
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &dump); err != nil {
				t.Fatal(err)
			}
			events := &Events{Prompts: dump.Prompts, ToolCalls: dump.ToolCalls, FirstSeen: dump.FirstSeen}
			for _, e := range dump.Events {
				events.Events = append(events.Events, Event{At: e.At, Project: e.Project, Language: e.Language, Provider: e.Provider,
					SourceType: e.SourceType, Client: e.Client, Model: e.Model, Session: e.Session,
					TotalTokens: e.TotalTokens, LinesAdded: e.LinesAdded, LinesRemoved: e.LinesRemoved})
			}
			loc, err := time.LoadLocation(dump.Timezone)
			if err != nil {
				t.Fatal(err)
			}
			t0 := time.Now()
			got, err := Data(events, Reader{Location: loc, Country: dump.Country, Locale: "zh", Today: dump.Today, UTCToday: dump.UTCToday}, engine, dump.Window)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%d events in %v", len(events.Events), time.Since(t0))
			encoded, _ := json.Marshal(got)
			var mine map[string]any
			json.Unmarshal(encoded, &mine)
			names := make([]string, 0, len(dump.Server))
			for k := range dump.Server {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, name := range names {
				var diffs []string
				diff(name, dump.Server[name], mine[name], &diffs)
				if len(diffs) > 0 {
					if len(diffs) > 6 {
						diffs = append(diffs[:6], fmt.Sprintf("… %d more", len(diffs)-6))
					}
					t.Errorf("%s differs:\n  %s", name, joinLines(diffs))
				}
			}
		})
	}
}

func joinLines(lines []string) string {
	out := ""
	for i, l := range lines {
		if i > 0 {
			out += "\n  "
		}
		out += l
	}
	return out
}

func diff(path string, want, got any, out *[]string) {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: want object, got %v", path, short(got)))
			return
		}
		// A ranking's tie: the database orders equal counts as it likes.
		if c, ok := w["calls"]; ok && reflect.DeepEqual(c, g["calls"]) {
			if _, named := w["tool"]; named {
				return
			}
		}
		for k, v := range w {
			diff(path+"."+k, v, g[k], out)
		}
		for k := range g {
			if _, ok := w[k]; !ok {
				*out = append(*out, fmt.Sprintf("%s.%s: extra %v", path, k, short(g[k])))
			}
		}
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			*out = append(*out, fmt.Sprintf("%s: want %d items %v, got %v", path, len(w), short(w), short(got)))
			return
		}
		for i := range w {
			diff(fmt.Sprintf("%s[%d]", path, i), w[i], g[i], out)
		}
	default:
		if !reflect.DeepEqual(want, got) {
			*out = append(*out, fmt.Sprintf("%s: want %v, got %v", path, short(want), short(got)))
		}
	}
}

func short(v any) string {
	b, _ := json.Marshal(v)
	if len(b) > 160 {
		return string(b[:160]) + "…"
	}
	return string(b)
}
