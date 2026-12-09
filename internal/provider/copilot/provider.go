package copilot

import (
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

// Provider loads GitHub Copilot CLI usage entries.
type Provider struct{ usageprovider.Base }

var _ usageprovider.Provider = Provider{}

// WithPaths returns a GitHub Copilot CLI provider configured with data roots.
func (p Provider) WithPaths(paths []string) usageprovider.Provider {
	p.Base = usageprovider.NewBase(paths)
	return p
}

// Provider returns the GitHub Copilot CLI provider id.
func (Provider) Provider() usage.Provider { return usage.ProviderCopilot }

// WithFileFilter returns a GitHub Copilot CLI provider that skips source files the
// filter rejects.
func (p Provider) WithFileFilter(filter usage.FileFilter) usageprovider.Provider {
	p.Base = p.WithFilterSet(filter)
	return p
}

// WithRowCursors returns a GitHub Copilot CLI provider that reads its usage
// database from where the previous scan stopped.
func (p Provider) WithRowCursors(cursors usage.RowCursors) usageprovider.Provider {
	p.Base = p.WithCursorsSet(cursors)
	return p
}

// Entries loads normalized GitHub Copilot CLI usage entries, newest first.
func (p Provider) Entries() ([]usage.Entry, error) {
	entries, err := loadEntries(p.Paths(), p.Filter(), p.Cursors())
	if usage.Fatal(err) {
		return nil, err
	}
	return usageprovider.SortEntriesByTimestampDesc(entries), err
}
