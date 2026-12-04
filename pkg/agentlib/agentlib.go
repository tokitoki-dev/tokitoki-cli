// Package agentlib exposes Tokitoki's local usage sync engine for native
// front-ends.
package agentlib

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agent"
	"github.com/tokitoki-dev/tokitoki-cli/internal/cli"
	"github.com/tokitoki-dev/tokitoki-cli/internal/config"
	"github.com/tokitoki-dev/tokitoki-cli/internal/deviceauth"
	"github.com/tokitoki-dev/tokitoki-cli/internal/langdetect"
	"github.com/tokitoki-dev/tokitoki-cli/internal/project"
	"github.com/tokitoki-dev/tokitoki-cli/internal/statusbar"
	"github.com/tokitoki-dev/tokitoki-cli/internal/store"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagescan"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageupload"
)

const (
	// DefaultUploadTimeout is the maximum duration for one scan and upload run.
	DefaultUploadTimeout = 2 * time.Minute

	// DefaultLockTimeout is the maximum duration to wait for another Tokitoki
	// command to release the shared local data lock.
	DefaultLockTimeout = DefaultUploadTimeout + 10*time.Second
)

// Provider identifies a local AI usage source.
type Provider string

const (
	// ProviderClaude identifies Claude usage files.
	ProviderClaude Provider = "claude"

	// ProviderCodex identifies Codex usage files.
	ProviderCodex Provider = "codex"

	// ProviderCopilot identifies GitHub Copilot CLI usage files.
	ProviderCopilot Provider = "copilot"

	// ProviderGemini identifies Gemini CLI usage files.
	ProviderGemini Provider = "gemini"

	// ProviderKimi identifies Kimi usage files.
	ProviderKimi Provider = "kimi"

	// ProviderQwen identifies Qwen usage files.
	ProviderQwen Provider = "qwen"

	// ProviderOpenClaw identifies OpenClaw usage files.
	ProviderOpenClaw Provider = "openclaw"

	// ProviderPi identifies pi-agent usage files.
	ProviderPi Provider = "pi"

	// ProviderAmp identifies Amp usage files.
	ProviderAmp Provider = "amp"

	// ProviderDroid identifies Droid usage files.
	ProviderDroid Provider = "droid"

	// ProviderKilo identifies Kilo usage files.
	ProviderKilo Provider = "kilo"

	// ProviderHermes identifies Hermes Agent usage files.
	ProviderHermes Provider = "hermes"

	// ProviderCodebuff identifies Codebuff usage files.
	ProviderCodebuff Provider = "codebuff"

	// ProviderOpenCode identifies OpenCode usage files.
	ProviderOpenCode Provider = "opencode"

	// ProviderGoose identifies Goose usage files.
	ProviderGoose Provider = "goose"

	// ProviderWorkbuddy identifies WorkBuddy usage files.
	ProviderWorkbuddy Provider = "workbuddy"

	// ProviderAntigravity identifies Google Antigravity conversations: the
	// desktop app, the IDE and the CLI.
	ProviderAntigravity Provider = "antigravity"

	// ProviderCursor identifies the Cursor desktop app's conversations. The
	// app is sold as Grok Build since late 2026 and keeps its data where
	// Cursor did.
	ProviderCursor Provider = "cursor"
)

var (
	// ErrMissingAPIKey is returned when the shared data directory does not have
	// a configured API key. It aliases the inner package's sentinel so a key
	// error raised anywhere in the stack compares equal here.
	ErrMissingAPIKey = cli.ErrNoAPIKey

	// ErrNoScanDirectories is returned when a sync call has no provider
	// directory to scan.
	ErrNoScanDirectories = errors.New("nothing to scan; pass at least one provider directory")
)

// Options configures a Client.
type Options struct {
	// DataDir is the directory used for shared agent state. When empty, the
	// default is ~/.tokitoki.
	DataDir string

	// LockTimeout controls how long calls that mutate shared state wait for the
	// local data lock. When zero, DefaultLockTimeout is used.
	LockTimeout time.Duration

	// Logger receives warnings from lower-level agent components. When nil,
	// logs are discarded.
	Logger *slog.Logger
}

// SyncOptions selects provider data directories for one sync run.
type SyncOptions struct {
	// ProviderDirs selects data directories by provider. This is the extension
	// point for new local AI agents.
	ProviderDirs map[Provider][]string
}

// Heartbeat describes one activity sample: an editor working on a file
// (SourceType ide, the default) or an app in front (SourceType app).
type Heartbeat struct {
	// SourceType is usage.SourceTypeIDE — the default, and all an editor
	// plugin ever sends — or usage.SourceTypeApp.
	SourceType string
	// Provider is what produced the heartbeat and Client the name a person
	// sees: an editor's id and display name, or an app's bundle id and name.
	// Editor sets both at once, which is what every editor plugin sends;
	// Provider or Client, when given, wins over it.
	Provider string
	Client   string
	Editor   string
	// Category is what the time went to: an editor's activity (coding when
	// empty, debugging, …), or the category an app declares for itself
	// (LSApplicationCategoryType), reported as is.
	Category string
	// Plugin is who reported the heartbeat, after what it came from:
	// "<host>/<host version> <plugin>/<plugin version>" — "Visual Studio
	// Code/1.105.0 tokitoki-vscode/0.4.2", "Slack/4.41.105
	// tokitoki-macos/0.1.9". The host's version becomes the event's
	// ProviderVersion; a string shaped otherwise gives none.
	Plugin    string
	Timestamp time.Time

	// The rest describe a file, and only an editor heartbeat has one. An app
	// heartbeat leaves them empty: what is open inside an app takes a
	// permission its client does not ask for.

	// Entity is the file; required for an editor heartbeat.
	Entity string
	// ProjectPath is the editor's root folder. SendHeartbeat files the event
	// under the project internal/project decides from it and Entity — the
	// same one AI agents working there are filed under.
	ProjectPath string
	// Project is a name the editor insists on, overriding that decision.
	//
	// Deprecated: only editor plugins released before the CLI named projects
	// from repositories send it; current ones leave it empty. Delete it with
	// project.Input.Project.
	Project        string
	Language       string
	Branch         string
	IsWrite        bool
	LineNumber     int
	CursorPosition int
	LinesInFile    int
	// Lines the user typed and deleted in this file since its previous
	// heartbeat. The server files every line on an IDE heartbeat as human
	// work, so the editor must count only what a person typed — see the
	// VS Code extension's lineChanges.ts. Negative values are treated as 0.
	LinesAdded   int
	LinesRemoved int
}

// Client provides local settings and usage sync operations for native clients.
type Client struct {
	dataDir     string
	lockTimeout time.Duration
	logger      *slog.Logger
}

// New creates a Client and ensures its data directory exists.
func New(options Options) (*Client, error) {
	dataDir := options.DataDir
	var err error
	if dataDir == "" {
		dataDir, err = store.InitializeDataDir()
	} else {
		err = os.MkdirAll(dataDir, 0o700)
	}
	if err != nil {
		return nil, err
	}

	lockTimeout := options.LockTimeout
	if lockTimeout <= 0 {
		lockTimeout = DefaultLockTimeout
	}

	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	return &Client{
		dataDir:     dataDir,
		lockTimeout: lockTimeout,
		logger:      logger,
	}, nil
}

// DataDir returns the directory used for shared agent state.
func (c *Client) DataDir() string {
	return c.dataDir
}

// SetAPIKey saves apiKey in the shared local agent store.
func (c *Client) SetAPIKey(apiKey string) error {
	return c.withDataLock(func() error {
		fileStore, err := store.Open(c.dataDir)
		if err != nil {
			return err
		}
		return agent.New(fileStore, c.logger).SaveAPIKey(apiKey)
	})
}

// SetHostname stores the label this machine's uploads carry. Empty removes
// the override so the system hostname is used again.
func (c *Client) SetHostname(hostname string) error {
	return c.withDataLock(func() error {
		fileStore, err := store.Open(c.dataDir)
		if err != nil {
			return err
		}
		return agent.New(fileStore, c.logger).SaveHostname(hostname)
	})
}

// Hostname returns the label this machine's uploads carry, every override
// applied — the name the dashboard will show.
func (c *Client) Hostname() (string, error) {
	fileStore, err := store.Open(c.dataDir)
	if err != nil {
		return "", err
	}
	settings, err := agent.New(fileStore, c.logger).Settings()
	if err != nil {
		return "", err
	}
	return usageupload.DeviceName(settings), nil
}

// GetAPIKey returns the configured API key.
func (c *Client) GetAPIKey() (string, error) {
	fileStore, err := store.Open(c.dataDir)
	if err != nil {
		return "", err
	}
	settings, err := agent.New(fileStore, c.logger).Settings()
	if err != nil {
		return "", err
	}
	if settings.APIKey == "" {
		return "", ErrMissingAPIKey
	}
	return settings.APIKey, nil
}

// BaseURL returns the Tokitoki server every subsystem talks to — usage
// uploads, update checks, and the web dashboard alike. Front-ends open it
// when they need a plain link to the server (for example as the fallback
// when DashboardURL cannot mint a signed login link).
func BaseURL() string {
	return usageupload.BaseURL()
}

// DashboardURL exchanges the stored API key for a one-time browser login URL.
// Opening it signs the user straight into their web dashboard — no password.
func (c *Client) DashboardURL(ctx context.Context) (string, error) {
	apiKey, err := c.GetAPIKey()
	if err != nil {
		return "", err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return deviceauth.DashboardURL(ctx, usageupload.BaseURL(), apiKey)
}

// Today returns today's active time and tokens for the account behind the
// stored key, as the server computes them — the dashboard's rule and clock,
// so every machine with the key shows one number. A successful answer is
// cached; when the server cannot be reached the cached answer comes back
// marked stale rather than an error, so a status bar keeps its last figure
// through an outage the way it keeps queued heartbeats. A rejected key is
// not an outage: that error is returned so the front-end re-prompts.
//
// project, when not empty, adds that project's share of the day to the
// report — the figure a window shows for the folder it has open.
func (c *Client) Today(ctx context.Context, project string) (statusbar.Report, error) {
	apiKey, err := c.GetAPIKey()
	if err != nil {
		return statusbar.Report{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	report, err := statusbar.Fetch(ctx, usageupload.BaseURL(), apiKey, project)
	if errors.Is(err, statusbar.ErrUnauthorized) {
		return statusbar.Report{}, err
	}
	// The cache is a convenience on both sides of this: a database that will
	// not open costs the fallback, never the answer the server just gave.
	usageDB, dbErr := usagedb.Open(store.UsageDBPath(c.dataDir))
	if dbErr != nil {
		c.logger.Warn("today: cache unavailable", "error", dbErr)
		return report, err
	}
	defer usageDB.Close()
	if err == nil {
		if saveErr := statusbar.Save(usageDB, report); saveErr != nil {
			c.logger.Warn("today: cache not written", "error", saveErr)
		}
		return report, nil
	}
	if cached, ok := statusbar.Load(usageDB, project); ok {
		c.logger.Warn("today: serving cached figure", "error", err)
		return cached, nil
	}
	return statusbar.Report{}, err
}

// VerifyAPIKey checks the stored API key against the server. A definite
// answer returns (true, nil) or (false, nil); network or server trouble is
// an error so callers can tell "invalid" apart from "could not check".
func (c *Client) VerifyAPIKey(ctx context.Context) (bool, error) {
	apiKey, err := c.GetAPIKey()
	if err != nil {
		return false, err
	}
	return c.VerifyAPIKeyValue(ctx, apiKey)
}

// VerifyAPIKeyValue checks the given key against the server without touching
// the stored one — front-ends verify a candidate key before saving it. Same
// answer semantics as VerifyAPIKey.
func (c *Client) VerifyAPIKeyValue(ctx context.Context, apiKey string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return deviceauth.VerifyKey(ctx, usageupload.BaseURL(), apiKey)
}

const (
	// syncDrainPoll is how often the upload half re-checks the queue while a
	// scan is still running.
	syncDrainPoll = 250 * time.Millisecond

	// syncDrainMinBatch is how many events must be queued before a drain runs
	// alongside a still-running scan.
	//
	// Without it the drain chases the scan: it sends whatever landed in the
	// last few milliseconds, so a scan producing a trickle of events turns
	// into a request per handful. Waiting for a worthwhile batch trades a
	// little latency — bounded by the scan itself, since the final drain sends
	// everything regardless — for far fewer, fuller requests.
	syncDrainMinBatch = 500
)

// Sync scans selected provider directories and uploads newly discovered
// events. Scanning is local and always runs; without a configured API key the
// events simply stay queued and upload resumes once a key is saved.
//
// The two halves run at the same time. A scan queues each file's events as it
// finishes that file, so the upload half has work to send long before the scan
// is done — on a first run over a large history that is the difference between
// uploading throughout the scan and sitting idle until it ends. They share no
// state but the queue: the scan writes to it, the drain reads from it.
//
// Sync returns only once both halves are finished, because callers are
// one-shot processes that exit when it returns. The drain therefore keeps
// polling until the scan has stopped producing and the queue is empty.
func (c *Client) Sync(ctx context.Context, options SyncOptions) error {
	providerDirs := normalizeProviderDirs(options.ProviderDirs)
	if len(providerDirs) == 0 {
		return ErrNoScanDirectories
	}
	if ctx == nil {
		ctx = context.Background()
	}

	fileStore, err := store.Open(c.dataDir)
	if err != nil {
		return err
	}
	settings, err := agent.New(fileStore, c.logger).Settings()
	if err != nil {
		return err
	}

	usageDB, err := usagedb.Open(store.UsageDBPath(c.dataDir))
	if err != nil {
		return err
	}
	defer usageDB.Close()

	scanner := usagescan.New(usageDB)
	scanner.Logger = c.logger
	app := &cli.App{
		Agent:        agent.New(fileStore, c.logger),
		UsageDB:      usageDB,
		Scanner:      scanner,
		ProviderDirs: providerDirs,
		Out:          io.Discard,
	}

	ingest := func() error {
		err := app.Ingest()
		c.housekeep(usageDB)
		return err
	}

	// Without a key there is nothing to drain into, so the scan runs alone and
	// its events wait in the queue for a run that has one.
	if settings.APIKey == "" {
		c.logger.Debug("skip upload; API key is not configured")
		return c.withDataLock(ingest)
	}

	scanDone := make(chan struct{})
	var scanErr, uploadErr error
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		defer close(scanDone)
		// Ingestion mutates shared local state and runs under the data lock;
		// the drain talks to the network and holds no lock, so a slow upload
		// never makes another process's ingestion wait.
		scanErr = c.withDataLock(ingest)
	}()

	go func() {
		defer wg.Done()
		uploadErr = c.drainUntil(ctx, settings, usageDB, scanDone)
	}()

	wg.Wait()
	return errors.Join(scanErr, uploadErr)
}

// drainUntil uploads queued events until done is closed and the queue has been
// drained after that, or until ctx ends.
//
// The final drain after done matters: the scan's last file is queued moments
// before it finishes, and a drain that stopped at the same instant would leave
// those events for the next run.
func (c *Client) drainUntil(ctx context.Context, settings agent.Settings, usageDB *usagedb.DB, done <-chan struct{}) error {
	for {
		select {
		case <-done:
			// The scan has stopped adding work, so there is nothing left to
			// wait for. This pass sends everything, however little, and its
			// error is the one worth reporting: it is the last chance these
			// events had to go out during this run.
			return usageupload.SyncPending(ctx, settings, usageDB)
		case <-ctx.Done():
			// The run is out of time. The scan's events are queued and a later
			// run sends them, so this is not a failure of the sync.
			return nil
		default:
		}

		// While the scan is still producing, send only once enough has piled
		// up to fill a request. Draining on every tick would chase the scan
		// and spend a round-trip on whatever handful arrived since the last
		// one.
		queued, err := usageDB.PendingCount(time.Now())
		if err != nil {
			return err
		}
		if queued >= syncDrainMinBatch {
			// One batch per pass. Draining to empty here would follow the scan
			// down to its trickle; stopping lets the queue refill.
			//
			// A failure here is not fatal to the run. The scan is still going,
			// and returning would leave it with no uploader at all — including
			// for the final drain, which is where the events actually need to
			// be sent. Uploads retry with backoff, so the next pass tries
			// again and the final drain reports whatever still fails.
			if err := usageupload.SyncPendingBatches(ctx, settings, usageDB, 1); err != nil {
				c.logger.Debug("mid-scan upload failed; will retry", "error", err)
			}
		}

		select {
		case <-done:
			return usageupload.SyncPending(ctx, settings, usageDB)
		case <-ctx.Done():
			return nil
		case <-time.After(syncDrainPoll):
		}
	}
}

// Upload drains queued events to the server without scanning first.
//
// Scanning and uploading share no state but the local queue: a scan writes
// events into it and an upload drains them. Nothing about the drain depends on
// a scan having just run, so a caller that wants the two to proceed at their
// own pace runs Scan and Upload on separate schedules — an upload no longer
// waits for a scan to finish before sending what is already queued, and a slow
// or failing scan cannot hold back events that were queued minutes ago.
//
// A missing API key is not an error here. Events stay queued until a key
// exists, which is the same thing Sync does.
func (c *Client) Upload(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	fileStore, err := store.Open(c.dataDir)
	if err != nil {
		return err
	}
	settings, err := agent.New(fileStore, c.logger).Settings()
	if err != nil {
		return err
	}
	if settings.APIKey == "" {
		c.logger.Debug("skip upload; API key is not configured")
		return nil
	}

	usageDB, err := usagedb.Open(store.UsageDBPath(c.dataDir))
	if err != nil {
		return err
	}
	defer usageDB.Close()

	return usageupload.SyncPending(ctx, settings, usageDB)
}

// Scan ingests provider directories into the local queue without uploading.
// It is the other half of Sync, for callers running the two on separate
// schedules.
func (c *Client) Scan(options SyncOptions) error {
	providerDirs := normalizeProviderDirs(options.ProviderDirs)
	if len(providerDirs) == 0 {
		return ErrNoScanDirectories
	}

	usageDB, err := usagedb.Open(store.UsageDBPath(c.dataDir))
	if err != nil {
		return err
	}
	defer usageDB.Close()

	scanner := usagescan.New(usageDB)
	scanner.Logger = c.logger
	app := &cli.App{
		UsageDB:      usageDB,
		Scanner:      scanner,
		ProviderDirs: providerDirs,
		Out:          io.Discard,
	}
	return c.withDataLock(func() error {
		err := app.Ingest()
		c.housekeep(usageDB)
		return err
	})
}

const (
	housekeepKey      = "housekeep"
	housekeepInterval = 24 * time.Hour
)

// housekeep keeps the data directory from growing without bound: once a day
// it drops events older than the retention period, gives the space they held
// back to the disk, and removes files an older binary left behind. It rides
// on the scan because every front-end runs one, and under the scan's data
// lock so no other process is ingesting meanwhile.
//
// Nothing here can fail a sync. A step that fails is logged and tried again
// tomorrow — a file held open on Windows, a database another process is
// writing to this second.
func (c *Client) housekeep(usageDB *usagedb.DB) {
	due, err := usageDB.Due(housekeepKey, housekeepInterval)
	if err != nil || !due {
		return
	}
	pruned, err := usageDB.Prune(time.Now().Add(-usagedb.Retention))
	if err != nil {
		c.logger.Warn("housekeeping: prune failed", "error", err)
	}
	compacted, err := usageDB.Compact()
	if err != nil {
		c.logger.Warn("housekeeping: compact failed", "error", err)
	}
	store.RemoveLegacyFiles(c.dataDir)
	c.logger.Info("housekeeping finished", "pruned", pruned, "compacted", compacted)
}

// SendHeartbeat queues one activity sample, editor or app, and attempts upload.
// If the network is unavailable the event stays queued in the shared local
// database and a later heartbeat or normal sync retries it with backoff.
//
// One heartbeat, one key: hash(source type, provider, entity, time, write).
// An app heartbeat has no entity and never writes, so its key is the same
// formula with those two empty, not a second formula.
func (c *Client) SendHeartbeat(ctx context.Context, heartbeat Heartbeat) error {
	sourceType := cmp.Or(strings.TrimSpace(heartbeat.SourceType), usage.SourceTypeIDE)
	provider := cmp.Or(strings.TrimSpace(heartbeat.Provider), strings.TrimSpace(heartbeat.Editor))
	if heartbeat.Timestamp.IsZero() {
		heartbeat.Timestamp = time.Now().UTC()
	}
	timestamp := heartbeat.Timestamp.UTC()

	entry := usage.Entry{
		SourceType: sourceType,
		EventKind:  usage.EventKindHeartbeat,
		Timestamp:  timestamp,
		Date:       timestamp.Format("2006-01-02"),
		OS:         usage.NormalizeOS(runtime.GOOS),
		Client:     cmp.Or(strings.TrimSpace(heartbeat.Client), strings.TrimSpace(heartbeat.Editor)),
		Category:   strings.TrimSpace(heartbeat.Category),
		Raw:        map[string]any{"plugin": strings.TrimSpace(heartbeat.Plugin)},
		// The editor's or the app's own version, never the reporter's.
		ProviderVersion: hostVersion(heartbeat.Plugin),
	}
	switch sourceType {
	case usage.SourceTypeIDE:
		if strings.TrimSpace(heartbeat.Entity) == "" {
			return errors.New("heartbeat entity is required")
		}
		if provider == "" {
			return errors.New("heartbeat editor is required")
		}
		// An editor arrives spelled the way its host spells itself; lower
		// case here, and the server's slug merges the rest.
		entry.Provider = usage.Provider(strings.ToLower(provider))
		c.describeFile(&entry, heartbeat)
	case usage.SourceTypeApp:
		if provider == "" {
			return errors.New("app heartbeat provider is required")
		}
		// A bundle id is already one spelling per app, chosen by its
		// developer: kept as sent, case included.
		entry.Provider = usage.Provider(provider)
		// No project: nothing read without a permission says which project
		// an app was used for, and a guess would only inflate project time.
	default:
		return fmt.Errorf("heartbeat source type %q is neither ide nor app", sourceType)
	}

	// From the event as recorded, never from a flag it does not keep: an
	// app has no write flag, so --write cannot make two of its heartbeats
	// differ in id and nothing else. An editor's is the flag as passed.
	entry.ID = usage.StableID(
		entry.SourceType,
		string(entry.Provider),
		entry.Entity,
		timestamp.Format(time.RFC3339Nano),
		fmt.Sprintf("%t", entry.IsWrite != nil && *entry.IsWrite),
	)
	return c.enqueue(ctx, entry)
}

// describeFile fills in what an editor heartbeat knows by being about a file:
// the project and branch it belongs to — decided the way they are for AI
// agents working in the same folder — its language, the cursor, and the lines
// typed since the last heartbeat.
func (c *Client) describeFile(entry *usage.Entry, heartbeat Heartbeat) {
	// An identity file that cannot be read is skipped and must not cost the
	// heartbeat itself.
	resolved, err := project.Resolve(project.Input{
		Entity:      heartbeat.Entity,
		ProjectPath: heartbeat.ProjectPath,
		Project:     heartbeat.Project,
		Branch:      heartbeat.Branch,
	})
	if err != nil {
		c.logger.Warn("project identity file ignored", "error", err)
	}
	language := heartbeat.Language
	if strings.TrimSpace(language) == "" {
		language = langdetect.FromPath(heartbeat.Entity)
	}
	if entry.Category == "" {
		entry.Category = "coding"
	}

	isWrite := heartbeat.IsWrite
	entry.Entity = strings.TrimSpace(heartbeat.Entity)
	entry.EntityType = "file"
	entry.Project = strings.TrimSpace(resolved.Project)
	entry.ProjectPath = strings.TrimSpace(resolved.ProjectPath)
	entry.Branch = strings.TrimSpace(resolved.Branches.At(heartbeat.Timestamp))
	entry.GitRemote = resolved.GitRemote
	entry.Language = usage.NormalizeLanguage(language)
	entry.IsWrite = &isWrite
	entry.LinesAdded = uint64(max(heartbeat.LinesAdded, 0))
	entry.LinesRemoved = uint64(max(heartbeat.LinesRemoved, 0))
	entry.Raw["line_number"] = heartbeat.LineNumber
	entry.Raw["cursor_position"] = heartbeat.CursorPosition
	entry.Raw["lines_in_file"] = heartbeat.LinesInFile
}

// enqueue persists one event and then drains the queue. The network being
// unavailable leaves the event queued in the shared local database, and a
// later heartbeat or normal sync retries it with backoff.
func (c *Client) enqueue(ctx context.Context, entry usage.Entry) error {
	if ctx == nil {
		ctx = context.Background()
	}

	usageDB, err := usagedb.Open(store.UsageDBPath(c.dataDir))
	if err != nil {
		return err
	}
	defer usageDB.Close()

	// Queue the event under the data lock, then drain without one.
	// The drain can take the whole network timeout; heartbeats from other
	// editors must be able to enqueue while it runs, not wait behind it.
	//
	// Queueing is local work and never depends on the API key: an editor that
	// starts sending heartbeats before the user configures one must not drop
	// them. The key only gates the upload half below.
	var settings agent.Settings
	if err := c.withDataLock(func() error {
		fileStore, err := store.Open(c.dataDir)
		if err != nil {
			return err
		}
		settings, err = agent.New(fileStore, c.logger).Settings()
		if err != nil {
			return err
		}
		_, err = usageDB.InsertEvents([]usage.Entry{entry})
		return err
	}); err != nil {
		return err
	}

	if settings.APIKey == "" {
		c.logger.Debug("skip upload; API key is not configured")
		return nil
	}
	return usageupload.SyncPending(ctx, settings, usageDB)
}

func normalizeProviderDirs(raw map[Provider][]string) map[usage.Provider][]string {
	providerDirs := make(map[usage.Provider][]string, len(raw))
	for provider, dirs := range raw {
		for _, dir := range dirs {
			if dir != "" {
				providerDirs[usage.Provider(provider)] = append(providerDirs[usage.Provider(provider)], dir)
			}
		}
	}
	return providerDirs
}

func (c *Client) withDataLock(fn func() error) error {
	lock, err := store.AcquireDataLock(c.dataDir, c.lockTimeout)
	if err != nil {
		return err
	}
	defer lock.Close()
	return fn()
}

// DefaultDataDir returns the shared Tokitoki data directory.
func DefaultDataDir() (string, error) {
	if err := config.Validate(); err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, config.DataDirName), nil
}

// DefaultProviderDirs returns the built-in provider data directories.
func DefaultProviderDirs() map[Provider][]string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	// The Copilot CLI keeps its data wherever COPILOT_HOME says, when set.
	copilot := []string{filepath.Join(home, ".copilot")}
	if custom := strings.TrimSpace(os.Getenv("COPILOT_HOME")); custom != "" && custom != copilot[0] {
		copilot = append(copilot, custom)
	}
	return map[Provider][]string{
		ProviderClaude:   {filepath.Join(home, ".claude")},
		ProviderCodex:    {filepath.Join(home, ".codex")},
		ProviderCopilot:  copilot,
		ProviderGemini:   {filepath.Join(home, ".gemini", "tmp")},
		ProviderKimi:     {filepath.Join(home, ".kimi"), filepath.Join(home, ".kimi-code")},
		ProviderQwen:     {filepath.Join(home, ".qwen")},
		ProviderOpenClaw: {filepath.Join(home, ".openclaw"), filepath.Join(home, ".clawdbot"), filepath.Join(home, ".moltbot"), filepath.Join(home, ".moldbot")},
		ProviderPi:       {filepath.Join(home, ".pi", "agent", "sessions")},
		ProviderAmp:      {filepath.Join(home, ".local", "share", "amp")},
		ProviderDroid:    {filepath.Join(home, ".factory", "sessions")},
		ProviderKilo:     {filepath.Join(home, ".local", "share", "kilo")},
		ProviderHermes:   {filepath.Join(home, ".hermes")},
		ProviderCodebuff: {filepath.Join(home, ".config", "manicode"), filepath.Join(home, ".config", "manicode-dev"), filepath.Join(home, ".config", "manicode-staging")},
		ProviderOpenCode: {
			filepath.Join(home, ".local", "share", "opencode"),
			filepath.Join(home, "Library", "Application Support", "opencode"),
			filepath.Join(home, "AppData", "Local", "opencode"),
			filepath.Join(home, "AppData", "Roaming", "opencode"),
		},
		ProviderGoose: {
			filepath.Join(home, ".local", "share", "goose", "sessions", "sessions.db"),
			filepath.Join(home, "Library", "Application Support", "goose", "sessions", "sessions.db"),
			filepath.Join(home, ".local", "share", "Block", "goose", "sessions", "sessions.db"),
		},
		ProviderWorkbuddy: {filepath.Join(home, ".workbuddy")},
		// Every Antigravity product keeps a directory of its own next to
		// Gemini CLI's; the provider finds them under this one.
		ProviderAntigravity: {
			filepath.Join(home, ".gemini"),
			filepath.Join(home, ".config", "antigravity"),
		},
		// The app's global storage, where each platform puts it.
		ProviderCursor: {
			filepath.Join(home, ".config", "Cursor", "User", "globalStorage"),
			filepath.Join(home, "Library", "Application Support", "Cursor", "User", "globalStorage"),
			filepath.Join(home, "AppData", "Roaming", "Cursor", "User", "globalStorage"),
		},
	}
}

// hostVersion reads the version of what a heartbeat came from — the editor,
// or the app in front — out of the string its reporter identifies itself
// with: "<host>/<host version> <plugin>/<plugin version>", e.g. "Visual Studio
// Code/1.105.0 tokitoki-vscode/0.4.2" or "Slack/4.41.105 tokitoki-macos/0.1.9".
// The host's name may hold spaces; its version does not. Empty when the string
// is shaped any other way — a version is reported, never guessed.
func hostVersion(plugin string) string {
	plugin = strings.TrimSpace(plugin)
	cut := strings.LastIndex(plugin, " ")
	if cut < 0 {
		return ""
	}
	editor := strings.TrimSpace(plugin[:cut])
	slash := strings.LastIndex(editor, "/")
	if slash < 0 || slash == len(editor)-1 {
		return ""
	}
	version := editor[slash+1:]
	if version[0] < '0' || version[0] > '9' || strings.ContainsAny(version, " \t") {
		return ""
	}
	return version
}
