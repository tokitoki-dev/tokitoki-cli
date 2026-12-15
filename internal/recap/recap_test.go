package recap

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// synthetic is a month and a half of one person's work, as the local queue
// holds it: Claude Code in two projects most evenings, VS Code heartbeats.
func synthetic(t *testing.T) *Events {
	t.Helper()
	c := NewCollector()
	add := func(v map[string]any) {
		raw, _ := json.Marshal(v)
		c.Add(raw)
	}
	tokyo, _ := time.LoadLocation("Asia/Tokyo")
	n := 0
	for day := 0; day < 45; day++ {
		if day%7 == 5 {
			continue
		}
		date := time.Date(2026, 10, 1+day, 0, 0, 0, 0, tokyo)
		project := []string{"tokitoki", "garden", "notes"}[day%3]
		lang := []string{"TypeScript", "Go", "Python", "Rust"}[day%4]
		session := fmt.Sprintf("s-%d", day)
		for minute := 0; minute < 150; minute += 3 {
			at := date.Add(time.Duration(20*60+minute) * time.Minute).Format(time.RFC3339Nano)
			n++
			add(map[string]any{"id": fmt.Sprintf("a%d", n), "provider": "claude_code", "source_type": "ai", "event_kind": "api_call",
				"timestamp": at, "session_id": session, "project": project, "model": "claude-opus-5-5", "language": lang,
				"usage": map[string]any{"input_tokens": 900, "output_tokens": 300}})
			n++
			add(map[string]any{"id": fmt.Sprintf("h%d", n), "provider": "Visual Studio Code", "source_type": "ide",
				"timestamp": date.Add(time.Duration(20*60+minute)*time.Minute + 90*time.Second).Format(time.RFC3339Nano), "project": project, "language": lang, "entity": "/src/main"})
			if minute%15 == 0 {
				n++
				add(map[string]any{"id": fmt.Sprintf("p%d", n), "provider": "claude_code", "source_type": "ai", "event_kind": "prompt",
					"timestamp": at, "session_id": session, "project": project, "prompt": map[string]any{"prompt_id": fmt.Sprintf("q%d", n)}})
				n++
				add(map[string]any{"id": fmt.Sprintf("t%d", n), "provider": "claude_code", "source_type": "ai", "event_kind": "tool_call",
					"timestamp": at, "session_id": session, "project": project, "tool": map[string]any{"call_id": fmt.Sprintf("c%d", n), "name": "Edit"}})
			}
		}
	}
	return c.Events()
}

func TestDataFromSyntheticEvents(t *testing.T) {
	engine, err := NewEngine(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	events := synthetic(t)
	tokyo, _ := time.LoadLocation("Asia/Tokyo")
	country := "JP"
	reader := Reader{Location: tokyo, Country: &country, Locale: "zh", Today: "2026-12-15", UTCToday: "2026-12-15"}
	data, err := Data(events, reader, engine, Window{From: "2026-01-01", To: "2026-12-15"})
	if err != nil {
		t.Fatal(err)
	}
	o := data["get_overview"].(Overview)
	if o.ActiveDays != 39 || o.Projects != 3 || o.AITokens != 39*50*1200 {
		t.Fatalf("overview: %+v", o)
	}
	ai := data["get_ai_usage"].(AIUsage)
	if len(ai.Agents) != 1 || ai.Agents[0].Agent != "claudecode" || ai.Agents[0].Sessions != 39 || ai.Prompts != 39*10 || ai.TopTools[0].Tool != "Edit" {
		t.Fatalf("ai usage: %+v", ai)
	}
	tools := data["get_dev_tools"].(DevTools)
	if len(tools.Environments) != 2 {
		t.Fatalf("environments: %+v", tools.Environments)
	}

	var ready Readiness
	if err := engine.call("readiness", map[string]any{"data": data, "locale": "zh"}, &ready); err != nil || !ready.OK {
		t.Fatalf("readiness: %+v %v", ready, err)
	}
	var role string
	if err := engine.call("role", data["get_persona"].(Persona).Signals, &role); err != nil || role == "" {
		t.Fatalf("role %q: %v", role, err)
	}
	var prompt string
	if err := engine.call("prompt", map[string]any{"theme": "year-2026", "locale": "zh", "timezone": "Asia/Tokyo",
		"today": "2026-12-15", "name": nil, "memberSince": "2026-10-01", "data": data}, &prompt); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "get_overview") && !strings.Contains(prompt, "active_hours") {
		t.Fatalf("the prompt carries no data: %.300s", prompt)
	}
}

func TestTooLittleData(t *testing.T) {
	engine, err := NewEngine(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	reader := Reader{Location: time.UTC, Locale: "en", Today: "2026-12-15", UTCToday: "2026-12-15"}
	data, err := Data(&Events{}, reader, engine, Window{From: "2026-01-01", To: "2026-12-15"})
	if err != nil {
		t.Fatal(err)
	}
	var ready Readiness
	if err := engine.call("readiness", map[string]any{"data": data, "locale": "en"}, &ready); err != nil || ready.OK || ready.Reason == nil {
		t.Fatalf("an empty queue was ready: %+v %v", ready, err)
	}
}
