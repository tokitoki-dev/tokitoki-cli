// Package kilo loads Kilo usage. Kilo's engine is a fork of OpenCode's: one
// SQLite database of the same layout, kilo.db, whose numbers mean what
// OpenCode's do. It is read by OpenCode's reader under Kilo's own name, so
// that what is learned about one is not relearned for the other.
package kilo

import (
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/opencode"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

// Provider loads Kilo usage entries.
type Provider struct{ usageprovider.Base }

var _ usageprovider.Provider = Provider{}

// WithPaths returns a Kilo provider configured with data roots.
func (p Provider) WithPaths(paths []string) usageprovider.Provider {
	p.Base = usageprovider.NewBase(paths)
	return p
}

// Provider returns the Kilo provider id.
func (Provider) Provider() usage.Provider { return usage.ProviderKilo }

// WithFileFilter returns a Kilo provider that leaves a database alone when
// neither it nor its write-ahead log changed since the previous scan.
func (p Provider) WithFileFilter(filter usage.FileFilter) usageprovider.Provider {
	p.Base = p.WithFilterSet(filter)
	return p
}

// WithRowCursors returns a Kilo provider that reads only the sessions its
// database has written to since the previous scan.
func (p Provider) WithRowCursors(cursors usage.RowCursors) usageprovider.Provider {
	p.Base = p.WithCursorsSet(cursors)
	return p
}

// Entries loads normalized Kilo usage entries, newest first.
func (p Provider) Entries() ([]usage.Entry, error) {
	entries, err := opencode.Kilo.Entries(p.Paths(), p.Filter(), p.Cursors())
	if usage.Fatal(err) {
		return nil, err
	}
	return usageprovider.SortEntriesByTimestampDesc(entries), err
}
