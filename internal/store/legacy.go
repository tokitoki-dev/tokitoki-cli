package store

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// legacyFiles are files an older binary kept in the data directory that this
// one has no use for. The periodic stamps and the log forwarder's cursor now
// live in the database (usagedb's meta table, which took their content in
// when it was created); upload.lock has had no holder for a long time.
//
// The list is only ever added to. An older binary sharing the directory — a
// front-end's bundled copy, run while the shared one is missing — writes
// these again, and they are removed again.
var legacyFiles = []string{
	"last-update-check",
	"data/today.json",
	"data/today.json.tmp",
	"state/last-ping",
	"state/log-ship",
	"state/log-cursor.json",
	"state/log-cursor.json.tmp",
	"state/log-shipped.json",
	"state/log-shipped.json.tmp",
	"state/upload.lock",
}

// staleTempAge is how old a temp file at the top of the data directory must
// be before it is taken for abandoned. Older binaries staged their atomic
// writes there, and one may be mid-write right now.
const staleTempAge = time.Hour

// RemoveLegacyFiles deletes what older binaries left in dataDir. It reports
// nothing: a file that cannot be removed now (Windows refuses while another
// process has it open) is removed by a later pass, and none of them is ever
// read.
func RemoveLegacyFiles(dataDir string) {
	for _, name := range legacyFiles {
		_ = os.Remove(filepath.Join(dataDir, filepath.FromSlash(name)))
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), ".") || !strings.Contains(entry.Name(), ".tmp.") {
			continue
		}
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > staleTempAge {
			_ = os.Remove(filepath.Join(dataDir, entry.Name()))
		}
	}
}
