package agentlib

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/store"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
)

func queue(t *testing.T, client *Client, uploaded bool, id string, at time.Time) {
	t.Helper()
	db, err := usagedb.Open(store.UsageDBPath(client.DataDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.InsertEvents([]usage.Entry{{ID: id, Provider: usage.ProviderClaude, Timestamp: at, Project: "demo"}}); err != nil {
		t.Fatal(err)
	}
	if uploaded {
		if err := db.MarkEventsUploaded([]string{id}); err != nil {
			t.Fatal(err)
		}
	}
}

func eventIDs(t *testing.T, client *Client) map[string]bool {
	t.Helper()
	db, err := usagedb.Open(store.UsageDBPath(client.DataDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	entries, err := db.EventsSince(time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, entry := range entries {
		ids[entry.ID] = true
	}
	return ids
}

// A scan is what every front-end runs, so it is what keeps the data
// directory in bounds: once a day it drops what is past retention and what an
// older binary left behind, and nothing that is still owed to the server.
func TestScanHousekeepsOnceADay(t *testing.T) {
	client := newTestClient(t)
	scan := func() {
		t.Helper()
		err := client.Scan(SyncOptions{ProviderDirs: map[Provider][]string{ProviderClaude: {t.TempDir()}}})
		if err != nil {
			t.Fatal(err)
		}
	}

	old := time.Now().Add(-usagedb.Retention - 24*time.Hour)
	queue(t, client, true, "old-uploaded", old)
	queue(t, client, false, "old-unsent", old)
	queue(t, client, true, "recent-uploaded", time.Now().Add(-time.Hour))

	stale := filepath.Join(client.DataDir(), "state", "last-ping")
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	scan()

	ids := eventIDs(t, client)
	if ids["old-uploaded"] {
		t.Error("an uploaded event past retention survived housekeeping")
	}
	if !ids["old-unsent"] {
		t.Error("an event still waiting to be sent was dropped for being old")
	}
	if !ids["recent-uploaded"] {
		t.Error("an event inside retention was dropped")
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("an older binary's stamp file survived housekeeping (err = %v)", err)
	}

	// The next scan is seconds later, not a day: it leaves everything alone.
	queue(t, client, true, "old-again", old)
	scan()
	if !eventIDs(t, client)["old-again"] {
		t.Error("housekeeping ran twice inside a day")
	}
}
