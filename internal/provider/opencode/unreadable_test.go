package opencode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

// A database that cannot be read is reported, for each engine, so the scanner
// leaves it unrecorded and reads it once it can. Kilo keeps no legacy message
// files, which is the path that once returned before reporting it.
func TestUnreadableDatabaseIsReported(t *testing.T) {
	for _, engine := range []Engine{OpenCode, Kilo} {
		t.Run(engine.Database, func(t *testing.T) {
			root := t.TempDir()
			broken := filepath.Join(root, engine.Database+".db")
			if err := os.WriteFile(broken, []byte("not a database, not even close to one"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := loadEntries(engine, []string{root}, nil, nil)
			unreadable, ok := usage.AsUnreadable(err)
			if !ok {
				t.Fatalf("loadEntries error = %v, want the broken database reported as unreadable", err)
			}
			var paths []string
			unreadable.Each(func(path string, _ error) { paths = append(paths, path) })
			if len(paths) != 1 || paths[0] != broken {
				t.Fatalf("unreadable = %v, want [%s]", paths, broken)
			}
		})
	}
}
