package usagescan

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/claude"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/codex"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

// TestUnreadableFileIsPassedOverAndReadOnceItCanBe: one source file without
// read permission — a transcript `sudo claude` left owned by root — must not
// stop the files after it from being read, must not fail the scan, and must
// be read as soon as it can be. Permission is the case that proves the last
// part: restoring it changes neither size nor mtime, so a file whose state
// had been recorded would look already read, for good.
//
// Claude stands for the providers that store file by file, Codex for those
// that read every file before storing any.
func TestUnreadableFileIsPassedOverAndReadOnceItCanBe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod does not take read permission away on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads files without read permission")
	}

	for _, tc := range []struct {
		name     string
		provider usageprovider.Provider
		write    func(t *testing.T, dir string, n int) string
	}{
		{"claude", claude.Provider{}, writeClaudeSession},
		{"codex", codex.Provider{}, writeCodexRollout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := []string{tc.write(t, dir, 1), tc.write(t, dir, 2), tc.write(t, dir, 3)}
			// Quiet for long enough that the scan records what it reads.
			past := time.Now().Add(-time.Hour)
			for _, file := range files {
				if err := os.Chtimes(file, past, past); err != nil {
					t.Fatal(err)
				}
			}
			locked := files[1]
			if err := os.Chmod(locked, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })

			db, err := usagedb.Open(filepath.Join(t.TempDir(), "usage.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			scanner := New(db, tc.provider)
			dirs := map[usage.Provider][]string{tc.provider.Provider(): {dir}}

			if _, err := scanner.Scan(dirs); err != nil {
				t.Fatalf("Scan = %v, want the unreadable file passed over without failing the scan", err)
			}
			if got := storedEvents(t, db); got != 2 {
				t.Fatalf("stored %d events, want the 2 of the readable files", got)
			}

			if err := os.Chmod(locked, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := scanner.Scan(dirs); err != nil {
				t.Fatal(err)
			}
			if got := storedEvents(t, db); got != 3 {
				t.Fatalf("stored %d events after restoring permission, want 3", got)
			}
		})
	}
}

func storedEvents(t *testing.T, db *usagedb.DB) int {
	t.Helper()
	entries, err := db.EventsSince(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// writeClaudeSession writes the n-th of a few one-call Claude transcripts.
func writeClaudeSession(t *testing.T, dir string, n int) string {
	t.Helper()
	path := filepath.Join(dir, "projects", "-repo", fmt.Sprintf("session-%d.jsonl", n))
	line := fmt.Sprintf(`{"timestamp":"2026-06-04T01:02:0%dZ","cwd":"/repo","sessionId":"session-%d",`+
		`"requestId":"req-%d","message":{"id":"msg-%d","model":"claude",`+
		`"usage":{"input_tokens":%d,"output_tokens":1}}}`+"\n", n, n, n, n, n)
	writeFixture(t, path, line)
	return path
}

// writeCodexRollout writes the n-th of a few one-call Codex rollouts.
func writeCodexRollout(t *testing.T, dir string, n int) string {
	t.Helper()
	path := filepath.Join(dir, "sessions", "2026", "06", "04", fmt.Sprintf("rollout-session-%d.jsonl", n))
	lines := fmt.Sprintf(`{"timestamp":"2026-06-04T01:02:03Z","type":"session_meta","payload":{"id":"session-%d","cwd":"/repo"}}
{"timestamp":"2026-06-04T01:02:04Z","type":"turn_context","payload":{"cwd":"/repo","model":"gpt-5.2-codex"}}
{"timestamp":"2026-06-04T01:02:05Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":0,"output_tokens":5,"reasoning_output_tokens":0,"total_tokens":%d},"last_token_usage":{"input_tokens":%d,"cached_input_tokens":0,"output_tokens":5,"reasoning_output_tokens":0,"total_tokens":%d}}}}
`, n, 10*n, 10*n+5, 10*n, 10*n+5)
	writeFixture(t, path, lines)
	return path
}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
