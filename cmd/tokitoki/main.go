// Command tokitoki scans local Claude Code/Codex usage files and uploads the
// resulting events to the local Tokitoki server.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/applog"
	"github.com/tokitoki-dev/tokitoki-cli/internal/buildinfo"
	"github.com/tokitoki-dev/tokitoki-cli/internal/client"
	"github.com/tokitoki-dev/tokitoki-cli/internal/config"
	"github.com/tokitoki-dev/tokitoki-cli/internal/logship"
	"github.com/tokitoki-dev/tokitoki-cli/internal/project"
	"github.com/tokitoki-dev/tokitoki-cli/internal/selfupdate"
	"github.com/tokitoki-dev/tokitoki-cli/internal/store"
	"github.com/tokitoki-dev/tokitoki-cli/internal/telemetry"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagestats"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageupload"
)

const (
	defaultSyncInterval = 5 * time.Minute
	// defaultUploadInterval paces the queue drain. It runs far more often
	// than the scan because an empty queue costs one indexed query, and
	// because it bounds how long a freshly scanned event waits to be sent.
	defaultUploadInterval = 30 * time.Second
	// updateInterval paces the service worker's self-update checks. The
	// first check runs immediately after start, so a freshly installed or
	// relaunched service is current within one loop iteration.
	updateInterval = 12 * time.Hour
	updateTimeout  = 5 * time.Minute
)

// version comes from internal/buildinfo, the one place release builds stamp;
// go-install builds resolve it from the module version recorded in the
// binary. "dev" marks a local build, which never self-updates.
var version = buildinfo.Resolved()

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		usage()
		return 0
	}
	if len(args) >= 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h") {
		usageDetailed(args)
		return 0
	}
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version" || args[0] == "-v") {
		fmt.Fprintln(os.Stdout, version)
		return 0
	}
	if err := useConfiguredServer(); err != nil {
		fmt.Fprintln(os.Stderr, "tokitoki:", err)
		return 1
	}

	// Everything past this point does work worth a record. The start and
	// finish lines bracket it: a start with no finish under the same pid is a
	// run that was killed or hung — a front-end's timeout, the OOM killer —
	// which is a failure no line inside the run could ever have reported.
	command := commandName(args)
	logger, crashed := openLogger(command)
	runLogger = logger
	// A crash loop never reaches the end of a run, so the crash the last run
	// left is forwarded now, before this one does whatever crashed that one.
	if crashed {
		forwardLog(true)
	}
	bracketed := logsRun(command)
	started := time.Now()
	if bracketed {
		runLogger.Info("run started")
	}
	code := dispatch(args)
	if bracketed || code != 0 {
		runLogger.Info("run finished", "exit_code", code, "duration_ms", time.Since(started).Milliseconds())
	}
	if forwardsLog(command) {
		forwardLog(false)
	}
	return code
}

// logsRun picks the commands whose runs are bracketed in the log. The ones
// left out read a local file and print it: they cannot hang on a network or
// be killed mid-work, front-ends call them far more often than anything
// else, and their two lines apiece were most of the log. One that fails
// still logs its finish, and whatever went wrong inside it.
func logsRun(command string) bool {
	switch command {
	case "get", "project", "data-dir", "server-url", "scan-dirs":
		return false
	}
	return true
}

// forwardsLog picks the commands that carry the log's errors to the server
// when they finish: the ones a front-end already runs on a schedule and
// already expects to spend time on the network. `today` and `get key` sit in
// a status bar's or a settings pane's critical path and must not acquire a
// ten-second worst case for something that is not theirs to do.
func forwardsLog(command string) bool {
	return command == "sync" || command == "heartbeat"
}

// forwardLog sends the log's new Error lines to the server (internal/
// logship). A failure here is logged below Error on purpose: it must not
// become an error to forward, or one unreachable server would feed itself.
func forwardLog(force bool) {
	dir, err := store.InitializeDataDir()
	if err != nil {
		return
	}
	apiKey := ""
	if fileStore, err := store.Open(dir); err == nil {
		if settings, err := fileStore.LoadSettings(); err == nil {
			apiKey = settings.APIKey
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), logship.Timeout)
	defer cancel()
	err = logship.Ship(ctx, logship.Options{
		DataDir: dir,
		BaseURL: usageupload.BaseURL(),
		APIKey:  apiKey,
		Force:   force,
	})
	if err != nil {
		defaultLogger().Debug("log forwarding failed", "error", err)
	}
}

// commandName labels a run in the log. Never the arguments themselves:
// `set key <KEY>` carries the API key on the command line.
func commandName(args []string) string {
	if strings.HasPrefix(args[0], "-") {
		// The legacy flags-only spelling of sync (`tokitoki --check-update`).
		return "sync"
	}
	return args[0]
}

func dispatch(args []string) int {
	if len(args) > 0 && args[0] == "update" {
		return runUpdate(args[1:])
	}
	if len(args) > 0 && args[0] == "heartbeat" {
		return runHeartbeat(args[1:])
	}
	if len(args) > 0 && args[0] == "set" {
		return runSet(args[1:])
	}
	if len(args) > 0 && args[0] == "get" {
		return runGet(args[1:])
	}
	if len(args) > 0 && args[0] == "verify" {
		return runVerify(args[1:])
	}
	if len(args) > 0 && args[0] == "stats" {
		return runStats(args[1:])
	}
	if len(args) > 0 && args[0] == "wrap" {
		return runWrap(args[1:])
	}
	if len(args) > 0 && args[0] == "today" {
		return runToday(args[1:])
	}
	if len(args) > 0 && args[0] == "project" {
		return runProject(args[1:])
	}
	if len(args) > 0 && args[0] == "upload" {
		return runUploadSwitch(args[1:])
	}
	if len(args) > 0 && args[0] == "data-dir" {
		return runDataDir(args[1:])
	}
	if len(args) > 0 && args[0] == "server-url" {
		return runServerURL(args[1:])
	}
	if len(args) > 0 && args[0] == "scan-dirs" {
		return runScanDirs(args[1:])
	}
	if len(args) > 0 && args[0] == "__service-run" {
		return runServiceWorker(args[1:])
	}
	if len(args) > 0 && args[0] == "service" {
		return runService(args[1:])
	}
	// The documented `sync` subcommand and the legacy flags-only spelling
	// (`tokitoki --check-update`) run the same code; only `tokitoki` with
	// nothing at all means "show me the usage" (handled above).
	if args[0] == "sync" {
		return runSyncCommand(args[1:])
	}
	return runSyncCommand(args)
}

func runSyncCommand(args []string) int {
	runFlags, ok := parseRunFlags(args)
	if !ok {
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	syncCtx, cancel := context.WithTimeout(ctx, client.DefaultUploadTimeout)
	syncErr := runSync(syncCtx, runFlags.providerDirs, os.Stdout)
	cancel()

	// The update check runs even after a failed sync: a broken deployment
	// must still be able to replace itself with a fixed release.
	if runFlags.checkUpdate {
		maybeCheckUpdate(defaultLogger())
	}
	// The ping likewise runs regardless of the sync outcome: an install whose
	// sync fails (most often: no API key) is exactly the install it exists to
	// count.
	telemetry.MaybePing(defaultLogger(), usageupload.BaseURL())
	if syncErr != nil {
		return fail(defaultLogger(), syncErr)
	}
	return 0
}

// maybeCheckUpdate self-updates at most once per updateInterval across
// runs. The check is claimed before the attempt, so network failures are
// throttled the same as successes.
func maybeCheckUpdate(logger *slog.Logger) {
	due, err := updateCheckDue()
	if err != nil {
		logger.Warn("tokitoki update check skipped", "error", err)
		return
	}
	if !due {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), updateTimeout)
	defer cancel()
	if _, err := selfupdate.Upgrade(ctx, logger, usageupload.BaseURL(), version); err != nil {
		logger.Warn("tokitoki self-update failed", "error", err)
	}
}

func runHeartbeat(args []string) int {
	flags := flag.NewFlagSet("tokitoki heartbeat", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	sourceType := flags.String("source-type", "ide", "ide (an editor on a file) or app (the app in front)")
	provider := flags.String("provider", "", "what produced it: an editor's id, or an app's bundle id")
	clientName := flags.String("client", "", "its name as a person sees it")
	entity := flags.String("entity", "", "absolute path of the active file")
	timestamp := flags.Float64("time", 0, "heartbeat time as Unix seconds")
	// Deprecated: --project exists only for editor plugins released before
	// the CLI named projects from repositories; current plugins never pass
	// it. Delete it with project.Input.Project.
	project := flags.String("project", "", "deprecated: project name for older editor plugins")
	projectFolder := flags.String("project-folder", "", "absolute project root")
	language := flags.String("language", "", "file language")
	branch := flags.String("branch", "", "branch, used only when the checkout's own cannot be read")
	editor := flags.String("editor", "", "editor identifier")
	plugin := flags.String("plugin", "", "editor and plugin version")
	category := flags.String("category", "", "an editor's activity (default coding), or an app's declared category")
	write := flags.Bool("write", false, "mark this heartbeat as a file write")
	lineNumber := flags.Int("lineno", 0, "one-based cursor line")
	cursorPosition := flags.Int("cursorpos", 0, "one-based cursor column")
	linesInFile := flags.Int("lines-in-file", 0, "number of lines in the file")
	linesAdded := flags.Int("lines-added", 0, "lines the user typed since the last heartbeat for this file")
	linesRemoved := flags.Int("lines-removed", 0, "lines the user deleted since the last heartbeat for this file")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "tokitoki heartbeat does not accept positional arguments")
		return 2
	}
	// --editor names an editor, and only an editor heartbeat has one. It has
	// no default: every editor plugin has always passed it, and a default
	// would only file a forgetful caller's time under the wrong editor.
	editorName := ""
	switch *sourceType {
	case "ide":
		if strings.TrimSpace(*entity) == "" {
			fmt.Fprintln(os.Stderr, "tokitoki heartbeat requires --entity")
			return 2
		}
		if strings.TrimSpace(*provider) == "" && strings.TrimSpace(*editor) == "" {
			fmt.Fprintln(os.Stderr, "tokitoki heartbeat requires --editor")
			return 2
		}
		editorName = *editor
	case "app":
		if strings.TrimSpace(*provider) == "" {
			fmt.Fprintln(os.Stderr, "tokitoki heartbeat --source-type app requires --provider")
			return 2
		}
	default:
		fmt.Fprintln(os.Stderr, "tokitoki heartbeat --source-type must be ide or app")
		return 2
	}

	// Editors with no API key configured never reach the sync path — their
	// front-ends skip it — so a heartbeat attempt is the only run this install
	// makes. Deferred so it counts the install whether or not the send fails.
	defer telemetry.MaybePing(defaultLogger(), usageupload.BaseURL())

	c, err := client.New(client.Options{Logger: defaultLogger()})
	if err != nil {
		return fail(defaultLogger(), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), client.DefaultUploadTimeout)
	defer cancel()
	err = c.SendHeartbeat(ctx, client.Heartbeat{
		SourceType:     *sourceType,
		Provider:       *provider,
		Client:         *clientName,
		Entity:         *entity,
		Timestamp:      heartbeatTime(*timestamp),
		Project:        *project,
		ProjectPath:    *projectFolder,
		Language:       *language,
		Branch:         *branch,
		Editor:         editorName,
		Plugin:         *plugin,
		Category:       *category,
		IsWrite:        *write,
		LineNumber:     *lineNumber,
		CursorPosition: *cursorPosition,
		LinesInFile:    *linesInFile,
		LinesAdded:     *linesAdded,
		LinesRemoved:   *linesRemoved,
	})
	if err != nil {
		return fail(defaultLogger(), err)
	}
	if err := writeJSON(os.Stdout, map[string]bool{"ok": true}); err != nil {
		return fail(defaultLogger(), err)
	}
	return 0
}

// heartbeatTime is a --time flag's instant: Unix seconds with a fraction, or
// now when the flag was left at zero.
func heartbeatTime(unixSeconds float64) time.Time {
	if unixSeconds == 0 {
		return time.Now().UTC()
	}
	seconds := int64(unixSeconds)
	nanoseconds := int64((unixSeconds - float64(seconds)) * float64(time.Second))
	return time.Unix(seconds, nanoseconds).UTC()
}

func parseRunFlags(args []string) (workerFlags, bool) {
	flags := flag.NewFlagSet("tokitoki", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	providerDirs := newProviderDirFlags(client.DefaultProviderDirs())
	flags.Var(providerDirs, "provider-dir", "provider data directory to scan (provider=dir; repeatable)")
	checkUpdate := flags.Bool("check-update", false, "self-update after the sync, at most once per 12h")
	if err := flags.Parse(args); err != nil {
		return workerFlags{}, false
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "tokitoki does not use subcommands; run `tokitoki --help`")
		return workerFlags{}, false
	}
	dirs := providerDirs.ProviderDirs()
	if len(dirs) == 0 {
		fmt.Fprintln(os.Stderr, "nothing to scan; pass --provider-dir provider=dir")
		return workerFlags{}, false
	}
	return workerFlags{
		providerDirs: dirs,
		explicitDirs: providerDirs.Explicit(),
		checkUpdate:  *checkUpdate,
	}, true
}

func runSync(ctx context.Context, providerDirs map[client.Provider][]string, out io.Writer) error {
	c, err := client.New(client.Options{Logger: defaultLogger()})
	if err != nil {
		return err
	}
	// With uploading switched off the scan still runs and its events stay
	// queued, which is exactly what a sync without an API key does. Calling
	// Scan rather than Sync is the whole difference: the queue keeps filling,
	// so enabling uploads later sends everything collected in between.
	if store.UploadDisabled(c.DataDir()) {
		if err := c.Scan(client.SyncOptions{ProviderDirs: providerDirs}); err != nil {
			return err
		}
		return writeJSON(out, map[string]bool{"ok": true})
	}
	if err := c.Sync(ctx, client.SyncOptions{ProviderDirs: providerDirs}); err != nil {
		return err
	}
	return writeJSON(out, map[string]bool{"ok": true})
}

func runSet(args []string) int {
	if len(args) != 2 || (args[0] != "key" && args[0] != "hostname") {
		fmt.Fprintln(os.Stderr, "usage: tokitoki set <key|hostname> <VALUE>")
		return 2
	}

	logger := defaultLogger()
	c, err := client.New(client.Options{Logger: logger})
	if err != nil {
		return fail(logger, err)
	}
	switch args[0] {
	case "key":
		if err := c.SetAPIKey(args[1]); err != nil {
			return fail(logger, err)
		}
		// Unthrottled: has_api_key flipping to true is the funnel transition
		// the server is waiting on, and the daily ping already reported false
		// today.
		telemetry.Ping(logger, usageupload.BaseURL())
	case "hostname":
		if err := c.SetHostname(args[1]); err != nil {
			return fail(logger, err)
		}
	}
	if err := writeJSON(os.Stdout, map[string]bool{"ok": true}); err != nil {
		return fail(logger, err)
	}
	return 0
}

func runGet(args []string) int {
	if len(args) != 1 || (args[0] != "key" && args[0] != "hostname" && args[0] != "dashboard-url") {
		fmt.Fprintln(os.Stderr, "usage: tokitoki get <key|hostname|dashboard-url>")
		return 2
	}

	logger := defaultLogger()
	c, err := client.New(client.Options{Logger: logger})
	if err != nil {
		return fail(logger, err)
	}

	var value string
	switch args[0] {
	case "key":
		value, err = c.GetAPIKey()
	case "hostname":
		value, err = c.Hostname()
	case "dashboard-url":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		value, err = c.DashboardURL(ctx)
	}
	if err != nil {
		return fail(logger, err)
	}
	fmt.Fprintln(os.Stdout, value)
	return 0
}

func updateCheckDue() (bool, error) {
	dir, err := store.InitializeDataDir()
	if err != nil {
		return false, err
	}
	usageDB, err := usagedb.Open(store.UsageDBPath(dir))
	if err != nil {
		return false, err
	}
	defer usageDB.Close()
	return usageDB.Due("update-check", updateInterval)
}

func runVerify(args []string) int {
	if len(args) < 1 || len(args) > 2 || args[0] != "key" {
		fmt.Fprintln(os.Stderr, "usage: tokitoki verify key [<key>]")
		return 2
	}

	logger := defaultLogger()
	c, err := client.New(client.Options{Logger: logger})
	if err != nil {
		return fail(logger, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// An invalid key is a definite answer, not a failure: exit 0 with
	// valid:false so callers can tell it apart from "could not check".
	// With an explicit key argument the stored key is not consulted, so
	// front-ends can verify a candidate before saving it.
	var valid bool
	if len(args) == 2 {
		valid, err = c.VerifyAPIKeyValue(ctx, args[1])
	} else {
		valid, err = c.VerifyAPIKey(ctx)
	}
	if err != nil {
		return fail(logger, err)
	}
	if err := writeJSON(os.Stdout, map[string]any{"ok": true, "valid": valid}); err != nil {
		return fail(logger, err)
	}
	return 0
}

// runToday prints today's figure for the status bar as the server computes
// it. Network, with the last answer as an offline fallback (marked stale);
// exit 3 when no key is configured, like every other command that needs one.
func runToday(args []string) int {
	flags := flag.NewFlagSet("tokitoki today", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	project := flags.String("project", "", "also report this project's share of the day")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "tokitoki today does not accept positional arguments")
		return 2
	}

	logger := defaultLogger()
	c, err := client.New(client.Options{Logger: logger})
	if err != nil {
		return fail(logger, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	report, err := c.Today(ctx, strings.TrimSpace(*project))
	if err != nil {
		return fail(logger, err)
	}
	if err := writeJSON(os.Stdout, report); err != nil {
		return fail(logger, err)
	}
	return 0
}

// runProject prints the project a heartbeat from the same file and folder
// would be filed under. Editors ask it for the name to show and to pass as `today
// --project` / `stats --project`, so their status bars read the project the
// heartbeats land in instead of re-deriving it. Local, no key needed.
func runProject(args []string) int {
	flags := flag.NewFlagSet("tokitoki project", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	entity := flags.String("entity", "", "absolute path of the active file")
	projectFolder := flags.String("project-folder", "", "the editor's folder")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "tokitoki project does not accept positional arguments")
		return 2
	}
	if strings.TrimSpace(*entity) == "" && strings.TrimSpace(*projectFolder) == "" {
		fmt.Fprintln(os.Stderr, "tokitoki project requires --entity or --project-folder")
		return 2
	}

	logger := defaultLogger()
	resolved, err := project.Resolve(project.Input{
		Entity:      *entity,
		ProjectPath: *projectFolder,
	})
	if err != nil {
		logger.Warn("project identity file ignored", "error", err)
	}
	if err := writeJSON(os.Stdout, map[string]string{
		"project":      resolved.Project,
		"project_path": resolved.ProjectPath,
	}); err != nil {
		return fail(logger, err)
	}
	return 0
}

// runStats aggregates the local event database into a JSON report. It never
// touches the network and needs no API key: this is what front-ends render so
// a fresh install has something to show before any configuration.
// statsMaxDays is the longest window `stats` reports: what the local
// database keeps.
const statsMaxDays = int(usagedb.Retention / (24 * time.Hour))

func runStats(args []string) int {
	flags := flag.NewFlagSet("tokitoki stats", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	days := flags.Int("days", 30, "number of calendar days to report, ending today")
	project := flags.String("project", "", "additionally nest a report scoped to this project name")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "tokitoki stats does not accept positional arguments")
		return 2
	}
	if *days < 1 {
		fmt.Fprintln(os.Stderr, "tokitoki stats --days must be at least 1")
		return 2
	}
	// Events older than the retention period are gone, so a longer window
	// would be answered with a quiet undercount. A shorter report that says
	// how many days it covers is the honest answer — and unlike an error, one
	// a front-end asking for more can still draw.
	if *days > statsMaxDays {
		*days = statsMaxDays
	}

	logger := defaultLogger()
	dataDir, err := store.InitializeDataDir()
	if err != nil {
		return fail(logger, err)
	}
	usageDB, err := usagedb.Open(store.UsageDBPath(dataDir))
	if err != nil {
		return fail(logger, err)
	}
	defer usageDB.Close()

	// The window starts at local midnight `days-1` days back; querying one
	// extra day of raw timestamps lets Build apply the local-date boundary
	// instead of this query approximating it in UTC.
	now := time.Now()
	entries, err := usageDB.EventsSince(now.AddDate(0, 0, -*days))
	if err != nil {
		return fail(logger, err)
	}
	var report usagestats.Report
	if *project != "" {
		report = usagestats.BuildForProject(entries, *days, now, *project)
	} else {
		report = usagestats.Build(entries, *days, now)
	}
	if err := writeJSON(os.Stdout, report); err != nil {
		return fail(logger, err)
	}
	return 0
}

// runDataDir prints the directory this binary keeps its state in. The path is
// stamped at build time, so with a development and an installed binary on one
// machine this is how you tell which state you are about to look at — asking
// the binary beats inferring it from how it was built.
func runDataDir(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: tokitoki data-dir")
		return 2
	}
	logger := defaultLogger()
	dir, err := store.DefaultDataDir()
	if err != nil {
		return fail(logger, err)
	}
	fmt.Fprintln(os.Stdout, dir)
	return 0
}

// runScanDirs prints the directories a sync reads, one per line: those of
// this machine and of the WSL distributions running now, existing ones only.
// A front-end watches them to sync soon after an agent writes, instead of
// keeping a list of its own that would fall behind this binary's.
func runScanDirs(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: tokitoki scan-dirs")
		return 2
	}
	for _, dir := range client.ScanDirs() {
		fmt.Fprintln(os.Stdout, dir)
	}
	return 0
}

// useConfiguredServer points this run at the server the data directory's
// config/server_url names, if it names one; otherwise the run reports to
// production (config.DefaultServerURL).
func useConfiguredServer() error {
	dir, err := store.DefaultDataDir()
	if err != nil {
		return err
	}
	url, err := store.ServerURLOverride(dir)
	if err != nil {
		return err
	}
	if url != "" {
		config.ServerURL = url
	}
	return nil
}

// runServerURL prints the server this install reports to: production, or the
// one its config/server_url names.
func runServerURL(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: tokitoki server-url")
		return 2
	}
	fmt.Fprintln(os.Stdout, usageupload.BaseURL())
	return 0
}

// runUploadSwitch flips and reports the upload switch. Scanning is never
// affected: a disabled install keeps queueing events locally, so enabling it
// again sends everything that accumulated in between rather than starting
// from the moment the switch flipped.
func runUploadSwitch(args []string) int {
	if len(args) != 1 || (args[0] != "enable" && args[0] != "disable" && args[0] != "status") {
		fmt.Fprintln(os.Stderr, "usage: tokitoki upload <enable|disable|status>")
		return 2
	}

	logger := defaultLogger()
	dataDir, err := store.InitializeDataDir()
	if err != nil {
		return fail(logger, err)
	}

	switch args[0] {
	case "disable":
		err = store.DisableUpload(dataDir)
	case "enable":
		err = store.EnableUpload(dataDir)
	}
	if err != nil {
		return fail(logger, err)
	}

	if err := writeJSON(os.Stdout, map[string]any{
		"ok":      true,
		"enabled": !store.UploadDisabled(dataDir),
	}); err != nil {
		return fail(logger, err)
	}
	return 0
}

func runUpdate(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: tokitoki update")
		return 2
	}

	logger := defaultLogger()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()

	result, err := selfupdate.Upgrade(ctx, logger, usageupload.BaseURL(), version)
	if err != nil {
		return fail(logger, err)
	}
	if err := writeJSON(os.Stdout, map[string]any{
		"ok":      true,
		"updated": result.Updated,
		"version": result.Version,
	}); err != nil {
		return fail(logger, err)
	}
	return 0
}

type workerFlags struct {
	providerDirs map[client.Provider][]string
	// explicitDirs records whether providerDirs came from --provider-dir
	// rather than the built-in defaults. Installed units only bake explicit
	// dirs into ExecStart: defaults must resolve from the service user's
	// home at run time, not the installer's at install time.
	explicitDirs   bool
	interval       time.Duration
	uploadInterval time.Duration
	checkUpdate    bool
}

func runServiceWorker(args []string) int {
	flags, ok := parseWorkerFlags("tokitoki __service-run", args)
	if !ok {
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runWorkerLoop(ctx, flags)
}

// runWorkerLoop scans and uploads on independent schedules.
//
// The two halves share nothing but the local queue: scanning writes events
// into it, uploading drains them. Running them on one ticker meant an upload
// could not start until a scan finished, so a cold start spent its whole scan
// with events queued and the network idle. Apart they proceed at their own
// pace, and the upload ticker runs faster because draining a queue that is
// usually empty costs one indexed query.
//
// Neither half knows the other exists. A scan that fails does not stop queued
// events from being sent, and an upload that fails does not stop new events
// from being queued.
func runWorkerLoop(ctx context.Context, flags workerFlags) int {
	logger := defaultLogger()

	c, err := client.New(client.Options{Logger: logger})
	if err != nil {
		logger.Error("tokitoki worker failed to start", "error", err)
		return 1
	}

	// A successful self-update replaces the binary on disk while this process
	// still runs the old code, so it stops every loop and exits for the
	// service manager to restart. Cancelling here is what ends the scan and
	// upload loops too.
	workerCtx, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		runIntervalLoop(workerCtx, flags.interval, func(context.Context) {
			if err := c.Scan(client.SyncOptions{ProviderDirs: flags.providerDirs}); err != nil {
				logFailure(logger, "tokitoki scan failed", err)
			}
			telemetry.MaybePing(logger, usageupload.BaseURL())
		})
	}()

	go func() {
		defer wg.Done()
		runIntervalLoop(workerCtx, flags.uploadInterval, func(runCtx context.Context) {
			// Checked every tick, not once at start: flipping the switch
			// takes effect on a running service without restarting it.
			if store.UploadDisabled(c.DataDir()) {
				return
			}
			if err := c.Upload(runCtx); err != nil {
				logFailure(logger, "tokitoki upload failed", err)
			}
			// The service is one long run with no finish to hang this on, so
			// it rides the upload tick; logship's own interval keeps it to
			// one pass in ten minutes.
			forwardLog(false)
		})
	}()

	runUpdateLoop(workerCtx, logger, flags.interval)
	stopWorkers()
	wg.Wait()
	return 0
}

// runIntervalLoop runs work immediately and then every interval until ctx is
// done. Each run is bounded by its own timeout so one slow pass cannot stall
// the schedule forever.
func runIntervalLoop(ctx context.Context, interval time.Duration, work func(context.Context)) {
	// NewTicker panics on a non-positive interval. A caller that never set one
	// wants the default cadence, not a crashed worker.
	if interval <= 0 {
		interval = defaultSyncInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		runCtx, cancel := context.WithTimeout(ctx, client.DefaultUploadTimeout)
		work(runCtx)
		cancel()

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// runUpdateLoop checks for a new binary until ctx is done or one is
// installed. The caller then exits so the service manager restarts into it.
func runUpdateLoop(ctx context.Context, logger *slog.Logger, interval time.Duration) {
	// Zero means "never checked", so the first iteration checks right away.
	var lastUpdateCheck time.Time
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if time.Since(lastUpdateCheck) >= updateInterval {
			lastUpdateCheck = time.Now()
			checkCtx, cancel := context.WithTimeout(ctx, updateTimeout)
			result, err := selfupdate.Upgrade(checkCtx, logger, usageupload.BaseURL(), version)
			cancel()
			if err != nil {
				logger.Warn("tokitoki self-update failed", "error", err)
			} else if result.Updated {
				// The binary on disk is new but this process is still the
				// old code. Stop; the service manager restarts us as the
				// new version.
				return
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runService(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: tokitoki service <install|uninstall|start|stop|restart|status> [options]")
		return 2
	}

	action := args[0]
	flags, userService, ok := parseServiceFlags(args[1:])
	if !ok {
		return 2
	}
	return platformService(action, flags, userService)
}

func parseWorkerFlags(name string, args []string) (workerFlags, bool) {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	providerDirs := newProviderDirFlags(client.DefaultProviderDirs())
	flags.Var(providerDirs, "provider-dir", "provider data directory to scan (provider=dir; repeatable)")
	interval := flags.Duration("interval", defaultSyncInterval, "scan interval")
	uploadInterval := flags.Duration("upload-interval", defaultUploadInterval, "queue drain interval")
	if err := flags.Parse(args); err != nil {
		return workerFlags{}, false
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "%s does not accept positional arguments\n", name)
		return workerFlags{}, false
	}
	if *interval <= 0 {
		fmt.Fprintln(os.Stderr, "interval must be greater than zero")
		return workerFlags{}, false
	}
	dirs := providerDirs.ProviderDirs()
	if len(dirs) == 0 {
		fmt.Fprintln(os.Stderr, "nothing to scan; pass --provider-dir provider=dir")
		return workerFlags{}, false
	}
	return workerFlags{
		providerDirs:   dirs,
		interval:       *interval,
		uploadInterval: *uploadInterval,
	}, true
}

func parseServiceFlags(args []string) (workerFlags, bool, bool) {
	flags := flag.NewFlagSet("tokitoki service", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	providerDirs := newProviderDirFlags(client.DefaultProviderDirs())
	flags.Var(providerDirs, "provider-dir", "provider data directory to scan (provider=dir; repeatable)")
	interval := flags.Duration("interval", defaultSyncInterval, "sync interval")
	system := flags.Bool("system", false, "install as a system service instead of a user service")
	if err := flags.Parse(args); err != nil {
		return workerFlags{}, false, false
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "tokitoki service options must appear after the action")
		return workerFlags{}, false, false
	}
	if *interval <= 0 {
		fmt.Fprintln(os.Stderr, "interval must be greater than zero")
		return workerFlags{}, false, false
	}
	dirs := providerDirs.ProviderDirs()
	if len(dirs) == 0 {
		fmt.Fprintln(os.Stderr, "nothing to scan; pass --provider-dir provider=dir")
		return workerFlags{}, false, false
	}
	return workerFlags{
		providerDirs:   dirs,
		explicitDirs:   providerDirs.Explicit(),
		interval:       *interval,
		uploadInterval: defaultUploadInterval,
	}, !*system, true
}

type providerDirFlags struct {
	dirs map[client.Provider][]string
	set  bool
}

func newProviderDirFlags(defaults map[client.Provider][]string) *providerDirFlags {
	return &providerDirFlags{dirs: copyProviderDirs(defaults)}
}

func (f *providerDirFlags) String() string {
	if f == nil {
		return ""
	}
	return strings.Join(providerDirArgs(f.dirs), ",")
}

func (f *providerDirFlags) Set(value string) error {
	provider, dir, ok := strings.Cut(value, "=")
	provider = strings.TrimSpace(provider)
	dir = strings.TrimSpace(dir)
	if !ok || provider == "" || dir == "" {
		return fmt.Errorf("provider directory must use provider=dir")
	}
	if !f.set {
		f.dirs = make(map[client.Provider][]string)
		f.set = true
	}
	f.dirs[client.Provider(provider)] = append(f.dirs[client.Provider(provider)], dir)
	return nil
}

func (f *providerDirFlags) ProviderDirs() map[client.Provider][]string {
	if f == nil {
		return nil
	}
	return copyProviderDirs(f.dirs)
}

// Explicit reports whether any --provider-dir was passed, as opposed to the
// dirs being the built-in defaults.
func (f *providerDirFlags) Explicit() bool {
	return f != nil && f.set
}

func serviceArguments(flags workerFlags) []string {
	args := []string{"__service-run"}
	for _, value := range providerDirArgs(flags.providerDirs) {
		args = append(args, "--provider-dir", value)
	}
	return append(args, "--interval", flags.interval.String())
}

func providerDirArgs(providerDirs map[client.Provider][]string) []string {
	values := make([]string, 0)
	providers := make([]client.Provider, 0, len(providerDirs))
	for provider := range providerDirs {
		providers = append(providers, provider)
	}
	sort.Slice(providers, func(i, j int) bool {
		return providers[i] < providers[j]
	})
	for _, provider := range providers {
		dirs := append([]string{}, providerDirs[provider]...)
		sort.Strings(dirs)
		for _, dir := range dirs {
			if dir != "" {
				values = append(values, fmt.Sprintf("%s=%s", provider, dir))
			}
		}
	}
	return values
}

func copyProviderDirs(providerDirs map[client.Provider][]string) map[client.Provider][]string {
	copied := make(map[client.Provider][]string, len(providerDirs))
	for provider, dirs := range providerDirs {
		for _, dir := range dirs {
			if dir != "" {
				copied[provider] = append(copied[provider], dir)
			}
		}
	}
	return copied
}

func usage() {
	fmt.Fprint(os.Stderr, `Usage: tokitoki [COMMAND] [OPTIONS]

Sync local AI usage to Tokitoki server

Commands:
  sync                          Scan and upload usage events (default)
  set key <API_KEY>             Configure API key
  set hostname <NAME>           Name this machine on the dashboard
  get key                       Show current API key
  get hostname                  Show the machine name uploads carry
  get dashboard-url             Show dashboard URL
  verify key [<KEY>]            Test API key connectivity (default: stored key)
  stats [--days N] [--project NAME]  Report local usage stats as JSON
  wrap [OPTIONS]                Write your year in review as an HTML file, with your own model
  today [--project NAME]        Show today's active time from the server as JSON
  project --project-folder DIR  Show the project a folder's work is filed under
  upload enable|disable|status  Turn uploading on or off
  data-dir                      Show where this binary keeps its state
  server-url                    Show which server this install reports to
  scan-dirs                     Show the agent data directories a sync reads
  service SUBCOMMAND            Manage sync service
    install                     Register service
    uninstall                   Unregister service
    start|stop|restart|status   Control service
  update                        Check and install new version
  heartbeat                     Submit heartbeat event (editor or app)
  version, -v, --version        Show version
  help, -h, --help              Show this message

Options:
  --provider-dir PROVIDER=DIR   Scan specific provider directory
  --check-update                Check for updates after sync
  --interval DURATION           Sync interval (service mode)
  --provider-dir PROVIDER=DIR   Scan specific provider (repeatable)

Examples:
  tokitoki                      Upload usage now
  tokitoki set key tt_live_xxx  Configure API key
  tokitoki get dashboard-url    Show dashboard
  tokitoki upload disable       Stop uploading (keeps collecting locally)
  tokitoki service install      Register sync service (user mode)
  tokitoki service status       Check service status
  tokitoki update               Install latest version

For more help: tokitoki help
`)
}

func usageDetailed(args []string) {
	if len(args) > 1 {
		topic := args[1]
		switch topic {
		case "service":
			fmt.Fprint(os.Stderr, `service SUBCOMMAND [OPTIONS]

Manage the Tokitoki sync service on your system.

Subcommands:
  install                       Register service for automatic sync
  uninstall                     Unregister service
  start                         Start the service
  stop                          Stop the service
  restart                        Restart the service
  status                        Show service status

Options:
  --interval DURATION           Sync interval (default 5m)
  --provider-dir PROVIDER=DIR   Custom provider directory
  --system                      Install as system service (requires root)

Details:
  On Linux, 'tokitoki service install' creates a systemd user service
  that runs every 5 minutes. Use 'systemctl --user' to manage it:
    systemctl --user status toki.timer
    systemctl --user stop toki.timer
    systemctl --user start toki.timer

  For system-wide installation (all users), use:
    sudo tokitoki service install --system

  On macOS and Windows, uses the OS service manager instead.
`)
		case "heartbeat":
			fmt.Fprint(os.Stderr, `heartbeat [OPTIONS]

Submit a heartbeat: an editor working on a file (the default), or the app
in front (--source-type app).

Editor heartbeat:
  --entity FILE                 File being edited (required)
  --editor NAME                 Editor name, e.g. vscode, vim (required
                                unless --provider is given); sets both
                                --provider and --client
  --project-folder DIR          The editor's root folder
  --project NAME                Deprecated, for older editor plugins only:
                                name the project; only a .tokitoki file
                                outranks it (see Project)
  --language LANG               Programming language (default: from the path)
  --branch NAME                 Branch, used only when the Git checkout's own
                                cannot be read
  --category NAME               coding, code reviewing, debugging, building
                                (default: coding)
  --write                       Mark as a file write (default: read)
  --lineno N, --cursorpos N     Cursor position, one-based
  --lines-in-file N             Length of the file
  --lines-added N               Lines the user typed since the last heartbeat
  --lines-removed N             Lines the user deleted since the last heartbeat

App heartbeat (--source-type app):
  --provider ID                 The app's id from the OS, e.g. a macOS bundle
                                id (required)
  --client NAME                 The app's name as a person sees it
  --category TYPE               The category the app declares for itself
                                (LSApplicationCategoryType)
  --plugin STRING               "App/VERSION reporter/VERSION", e.g.
                                "Slack/4.41.105 tokitoki-macos/0.1.9"; the
                                app's version is read from it, as an
                                editor's is from an editor plugin's
  The editor options above do not apply: an app heartbeat has no file.
  App heartbeats are queued and set off an upload at most every 5 minutes;
  a sync or an editor heartbeat in between takes them along.

Both:
  --source-type TYPE            ide (default) or app
  --provider ID, --client NAME  What produced it and its name; for an editor
                                they override what --editor sets
  --time SECONDS                Unix time of the activity (default: now)
  --plugin STRING               What it came from and its version, then the
                                reporting plugin and its: "Visual Studio
                                Code/1.105.0 tokitoki-vscode/0.4.2"

Project:
  Editor heartbeats only. First match wins:
    1. a .tokitoki file above the entity, then above --project-folder
    2. --project (deprecated, older editor plugins only)
    3. the repository holding the entity, then --project-folder
       (a git worktree counts as its repository; a submodule as its own)
    4. the --project-folder folder itself
  The project is decided the way it is for AI agents working in the same
  folder. 'tokitoki project' prints the answer without recording anything.

Time:
  The server credits each heartbeat with the time until the next one: up to
  15 minutes for an editor, whose events can pause while someone reads; at
  most 90 seconds for an app, whose client sends one every minute while
  someone is at the computer. App time is kept apart from coding time:
  'tokitoki stats' and every coding figure on the dashboard leave app
  heartbeats out.

Examples:
  tokitoki heartbeat \
    --entity /repo/main.go \
    --project-folder /repo \
    --editor vscode \
    --language go

  tokitoki heartbeat --source-type app \
    --provider com.tinyspeck.slackmacgap \
    --client Slack \
    --category public.app-category.business
`)
		case "data-dir":
			fmt.Fprint(os.Stderr, `data-dir

Show the directory this binary keeps its state in.

Details:
  The directory is a build parameter, fixed when the binary is compiled.
  Binaries built with different values share nothing — not the API key,
  not the event queue, not the locks — so any number of them run on one
  machine without seeing each other's data.

  Use this when more than one binary is around and you need to know which
  state you are about to inspect or delete.

Example:
  tokitoki data-dir
`)
		case "scan-dirs":
			fmt.Fprint(os.Stderr, `scan-dirs

Show the agent data directories a sync reads, one per line.

Details:
  Every agent this binary knows keeps its data in a directory of its own;
  sync reads each one that exists, so there is nothing to configure. The
  list follows the agents' own settings (CLAUDE_CONFIG_DIR, CODEX_HOME,
  COPILOT_HOME, XDG_CONFIG_HOME).

  WSL distributions are not read. Setting TOKITOKI_WSL=on on Windows adds
  the homes of the distributions running now
  (\\wsl$\<distribution>\home\<user>\...); this is for development
  and not yet supported.

  Front-ends watch these directories to sync soon after an agent writes.

Example:
  tokitoki scan-dirs
`)
		case "server-url":
			fmt.Fprint(os.Stderr, `server-url

Show the server this install reports to.

Details:
  The server is https://tokitoki.dev unless the data directory holds
  config/server_url, a file with one URL in it; then it is that URL. A
  development or test install writes the file to point at its own server.
  Nothing in the environment changes it, so every front-end that launches
  this binary — the desktop app, the editor plugins, a service unit —
  reaches the same server, whether or not it thought to pass one along.

Example:
  tokitoki server-url
`)
		case "upload":
			fmt.Fprint(os.Stderr, `upload enable|disable|status

Turn uploading on or off.

Subcommands:
  disable                       Stop uploading to the server
  enable                        Resume uploading
  status                        Report whether uploading is on

Details:
  Only uploading is affected. Scanning keeps running while uploads are
  disabled, so events pile up in the local database and are all sent once
  you enable uploading again — nothing recorded in between is lost.

  The switch is one file: ~/.tokitoki/state/upload-disabled. Its existence
  is the whole setting, so you can flip it without the CLI:
    touch ~/.tokitoki/state/upload-disabled    # same as: tokitoki upload disable
    rm -f ~/.tokitoki/state/upload-disabled    # same as: tokitoki upload enable

  Every subcommand is idempotent — enabling an already-enabled install
  succeeds and changes nothing.

Examples:
  tokitoki upload disable
  tokitoki upload status
  tokitoki upload enable
`)
		case "project":
			fmt.Fprint(os.Stderr, `project [OPTIONS]

Print, as JSON, the project a heartbeat from the same file and folder
would be filed under. Nothing is recorded and no API key is needed: editors use it
to show the name their heartbeats land in, and to pass it on to
'today --project' and 'stats --project'.

Options (at least one of --entity, --project-folder):
  --entity FILE                 File being edited
  --project-folder DIR          The editor's root folder

The rules are the heartbeat's: see 'tokitoki help heartbeat'.

Output:
  {"project":"payments-api","project_path":"/Users/me/src/payments-api"}

Example:
  tokitoki project --project-folder ~/src/payments-api/apps/web
`)
		case "today":
			fmt.Fprint(os.Stderr, `today [--project NAME]

Print today's active time and tokens as JSON, computed by the server for
the account behind the stored API key — the same figure, rule and clock
as the dashboard, so every machine holding the key shows one number.

Options:
  --project NAME                Also report NAME's share of the day, as
                                "project" — what an editor window shows
                                for the folder it has open, named by
                                'tokitoki project'

Details:
  The last successful answer is kept in the data directory. When the
  server cannot be reached it is printed with "stale": true instead of
  failing, so a status bar keeps its last figure through an outage.
  A rejected key is not an outage and fails.

  Exit codes: 0 printed, 3 no API key configured, 1 otherwise.

Output:
  {"date":"2026-09-17","timezone":"Asia/Tokyo","scope":"personal",
   "active_seconds":12204,"total_tokens":1830000,"text":"3h 23m",
   "project":{"name":"tracklm","active_seconds":5400,"total_tokens":900000,"text":"1h 30m"},
   "stale":false,"fetched_at":"2026-09-17T08:00:00Z"}
`)
		case "set", "get":
			fmt.Fprint(os.Stderr, `get|set [SUBCOMMAND]

Manage Tokitoki settings.

Subcommands:
  key                           API key (get or set)
  hostname                      Machine name on the dashboard (get or set)
  dashboard-url                 Dashboard URL (get only)

The API key is stored in ~/.tokitoki/config/api_key

The machine name labels every uploaded event, so the dashboard can split
time by machine. It defaults to the system hostname without its domain.
"set hostname" stores an override; set hostname "" removes it. The
TOKITOKI_HOSTNAME environment variable outranks both, for containers and
CI runners whose hostname is a random id.

Examples:
  tokitoki set key tt_live_xxx
  tokitoki get key
  tokitoki set hostname studio
  tokitoki get hostname
  tokitoki get dashboard-url
`)
		default:
			fmt.Fprintf(os.Stderr, "No detailed help for '%s'\n", topic)
		}
		return
	}

	fmt.Fprint(os.Stderr, `tokitoki — Sync local AI coding usage to the Tokitoki server

DESCRIPTION
  Tokitoki scans your local Claude Code, Codex, Copilot, and other AI tool
  data directories, and uploads usage events to your Tokitoki dashboard.
  It runs once per invocation, or continuously via a registered service.

GETTING STARTED
  1. Get your API key at https://tokitoki.dev/settings
  2. Configure it: tokitoki set key <YOUR_KEY>
  3. Run once: tokitoki
  4. Or set up service: tokitoki service install

COMMANDS
  sync [OPTIONS]                Scan and upload usage (default command)
  service [SUBCOMMAND]          Manage automatic sync service
  set key <API_KEY>             Store API key
  set hostname <NAME>           Name this machine on the dashboard
  get key|hostname|dashboard-url  Retrieve settings
  verify key [<KEY>]            Test API key
  stats [--days N]              Report local usage stats as JSON (default 30 days, at most 90)
  wrap [OPTIONS]                Write your year in review as an HTML file, with your own model
  today [--project NAME]        Today's active time and tokens, from the server
  project [OPTIONS]             Show the project a file or folder belongs to
  upload enable|disable|status  Turn uploading on or off
  data-dir                      Show where this binary keeps its state
  server-url                    Show which server this install reports to
  heartbeat [OPTIONS]           Submit a heartbeat: an editor's file or the app in front
  update                        Install the latest version
  version                       Show version

OPTIONS
  --provider-dir PROVIDER=DIR   Scan a specific provider instead of defaults
  --check-update                Check for updates after each sync
  --interval DURATION           Sync interval (for service mode)

ENVIRONMENT
  TOKITOKI_NO_TELEMETRY         Disable the anonymous install ping

  The server URL and the data directory are not environment variables:
  see 'tokitoki server-url' and 'tokitoki data-dir'.

For command-specific help, use: tokitoki help COMMAND

Examples:
  tokitoki help service         Service management details
  tokitoki help upload          Upload switch details
  tokitoki help heartbeat       Heartbeat event details
  tokitoki help get             Configuration help
`)
}

// runLogger is the logger of the command this process is running, opened by
// run. It is a variable rather than a sync.Once so that each run gets its own:
// a test that runs two commands under two home directories gets two logs.
var runLogger *slog.Logger

// defaultLogger returns the run's logger. Code reached without going through
// run — a test calling a helper directly — gets the stderr half alone.
func defaultLogger() *slog.Logger {
	if runLogger != nil {
		return runLogger
	}
	return applog.New("", os.Stderr)
}

// openLogger opens log/tokitoki.log for this run and makes it the process
// default, so packages that log through slog directly land in the same file.
// A data directory that cannot be set up costs the file, never the command.
//
// crashed reports that the previous run died of a panic, which has just been
// written into this log.
func openLogger(command string) (logger *slog.Logger, crashed bool) {
	dir, err := store.InitializeDataDir()
	if err != nil {
		dir = ""
	}
	logger = applog.New(dir, os.Stderr,
		slog.String("cmd", command),
		slog.String("version", version),
		slog.Int("pid", os.Getpid()),
	)
	crashed = applog.CaptureCrashes(dir, logger)
	slog.SetDefault(logger)
	return logger, crashed
}

// exitNoAPIKey marks the one failure a caller can act on: no key is
// configured. Front-ends prompt for a key on this code and treat every other
// non-zero exit as a transient problem to log and retry, instead of guessing
// from the error text.
const exitNoAPIKey = 3

// logFailure records err at the level it deserves.
//
// Error means one thing: this install is broken in a way that will not fix
// itself and that nobody else can see — the queue will not open, the data
// lock is never released, the state directory cannot be written. Everything
// expected is a warning: no key yet, the network is down, the run was
// cancelled or ran out of time, the server answered with an error (it has its
// own record of that). The line is drawn here, once, because every command's
// failure passes through here; the level is what a reader, or anything that
// later forwards this file, filters on.
func logFailure(logger *slog.Logger, message string, err error) {
	logger.Log(context.Background(), failureLevel(err), message, "error", err)
}

func failureLevel(err error) slog.Level {
	var status *usageupload.StatusError
	var transport *url.Error
	switch {
	case errors.Is(err, client.ErrMissingAPIKey),
		errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &status),
		errors.As(err, &transport):
		return slog.LevelWarn
	}
	return slog.LevelError
}

func fail(logger *slog.Logger, err error) int {
	logFailure(logger, "tokitoki failed", err)
	if errors.Is(err, client.ErrMissingAPIKey) {
		return exitNoAPIKey
	}
	return 1
}

func writeJSON(out io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s\n", data)
	return err
}
