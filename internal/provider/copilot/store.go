package copilot

import (
	"database/sql"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdata"
	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

// The Copilot CLI stopped exporting OpenTelemetry files and now records every
// API call in ~/.copilot/session-store.db: assistant_usage_events holds the
// per-call token counts and sessions holds the working directory the session
// ran in.

// storeSession is one row of the sessions table: where a session ran.
type storeSession struct {
	cwd string
}

// storeEvent is one row of assistant_usage_events: one API call's usage.
type storeEvent struct {
	sessionID string
	turnKey   string
	model     string
	timestamp time.Time
	tokens    usage.TokenUsage
	// effort is the reasoning level the call was made at, "" when the store
	// does not say.
	effort string
}

// usageTable is the store's one table of API calls. Its rows are written once,
// when a call's usage arrives, under an id that only grows — which is what
// lets a scan read just the rows past the last one it saw.
const usageTable = "assistant_usage_events"

// store is one open session-store.db and the rows of it that are new to this
// scan.
type store struct {
	path string
	db   *sql.DB
	dbh  *agentdb.DB
	// span is the new rows. It is empty when nothing was written since the
	// previous scan.
	span agentdb.Span
}

// everyRow is the span of a store read with no cursor.
var everyRow = agentdb.Span{Through: math.MaxInt64}

// openStores opens the usage databases and works out what is new in each.
//
// A store the filter says is untouched has nothing new. One that was written
// to is asked for the rows past its cursor; without cursors, for all of them.
// Either way it stays open: its older rows are still what tells a transcript's
// usage record, or an OpenTelemetry span, that the call is already counted,
// and those are looked up per session once it is known which sessions matter.
//
// A missing or unreadable store is not an error: the CLI version in use may
// simply predate it.
func openStores(paths []string, filter usage.FileFilter, cursors usage.RowCursors) []*store {
	stores := make([]*store, 0, len(paths))
	for _, path := range paths {
		if !agentdb.ExistingSQLiteFile(path) {
			continue
		}
		changed := agentdb.SQLiteChanged(path, filter)
		db, err := agentdb.OpenSQLite(path)
		if err != nil {
			continue
		}
		opened := &store{path: path, db: db.DB, dbh: db}
		stores = append(stores, opened)
		if !changed {
			continue
		}
		if cursors == nil {
			opened.span = everyRow
			continue
		}
		key := agentdb.CursorKey(path, usageTable)
		previous, _ := cursors.Load(key)
		span, next, err := agentdb.Appended(db.DB, usageTable, "id", previous)
		if err != nil {
			// No such table: a store from before the CLI recorded usage.
			continue
		}
		opened.span = span
		cursors.Save(key, next)
	}
	return stores
}

func closeStores(stores []*store) {
	for _, opened := range stores {
		_ = opened.dbh.Close()
	}
}

const storeEventColumns = `
	session_id,
	COALESCE(turn_index, -1),
	model,
	COALESCE(input_tokens, 0),
	COALESCE(output_tokens, 0),
	COALESCE(cache_read_tokens, 0),
	COALESCE(cache_write_tokens, 0),
	COALESCE(reasoning_tokens, 0),
	COALESCE(token_details_json, ''),
	COALESCE(created_at, '')`

// effortColumn is the reasoning level of a row. The column arrived in a later
// CLI release; a store from before it is read without one.
const effortColumn = "reasoning_effort"

// eventColumns is what a row is read as: the columns every store has, then
// the level where this store records it.
func (s *store) eventColumns() string {
	if agentdb.HasColumn(s.db, usageTable, effortColumn) {
		return storeEventColumns + `, COALESCE(` + effortColumn + `, '')`
	}
	return storeEventColumns + `, ''`
}

// freshSessions names the sessions the store gained rows for since the
// previous scan.
func (s *store) freshSessions() []string {
	if s.span.Empty() {
		return nil
	}
	rows, err := s.db.Query(`SELECT DISTINCT session_id FROM `+usageTable+` WHERE id > ? AND id <= ?`, s.span.After, s.span.Through)
	if err != nil {
		return nil
	}
	defer rows.Close()
	sessions := make([]string, 0)
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			sessions = append(sessions, strings.TrimSpace(id))
		}
	}
	return sessions
}

// eventsOf reads every row of the sessions in scope, old and new.
func (s *store) eventsOf(scope agentdb.Scope) []storeEvent {
	events := make([]storeEvent, 0)
	_ = scope.Each(s.db, `SELECT`+s.eventColumns()+` FROM `+usageTable+` WHERE %s ORDER BY id ASC`, "session_id", func(rows *sql.Rows) {
		if event, ok := scanStoreEvent(rows); ok {
			events = append(events, event)
		}
	})
	return events
}

// sessionsOf reads where the sessions in scope ran.
func (s *store) sessionsOf(scope agentdb.Scope, sessions map[string]storeSession) {
	_ = scope.Each(s.db, `SELECT id, COALESCE(cwd, '') FROM sessions WHERE %s`, "id", func(rows *sql.Rows) {
		var id, cwd string
		if err := rows.Scan(&id, &cwd); err != nil {
			return
		}
		sessions[id] = storeSession{cwd: strings.TrimSpace(cwd)}
	})
}

func scanStoreEvent(rows *sql.Rows) (storeEvent, bool) {
	var sessionID, model, details, createdAt, effort string
	var turnIndex, input, output, cacheRead, cacheWrite, reasoning int64
	if err := rows.Scan(&sessionID, &turnIndex, &model, &input, &output, &cacheRead, &cacheWrite, &reasoning, &details, &createdAt, &effort); err != nil {
		return storeEvent{}, false
	}
	timestamp, ok := parseStoreTimestamp(createdAt)
	if !ok {
		return storeEvent{}, false
	}
	tokens := normalizeStoreTokens(input, output, cacheRead, cacheWrite, reasoning, details)
	if !nonZeroTokens(tokens) {
		return storeEvent{}, false
	}
	turnKey := ""
	if turnIndex >= 0 {
		turnKey = strconv.FormatInt(turnIndex, 10)
	}
	return storeEvent{
		sessionID: strings.TrimSpace(sessionID),
		turnKey:   turnKey,
		model:     strings.TrimSpace(model),
		timestamp: timestamp,
		tokens:    tokens,
		effort:    usage.NormalizeEffort(effort),
	}, true
}

// normalizeStoreTokens splits the raw counters into disjoint buckets. The
// store's input_tokens includes the cached reads and writes, and its
// output_tokens includes the reasoning tokens, so summing the raw columns
// would bill the overlaps twice. token_details_json carries the exact split
// when it agrees with the raw totals; otherwise the overlaps are subtracted.
func normalizeStoreTokens(input, output, cacheRead, cacheWrite, reasoning int64, detailsJSON string) usage.TokenUsage {
	inputRaw := clampUint(input)
	outputRaw := clampUint(output)
	cacheReadRaw := clampUint(cacheRead)
	cacheWriteRaw := clampUint(cacheWrite)
	reasoningRaw := clampUint(reasoning)

	tokens := usage.TokenUsage{}
	if details, ok := parseTokenDetails(detailsJSON); ok &&
		details.input+details.cacheRead+details.cacheWrite == inputRaw &&
		details.output == outputRaw {
		tokens.InputTokens = details.input
		tokens.CacheReadInputTokens = details.cacheRead
		tokens.CacheCreationInputTokens = details.cacheWrite
		tokens.OutputTokens = details.output
	} else {
		read := min(cacheReadRaw, inputRaw)
		write := min(cacheWriteRaw, inputRaw-read)
		tokens.InputTokens = inputRaw - read - write
		tokens.CacheReadInputTokens = read
		tokens.CacheCreationInputTokens = write
		tokens.OutputTokens = outputRaw
	}

	tokens.ReasoningOutputTokens = min(reasoningRaw, tokens.OutputTokens)
	tokens.OutputTokens -= tokens.ReasoningOutputTokens
	tokens.TotalTokens = tokens.InputTokens +
		tokens.CacheReadInputTokens +
		tokens.CacheCreationInputTokens +
		tokens.OutputTokens +
		tokens.ReasoningOutputTokens
	return tokens
}

type tokenDetails struct {
	input, output, cacheRead, cacheWrite uint64
}

// parseTokenDetails reads token_details_json, a list of
// {"tokenType": "input", "tokenCount": 123, ...} objects.
func parseTokenDetails(raw string) (tokenDetails, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return tokenDetails{}, false
	}
	var rows []struct {
		TokenType  string      `json:"tokenType"`
		TokenCount json.Number `json:"tokenCount"`
	}
	if err := json.Unmarshal([]byte(raw), &rows); err != nil || len(rows) == 0 {
		return tokenDetails{}, false
	}
	details := tokenDetails{}
	for _, row := range rows {
		count := agentdata.UintValue(row.TokenCount)
		switch row.TokenType {
		case "input":
			details.input += count
		case "output":
			details.output += count
		case "cache_read":
			details.cacheRead += count
		case "cache_write", "cache_creation":
			details.cacheWrite += count
		default:
			// An unknown bucket means the sum check below cannot be trusted.
			return tokenDetails{}, false
		}
	}
	return details, true
}

func parseStoreTimestamp(raw string) (time.Time, bool) {
	if timestamp, ok := agentdata.ParseTimestampString(raw); ok {
		return timestamp, true
	}
	// SQLite's datetime('now') default writes "2006-01-02 15:04:05" in UTC.
	if timestamp, err := time.Parse("2006-01-02 15:04:05", strings.TrimSpace(raw)); err == nil {
		return timestamp.UTC(), true
	}
	return time.Time{}, false
}

func clampUint(value int64) uint64 {
	if value < 0 {
		return 0
	}
	return uint64(value)
}

func nonZeroTokens(tokens usage.TokenUsage) bool {
	return tokens.InputTokens+tokens.OutputTokens+
		tokens.CacheReadInputTokens+tokens.CacheCreationInputTokens+
		tokens.ReasoningOutputTokens > 0
}
