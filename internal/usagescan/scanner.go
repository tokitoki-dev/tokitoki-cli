package usagescan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agentdb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/project"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/amp"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/antigravity"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/claude"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/codebuff"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/codex"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/copilot"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/cursor"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/droid"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/gemini"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/goose"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/hermes"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/kilo"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/kimi"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/openclaw"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/opencode"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/pi"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/qwen"
	"github.com/tokitoki-dev/tokitoki-cli/internal/provider/workbuddy"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageprovider"
	"github.com/tokitoki-dev/tokitoki-cli/internal/wsl"
)

type Scanner struct {
	db            *usagedb.DB
	providers     map[usage.Provider]usageprovider.Provider
	providerOrder []usage.Provider

	// Logger receives warnings about project identity files that exist but
	// cannot be read. Nil discards them.
	Logger *slog.Logger

	// snapshotted and snapshotEvery are agentdb.ReadsSnapshot and
	// snapshotInterval; fields so tests can stand in.
	snapshotted   func(path string) bool
	snapshotEvery time.Duration
}

// snapshotInterval is the least time between two reads of one database that
// is read from a copy (see agentdb.OpenSQLite). An agent left running writes
// to its database all the time, so every scan finds it changed, and every
// read copies the whole file out of the distribution to pick up a few rows.
// Reading it this often at most costs nothing but minutes: a database passed
// over keeps its recorded state and its cursors, and the next read that is
// due takes everything written since.
const snapshotInterval = 10 * time.Minute

// snapshotKeyPrefix starts the meta keys that hold when each such database
// was last read.
const snapshotKeyPrefix = "wsl-snapshot:"

// Result describes how many usage events were processed for each provider.
type Result struct {
	Providers map[usage.Provider]ProviderResult `json:"providers,omitempty"`
}

// ProviderResult describes the entries loaded and inserted for one provider.
type ProviderResult struct {
	EventsParsed   int `json:"events_parsed"`
	EventsInserted int `json:"events_inserted"`
}

// DefaultProviders returns the built-in usage providers.
func DefaultProviders() []usageprovider.Provider {
	return []usageprovider.Provider{
		claude.Provider{},
		codex.Provider{},
		copilot.Provider{},
		gemini.Provider{},
		kimi.Provider{},
		qwen.Provider{},
		openclaw.Provider{},
		pi.Provider{},
		amp.Provider{},
		droid.Provider{},
		kilo.Provider{},
		hermes.Provider{},
		codebuff.Provider{},
		opencode.Provider{},
		goose.Provider{},
		workbuddy.Provider{},
		antigravity.Provider{},
		cursor.Provider{},
	}
}

// New creates a scanner. When providers is empty, the built-in providers are
// used. Tests and new agent integrations can pass custom providers directly.
func New(db *usagedb.DB, providers ...usageprovider.Provider) *Scanner {
	if len(providers) == 0 {
		providers = DefaultProviders()
	}
	scanner := &Scanner{
		db:            db,
		providers:     make(map[usage.Provider]usageprovider.Provider, len(providers)),
		snapshotted:   agentdb.ReadsSnapshot,
		snapshotEvery: snapshotInterval,
	}
	for _, provider := range providers {
		scanner.registerProvider(provider)
	}
	return scanner
}

// Scan loads entries from the selected provider data roots.
func (s *Scanner) Scan(providerDirs map[usage.Provider][]string) (Result, error) {
	var result Result
	var errs []error

	// Stat snapshots of files already ingested. On error scan everything:
	// re-parsing is wasted work, skipping is lost data.
	scanned, err := s.db.ScannedFiles()
	if err != nil {
		scanned = nil
		if s.Logger != nil {
			s.Logger.Warn("scanned file states unavailable, scanning all files", "error", err)
		}
	}

	for _, providerID := range s.scanOrder(providerDirs) {
		dirs := filterPaths(providerDirs[providerID])
		if len(dirs) == 0 {
			continue
		}
		provider, ok := s.providers[providerID]
		if !ok {
			errs = append(errs, fmt.Errorf("no usage provider registered for %q", providerID))
			continue
		}
		for _, group := range groupByRoot(dirs) {
			providerResult, err := s.scanProvider(provider, group.dirs, group.root, scanned)
			result.addProviderResult(providerID, providerResult)
			if err != nil && group.root != "" {
				// A distribution can stop between listing and reading, and its
				// share then vanishes mid-scan. That is the distribution's
				// state, not a fault of this run: what was read is kept, the
				// rest waits for the next scan that finds it running, and
				// Windows' own data still goes up now.
				s.log(slog.LevelWarn, "WSL scan incomplete", "provider", string(providerID), "distro", group.root, "error", err)
				continue
			}
			if err != nil {
				errs = append(errs, err)
				// Logged here, where the provider is still known. The caller
				// gets these joined with whatever else went wrong in the run,
				// and a joined error names nobody.
				s.log(slog.LevelError, "provider scan failed", "provider", string(providerID), "error", err)
			}
		}
	}

	s.logResult(result)
	return result, errors.Join(errs...)
}

func (s *Scanner) log(level slog.Level, message string, args ...any) {
	if s.Logger != nil {
		s.Logger.Log(context.Background(), level, message, args...)
	}
}

// logResult records what the scan found. Parsed and inserted are both kept
// because their gap is the interesting part: events parsed and not inserted
// were already queued, which is every steady-state scan, while a scan that
// parses nothing week after week from a tool the user runs daily is a parser
// the tool's format has moved away from — a failure with no error to log.
func (s *Scanner) logResult(result Result) {
	parsed, inserted := 0, 0
	queued := make([]any, 0, len(result.Providers))
	for provider, r := range result.Providers {
		parsed += r.EventsParsed
		inserted += r.EventsInserted
		if r.EventsInserted > 0 {
			queued = append(queued, slog.Int(string(provider), r.EventsInserted))
		}
	}
	level := slog.LevelDebug
	if inserted > 0 {
		level = slog.LevelInfo
	}
	s.log(level, "scan finished", "parsed", parsed, "inserted", inserted, slog.Group("queued", queued...))
}

func (s *Scanner) scanProvider(provider usageprovider.Provider, paths []string, root string, scanned map[string]usagedb.FileState) (ProviderResult, error) {
	var result ProviderResult
	configured := providerWithPaths(provider, paths)
	if streamer, ok := configured.(streamProvider); ok {
		return s.scanStreaming(provider.Provider(), streamer, root, scanned)
	}
	pending := make(map[string]usagedb.FileState)
	started := time.Now()
	if filterable, ok := configured.(filterConfiguredProvider); ok && scanned != nil {
		due := make(map[string]bool)
		configured = filterable.WithFileFilter(func(path string) bool {
			info, err := os.Stat(path)
			if err != nil || info.IsDir() {
				return true
			}
			state := usagedb.FileState{Size: info.Size(), MtimeNS: info.ModTime().UnixNano()}
			if previous, ok := scanned[path]; ok && unchanged(previous, state) {
				return false
			}
			// Passed over before its state is recorded, so it is still
			// changed the next time it is asked about.
			if !s.snapshotDue(path, due) {
				return false
			}
			if settled(info.ModTime(), started) {
				pending[path] = state
			}
			return true
		})
	}
	if seekable, ok := configured.(cursorConfiguredProvider); ok && scanned != nil {
		configured = seekable.WithRowCursors(tableCursors{scanned: scanned, pending: pending})
	}
	entries, err := configured.Entries()
	unreadable, partial := usage.AsUnreadable(err)
	if err != nil && !partial {
		return result, err
	}
	if partial {
		s.passOver(provider.Provider(), unreadable, pending)
	}
	s.prepare(entries, root)
	insert := s.db.InsertEvents
	if totals, ok := configured.(totalsProvider); ok && totals.ReportsRunningTotals() {
		insert = s.db.InsertGrowth
	}
	inserted, err := insert(entries)
	if err != nil {
		return result, err
	}
	// The stat snapshots were taken before parsing, so a write that lands
	// mid-scan still changes the stored state and forces a re-scan. The table
	// cursors ride along in the same write: a cursor that moved without its
	// events being stored would skip them for good.
	if err := s.db.UpsertScannedFiles(pending); err != nil {
		return result, err
	}
	result.EventsParsed = len(entries)
	result.EventsInserted = inserted
	return result, nil
}

// unchanged reports whether a file's current stat matches the one recorded
// when it was last scanned, meaning it holds nothing new.
//
// Only size and mtime are compared. Offset is where the last pass stopped
// reading, not a property of the file, and a file that ended mid-line has an
// offset behind its size while still being unchanged.
func unchanged(previous, current usagedb.FileState) bool {
	return previous.Size == current.Size && previous.MtimeNS == current.MtimeNS
}

// snapshotDue reports whether a changed file may be read now. Every file may
// but a database read from a copy, which is read once per snapshotEvery.
//
// A database is asked about twice in one scan, as itself and as its
// write-ahead log (agentdb.SQLiteChanged). Both get the one answer, kept in
// decided: the first question claims the turn, and asking again would find it
// taken.
func (s *Scanner) snapshotDue(path string, decided map[string]bool) bool {
	database := strings.TrimSuffix(path, "-wal")
	if !s.snapshotted(database) {
		return true
	}
	if due, ok := decided[database]; ok {
		return due
	}
	// Agents inside a distribution keep transcripts there too. Those are read
	// in place from where the last read stopped, and are never held back.
	if database == path && !agentdb.IsSQLiteFile(path) {
		return true
	}
	due, err := s.db.Due(snapshotKeyPrefix+database, s.snapshotEvery)
	if err != nil {
		// Reading too often is wasted work; not reading is lost data.
		due = true
	}
	decided[database] = due
	return due
}

// unsettledFor is how long after a file's last write its size and mtime are
// not yet taken as the measure of what it holds.
const unsettledFor = 2 * time.Second

// settled reports whether a file's stat can be recorded as "read up to
// here". Size and mtime tell one state of a file from the next only when a
// write changes one of them, and that is not a given: a database rewrites a
// page without growing, and a filesystem stamps mtime on a clock that ticks —
// every few milliseconds here, every second or two elsewhere. A write that
// lands in the same tick as the one before it, after the scan has read the
// file, leaves the stat exactly as recorded and would never be seen.
//
// So the stat of a file written within the last couple of seconds is not
// recorded at all. The next scan finds the file changed whatever happened to
// it, reads it again, and records it once it has been quiet long enough for
// any further write to show.
func settled(modified, scanStarted time.Time) bool {
	return scanStarted.Sub(modified) >= unsettledFor
}

// fullyConsumed reports whether the recorded offset reached the end of the
// recorded size.
//
// A file can be unchanged and still hold unread bytes: a trailing partial line
// leaves the offset short, and so would any state written by a version that
// stat'd a file after parsing it. Treating "unchanged" alone as "nothing to
// do" would skip those bytes for as long as the file stays quiet — which for a
// finished session transcript is forever.
func fullyConsumed(state usagedb.FileState) bool {
	return state.Offset >= state.Size
}

// scanStreaming ingests a provider one source file at a time, committing each
// file's events and then recording where parsing stopped.
//
// The order within a file is what makes an interrupted scan safe: events are
// stored first, and only then does the file's offset advance. A crash between
// the two costs a re-parse of one file, which is wasted work. The reverse
// order would record progress over events that were never stored, and that is
// lost data — see UpsertScannedFiles.
func (s *Scanner) scanStreaming(providerID usage.Provider, streamer streamProvider, root string, scanned map[string]usagedb.FileState) (ProviderResult, error) {
	var result ProviderResult

	// A file whose stat is unchanged holds nothing new. Skipping it here is
	// what keeps a steady-state scan proportional to what was just written
	// rather than to the whole history on disk.
	if filterable, ok := streamer.(filterConfiguredProvider); ok && scanned != nil {
		if restreamed, ok := filterable.WithFileFilter(func(path string) bool {
			state, seen := scanned[path]
			if !seen {
				return true
			}
			info, err := os.Stat(path)
			if err != nil || info.IsDir() {
				return true
			}
			if !unchanged(state, usagedb.FileState{Size: info.Size(), MtimeNS: info.ModTime().UnixNano()}) {
				return true
			}
			// Unchanged, but the last pass stopped short of the end. Those
			// bytes are still unread and this is the only thing that will
			// come back for them.
			return !fullyConsumed(state)
		}).(streamProvider); ok {
			streamer = restreamed
		}
	}

	// Stats taken when each file was handed to the parser. Recording the size
	// as it was *before* parsing is what makes an append during the parse
	// safe: stat'ing afterwards would pair a size that already counts the new
	// bytes with an offset that stops short of them, so the next scan would
	// see an unchanged size, skip the file, and lose everything written while
	// it was being read.
	seenAt := make(map[string]usagedb.FileState)

	resume := func(path string) int64 {
		info, err := os.Stat(path)
		if err == nil {
			seenAt[path] = usagedb.FileState{Size: info.Size(), MtimeNS: info.ModTime().UnixNano()}
		}
		state, ok := scanned[path]
		if !ok || err != nil {
			return 0
		}
		// A file shorter than where we stopped was truncated or replaced, so
		// the stored offset points into content that no longer exists. The
		// only safe reading is from the beginning.
		if info.Size() < state.Offset {
			return 0
		}
		return state.Offset
	}

	emit := func(path string, entries []usage.Entry, offset int64) error {
		s.prepare(entries, root)
		inserted, err := s.db.InsertEvents(entries)
		if err != nil {
			return err
		}
		result.EventsParsed += len(entries)
		result.EventsInserted += inserted

		state, ok := seenAt[path]
		if !ok {
			// Without a stat there is no honest state to record. Leaving the
			// previous one alone re-parses this file next time, which is the
			// harmless outcome.
			return nil
		}
		state.Offset = offset
		return s.db.UpsertScannedFiles(map[string]usagedb.FileState{path: state})
	}

	err := streamer.StreamEntries(resume, emit)
	if unreadable, partial := usage.AsUnreadable(err); partial {
		// Their offsets were never moved, so nothing is left to forget.
		s.passOver(providerID, unreadable, nil)
		return result, nil
	}
	return result, err
}

// passOver logs the files a provider could not read and forgets what was
// noted about them this scan, so the next scan reads them again — the
// permission fixed, the disk back — rather than taking them for read.
// A database's state is its file's, its write-ahead log's and its tables'
// cursors, and all of them go.
func (s *Scanner) passOver(provider usage.Provider, unreadable *usage.UnreadableFiles, pending map[string]usagedb.FileState) {
	unreadable.Each(func(path string, err error) {
		s.log(slog.LevelWarn, "source file skipped", "provider", string(provider), "path", path, "error", err)
		if pending == nil {
			return
		}
		delete(pending, path)
		delete(pending, path+"-wal")
		for key := range pending {
			if strings.HasPrefix(key, path+"#") {
				delete(pending, key)
			}
		}
	})
}

// resolveProjects replaces each entry's project with the one project.Resolve
// decides, and its branch with the one the checkout was on when the event
// happened. What a provider put there — an agent's working directory and its
// folder name — is only the input: an agent that cd'd into src/ is still
// working in the repository around it.
//
// It runs after providers have built their event IDs, so a project decided
// differently never changes an ID and never re-uploads an event.
// prepare finishes what a provider read before it is queued: what kind of
// activity it is, and which project it belongs to. Everything a provider reads
// is an agent's log, so this is where an event becomes "ai" — stated here,
// once, rather than assumed by the server of any event that names no type.
// It runs after providers have built their event IDs, and no ID includes
// either field, so neither can re-upload an event.
//
// root is the WSL distribution share the entries were read from, or empty.
// An agent there recorded Linux paths, which are made paths this machine can
// open before anything looks for the repository they are in.
func (s *Scanner) prepare(entries []usage.Entry, root string) {
	for i := range entries {
		entries[i].SourceType = usage.SourceTypeAI
		if root != "" {
			hostPaths(&entries[i], root)
		}
	}
	s.resolveProjects(entries)
}

// hostPaths turns the paths an agent inside WSL recorded into Windows paths.
func hostPaths(entry *usage.Entry, root string) {
	entry.ProjectPath = wsl.HostPath(root, entry.ProjectPath)
	entry.Entity = wsl.HostPath(root, entry.Entity)
	for i := range entry.Files {
		entry.Files[i].Path = wsl.HostPath(root, entry.Files[i].Path)
	}
}

// rootGroup is the dirs of one provider that lie in one place: this machine
// (root empty) or one WSL distribution.
type rootGroup struct {
	root string
	dirs []string
}

// groupByRoot splits a provider's dirs by the WSL distribution they lie in,
// keeping the order they were given in. Each group is scanned on its own so
// its entries are translated against the one distribution they came from.
func groupByRoot(dirs []string) []rootGroup {
	var groups []rootGroup
	index := make(map[string]int)
	for _, dir := range dirs {
		root, _ := wsl.Root(dir)
		key := strings.ToLower(root)
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, rootGroup{root: root})
		}
		groups[i].dirs = append(groups[i].dirs, dir)
	}
	return groups
}

func (s *Scanner) resolveProjects(entries []usage.Entry) {
	type cacheKey struct {
		entityDir   string
		projectPath string
		project     string
	}
	cache := make(map[cacheKey]project.Result)

	for i := range entries {
		// A provider's name is only ever its folder's name or its own label,
		// never a choice to defend: it is the last resort.
		input := project.Input{
			Entity:      entries[i].Entity,
			ProjectPath: entries[i].ProjectPath,
			Fallback:    entries[i].Project,
		}
		// Resolve only looks at an entity's folder, so events about sibling
		// files share one lookup.
		key := cacheKey{
			entityDir:   entityDir(input.Entity),
			projectPath: strings.TrimSpace(input.ProjectPath),
			project:     strings.TrimSpace(input.Fallback),
		}
		resolved, ok := cache[key]
		if !ok {
			var err error
			resolved, err = project.Resolve(input)
			// An unreadable .tokitoki is skipped, never fatal: a stray broken
			// file somewhere on disk must not stop usage from flowing. Cached
			// with the rest, it is reported once per batch, not per event.
			if err != nil && s.Logger != nil {
				s.Logger.Warn("project identity file ignored", "error", err)
			}
			cache[key] = resolved
		}
		entries[i].Project = resolved.Project
		entries[i].ProjectPath = resolved.ProjectPath
		entries[i].Branch = resolved.Branches.At(entries[i].Timestamp)
		entries[i].GitRemote = resolved.GitRemote
	}
}

func entityDir(entity string) string {
	entity = strings.TrimSpace(entity)
	if entity == "" || !filepath.IsAbs(entity) {
		return ""
	}
	return filepath.Dir(filepath.Clean(entity))
}

type pathConfiguredProvider interface {
	WithPaths(paths []string) usageprovider.Provider
}

// streamProvider is implemented by providers whose sources are append-only
// files that can be parsed one at a time and resumed mid-file. The scanner
// commits each file's events as they arrive instead of holding an entire
// provider's history in memory and writing it once at the end.
//
// It is deliberately optional. A provider whose events come from a SQLite
// database, or one that must join across sources before it knows anything,
// has no per-file boundary to commit on and keeps using Entries().
type streamProvider interface {
	// StreamEntries parses each source file and calls emit once per file with
	// that file's entries and the offset to resume from next time. Providers
	// pass the resume offset from resume(path) to their reader.
	//
	// emit returning an error aborts the scan: it means the events could not
	// be stored, and continuing would advance past data that was never saved.
	StreamEntries(resume func(path string) int64, emit func(path string, entries []usage.Entry, offset int64) error) error
}

// totalsProvider is implemented by providers whose source keeps one running
// total per session, rewritten as the session grows, instead of one record per
// API call. Their entries are those totals, which the store turns into the
// growth between reads (usagedb.InsertGrowth); stored as they are, a session
// read twice while it grows would be counted twice.
type totalsProvider interface {
	ReportsRunningTotals() bool
}

// filterConfiguredProvider is implemented by providers that can skip source
// files the filter rejects. Providers without it are always fully scanned.
type filterConfiguredProvider interface {
	WithFileFilter(filter usage.FileFilter) usageprovider.Provider
}

// cursorConfiguredProvider is implemented by providers that read a database
// and can pick a table up where the previous scan left it. Providers without
// it read their databases whole.
type cursorConfiguredProvider interface {
	WithRowCursors(cursors usage.RowCursors) usageprovider.Provider
}

// tableCursors keeps table cursors in the scanned-files state, one row per
// table next to the rows of the files: a table's row has the cursor where a
// file's has its read offset, and no size or mtime of its own — the database
// file and its write-ahead log have rows for those.
type tableCursors struct {
	scanned map[string]usagedb.FileState
	pending map[string]usagedb.FileState
}

func (c tableCursors) Load(key string) (usage.RowCursor, bool) {
	state, ok := c.scanned[key]
	if !ok {
		return usage.RowCursor{}, false
	}
	return usage.RowCursor{Position: state.Offset, Mark: state.Mark}, true
}

func (c tableCursors) Save(key string, cursor usage.RowCursor) {
	c.pending[key] = usagedb.FileState{Offset: cursor.Position, Mark: cursor.Mark}
}

func providerWithPaths(provider usageprovider.Provider, paths []string) usageprovider.Provider {
	configured, ok := provider.(pathConfiguredProvider)
	if !ok {
		return provider
	}
	return configured.WithPaths(paths)
}

func (s *Scanner) registerProvider(provider usageprovider.Provider) {
	if provider == nil {
		return
	}
	providerID := provider.Provider()
	if _, exists := s.providers[providerID]; !exists {
		s.providerOrder = append(s.providerOrder, providerID)
	}
	s.providers[providerID] = provider
}

func (s *Scanner) scanOrder(providerDirs map[usage.Provider][]string) []usage.Provider {
	seen := make(map[usage.Provider]bool, len(providerDirs))
	order := make([]usage.Provider, 0, len(providerDirs))
	for _, providerID := range s.providerOrder {
		if len(filterPaths(providerDirs[providerID])) == 0 {
			continue
		}
		seen[providerID] = true
		order = append(order, providerID)
	}

	unknown := make([]usage.Provider, 0)
	for providerID, dirs := range providerDirs {
		if seen[providerID] || len(filterPaths(dirs)) == 0 {
			continue
		}
		unknown = append(unknown, providerID)
	}
	sort.Slice(unknown, func(i, j int) bool {
		return unknown[i] < unknown[j]
	})
	return append(order, unknown...)
}

func (r *Result) addProviderResult(provider usage.Provider, result ProviderResult) {
	if r.Providers == nil {
		r.Providers = make(map[usage.Provider]ProviderResult)
	}
	total := r.Providers[provider]
	total.EventsParsed += result.EventsParsed
	total.EventsInserted += result.EventsInserted
	r.Providers[provider] = total
}

func filterPaths(paths []string) []string {
	filtered := make([]string, 0, len(paths))
	for _, path := range paths {
		if path != "" {
			filtered = append(filtered, path)
		}
	}
	return filtered
}
