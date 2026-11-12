package main

import (
	"encoding/json"
	"testing"
)

// Events older than the retention period are not kept, so a longer window is
// answered with the longest one there is — a report that says how many days
// it covers, not an error an older front-end cannot draw and not a year of
// zeroes that looks like an answer.
func TestStatsWindowStopsAtRetention(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	code, out := runCapturingStdout(t, []string{"stats", "--days", "366"})
	if code != 0 {
		t.Fatalf("stats --days 366 exited %d", code)
	}
	var report struct {
		Days  int `json:"days"`
		Daily []struct {
			Date string `json:"date"`
		} `json:"daily"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("stats output is not JSON: %v\n%s", err, out)
	}
	if report.Days != statsMaxDays || len(report.Daily) != statsMaxDays {
		t.Fatalf("days = %d with %d daily entries, want %d of each", report.Days, len(report.Daily), statsMaxDays)
	}
	if statsMaxDays != 90 {
		t.Fatalf("statsMaxDays = %d, want 90", statsMaxDays)
	}

	if code := run([]string{"stats", "--days", "0"}); code != 2 {
		t.Fatalf("stats --days 0 exited %d, want 2", code)
	}
}
