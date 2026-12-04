package providertest

import (
	"os"
	"testing"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
)

// ScanState stands in for the scanner between two scans of one provider: the
// state each source file was last seen in, and where each database table was
// left. Changed is the file filter to hand a provider, and the ScanState
// itself the row cursors.
type ScanState struct {
	files   map[string][2]int64
	Cursors map[string]usage.RowCursor
}

func NewScanState() *ScanState {
	return &ScanState{files: make(map[string][2]int64), Cursors: make(map[string]usage.RowCursor)}
}

func (s *ScanState) Load(key string) (usage.RowCursor, bool) {
	cursor, ok := s.Cursors[key]
	return cursor, ok
}

func (s *ScanState) Save(key string, cursor usage.RowCursor) { s.Cursors[key] = cursor }

// Changed reports whether a file's size or mtime differs from the last time
// it was asked about, as the scanner's own filter does.
func (s *ScanState) Changed(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return true
	}
	state := [2]int64{info.Size(), info.ModTime().UnixNano()}
	if s.files[path] == state {
		return false
	}
	s.files[path] = state
	return true
}

// Touch moves a file's mtime forward, past every time Touch has set before.
// A test writes twice within one tick of the filesystem clock, and the
// second write would go unseen; an agent does not.
func Touch(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	later := info.ModTime()
	if touched.After(later) {
		later = touched
	}
	later = later.Add(time.Second)
	touched = later
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
}

var touched time.Time
