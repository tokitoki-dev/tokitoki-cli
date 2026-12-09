package goose

import (
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

// Provider loads Goose usage entries.
type Provider struct{ usageprovider.Base }

var _ usageprovider.Provider = Provider{}

// WithPaths returns a Goose provider configured with data roots.
func (p Provider) WithPaths(paths []string) usageprovider.Provider {
	p.Base = usageprovider.NewBase(paths)
	return p
}

// ReportsRunningTotals says each entry is a session's total so far — Goose
// rewrites a session's row in its sessions table as the session grows — not one API call; the store keeps the
// growth between reads (usagedb.InsertGrowth).
func (Provider) ReportsRunningTotals() bool { return true }

// Provider returns the Goose provider id.
func (Provider) Provider() usage.Provider { return usage.ProviderGoose }

// WithFileFilter returns a Goose provider that leaves a database alone when
// neither it nor its write-ahead log changed since the previous scan.
func (p Provider) WithFileFilter(filter usage.FileFilter) usageprovider.Provider {
	p.Base = p.WithFilterSet(filter)
	return p
}

// Entries loads normalized Goose usage entries, newest first.
func (p Provider) Entries() ([]usage.Entry, error) {
	entries, err := loadEntries(p.Paths(), p.Filter())
	if usage.Fatal(err) {
		return nil, err
	}
	return usageprovider.SortEntriesByTimestampDesc(entries), err
}
