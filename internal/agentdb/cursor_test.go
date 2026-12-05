package agentdb

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

func cursorFixture(t *testing.T, statements ...string) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.db")
	writer, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	exec(t, writer, statements...)
	return path, writer
}

func exec(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

func reader(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db.DB
}

// TestAppendedReadsOnlyWhatIsNew follows one table through the life a cursor
// has to survive: a first read, a read with nothing new, a read after more
// rows, and a read after the table was emptied and filled again.
func TestAppendedReadsOnlyWhatIsNew(t *testing.T) {
	path, writer := cursorFixture(t,
		`CREATE TABLE calls (id INTEGER PRIMARY KEY AUTOINCREMENT, model TEXT, tokens INTEGER)`,
		`INSERT INTO calls (model, tokens) VALUES ('a', 1), ('a', 2)`,
	)
	db := reader(t, path)

	span, cursor, err := Appended(db, "calls", "id", usage.RowCursor{})
	if err != nil {
		t.Fatal(err)
	}
	if span != (Span{After: 0, Through: 2}) || cursor.Position != 2 || cursor.Mark == "" {
		t.Fatalf("first read: span %+v cursor %+v, want rows 1-2 and a marked cursor at 2", span, cursor)
	}

	span, same, err := Appended(db, "calls", "id", cursor)
	if err != nil {
		t.Fatal(err)
	}
	if !span.Empty() || same != cursor {
		t.Fatalf("nothing new: span %+v cursor %+v, want an empty span and cursor %+v", span, same, cursor)
	}

	exec(t, writer, `INSERT INTO calls (model, tokens) VALUES ('a', 3)`)
	span, cursor, err = Appended(db, "calls", "id", cursor)
	if err != nil {
		t.Fatal(err)
	}
	if span != (Span{After: 2, Through: 3}) || cursor.Position != 3 {
		t.Fatalf("one more row: span %+v cursor %+v, want row 3 alone", span, cursor)
	}

	// A different database under the same path: the ids run as far as
	// before, and the rows are not the ones the cursor was taken from.
	exec(t, writer,
		`DELETE FROM calls`,
		`DELETE FROM sqlite_sequence WHERE name = 'calls'`,
		`INSERT INTO calls (model, tokens) VALUES ('b', 7), ('b', 8), ('b', 9), ('b', 10)`,
	)
	span, cursor, err = Appended(db, "calls", "id", cursor)
	if err != nil {
		t.Fatal(err)
	}
	if span != (Span{After: 0, Through: 4}) || cursor.Position != 4 {
		t.Fatalf("rebuilt table: span %+v cursor %+v, want every row again", span, cursor)
	}

	// And one that has fewer rows than the cursor has read.
	exec(t, writer, `DELETE FROM calls WHERE id > 1`)
	span, _, err = Appended(db, "calls", "id", cursor)
	if err != nil {
		t.Fatal(err)
	}
	if span != (Span{After: 0, Through: 1}) {
		t.Fatalf("shorter table: span %+v, want every row again", span)
	}
}

func TestAppendedOnAnEmptyOrMissingTable(t *testing.T) {
	path, _ := cursorFixture(t, `CREATE TABLE calls (id INTEGER PRIMARY KEY AUTOINCREMENT, model TEXT)`)
	db := reader(t, path)

	span, cursor, err := Appended(db, "calls", "id", usage.RowCursor{Position: 5, Mark: "stale"})
	if err != nil {
		t.Fatal(err)
	}
	if !span.Empty() || cursor != (usage.RowCursor{}) {
		t.Fatalf("empty table: span %+v cursor %+v, want nothing to read and no cursor", span, cursor)
	}
	if _, _, err := Appended(db, "absent", "id", usage.RowCursor{}); err == nil {
		t.Fatal("a missing table must be reported, so the caller does not save a cursor for it")
	}
}

// TestUpdatedReadsFromTheLatestWriteSeen covers a table whose rows are
// completed in place: the read starts at the latest stamp seen — inclusive —
// and starts over when the table is not the one the cursor came from.
func TestUpdatedReadsFromTheLatestWriteSeen(t *testing.T) {
	path, writer := cursorFixture(t,
		`CREATE TABLE message (id TEXT PRIMARY KEY, time_created INTEGER, time_updated INTEGER)`,
		`INSERT INTO message VALUES ('m1', 100, 150), ('m2', 200, 200)`,
	)
	db := reader(t, path)

	since, cursor, err := Updated(db, "message", "time_updated", "time_created", usage.RowCursor{})
	if err != nil {
		t.Fatal(err)
	}
	if since != 0 || cursor != (usage.RowCursor{Position: 200, Mark: "100"}) {
		t.Fatalf("first read: since %d cursor %+v, want the whole table and a cursor at 200", since, cursor)
	}

	// m2 is completed, and m3 is written.
	exec(t, writer,
		`UPDATE message SET time_updated = 260 WHERE id = 'm2'`,
		`INSERT INTO message VALUES ('m3', 250, 250)`,
	)
	since, cursor, err = Updated(db, "message", "time_updated", "time_created", cursor)
	if err != nil {
		t.Fatal(err)
	}
	if since != 200 || cursor.Position != 260 {
		t.Fatalf("after writes: since %d cursor %+v, want to read from 200 and a cursor at 260", since, cursor)
	}

	// The oldest row is gone: not the table it was.
	exec(t, writer, `DELETE FROM message WHERE id = 'm1'`)
	since, cursor, err = Updated(db, "message", "time_updated", "time_created", cursor)
	if err != nil {
		t.Fatal(err)
	}
	if since != 0 || cursor.Mark != "200" {
		t.Fatalf("oldest row gone: since %d cursor %+v, want the whole table", since, cursor)
	}

	// Newest write older than the cursor: time ran backwards.
	since, _, err = Updated(db, "message", "time_updated", "time_created", usage.RowCursor{Position: 999, Mark: "200"})
	if err != nil {
		t.Fatal(err)
	}
	if since != 0 {
		t.Fatalf("cursor ahead of the table: since %d, want the whole table", since)
	}
}

// TestScopeAsksForManyIDsInSeveralStatements proves a scope larger than one
// statement can bind still returns every row, each once.
func TestScopeAsksForManyIDsInSeveralStatements(t *testing.T) {
	path, writer := cursorFixture(t, `CREATE TABLE message (id INTEGER PRIMARY KEY, session_id TEXT)`)
	ids := make([]string, 0, 1200)
	for i := 0; i < 1300; i++ {
		session := fmt.Sprintf("s%04d", i)
		exec(t, writer, fmt.Sprintf(`INSERT INTO message (session_id) VALUES ('%s')`, session))
		if i < 1200 {
			ids = append(ids, session)
		}
	}
	db := reader(t, path)

	count := func(scope Scope) int {
		seen := make(map[string]int)
		err := scope.Each(db, `SELECT session_id FROM message WHERE %s ORDER BY id`, "session_id", func(rows *sql.Rows) {
			var session string
			if err := rows.Scan(&session); err != nil {
				t.Fatal(err)
			}
			seen[session]++
		})
		if err != nil {
			t.Fatal(err)
		}
		for session, n := range seen {
			if n != 1 {
				t.Fatalf("session %s returned %d times", session, n)
			}
		}
		return len(seen)
	}
	if got := count(Only(ids)); got != 1200 {
		t.Fatalf("scoped rows = %d, want 1200", got)
	}
	if got := count(Everything()); got != 1300 {
		t.Fatalf("all rows = %d, want 1300", got)
	}
	if got := count(Scope{}); got != 0 {
		t.Fatalf("empty scope rows = %d, want 0", got)
	}
}
