// Package usagedb persists usage events and their upload queue state in a
// local SQLite database. Events are written first with status "pending" and
// uploaded afterwards; failed uploads back off exponentially so an offline
// machine retries calmly instead of hammering the network on every heartbeat.
package usagedb

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/codex"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	// backoffBaseSeconds is the delay after the first failed upload attempt.
	// Each further failure doubles it, capped at backoffMaxSeconds.
	backoffBaseSeconds = 30
	backoffMaxSeconds  = 3600
)

const schema = `
CREATE TABLE IF NOT EXISTS usage_events (
	id              TEXT PRIMARY KEY,
	ts              INTEGER NOT NULL,
	payload         TEXT NOT NULL,
	status          TEXT NOT NULL DEFAULT 'pending',
	attempt_count   INTEGER NOT NULL DEFAULT 0,
	next_attempt_at INTEGER NOT NULL DEFAULT 0,
	uploaded_at     INTEGER,
	last_error      TEXT NOT NULL DEFAULT '',
	lease_until     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_usage_events_queue ON usage_events(status, next_attempt_at);
CREATE INDEX IF NOT EXISTS idx_usage_events_ts ON usage_events(ts);
CREATE TABLE IF NOT EXISTS scanned_files (
	path     TEXT PRIMARY KEY,
	size     INTEGER NOT NULL,
	mtime_ns INTEGER NOT NULL,
	offset   INTEGER NOT NULL DEFAULT 0,
	mark     TEXT
);
CREATE TABLE IF NOT EXISTS session_totals (
	provider   TEXT NOT NULL,
	session_id TEXT NOT NULL,
	usage      TEXT NOT NULL,
	PRIMARY KEY (provider, session_id)
);
CREATE TABLE IF NOT EXISTS meta (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL
);
`

// Retention is how far back events are kept, by the time they happened. It is
// also the longest window `tokitoki stats` can answer for: asking the database
// about days it no longer holds would return a quiet undercount.
const Retention = 90 * 24 * time.Hour

// The meta table holds what Tokitoki has to remember between runs that is not
// an event: when a periodic job last ran, where the log forwarder stopped
// reading, the last answer the server gave. One row per key. These were once
// a file each under state/ and data/; see importLegacyFiles.
const (
	MetaToday      = "today"
	MetaLogCursor  = "log-cursor"
	MetaLogShipped = "log-shipped"
	// MetaAppUpload is when an app heartbeat last set off an upload.
	MetaAppUpload = "app-upload"
)

// FileState is the stat snapshot of a source file at the time it was last
// successfully scanned. A file whose current stat matches its stored state
// holds no events the database has not already seen.
//
// Size and MtimeNS answer "has this file changed at all"; Offset answers
// "where do we resume". They are deliberately separate: Size is the size
// stat'd at the start of the pass, while Offset is where parsing actually
// stopped, which is earlier whenever the file ended in a partial line.
type FileState struct {
	Size    int64
	MtimeNS int64

	// Offset is the byte position after the last fully-consumed line. Zero
	// means parse from the beginning — the correct default both for files
	// never seen before and for rows written by versions predating resume.
	Offset int64

	// Mark is set only on the rows that stand for a database table rather
	// than a file (path "<database>#<table>"). There Offset is the cursor —
	// the last row read — and Mark fingerprints what must still be in the
	// table for that cursor to hold; see usage.RowCursor.
	Mark string
}

type DB struct {
	db *sql.DB
}

func Open(path string) (*DB, error) {
	// Ensure the directory exists.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	// The DSN is a "file:" URI, so Windows paths must use forward slashes.
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)", filepath.ToSlash(path))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open usage db: %w", err)
	}
	db.SetMaxOpenConns(1)
	fresh, err := isFreshDatabase(db)
	// A file born this instant is switched to WAL by the first connection's
	// pragma. Two processes racing for that switch — a sync and an app
	// heartbeat started together on a fresh install — get SQLITE_BUSY at
	// once: SQLite refuses rather than waits, so busy_timeout never applies.
	// The loser tries again; once the file is in WAL mode the pragma does
	// nothing and nothing races again.
	for attempt := 1; isBusy(err) && attempt < openAttempts; attempt++ {
		time.Sleep(time.Duration(attempt) * 10 * time.Millisecond)
		fresh, err = isFreshDatabase(db)
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("inspect usage db: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate usage db: %w", err)
	}
	// A fresh database is born at the current version: the schema constant
	// already describes the final shape, so the migration chain only ever
	// runs against databases created by an older binary.
	if fresh {
		err = stampVersion(db)
	} else {
		// The data directory holding <dir>/data/<file>: where an older
		// binary left the files this one keeps in the database.
		err = migrate(db, filepath.Dir(filepath.Dir(path)))
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate usage db: %w", err)
	}
	return &DB{db: db}, nil
}

// openAttempts bounds that retry: under two seconds of waiting in all.
const openAttempts = 20

// isBusy reports SQLITE_BUSY in any of its extended forms.
func isBusy(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_BUSY
}

func isFreshDatabase(db *sql.DB) (bool, error) {
	var count int
	err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'usage_events'`).Scan(&count)
	return count == 0, err
}

func stampVersion(db *sql.DB) error {
	_, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, eventSchemaVersion))
	return err
}

// eventSchemaVersion tracks one-time data repairs, recorded in the SQLite
// user_version pragma. Versions 1 and 2 both rekey codex events: v1 dropped
// the source file's full path from the id (archiving moves the file), v2
// dropped file position entirely in favor of session + timestamp + tokens.
// The rekey recomputes from payload, so any older version jumps straight to
// the current scheme in one pass.
// Version 3 adds scanned_files.offset, which lets a scan resume mid-file
// instead of re-parsing every changed file from the beginning. Existing rows
// default to 0, meaning "start over" — correct, just not yet incremental.
//
// Version 4 adds usage_events.lease_until, which lets a claimed batch be
// reclaimed after the process that claimed it died mid-upload.
//
// Version 5 clears scanned_files. Claude file edits became events of their
// own (file_edit) instead of fields folded onto the API call that issued
// them — a fold that lost most of them. The edits already on disk are only
// recovered by reading every transcript again from the start; the API call
// events that re-parse alongside them keep their IDs and are ignored.
//
// Version 6 clears scanned_files again, for the same reason: Claude and Codex
// tool calls became events (tool_call, tool_result), and the history they
// were never read from is only reached by reading it again. Every event the
// re-read produces besides those already exists and is ignored.
//
// Version 7 clears it once more: prompts became events (prompt, prompt_end),
// and the questions already on disk are only reached by reading them again.
//
// Version 8 takes in the state an older binary kept as files (see
// importLegacyFiles). Everything that reads that state reads the meta table
// and nothing else, so this is the one place the files are ever looked at.
//
// Version 9 adds scanned_files.mark, for the rows that track a database table
// instead of a file. Existing rows are files and have none.
const eventSchemaVersion = 9

func migrate(db *sql.DB, dataDir string) error {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version >= eventSchemaVersion {
		return nil
	}
	if version < 2 {
		if err := rekeyCodexEvents(db); err != nil {
			return err
		}
	}
	if version < 3 {
		if err := addColumn(db, `ALTER TABLE scanned_files ADD COLUMN offset INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if version < 4 {
		if err := addColumn(db, `ALTER TABLE usage_events ADD COLUMN lease_until INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	// One full re-read serves every version since 5: a database older than
	// any of them gains its edits, tool calls and prompts from the same pass.
	if version < 7 {
		if _, err := db.Exec(`DELETE FROM scanned_files`); err != nil {
			return err
		}
	}
	if version < 8 {
		if err := importLegacyFiles(db, dataDir); err != nil {
			return err
		}
	}
	if version < 9 {
		if err := addColumn(db, `ALTER TABLE scanned_files ADD COLUMN mark TEXT`); err != nil {
			return err
		}
	}
	return stampVersion(db)
}

// legacyFiles are the JSON files an older binary kept beside the database,
// by the meta key that replaced each. Their content is stored as it is: the
// meta values are the same JSON.
var legacyFiles = map[string]string{
	MetaToday:      "data/today.json",
	MetaLogCursor:  "state/log-cursor.json",
	MetaLogShipped: "state/log-shipped.json",
}

// importLegacyFiles copies those files into the meta table. A missing or
// unreadable file is state that starts over, as it always was. The files are
// left where they are: removing what an older binary wrote is housekeeping's
// job (store.RemoveLegacyFiles), and an older binary may write them again.
func importLegacyFiles(db *sql.DB, dataDir string) error {
	now := time.Now().Unix()
	for key, name := range legacyFiles {
		data, err := os.ReadFile(filepath.Join(dataDir, filepath.FromSlash(name)))
		if err != nil || !json.Valid(data) {
			continue
		}
		if _, err := db.Exec(`INSERT OR IGNORE INTO meta (key, value, updated_at) VALUES (?, ?, ?)`, key, string(data), now); err != nil {
			return err
		}
	}
	return nil
}

// addColumn runs an ALTER TABLE ADD COLUMN that may already have been applied.
// The schema statement creates fresh databases at the current shape, so a
// column this migration adds can already exist by the time it runs; that
// duplicate-column error is the expected no-op, not a failure.
func addColumn(db *sql.DB, statement string) error {
	_, err := db.Exec(statement)
	if err != nil && strings.Contains(err.Error(), "duplicate column name") {
		return nil
	}
	return err
}

func rekeyCodexEvents(db *sql.DB) error {
	rows, err := db.Query(`SELECT id, payload, status FROM usage_events`)
	if err != nil {
		return err
	}
	defer rows.Close()

	type keeper struct {
		oldID   string
		payload string
		rank    int
	}
	keepers := make(map[string]keeper)
	drop := make([]string, 0)
	for rows.Next() {
		var id, payload, status string
		if err := rows.Scan(&id, &payload, &status); err != nil {
			return err
		}
		var entry usage.Entry
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			continue
		}
		if entry.Provider != usage.ProviderCodex {
			continue
		}
		newID := codex.StableEntryID(entry)
		candidate := keeper{oldID: id, payload: payload, rank: statusRank(status)}
		current, exists := keepers[newID]
		switch {
		case !exists:
			keepers[newID] = candidate
		case candidate.rank > current.rank:
			// Rows collapsing onto one id are the same event ingested twice
			// from the file's pre- and post-archive paths; the uploaded copy
			// wins so the duplicate is never re-uploaded.
			drop = append(drop, current.oldID)
			keepers[newID] = candidate
		default:
			drop = append(drop, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, id := range drop {
		if _, err := tx.Exec(`DELETE FROM usage_events WHERE id = ?`, id); err != nil {
			return err
		}
	}
	for newID, kept := range keepers {
		if kept.oldID == newID {
			continue
		}
		var entry usage.Entry
		if err := json.Unmarshal([]byte(kept.payload), &entry); err != nil {
			continue
		}
		entry.ID = newID
		payload, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE usage_events SET id = ?, payload = ? WHERE id = ?`, newID, string(payload), kept.oldID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func statusRank(status string) int {
	switch status {
	case "uploaded":
		return 3
	case "rejected":
		return 2
	default: // pending, failed
		return 1
	}
}

func (s *DB) Close() error {
	return s.db.Close()
}

// InsertEvents stores entries with status "pending". Entries whose ID already
// exists are skipped; the number of newly inserted entries is returned.
func (s *DB) InsertEvents(entries []usage.Entry) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	stmt, err := prepareInsert(tx)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	inserted := 0
	for _, entry := range entries {
		n, err := insertEvent(stmt, entry)
		if err != nil {
			return 0, err
		}
		inserted += n
	}
	return inserted, tx.Commit()
}

func prepareInsert(tx *sql.Tx) (*sql.Stmt, error) {
	return tx.Prepare(`INSERT OR IGNORE INTO usage_events (id, ts, payload) VALUES (?, ?, ?)`)
}

// insertEvent queues one event unless its id is already stored, reporting
// whether it was new.
func insertEvent(stmt *sql.Stmt, entry usage.Entry) (int, error) {
	if entry.ID == "" {
		return 0, fmt.Errorf("usage event id is required")
	}
	// An unnamed project or language is "Unknown" for an agent or an editor:
	// they always work on some file in some folder, only not one that could
	// be named. An app heartbeat is about neither and keeps both empty —
	// "Unknown" there would claim a project and a file type that do not
	// exist (server migration 0078).
	if entry.SourceType != usage.SourceTypeApp {
		entry.Language = usage.NormalizeLanguage(entry.Language)
		entry.Project = usage.NormalizeProject(entry.Project)
	}
	// Every stored event names its kind. Providers that predate the
	// field only ever produced API calls, so that is what an unset kind
	// means — stated here once rather than defaulted by every reader.
	if entry.EventKind == "" {
		entry.EventKind = usage.EventKindAPICall
	}
	payload, err := json.Marshal(entry)
	if err != nil {
		return 0, fmt.Errorf("encode usage event %q: %w", entry.ID, err)
	}
	result, err := stmt.Exec(entry.ID, entry.Timestamp.UTC().Unix(), string(payload))
	if err != nil {
		return 0, fmt.Errorf("save usage event %q: %w", entry.ID, err)
	}
	affected, err := result.RowsAffected()
	return int(affected), err
}

// InsertGrowth stores running totals: entries from sources that keep one row
// per session and rewrite it as the session grows (Goose, Hermes, Droid),
// each the session's total as last read. A total cannot be an event — it
// would be counted again every time it is read while it grows — so what is
// stored is each session's growth since the previous read, as an event of
// its own, keyed by the session and the total it brought the session to.
// Re-reading an unchanged session stores nothing, and a session's events add
// up to its latest total. session_totals holds the last total read; it is
// updated in the same transaction as the events, so a failed write can never
// count a stretch of growth twice.
func (s *DB) InsertGrowth(totals []usage.Entry) (int, error) {
	if len(totals) == 0 {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	stmt, err := prepareInsert(tx)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	inserted := 0
	for _, total := range totals {
		if total.SessionID == "" {
			return 0, fmt.Errorf("running total for %s has no session", total.Provider)
		}
		var stored string
		var last usage.TokenUsage
		err := tx.QueryRow(`SELECT usage FROM session_totals WHERE provider = ? AND session_id = ?`,
			string(total.Provider), total.SessionID).Scan(&stored)
		switch {
		case err == sql.ErrNoRows:
		case err != nil:
			return 0, err
		default:
			if err := json.Unmarshal([]byte(stored), &last); err != nil {
				return 0, fmt.Errorf("decode %s session %s total: %w", total.Provider, total.SessionID, err)
			}
		}

		reached, err := json.Marshal(total.Usage)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO session_totals (provider, session_id, usage) VALUES (?, ?, ?)`,
			string(total.Provider), total.SessionID, string(reached)); err != nil {
			return 0, err
		}

		growth := total
		growth.Usage = total.Usage.Since(last)
		if growth.Usage == (usage.TokenUsage{}) {
			continue
		}
		growth.ID = usage.StableID(string(total.Provider), "growth", total.SessionID, string(reached))
		n, err := insertEvent(stmt, growth)
		if err != nil {
			return 0, err
		}
		inserted += n
	}
	return inserted, tx.Commit()
}

// ScannedFiles returns the stat snapshot of every file recorded as scanned.
func (s *DB) ScannedFiles() (map[string]FileState, error) {
	rows, err := s.db.Query(`SELECT path, size, mtime_ns, offset, COALESCE(mark, '') FROM scanned_files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	states := make(map[string]FileState)
	for rows.Next() {
		var path string
		var state FileState
		if err := rows.Scan(&path, &state.Size, &state.MtimeNS, &state.Offset, &state.Mark); err != nil {
			return nil, err
		}
		states[path] = state
	}
	return states, rows.Err()
}

// UpsertScannedFiles records the stat snapshots of files whose events have
// been ingested. Call it only after the corresponding InsertEvents succeeded;
// recording a file before its events are stored would skip them forever.
func (s *DB) UpsertScannedFiles(states map[string]FileState) error {
	if len(states) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO scanned_files (path, size, mtime_ns, offset, mark) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for path, state := range states {
		if _, err := stmt.Exec(path, state.Size, state.MtimeNS, state.Offset, nullIfEmpty(state.Mark)); err != nil {
			return fmt.Errorf("save scanned file %q: %w", path, err)
		}
	}
	return tx.Commit()
}

func nullIfEmpty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// PendingEvents returns events due for upload at now, newest first. A limit
// of zero or less means no limit.
func (s *DB) PendingEvents(now time.Time, limit int) ([]usage.Entry, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := s.db.Query(`
		SELECT payload FROM usage_events
		WHERE status IN ('pending', 'failed') AND next_attempt_at <= ?
		ORDER BY ts DESC, id
		LIMIT ?`, now.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	entries := make([]usage.Entry, 0)
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		var entry usage.Entry
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			return nil, fmt.Errorf("decode usage event: %w", err)
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// EventsSince returns every event recorded at or after since, oldest first,
// regardless of upload status — local charts care about what happened, not
// about queue state. A payload that no longer decodes is skipped rather than
// failing the whole read: one corrupt row must not blank the chart.
func (s *DB) EventsSince(since time.Time) ([]usage.Entry, error) {
	rows, err := s.db.Query(`
		SELECT payload FROM usage_events
		WHERE ts >= ?
		ORDER BY ts, id`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	entries := make([]usage.Entry, 0)
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		var entry usage.Entry
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			continue
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// EachPayload hands every stored event's payload to fn, oldest first,
// whatever its upload status: everything the machine has recorded, for a
// report over all of it (`tokitoki wrap`) that would rather not hold a
// decoded usage.Entry per event. The bytes are only valid during the call.
func (s *DB) EachPayload(fn func(payload []byte) error) error {
	rows, err := s.db.Query(`SELECT payload FROM usage_events ORDER BY ts, id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return err
		}
		if err := fn(payload); err != nil {
			return err
		}
	}
	return rows.Err()
}

// PendingCount reports how many events are due for upload at now. It is the
// cheap question "is there enough queued to be worth a request", answered
// without claiming anything.
func (s *DB) PendingCount(now time.Time) (int, error) {
	var count int
	err := s.db.QueryRow(`
		SELECT count(*) FROM usage_events
		WHERE status IN ('pending', 'failed') AND next_attempt_at <= ?`, now.Unix()).Scan(&count)
	return count, err
}

// ClaimEvents takes ownership of a batch due for upload and returns it.
//
// Claiming marks the rows "sending" and stamps a lease. Two uploaders running
// at once therefore take different batches instead of both sending the same
// one: the UPDATE is atomic, so whichever runs second sees the rows already
// claimed and moves past them.
//
// Fresh work is claimed first. Only when there is none does it fall back to
// batches whose lease has expired — rows left "sending" by a process that
// died mid-upload. Keeping that fallback off the common path means a healthy
// queue never pays for it, and it also means a slow-but-alive uploader is not
// raced for its batch while ordinary work is still available.
//
// A duplicate send is harmless if it happens anyway: the server dedupes on
// event id and SyncPending counts a duplicate as uploaded. This is why the
// lease can be a plain timestamp rather than something that must be renewed.
func (s *DB) ClaimEvents(now time.Time, limit int, lease time.Duration) ([]usage.Entry, error) {
	if limit <= 0 {
		limit = -1
	}
	leaseUntil := now.Add(lease).Unix()

	entries, err := s.claim(`
		UPDATE usage_events SET status = 'sending', lease_until = ?
		WHERE id IN (
			SELECT id FROM usage_events
			WHERE status IN ('pending', 'failed') AND next_attempt_at <= ?
			ORDER BY ts DESC, id
			LIMIT ?
		)
		RETURNING payload`, leaseUntil, now.Unix(), limit)
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(entries) >= limit {
		return entries, nil
	}

	// Room left in this batch. Anything still "sending" past its lease belongs
	// to a process that is gone, so reclaiming it is the only way those events
	// are ever sent. Topping up rather than only checking when fresh work runs
	// out matters: on a machine whose queue never empties, an "only if idle"
	// check would never run and those events would be stranded indefinitely.
	remaining := limit - len(entries)
	if limit <= 0 {
		remaining = limit
	}
	expired, err := s.claim(`
		UPDATE usage_events SET status = 'sending', lease_until = ?
		WHERE id IN (
			SELECT id FROM usage_events
			WHERE status = 'sending' AND lease_until <= ?
			ORDER BY ts DESC, id
			LIMIT ?
		)
		RETURNING payload`, leaseUntil, now.Unix(), remaining)
	if err != nil {
		return nil, err
	}
	return append(entries, expired...), nil
}

func (s *DB) claim(query string, args ...any) ([]usage.Entry, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	entries := make([]usage.Entry, 0)
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		var entry usage.Entry
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			return nil, fmt.Errorf("decode usage event: %w", err)
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// ReleaseClaims returns claimed events to the queue without counting an
// attempt against them.
//
// It undoes a claim that resolved into nothing — a server response that did
// not account for every event it was sent. Those rows are not failures to back
// off from; they were simply never answered for, and the next pass should pick
// them up immediately rather than wait out their lease.
func (s *DB) ReleaseClaims(ids []string) error {
	return s.updateEach(ids, func(stmt *sql.Stmt, id string) error {
		_, err := stmt.Exec(id)
		return err
	}, `UPDATE usage_events SET status = 'pending', lease_until = 0 WHERE id = ? AND status = 'sending'`)
}

// MarkEventsUploaded marks ids as accepted by the server.
func (s *DB) MarkEventsUploaded(ids []string) error {
	now := time.Now().UTC().Unix()
	return s.updateEach(ids, func(stmt *sql.Stmt, id string) error {
		_, err := stmt.Exec(now, id)
		return err
	}, `UPDATE usage_events SET status = 'uploaded', uploaded_at = ?, last_error = '' WHERE id = ?`)
}

// MarkEventsRejected marks events the server refused permanently; they are
// never retried.
func (s *DB) MarkEventsRejected(rejected map[string]string) error {
	if len(rejected) == 0 {
		return nil
	}
	ids := make([]string, 0, len(rejected))
	for id := range rejected {
		ids = append(ids, id)
	}
	return s.updateEach(ids, func(stmt *sql.Stmt, id string) error {
		_, err := stmt.Exec(rejected[id], id)
		return err
	}, `UPDATE usage_events SET status = 'rejected', last_error = ? WHERE id = ?`)
}

// MarkEventsUploadFailed records a failed attempt and schedules the next one
// with exponential backoff computed from the previous attempt count.
func (s *DB) MarkEventsUploadFailed(ids []string, message string) error {
	now := time.Now().UTC().Unix()
	return s.updateEach(ids, func(stmt *sql.Stmt, id string) error {
		_, err := stmt.Exec(now, backoffBaseSeconds, backoffMaxSeconds, message, id)
		return err
	}, `UPDATE usage_events SET
		status = 'failed',
		attempt_count = attempt_count + 1,
		next_attempt_at = ? + min(? << min(attempt_count, 7), ?),
		last_error = ?,
		lease_until = 0
	WHERE id = ?`)
}

// Prune deletes events that happened before the given time and have nothing
// left to do: the server took them or turned them down. Events still waiting
// to be sent are kept however old they are.
//
// Age is the event's own time, not the time it was uploaded. A re-read of the
// whole history (see eventSchemaVersion) queues years of events at once; they
// are sent, and the next prune removes them again, instead of every one of
// them starting a fresh retention period on the day it was re-sent.
func (s *DB) Prune(before time.Time) (int64, error) {
	result, err := s.db.Exec(`DELETE FROM usage_events WHERE ts < ? AND status IN ('uploaded', 'rejected')`, before.Unix())
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// compactAbove is how much unused space the file may carry before Compact
// gives it back. Deleting rows only marks their pages free; SQLite reuses
// them and never returns them, so a file that once held a year of events
// stays that size forever.
const compactAbove = 32 << 20

// Compact rewrites the database without its unused pages when they add up to
// more than compactAbove, and reports whether it did. It needs the file to
// itself for the moment it takes: another process in the middle of a write
// makes it fail with SQLITE_BUSY, and the next attempt is as good as this one.
func (s *DB) Compact() (bool, error) {
	var free, pageSize int64
	if err := s.db.QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil {
		return false, err
	}
	if err := s.db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		return false, err
	}
	if free*pageSize < compactAbove {
		return false, nil
	}
	if _, err := s.db.Exec(`VACUUM`); err != nil {
		return false, err
	}
	// The rewrite went through the write-ahead log, which is now as large as
	// the database was.
	if _, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return true, err
	}
	return true, nil
}

// Due reports whether at least every has passed since key was last claimed,
// and claims it in the same statement — so of any number of processes asking
// at once, one is told yes. The claim is made before the work it guards: a
// job that fails is throttled the same as one that succeeds. An interval of
// zero always claims.
func (s *DB) Due(key string, every time.Duration) (bool, error) {
	now := time.Now().Unix()
	result, err := s.db.Exec(`
		INSERT INTO meta (key, updated_at) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET updated_at = excluded.updated_at
		WHERE meta.updated_at <= ?`, key, now, now-int64(every/time.Second))
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// Meta decodes the JSON stored under key into target and reports whether
// there was any. A missing or undecodable value leaves target as it was:
// state that cannot be read is state that starts over.
func (s *DB) Meta(key string, target any) bool {
	var value string
	if err := s.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&value); err != nil {
		return false
	}
	return json.Unmarshal([]byte(value), target) == nil
}

// SetMeta stores value under key as JSON.
func (s *DB) SetMeta(key string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`
		INSERT INTO meta (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, string(data), time.Now().Unix())
	return err
}

func (s *DB) updateEach(ids []string, exec func(*sql.Stmt, string) error, query string) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(query)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, id := range ids {
		if id == "" {
			continue
		}
		if err := exec(stmt, id); err != nil {
			return fmt.Errorf("update usage event %q: %w", id, err)
		}
	}
	return tx.Commit()
}
