package agentdb

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSQLiteURI(t *testing.T) {
	cases := map[string]string{
		"rel/a.db":            "file:rel/a.db",
		"/home/me/a#b/50%.db": "file:///home/me/a%23b/50%25.db",
		"/home/me/what?.db":   "file:///home/me/what%3f.db",
	}
	if runtime.GOOS == "windows" {
		cases = map[string]string{
			`C:\Users\me\a.db`:                  "file:///C:/Users/me/a.db",
			`\\wsl$\Ubuntu\home\me\opencode.db`: "file:////wsl$/Ubuntu/home/me/opencode.db",
			`C:\a#b\50%.db`:                     "file:///C:/a%23b/50%25.db",
		}
	}
	for path, want := range cases {
		if got := sqliteURI(path); got != want {
			t.Errorf("sqliteURI(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestOpenSQLiteUnderAwkwardNames(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a#b", "50%", "why?")
	if runtime.GOOS == "windows" {
		dir = filepath.Join(t.TempDir(), "a#b", "50%")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agent.db")
	setup, err := sql.Open("sqlite", sqliteURI(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.Exec("create table t (v integer); insert into t values (7)"); err != nil {
		t.Fatal(err)
	}
	_ = setup.Close()

	db, err := OpenSQLite(path)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("select v from t").Scan(&v); err != nil || v != 7 {
		t.Fatalf("read %d, %v; want 7", v, err)
	}
	if _, err := db.Exec("insert into t values (8)"); err == nil {
		t.Fatal("an agent's database must open read-only")
	}
}

// TestSnapshotReadsTheLogAndCleansUp is what a database inside WSL goes
// through: rows an agent has written but not yet checkpointed sit in the
// write-ahead log, and the copy must carry them; the copy goes on Close.
func TestSnapshotReadsTheLogAndCleansUp(t *testing.T) {
	tmp := t.TempDir()
	for _, name := range []string{"TMPDIR", "TEMP", "TMP"} {
		t.Setenv(name, tmp)
	}
	path := filepath.Join(t.TempDir(), "agent.db")
	writer, err := sql.Open("sqlite", sqliteURI(path)+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	writer.SetMaxOpenConns(1)
	if _, err := writer.Exec("create table t (v integer); insert into t values (1), (2)"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("the rows should still be in the log: %v", err)
	}

	db, err := openSnapshot(path)
	if err != nil {
		t.Fatalf("openSnapshot: %v", err)
	}
	var n int
	if err := db.QueryRow("select count(*) from t").Scan(&n); err != nil || n != 2 {
		t.Fatalf("read %d rows, %v; want 2", n, err)
	}
	copies, _ := filepath.Glob(filepath.Join(tmp, "tokitoki-agentdb-*"))
	if len(copies) != 1 {
		t.Fatalf("copies while open = %q, want one", copies)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if copies, _ := filepath.Glob(filepath.Join(tmp, "tokitoki-agentdb-*")); len(copies) != 0 {
		t.Fatalf("Close left %q behind", copies)
	}
}
