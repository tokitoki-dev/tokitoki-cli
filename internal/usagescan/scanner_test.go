package usagescan

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
)

func TestScanInsertsBuiltInProviderEntries(t *testing.T) {
	dir := t.TempDir()
	codexDir := filepath.Join(dir, "codex")
	sessionDir := filepath.Join(codexDir, "sessions", "2026", "06", "04")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(sessionDir, "rollout-session-a.jsonl"),
		[]byte(
			`{"timestamp":"2026-06-04T01:02:03Z","type":"session_meta","payload":{"id":"session-a","cwd":"/Users/me/workspace/tokitoki"}}`+"\n"+
				`{"timestamp":"2026-06-04T01:02:04Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}}`+"\n",
		),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	db, err := usagedb.Open(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	scanner := New(db)
	result, err := scanner.Scan(map[usage.Provider][]string{
		usage.ProviderCodex: []string{codexDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	codexResult := result.Providers[usage.ProviderCodex]
	if codexResult.EventsInserted != 1 {
		t.Fatalf("first events inserted = %d, want 1", codexResult.EventsInserted)
	}

	result, err = scanner.Scan(map[usage.Provider][]string{
		usage.ProviderCodex: []string{codexDir},
	})
	if err != nil {
		t.Fatal(err)
	}
	codexResult = result.Providers[usage.ProviderCodex]
	if codexResult.EventsInserted != 0 {
		t.Fatalf("second events inserted = %d, want 0", codexResult.EventsInserted)
	}
}

func TestScanSkipsUnchangedFiles(t *testing.T) {
	dir := t.TempDir()
	codexDir := filepath.Join(dir, "codex")
	sessionDir := filepath.Join(codexDir, "sessions", "2026", "06", "04")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sessionFile := filepath.Join(sessionDir, "rollout-session-a.jsonl")
	if err := os.WriteFile(
		sessionFile,
		[]byte(
			`{"timestamp":"2026-06-04T01:02:03Z","type":"session_meta","payload":{"id":"session-a","cwd":"/Users/me/workspace/tokitoki"}}`+"\n"+
				`{"timestamp":"2026-06-04T01:02:04Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}}`+"\n",
		),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	db, err := usagedb.Open(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	// Written a while ago: a file written this instant is read again on the
	// next scan whatever its stat says (see settled).
	quiet := time.Now().Add(-time.Minute)
	if err := os.Chtimes(sessionFile, quiet, quiet); err != nil {
		t.Fatal(err)
	}

	scanner := New(db)
	dirs := map[usage.Provider][]string{usage.ProviderCodex: {codexDir}}

	result, err := scanner.Scan(dirs)
	if err != nil {
		t.Fatal(err)
	}
	if parsed := result.Providers[usage.ProviderCodex].EventsParsed; parsed != 1 {
		t.Fatalf("first events parsed = %d, want 1", parsed)
	}

	result, err = scanner.Scan(dirs)
	if err != nil {
		t.Fatal(err)
	}
	if parsed := result.Providers[usage.ProviderCodex].EventsParsed; parsed != 0 {
		t.Fatalf("unchanged file events parsed = %d, want 0", parsed)
	}

	appended, err := os.OpenFile(sessionFile, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appended.WriteString(
		`{"timestamp":"2026-06-04T01:02:05Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":4,"output_tokens":5,"total_tokens":9}}}}` + "\n",
	); err != nil {
		t.Fatal(err)
	}
	if err := appended.Close(); err != nil {
		t.Fatal(err)
	}

	result, err = scanner.Scan(dirs)
	if err != nil {
		t.Fatal(err)
	}
	codexResult := result.Providers[usage.ProviderCodex]
	if codexResult.EventsParsed != 2 {
		t.Fatalf("appended file events parsed = %d, want 2", codexResult.EventsParsed)
	}
	if codexResult.EventsInserted != 1 {
		t.Fatalf("appended file events inserted = %d, want 1", codexResult.EventsInserted)
	}
}

func TestScanUsesRegisteredProvider(t *testing.T) {
	dir := t.TempDir()
	db, err := usagedb.Open(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	provider := fakeProvider{
		provider: usage.Provider("fixture"),
		entries: []usage.Entry{{
			Provider:  usage.Provider("fixture"),
			ID:        "fixture-event",
			Timestamp: time.Date(2026, 6, 4, 1, 2, 3, 0, time.UTC),
			Date:      "2026-06-04",
			Project:   "tracklm",
			Language:  usage.UnknownLanguage,
			Usage: usage.TokenUsage{
				InputTokens:  1,
				OutputTokens: 2,
				TotalTokens:  3,
			},
		}},
	}

	scanner := New(db, &provider)
	result, err := scanner.Scan(map[usage.Provider][]string{
		provider.provider: []string{dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(provider.paths) != 1 || provider.paths[0] != dir {
		t.Fatalf("provider paths = %#v, want scan dir", provider.paths)
	}
	providerResult := result.Providers[provider.provider]
	if providerResult.EventsInserted != 1 {
		t.Fatalf("events inserted = %d, want 1", providerResult.EventsInserted)
	}
}

// Everything a provider reads is an agent's, and the CLI says so on every
// event it queues — the server never has to assume a type. The ID the provider
// built is untouched: stating the type must not re-upload anything.
func TestScanQueuesProviderEntriesAsAIActivity(t *testing.T) {
	dir := t.TempDir()
	db, err := usagedb.Open(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	provider := fakeProvider{
		provider: usage.Provider("fixture"),
		entries: []usage.Entry{{
			Provider:  usage.Provider("fixture"),
			ID:        "typed-event",
			Timestamp: time.Now().UTC().Add(-time.Minute),
			Date:      time.Now().UTC().Format("2006-01-02"),
			Project:   "tracklm",
		}},
	}
	if _, err := New(db, &provider).Scan(map[usage.Provider][]string{
		provider.provider: {dir},
	}); err != nil {
		t.Fatal(err)
	}

	pending, err := db.PendingEvents(time.Now().UTC(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending events = %d, want 1", len(pending))
	}
	if pending[0].SourceType != usage.SourceTypeAI || pending[0].ID != "typed-event" {
		t.Fatalf("queued %q as %q, want typed-event as %q", pending[0].ID, pending[0].SourceType, usage.SourceTypeAI)
	}
}

func TestScanAppliesProjectFileToAgentEvents(t *testing.T) {
	dir := t.TempDir()
	projectDir := filepath.Join(dir, "checkout-folder")
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(projectDir, ".tokitoki"),
		[]byte("shared-ai-and-ide-name\nrelease\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	db, err := usagedb.Open(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	provider := fakeProvider{
		provider: usage.Provider("fixture"),
		entries: []usage.Entry{{
			Provider:    usage.Provider("fixture"),
			ID:          "project-file-event",
			Timestamp:   time.Now().UTC().Add(-time.Minute),
			Date:        time.Now().UTC().Format("2006-01-02"),
			Project:     "provider-name",
			ProjectPath: projectDir,
			Branch:      "provider-branch",
			Language:    usage.UnknownLanguage,
		}},
	}
	if _, err := New(db, &provider).Scan(map[usage.Provider][]string{
		provider.provider: {dir},
	}); err != nil {
		t.Fatal(err)
	}

	pending, err := db.PendingEvents(time.Now().UTC(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending events = %d, want 1", len(pending))
	}
	entry := pending[0]
	if entry.Project != "shared-ai-and-ide-name" {
		t.Fatalf("project = %q, want shared-ai-and-ide-name", entry.Project)
	}
	if entry.ProjectPath != projectDir {
		t.Fatalf("project path = %q, want %q", entry.ProjectPath, projectDir)
	}
	if entry.Branch != "release" {
		t.Fatalf("branch = %q, want release", entry.Branch)
	}
}

// An agent's log records the branch of the folder it was started in. Started
// in a folder of repositories, that is no branch at all ("HEAD"), and the work
// is in one of the repositories: each event takes the branch that repository
// had checked out when the event happened, whatever the provider said.
func TestResolveProjectsTakesEachEventsBranchFromItsCheckout(t *testing.T) {
	workspace := t.TempDir()
	repo := filepath.Join(workspace, "tracklm-nextjs")
	switched := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	for path, contents := range map[string]string{
		filepath.Join(repo, ".git", "HEAD"): "ref: refs/heads/feature\n",
		filepath.Join(repo, ".git", "logs", "HEAD"): fmt.Sprintf(
			"%[1]s %[1]s Dev <dev@example.com> %[2]d +0000\tcommit (initial): first\n"+
				"%[1]s %[1]s Dev <dev@example.com> %[3]d +0000\tcheckout: moving from main to feature\n",
			strings.Repeat("a", 40), switched.Add(-24*time.Hour).Unix(), switched.Unix()),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entity := filepath.Join(repo, "app", "page.tsx")
	entries := []usage.Entry{
		{ID: "before", ProjectPath: workspace, Entity: entity, Branch: "HEAD", Timestamp: switched.Add(-time.Hour)},
		{ID: "after", ProjectPath: workspace, Entity: entity, Branch: "HEAD", Timestamp: switched.Add(time.Hour)},
		{ID: "folder", ProjectPath: workspace, Branch: "HEAD", Timestamp: switched.Add(time.Hour)},
	}
	(&Scanner{}).resolveProjects(entries)
	for i, want := range []string{"main", "feature", ""} {
		if entries[i].Branch != want {
			t.Errorf("%s branch = %q, want %q", entries[i].ID, entries[i].Branch, want)
		}
	}
}

// One agent session that cd'd around a repository is one project, and the
// event IDs the provider built stay exactly as they were.
func TestResolveProjectsFoldsSubfoldersIntoTheirRepository(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "cps-dev")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	entries := []usage.Entry{
		{ID: "root", Project: "cps-dev", ProjectPath: repo},
		{ID: "web", Project: "web", ProjectPath: filepath.Join(repo, "cps-web", "apps", "web")},
		{ID: "edit", Project: "src", ProjectPath: filepath.Join(repo, "src"), Entity: filepath.Join(repo, "gateway", "main.py")},
	}
	(&Scanner{}).resolveProjects(entries)
	for i, id := range []string{"root", "web", "edit"} {
		if entries[i].ID != id || entries[i].Project != "cps-dev" || entries[i].ProjectPath != repo {
			t.Fatalf("entry %d = %q %q %q, want %q in cps-dev at %q", i, entries[i].ID, entries[i].Project, entries[i].ProjectPath, id, repo)
		}
	}
}

// Providers that know no folder keep the identity they always reported.
func TestResolveProjectsKeepsFolderlessProviderIdentity(t *testing.T) {
	entries := []usage.Entry{{ID: "amp", Project: "amp", ProjectPath: "Amp"}}
	(&Scanner{}).resolveProjects(entries)
	if entries[0].Project != "amp" || entries[0].ProjectPath != "Amp" {
		t.Fatalf("identity = %q %q, want amp/Amp unchanged", entries[0].Project, entries[0].ProjectPath)
	}
}

type fakeProvider struct {
	provider usage.Provider
	entries  []usage.Entry
	paths    []string
}

func (p fakeProvider) Provider() usage.Provider {
	return p.provider
}

func (p *fakeProvider) WithPaths(paths []string) usageprovider.Provider {
	p.paths = append([]string{}, paths...)
	return p
}

func (p *fakeProvider) Entries() ([]usage.Entry, error) {
	return p.entries, nil
}

// cursorProvider reads a table that has grown to `rows` rows, from wherever
// its cursor says the last scan stopped.
type cursorProvider struct {
	rows    int64
	fail    bool
	cursors usage.RowCursors
	loaded  []usage.RowCursor
}

func (p *cursorProvider) Provider() usage.Provider { return usage.ProviderCopilot }

func (p *cursorProvider) WithRowCursors(cursors usage.RowCursors) usageprovider.Provider {
	p.cursors = cursors
	return p
}

func (p *cursorProvider) Entries() ([]usage.Entry, error) {
	previous, _ := p.cursors.Load("/agent/store.db#calls")
	p.loaded = append(p.loaded, previous)
	p.cursors.Save("/agent/store.db#calls", usage.RowCursor{Position: p.rows, Mark: fmt.Sprintf("row-%d", p.rows)})
	if p.fail {
		// No session: the store refuses a running total like this, which
		// stands in for any insert that fails.
		return []usage.Entry{{Provider: usage.ProviderCopilot}}, nil
	}
	return nil, nil
}

func (p *cursorProvider) ReportsRunningTotals() bool { return p.fail }

// TestScanKeepsTableCursorsBetweenScans proves a provider is handed back the
// cursor it saved — and only if the scan that saved it stored its events.
func TestScanKeepsTableCursorsBetweenScans(t *testing.T) {
	dir := t.TempDir()
	db, err := usagedb.Open(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	provider := &cursorProvider{rows: 4}
	scanner := New(db, provider)
	dirs := map[usage.Provider][]string{usage.ProviderCopilot: {dir}}

	if _, err := scanner.Scan(dirs); err != nil {
		t.Fatal(err)
	}
	provider.rows, provider.fail = 9, true
	if _, err := scanner.Scan(dirs); err == nil {
		t.Fatal("the failing scan reported no error")
	}
	provider.fail = false
	if _, err := scanner.Scan(dirs); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(dirs); err != nil {
		t.Fatal(err)
	}

	want := []usage.RowCursor{
		{},                           // nothing saved yet
		{Position: 4, Mark: "row-4"}, // what the first scan saved
		{Position: 4, Mark: "row-4"}, // the failed scan's cursor was dropped
		{Position: 9, Mark: "row-9"}, // the third scan's was kept
	}
	if len(provider.loaded) != len(want) {
		t.Fatalf("scans = %d, want %d", len(provider.loaded), len(want))
	}
	for i := range want {
		if provider.loaded[i] != want[i] {
			t.Fatalf("scan %d was handed %+v, want %+v", i+1, provider.loaded[i], want[i])
		}
	}
}

// TestScanReadsAJustWrittenFileAgain proves a file is not marked as read
// while it is still fresh from a write: a second write in the same tick of
// the filesystem clock, to a file that does not grow, would otherwise leave
// no trace of itself.
func TestScanReadsAJustWrittenFileAgain(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "state.db")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := usagedb.Open(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	provider := &filteredProvider{file: file}
	scanner := New(db, provider)
	dirs := map[usage.Provider][]string{usage.ProviderHermes: {dir}}
	scan := func() {
		t.Helper()
		if _, err := scanner.Scan(dirs); err != nil {
			t.Fatal(err)
		}
	}

	scan()
	scan()
	quiet := time.Now().Add(-time.Minute)
	if err := os.Chtimes(file, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	scan()
	scan()

	want := []bool{true, true, true, false}
	for i := range want {
		if provider.changed[i] != want[i] {
			t.Fatalf("scan %d: changed = %v, want %v (all: %v)", i+1, provider.changed[i], want[i], provider.changed)
		}
	}
}

// filteredProvider asks the scanner's filter about one file on every scan.
type filteredProvider struct {
	file    string
	filter  usage.FileFilter
	changed []bool
}

func (p *filteredProvider) Provider() usage.Provider { return usage.ProviderHermes }

func (p *filteredProvider) WithFileFilter(filter usage.FileFilter) usageprovider.Provider {
	p.filter = filter
	return p
}

func (p *filteredProvider) Entries() ([]usage.Entry, error) {
	p.changed = append(p.changed, p.filter(p.file))
	return nil, nil
}

func TestWSLDirsAreScannedApartAndTranslated(t *testing.T) {
	groups := groupByRoot([]string{
		`C:\Users\me\.claude`,
		`\\wsl$\Ubuntu\home\me\.claude`,
		`\\wsl$\Debian\root\.claude`,
		`\\WSL$\ubuntu\home\other\.claude`,
	})
	if len(groups) != 3 || groups[0].root != "" || groups[1].root != `\\wsl$\Ubuntu` || len(groups[1].dirs) != 2 || groups[2].root != `\\wsl$\Debian` {
		t.Fatalf("groups = %+v, want this machine, then Ubuntu's two homes, then Debian", groups)
	}

	entry := usage.Entry{
		ProjectPath: "/home/me/repo",
		Entity:      "/home/me/repo/a.go",
		Files:       []usage.FileChange{{Path: "/mnt/c/work/b.go"}},
	}
	hostPaths(&entry, `\\wsl$\Ubuntu`)
	if entry.ProjectPath != `\\wsl$\Ubuntu\home\me\repo` || entry.Entity != `\\wsl$\Ubuntu\home\me\repo\a.go` || entry.Files[0].Path != `C:\work\b.go` {
		t.Fatalf("entry = %+v, want Windows paths", entry)
	}
}

// wslFailProvider fails whenever it is pointed into a WSL distribution, the
// way any provider does when the distribution stops mid-scan.
type wslFailProvider struct{ fakeProvider }

func (p *wslFailProvider) WithPaths(paths []string) usageprovider.Provider {
	return &wslFailProvider{fakeProvider{provider: p.provider, entries: p.entries, paths: append([]string{}, paths...)}}
}

func (p *wslFailProvider) Entries() ([]usage.Entry, error) {
	for _, path := range p.paths {
		if strings.Contains(path, `wsl$`) {
			return nil, errors.New("The network name cannot be found.")
		}
	}
	return p.entries, nil
}

// TestStoppedDistributionDoesNotFailTheScan: Windows' own data is stored and
// the scan reports success when only a distribution's share failed.
func TestStoppedDistributionDoesNotFailTheScan(t *testing.T) {
	dir := t.TempDir()
	db, err := usagedb.Open(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	provider := &wslFailProvider{fakeProvider{provider: usage.ProviderClaude, entries: []usage.Entry{{
		ID: "win-1", Provider: usage.ProviderClaude, SessionID: "s1", Model: "m",
		Timestamp: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC), Usage: usage.TokenUsage{InputTokens: 5},
	}}}}
	result, err := New(db, provider).Scan(map[usage.Provider][]string{
		usage.ProviderClaude: {dir, `\\wsl$\Ubuntu\home\me\.claude`},
	})
	if err != nil {
		t.Fatalf("Scan = %v, want the stopped distribution left for the next scan", err)
	}
	if got := result.Providers[usage.ProviderClaude].EventsInserted; got != 1 {
		t.Fatalf("inserted %d events, want Windows' one", got)
	}

	if _, err := New(db, &wslFailProvider{fakeProvider{provider: usage.ProviderClaude}}).Scan(map[usage.Provider][]string{
		usage.ProviderClaude: {`C:\Users\me\.claude-wsl$`},
	}); err == nil {
		t.Fatal("a failure outside WSL must still fail the scan")
	}
}

// TestSnapshotDatabasesAreReadOncePerInterval: a database read from a copy is
// passed over until its turn comes round again, its log with it, while a
// transcript beside it is read on every scan.
func TestSnapshotDatabasesAreReadOncePerInterval(t *testing.T) {
	dir := t.TempDir()
	database := filepath.Join(dir, "state.vscdb")
	if err := os.WriteFile(database, []byte("SQLite format 3\x00rest"), 0o600); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(transcript, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := usagedb.Open(filepath.Join(dir, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// Both files stay fresh from a write, so nothing but the interval can
	// make the scanner call either unchanged.
	provider := &multiFilterProvider{files: []string{database, database + "-wal", transcript}}
	if err := os.WriteFile(database+"-wal", []byte("log"), 0o600); err != nil {
		t.Fatal(err)
	}
	scanner := New(db, provider)
	scanner.snapshotted = func(path string) bool { return strings.HasPrefix(path, dir) }
	dirs := map[usage.Provider][]string{usage.ProviderHermes: {dir}}
	scan := func() []bool {
		t.Helper()
		if _, err := scanner.Scan(dirs); err != nil {
			t.Fatal(err)
		}
		return provider.changed
	}

	if got := scan(); !got[0] || !got[1] || !got[2] {
		t.Fatalf("first scan: changed = %v, want everything read", got)
	}
	if got := scan(); got[0] || got[1] || !got[2] {
		t.Fatalf("second scan: changed = %v, want the database and its log passed over, the transcript read", got)
	}
	scanner.snapshotEvery = 0
	if got := scan(); !got[0] || !got[1] || !got[2] {
		t.Fatalf("scan after the interval: changed = %v, want everything read", got)
	}

	scanner.snapshotEvery = snapshotInterval
	scanner.snapshotted = func(string) bool { return false }
	if got := scan(); !got[0] || !got[1] {
		t.Fatalf("a database read in place: changed = %v, want it never held back", got)
	}
}

// multiFilterProvider asks the scanner's filter about several files a scan.
type multiFilterProvider struct {
	files   []string
	filter  usage.FileFilter
	changed []bool
}

func (p *multiFilterProvider) Provider() usage.Provider { return usage.ProviderHermes }

func (p *multiFilterProvider) WithFileFilter(filter usage.FileFilter) usageprovider.Provider {
	p.filter = filter
	return p
}

func (p *multiFilterProvider) Entries() ([]usage.Entry, error) {
	p.changed = p.changed[:0]
	for _, file := range p.files {
		p.changed = append(p.changed, p.filter(file))
	}
	return nil, nil
}
