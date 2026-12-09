// Package cursor loads what the Cursor desktop app — sold since late 2026 as
// Grok Build — keeps of its agent conversations. The app's data directory,
// database and row layout kept Cursor's names through the rename, and so does
// this provider.
package cursor

import (
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

// Provider loads Cursor usage entries.
type Provider struct{ usageprovider.Base }

var _ usageprovider.Provider = Provider{}

// WithPaths returns a Cursor provider configured with data roots.
func (p Provider) WithPaths(paths []string) usageprovider.Provider {
	p.Base = usageprovider.NewBase(paths)
	return p
}

// Provider returns the Cursor provider id.
func (Provider) Provider() usage.Provider { return usage.ProviderCursor }

// WithFileFilter returns a Cursor provider that leaves a database alone when
// neither it nor its write-ahead log changed since the previous scan.
func (p Provider) WithFileFilter(filter usage.FileFilter) usageprovider.Provider {
	p.Base = p.WithFilterSet(filter)
	return p
}

// WithRowCursors returns a Cursor provider that reads only the conversations
// its database has written to since the previous scan.
func (p Provider) WithRowCursors(cursors usage.RowCursors) usageprovider.Provider {
	p.Base = p.WithCursorsSet(cursors)
	return p
}

// Entries loads normalized Cursor usage entries, newest first.
func (p Provider) Entries() ([]usage.Entry, error) {
	entries, err := loadEntries(p.Paths(), p.Filter(), p.Cursors())
	if usage.Fatal(err) {
		return nil, err
	}
	return usageprovider.SortEntriesByTimestampDesc(entries), err
}
