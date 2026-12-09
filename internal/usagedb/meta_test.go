package usagedb

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

// One caller in an interval is told the job is due, and an interval of zero
// always is: that is how a forced run resets the clock.
func TestDueClaimsOncePerInterval(t *testing.T) {
	db := openTestDB(t)

	for i, want := range []bool{true, false, false} {
		due, err := db.Due("job", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if due != want {
			t.Fatalf("call %d: due = %v, want %v", i+1, due, want)
		}
	}
	if due, err := db.Due("job", 0); err != nil || !due {
		t.Fatalf("Due(0) = %v, %v; want a claim", due, err)
	}
	if due, err := db.Due("other", time.Hour); err != nil || !due {
		t.Fatalf("a second key = %v, %v; want its own claim", due, err)
	}

	// An hour later it is due again.
	if _, err := db.db.Exec(`UPDATE meta SET updated_at = updated_at - 3600 WHERE key = 'job'`); err != nil {
		t.Fatal(err)
	}
	if due, err := db.Due("job", time.Hour); err != nil || !due {
		t.Fatalf("after the interval: due = %v, %v; want a claim", due, err)
	}
}

func TestMetaRoundTrip(t *testing.T) {
	db := openTestDB(t)

	type cursor struct {
		Offset int64 `json:"offset"`
	}
	got := cursor{Offset: 7}
	if db.Meta("cursor", &got) || got.Offset != 7 {
		t.Fatalf("Meta() on a missing key = %+v, want the target untouched", got)
	}
	if err := db.SetMeta("cursor", cursor{Offset: 42}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMeta("cursor", cursor{Offset: 43}); err != nil {
		t.Fatal(err)
	}
	if !db.Meta("cursor", &got) || got.Offset != 43 {
		t.Fatalf("Meta() = %+v, want the last value set", got)
	}
}

// legacyLayout builds a data directory as a version-7 binary left it: a
// database at that version and the state it kept as files beside it.
func legacyLayout(t *testing.T) (dir, dbPath string) {
	t.Helper()
	dir = t.TempDir()
	dbPath = filepath.Join(dir, "data", "tokitoki.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`DROP TABLE meta; PRAGMA user_version = 7`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"data/today.json":        `{"date":"2026-09-19","text":"1h 2m"}`,
		"state/log-cursor.json":  `{"offset":3588327,"head":"2026-11-11T18:08:38+09:00"}`,
		"state/log-shipped.json": `not json`,
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, dbPath
}

// The upgrade takes the files an older binary kept into the database once,
// so nothing that reads that state ever looks at a file.
func TestUpgradeImportsLegacyFiles(t *testing.T) {
	dir, dbPath := legacyLayout(t)

	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var today struct {
		Date string `json:"date"`
		Text string `json:"text"`
	}
	if !db.Meta(MetaToday, &today) || today.Date != "2026-09-19" || today.Text != "1h 2m" {
		t.Fatalf("today = %+v, want the cached report carried over", today)
	}
	var cursor struct {
		Offset int64 `json:"offset"`
	}
	if !db.Meta(MetaLogCursor, &cursor) || cursor.Offset != 3588327 {
		t.Fatalf("cursor = %+v, want the log cursor carried over", cursor)
	}
	// A file that is not JSON is state that starts over.
	var shipped map[string]any
	if db.Meta(MetaLogShipped, &shipped) {
		t.Fatalf("shipped = %v, want nothing from an unreadable file", shipped)
	}

	var version int
	if err := db.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != eventSchemaVersion {
		t.Fatalf("user_version = %d, want %d", version, eventSchemaVersion)
	}

	// Once. What the database holds now is newer than any file: an older
	// binary writing one again must not roll it back.
	if err := db.SetMeta(MetaToday, map[string]string{"date": "2026-09-20"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data", "today.json"), []byte(`{"date":"2026-01-01"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !reopened.Meta(MetaToday, &today) || today.Date != "2026-09-20" {
		t.Fatalf("today after reopening = %+v, want the database's own value", today)
	}
}

// A binary from before this version opens a database this one has upgraded:
// it checks only that the version is not older than its own, and never looks
// at a table it does not know.
func TestUpgradedDatabaseStillServesOlderQueries(t *testing.T) {
	_, dbPath := legacyLayout(t)
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.InsertEvents([]usage.Entry{testUsageEntry("event-a")}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// The statements a version-7 binary runs against the queue.
	for _, query := range []string{
		`DELETE FROM usage_events WHERE status = 'uploaded' AND uploaded_at < 0`,
		`UPDATE usage_events SET status = 'uploaded', uploaded_at = 1, last_error = '' WHERE id = 'event-a'`,
		`SELECT path, size, mtime_ns, offset FROM scanned_files`,
	} {
		if _, err := raw.Exec(query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
}

// Deleting rows frees pages inside the file and never shrinks it. Compact
// gives the space back once enough has piled up to be worth a rewrite.
func TestCompactShrinksFileAfterPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Enough payload to pass compactAbove once it is deleted.
	old := time.Now().Add(-2 * Retention)
	filler := strings.Repeat("x", 4096)
	const batches, perBatch = 12, 1000
	ids := make([]string, 0, batches*perBatch)
	for batch := 0; batch < batches; batch++ {
		entries := make([]usage.Entry, 0, perBatch)
		for i := 0; i < perBatch; i++ {
			entry := testUsageEntry(filepath.Join("old", string(rune('a'+batch)), time.Duration(i).String()))
			entry.Timestamp = old
			entry.Project = filler
			entries = append(entries, entry)
			ids = append(ids, entry.ID)
		}
		if _, err := db.InsertEvents(entries); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.MarkEventsUploaded(ids); err != nil {
		t.Fatal(err)
	}
	recent := testUsageEntry("recent")
	recent.Timestamp = time.Now()
	if _, err := db.InsertEvents([]usage.Entry{recent}); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkEventsUploaded([]string{"recent"}); err != nil {
		t.Fatal(err)
	}

	// Nothing to give back yet.
	if compacted, err := db.Compact(); err != nil || compacted {
		t.Fatalf("Compact() before pruning = %v, %v; want no rewrite", compacted, err)
	}
	before := fileSize(t, path)

	pruned, err := db.Prune(time.Now().Add(-Retention))
	if err != nil {
		t.Fatal(err)
	}
	if pruned != batches*perBatch {
		t.Fatalf("pruned = %d, want %d", pruned, batches*perBatch)
	}
	if compacted, err := db.Compact(); err != nil || !compacted {
		t.Fatalf("Compact() after pruning = %v, %v; want a rewrite", compacted, err)
	}

	after := fileSize(t, path)
	if after > before/4 {
		t.Fatalf("file is %d bytes after compacting, was %d: the space was not given back", after, before)
	}
	// What is inside the retention period is still there.
	kept, err := db.EventsSince(time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || kept[0].ID != "recent" {
		t.Fatalf("events after compacting = %+v, want the recent one", kept)
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}
