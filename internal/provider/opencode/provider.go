package opencode

import (
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

// Provider loads OpenCode usage entries.
type Provider struct{ usageprovider.Base }

var _ usageprovider.Provider = Provider{}

// WithPaths returns a OpenCode provider configured with data roots.
func (p Provider) WithPaths(paths []string) usageprovider.Provider {
	p.Base = usageprovider.NewBase(paths)
	return p
}

// Provider returns the OpenCode provider id.
func (Provider) Provider() usage.Provider { return usage.ProviderOpenCode }

// WithFileFilter returns a OpenCode provider that skips source files the
// filter rejects.
func (p Provider) WithFileFilter(filter usage.FileFilter) usageprovider.Provider {
	p.Base = p.WithFilterSet(filter)
	return p
}

// WithRowCursors returns an OpenCode provider that reads only the sessions
// its database has written to since the previous scan.
func (p Provider) WithRowCursors(cursors usage.RowCursors) usageprovider.Provider {
	p.Base = p.WithCursorsSet(cursors)
	return p
}

// Entries loads normalized OpenCode usage entries, newest first.
func (p Provider) Entries() ([]usage.Entry, error) {
	entries, err := OpenCode.Entries(p.Paths(), p.Filter(), p.Cursors())
	if usage.Fatal(err) {
		return nil, err
	}
	return usageprovider.SortEntriesByTimestampDesc(entries), err
}
