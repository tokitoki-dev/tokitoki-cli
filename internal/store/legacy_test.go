package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// What an older binary left behind goes; everything this one uses stays —
// including the upload switch, which older binaries read at this same path.
func TestRemoveLegacyFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, age time.Duration) string {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		modified := time.Now().Add(-age)
		if err := os.Chtimes(path, modified, modified); err != nil {
			t.Fatal(err)
		}
		return path
	}

	gone := []string{
		write("last-update-check", 0),
		write("data/today.json", 0),
		write("state/last-ping", 0),
		write("state/log-ship", 0),
		write("state/log-cursor.json", 0),
		write("state/log-shipped.json", 0),
		write("state/upload.lock", 0),
		// A write an older binary staged at the top and never finished.
		write(".api_key.tmp.123", 2*time.Hour),
	}
	kept := []string{
		write("config/api_key", 0),
		write("config/hostname", 0),
		write("data/tokitoki.db", 0),
		write("log/tokitoki.log", 0),
		write("log/crash.log", 0),
		write("state/tokitoki.lock", 0),
		write("state/upgrade.lock", 0),
		write("state/upload-disabled", 0),
		write("bin/tokitoki", 0),
		// Might be an older binary's write in progress right now.
		write(".api_key.tmp.456", 0),
		// Not ours to judge.
		write("tokitoki-sakura.log", 2*time.Hour),
	}

	RemoveLegacyFiles(dir)
	// Running it again finds nothing to do and breaks nothing.
	RemoveLegacyFiles(dir)

	for _, path := range gone {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s still there (err = %v)", path, err)
		}
	}
	for _, path := range kept {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s removed: %v", path, err)
		}
	}
}

// A setting is staged beside the file it replaces, so nothing is ever written
// at the top of the data directory.
func TestSavingSettingsLeavesTopOfDataDirEmpty(t *testing.T) {
	dir := t.TempDir()
	fileStore, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := fileStore.SaveAPIKey("key"); err != nil {
		t.Fatal(err)
	}
	if err := fileStore.SaveHostname("studio"); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			t.Errorf("file %q at the top of the data directory", entry.Name())
		}
	}
	configured, err := os.ReadDir(filepath.Join(dir, configDirName))
	if err != nil {
		t.Fatal(err)
	}
	if len(configured) != 2 {
		t.Fatalf("config/ holds %d entries, want api_key and hostname only", len(configured))
	}
}
