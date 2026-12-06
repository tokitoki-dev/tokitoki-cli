// Package agentdb reads the SQLite databases that local AI agents store their
// sessions in.
package agentdb

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdata"
	"github.com/tokitoki-dev/tokitoki-cli/internal/wsl"

	// agentdb is the only package that opens these databases, so the driver
	// registers here.
	_ "modernc.org/sqlite"
)

func floatValue(value any) (float64, bool) {
	switch typed := value.(type) {
	case json.Number:
		parsed, err := strconv.ParseFloat(typed.String(), 64)
		return parsed, err == nil && agentdata.IsFinite(parsed)
	case float64:
		return typed, agentdata.IsFinite(typed)
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed, err == nil && agentdata.IsFinite(parsed)
	default:
		return 0, false
	}
}

// OpenSQLite opens an agent's database for scanning. Read-only is not a
// preference but a guarantee: these files belong to running agents, and a
// scanner that can take write locks on them can also corrupt them.
//
// A database inside a WSL distribution is read from a copy. SQLite's locks do
// not hold across the \\wsl$ share, so opening it in place fails as busy, and
// its shared-memory index cannot be mapped there either. The file and its
// write-ahead log are copied to a temporary directory together, the copy is
// opened, and Close removes it.
func OpenSQLite(path string) (*DB, error) {
	if ReadsSnapshot(path) {
		return openSnapshot(path)
	}
	return open(sqliteURI(path)+"?mode=ro", nil)
}

// ReadsSnapshot reports whether OpenSQLite reads the database at path from a
// copy. A copy costs the whole file every time, however little of it is new,
// which is what a caller deciding how often to open one needs to know.
func ReadsSnapshot(path string) bool {
	_, inWSL := wsl.Root(path)
	return inWSL
}

// snapshotPrefix names the temporary directories copies are made in.
const snapshotPrefix = "tokitoki-agentdb-"

// RemoveStaleSnapshots deletes copies left behind by a process that never
// reached Close: killed mid-scan, or crashed. Nothing else would, and each is
// as large as the database it was made from. olderThan keeps it away from a
// copy another process is reading right now.
func RemoveStaleSnapshots(olderThan time.Duration) {
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), snapshotPrefix) {
			continue
		}
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > olderThan {
			_ = os.RemoveAll(filepath.Join(os.TempDir(), entry.Name()))
		}
	}
}

// sqliteMagic is how every SQLite database file begins.
const sqliteMagic = "SQLite format 3\x00"

// IsSQLiteFile reports whether the file at path is a SQLite database, by its
// first bytes rather than its name: agents name theirs .db, .sqlite, .vscdb.
func IsSQLiteFile(path string) bool {
	file, err := os.Open(path) // #nosec G304 -- an agent file the scan was pointed at
	if err != nil {
		return false
	}
	defer file.Close()
	header := make([]byte, len(sqliteMagic))
	_, err = io.ReadFull(file, header)
	return err == nil && string(header) == sqliteMagic
}

// DB is an agent's database opened for reading. Close also removes the copy
// a database in WSL was read from.
type DB struct {
	*sql.DB
	cleanup func()
}

func (db *DB) Close() error {
	err := db.DB.Close()
	if db.cleanup != nil {
		db.cleanup()
	}
	return err
}

func open(dsn string, cleanup func()) (*DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err == nil {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		if err = db.Ping(); err != nil {
			_ = db.Close()
		}
	}
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		return nil, err
	}
	return &DB{DB: db, cleanup: cleanup}, nil
}

// openSnapshot opens a copy of the database at path and its write-ahead log.
// The copy is opened writable, which only lets SQLite fold the log into the
// copy and build its index beside it; the original is never opened.
func openSnapshot(path string) (*DB, error) {
	dir, err := os.MkdirTemp("", snapshotPrefix)
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	copyPath := filepath.Join(dir, filepath.Base(path))
	if err := copyFile(path, copyPath); err != nil {
		cleanup()
		return nil, err
	}
	if err := copyFile(path+"-wal", copyPath+"-wal"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		cleanup()
		return nil, err
	}
	return open(sqliteURI(copyPath), cleanup)
}

func copyFile(from, to string) error {
	in, err := os.Open(from) // #nosec G304 -- an agent database the scan was pointed at
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(to) // #nosec G304 -- inside our own temporary directory
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// sqliteURI names a database file as the "file:" URI SQLite opens it by. An
// absolute path gets the empty authority, file:///home/me/a.db or
// file:///C:/me/a.db, and a UNC path keeps its two leading slashes after it,
// file:////wsl$/Ubuntu/home/me/a.db: written as file://wsl$/... the share
// would be read as an authority, which SQLite refuses. The characters a URI
// gives a meaning to are escaped so a directory named "a#b" or "50%" opens.
func sqliteURI(path string) string {
	slashed := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(filepath.ToSlash(path))
	if !filepath.IsAbs(path) && !strings.HasPrefix(slashed, "/") {
		return "file:" + slashed
	}
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return "file://" + slashed
}

func SqlString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(typed)
	case []byte:
		return strings.TrimSpace(string(typed))
	case int64:
		return strconv.FormatInt(typed, 10)
	case float64:
		if !agentdata.IsFinite(typed) {
			return ""
		}
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case time.Time:
		// A column declared TIMESTAMP or DATETIME comes back from the driver
		// as time.Time, whose default String() no timestamp parser reads.
		return typed.UTC().Format(time.RFC3339Nano)
	default:
		return strings.TrimSpace(fmt.Sprint(typed))
	}
}

func SqlUint(value any) uint64 {
	switch typed := value.(type) {
	case nil:
		return 0
	case int64:
		if typed > 0 {
			return uint64(typed)
		}
	case int:
		if typed > 0 {
			return uint64(typed)
		}
	case float64:
		return agentdata.FloatToUint(typed)
	case []byte:
		return agentdata.UintValue(string(typed))
	case string:
		return agentdata.UintValue(typed)
	}
	return 0
}

func SqlFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case nil:
		return 0, false
	case float64:
		return typed, !math.IsNaN(typed) && !math.IsInf(typed, 0)
	case int64:
		return float64(typed), true
	case []byte:
		return floatValue(string(typed))
	case string:
		return floatValue(typed)
	default:
		return 0, false
	}
}

// SQLiteChanged reports whether a database holds anything a scan has not
// seen, asking filter about the file and about its write-ahead log. A
// database in WAL mode takes its writes in "<path>-wal" and folds them into
// the main file only at a checkpoint — which for an agent left running can be
// hours away — so the main file's size and mtime alone say "unchanged" while
// new rows are already readable. Both are asked, always, so the filter
// records the state of each.
func SQLiteChanged(path string, filter func(string) bool) bool {
	if filter == nil {
		return true
	}
	changed := filter(path)
	if wal := path + "-wal"; ExistingSQLiteFile(wal) && filter(wal) {
		changed = true
	}
	return changed
}

func ExistingSQLiteFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func SqliteDBPaths(paths []string, defaultFile string, extraNames func(string) bool) []string {
	dbPaths := make([]string, 0)
	for _, root := range paths {
		info, err := os.Stat(root)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			if filepath.Base(root) == defaultFile || extraNames != nil && extraNames(filepath.Base(root)) {
				dbPaths = append(dbPaths, root)
			}
			continue
		}
		candidate := filepath.Join(root, defaultFile)
		if fileInfo, err := os.Stat(candidate); err == nil && !fileInfo.IsDir() {
			dbPaths = append(dbPaths, candidate)
		}
		if extraNames == nil {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !extraNames(entry.Name()) {
				continue
			}
			dbPaths = append(dbPaths, filepath.Join(root, entry.Name()))
		}
	}
	sort.Strings(dbPaths)
	return agentdata.UniqueStrings(dbPaths)
}

func ScanAny(rows *sql.Rows, values ...*any) bool {
	dest := make([]any, len(values))
	for i := range values {
		dest[i] = values[i]
	}
	return rows.Scan(dest...) == nil
}
