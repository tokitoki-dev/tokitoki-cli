package agentdb

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

// A scan that reads a whole database every time it changes does work in
// proportion to everything the agent ever did, to find the one call it made
// since the last look. The cursors here let a provider read only what is new,
// in the two ways a table can be new:
//
//   - Appended: rows are written once and never touched again, under a row
//     id that only grows. What is new is every row past the last id read.
//   - Updated: rows are written and then completed in place, and the table
//     stamps each write with a time. What is new is every row stamped at or
//     after the latest stamp seen.
//
// Either cursor is only a number, and a number says nothing about which
// database it was taken from. An agent's database can be deleted and built
// again, or replaced with another machine's, and the same number then points
// somewhere else. So each cursor carries a mark — a fingerprint of something
// in the table that cannot change while the database is the same one — and a
// cursor whose mark no longer matches is dropped. Dropping it is always safe:
// the table is read from the start and every event it yields that is already
// stored is ignored by its id.
//
// Nothing here writes the cursor down. The caller saves it through
// usage.RowCursors, which keeps it only once the scan's events are stored.

// CursorKey names one table of one database in a usage.RowCursors.
func CursorKey(dbPath, table string) string {
	return dbPath + "#" + table
}

// Span is the rows of an append-only table a scan has to read: those with an
// id above After, up to and including Through. Rows written while the scan is
// running lie past Through and belong to the next one.
type Span struct {
	After   int64
	Through int64
}

// Empty reports whether the span holds no rows.
func (s Span) Empty() bool { return s.Through <= s.After }

// Appended finds what an append-only table has gained since previous, and the
// cursor to save once those rows are stored. idColumn is the table's integer
// row id. The mark is a hash of the row the cursor points at: if that row is
// gone, or is no longer the row it was, the database is not the one the
// cursor was taken from, and the span starts over from the first row.
func Appended(db *sql.DB, table, idColumn string, previous usage.RowCursor) (Span, usage.RowCursor, error) {
	var last sql.NullInt64
	if err := db.QueryRow(`SELECT MAX(` + idColumn + `) FROM ` + table).Scan(&last); err != nil {
		return Span{}, usage.RowCursor{}, err
	}
	if !last.Valid {
		return Span{}, usage.RowCursor{}, nil
	}
	mark, err := rowMark(db, table, idColumn, last.Int64)
	if err != nil {
		return Span{}, usage.RowCursor{}, err
	}
	next := usage.RowCursor{Position: last.Int64, Mark: mark}

	span := Span{Through: last.Int64}
	if previous.Position > 0 && previous.Position <= last.Int64 && previous.Mark != "" {
		if mark, err := rowMark(db, table, idColumn, previous.Position); err == nil && mark == previous.Mark {
			span.After = previous.Position
		}
	}
	return span, next, nil
}

// rowMark hashes every column of one row. A missing row has no mark.
func rowMark(db *sql.DB, table, idColumn string, id int64) (string, error) {
	rows, err := db.Query(`SELECT * FROM `+table+` WHERE `+idColumn+` = ?`, id)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", rows.Err()
	}
	columns, err := rows.Columns()
	if err != nil {
		return "", err
	}
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	if err := rows.Scan(dest...); err != nil {
		return "", err
	}
	hash := sha256.New()
	for i, value := range values {
		// Length-prefixed, so that two columns cannot trade characters and
		// hash the same.
		text := SqlString(value)
		fmt.Fprintf(hash, "%s=%d:%s;", columns[i], len(text), text)
	}
	return hex.EncodeToString(hash.Sum(nil)[:16]), nil
}

// Updated finds where to read a table from whose rows are completed in
// place, and the cursor to save afterwards. updatedColumn holds the time of
// each row's last write and createdColumn the time it was first written, both
// as integers on the same clock.
//
// The rows to read are those with updatedColumn >= since. At or after, not
// after: two writes can land in the same instant with a scan between them,
// and the price of never missing the second is reading the first again. A
// since of zero reads the whole table.
//
// The mark is the earliest creation time in the table. It stays put for as
// long as the oldest row does; when it moves — the database was replaced, or
// the oldest session deleted — the table is read whole once. So it is when
// the newest write is older than the cursor: time does not run backwards in
// one database.
func Updated(db *sql.DB, table, updatedColumn, createdColumn string, previous usage.RowCursor) (since int64, next usage.RowCursor, err error) {
	var latest, earliest sql.NullInt64
	query := `SELECT MAX(` + updatedColumn + `), MIN(` + createdColumn + `) FROM ` + table
	if err := db.QueryRow(query).Scan(&latest, &earliest); err != nil {
		return 0, usage.RowCursor{}, err
	}
	if !latest.Valid {
		return 0, usage.RowCursor{}, nil
	}
	next = usage.RowCursor{Position: latest.Int64, Mark: fmt.Sprint(earliest.Int64)}
	if previous.Position > 0 && previous.Position <= next.Position && previous.Mark == next.Mark {
		since = previous.Position
	}
	return since, next, nil
}

// TableExists reports whether the database has a table of that name.
func TableExists(db *sql.DB, table string) bool {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n)
	return err == nil && n > 0
}

// Scope narrows a query to the rows that belong to some sessions — or
// whatever else the column named in Each identifies. The zero Scope selects
// nothing; Everything selects every row.
type Scope struct {
	all bool
	ids []string
}

// Everything is the scope of a full read.
func Everything() Scope { return Scope{all: true} }

// Only is the scope of the given ids.
func Only(ids []string) Scope { return Scope{ids: ids} }

// All reports whether the scope selects every row.
func (s Scope) All() bool { return s.all }

// Empty reports whether the scope selects nothing.
func (s Scope) Empty() bool { return !s.all && len(s.ids) == 0 }

// scopeChunk keeps each statement under SQLite's limit on bound parameters,
// which was 999 for most of its life.
const scopeChunk = 500

// Each runs query for the rows in scope and hands every result row to each.
// query holds one %s where its condition on column goes, as in
//
//	SELECT id, data FROM message WHERE %s ORDER BY time_created
//
// A scope of many ids is asked for in several statements, so an ORDER BY
// orders the rows of one id among themselves and no further.
func (s Scope) Each(db *sql.DB, query, column string, each func(*sql.Rows)) error {
	run := func(condition string, args []any) error {
		rows, err := db.Query(fmt.Sprintf(query, condition), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			each(rows)
		}
		return rows.Err()
	}
	if s.all {
		return run("1 = 1", nil)
	}
	for start := 0; start < len(s.ids); start += scopeChunk {
		chunk := s.ids[start:min(start+scopeChunk, len(s.ids))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		condition := column + ` IN (?` + strings.Repeat(`, ?`, len(chunk)-1) + `)`
		if err := run(condition, args); err != nil {
			return err
		}
	}
	return nil
}

// HasColumn reports whether a table has the named column. Agents add columns
// between releases, and asking an older database for one it lacks fails the
// whole query.
func HasColumn(db *sql.DB, table, column string) bool {
	var found int
	err := db.QueryRow(`SELECT 1 FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&found)
	return err == nil && found == 1
}
