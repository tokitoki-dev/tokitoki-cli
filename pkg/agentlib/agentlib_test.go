package agentlib

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/config"
	"github.com/tokitoki-dev/tokitoki-cli/internal/store"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/wsl"
)

func TestNewUsesDefaultDataDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	client, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(home, config.DataDirName)
	if client.DataDir() != want {
		t.Fatalf("DataDir() = %q, want %q", client.DataDir(), want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatal(err)
	}
}

func TestSetAndGetAPIKey(t *testing.T) {
	client := newTestClient(t)

	if err := client.SetAPIKey("  tokitoki_test_key \n"); err != nil {
		t.Fatal(err)
	}

	apiKey, err := client.GetAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	if apiKey != "tokitoki_test_key" {
		t.Fatalf("GetAPIKey() = %q, want saved key", apiKey)
	}
}

func TestGetAPIKeyReturnsMissingError(t *testing.T) {
	client := newTestClient(t)

	_, err := client.GetAPIKey()
	if !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("GetAPIKey() error = %v, want ErrMissingAPIKey", err)
	}
}

func TestSyncRejectsEmptyDirectories(t *testing.T) {
	client := newTestClient(t)

	err := client.Sync(context.Background(), SyncOptions{})
	if !errors.Is(err, ErrNoScanDirectories) {
		t.Fatalf("Sync() error = %v, want ErrNoScanDirectories", err)
	}
}

func TestNormalizeProviderDirsDropsEmptyDirectories(t *testing.T) {
	dirs := normalizeProviderDirs(map[Provider][]string{
		Provider("fixture"): {"fixture-dir"},
		ProviderCodex:       {""},
	})

	if got := dirs["fixture"]; len(got) != 1 || got[0] != "fixture-dir" {
		t.Fatalf("fixture dirs = %#v, want fixture-dir", got)
	}
	if got := dirs["codex"]; len(got) != 0 {
		t.Fatalf("codex dirs = %#v, want empty dirs dropped", got)
	}
}

func TestDefaultProviderDirsIncludesBuiltInProviders(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	dirs := DefaultProviderDirs()
	want := map[Provider]string{
		ProviderClaude:  filepath.Join(home, ".claude"),
		ProviderCodex:   filepath.Join(home, ".codex"),
		ProviderCopilot: filepath.Join(home, ".copilot"),
		ProviderGemini:  filepath.Join(home, ".gemini", "tmp"),
		ProviderKimi:    filepath.Join(home, ".kimi"),
		ProviderQwen:    filepath.Join(home, ".qwen"),
		ProviderPi:      filepath.Join(home, ".pi", "agent", "sessions"),
		ProviderAmp:     filepath.Join(home, ".local", "share", "amp"),
		ProviderDroid:   filepath.Join(home, ".factory", "sessions"),
		ProviderKilo:    filepath.Join(home, ".local", "share", "kilo"),
		ProviderHermes:  filepath.Join(home, ".hermes"),
		ProviderOpenCode: filepath.Join(home,
			".local", "share", "opencode",
		),
	}

	for provider, dir := range want {
		if got := dirs[provider]; len(got) == 0 || got[0] != dir {
			t.Fatalf("%s dirs = %#v, want first dir %q", provider, got, dir)
		}
	}
	if got := dirs[ProviderKimi]; len(got) != 2 || got[1] != filepath.Join(home, ".kimi-code") {
		t.Fatalf("kimi dirs = %#v, want .kimi and .kimi-code", got)
	}
	if got := dirs[ProviderOpenClaw]; len(got) != 4 {
		t.Fatalf("openclaw dirs = %#v, want four defaults", got)
	}
	if got := dirs[ProviderCodebuff]; len(got) != 3 {
		t.Fatalf("codebuff dirs = %#v, want three channel defaults", got)
	}
	if got := dirs[ProviderGoose]; len(got) != 3 {
		t.Fatalf("goose dirs = %#v, want three db path defaults", got)
	}
}

// Scanning is offline; a missing API key only means the upload half is
// skipped, so Sync succeeds and events queue locally for later.
func TestSyncWithoutAPIKeyScansOffline(t *testing.T) {
	client := newTestClient(t)
	claudeDir := t.TempDir()

	err := client.Sync(context.Background(), SyncOptions{
		ProviderDirs: map[Provider][]string{ProviderClaude: {claudeDir}},
	})
	if err != nil {
		t.Fatalf("Sync() without API key = %v, want offline scan to succeed", err)
	}
	if _, err := os.Stat(store.UsageDBPath(client.DataDir())); err != nil {
		t.Fatalf("usage database missing after offline sync: %v", err)
	}
}

// An editor may start sending heartbeats before the user signs in. The event
// must still be queued locally; only the upload is skipped.
func TestSendHeartbeatWithoutAPIKeyQueuesEvent(t *testing.T) {
	client := newTestClient(t)

	err := client.SendHeartbeat(context.Background(), Heartbeat{
		Entity: filepath.Join(t.TempDir(), "main.go"),
		Editor: "vscode",
	})
	if err != nil {
		t.Fatalf("SendHeartbeat() without API key = %v, want queued event", err)
	}

	usageDB, err := usagedb.Open(store.UsageDBPath(client.DataDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()

	pending, err := usageDB.PendingEvents(time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending events = %d, want 1 queued heartbeat", len(pending))
	}
}

func TestSendHeartbeatCarriesTypedLines(t *testing.T) {
	client := newTestClient(t)

	err := client.SendHeartbeat(context.Background(), Heartbeat{
		Entity:       filepath.Join(t.TempDir(), "main.go"),
		Editor:       "vscode",
		Category:     "code reviewing",
		LinesAdded:   3,
		LinesRemoved: -1,
	})
	if err != nil {
		t.Fatalf("SendHeartbeat() = %v", err)
	}

	usageDB, err := usagedb.Open(store.UsageDBPath(client.DataDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()

	pending, err := usageDB.PendingEvents(time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending events = %d, want 1", len(pending))
	}
	entry := pending[0]
	if entry.LinesAdded != 3 || entry.LinesRemoved != 0 {
		t.Fatalf("lines = +%d/-%d, want +3/-0 (a negative count is nothing typed)", entry.LinesAdded, entry.LinesRemoved)
	}
	if entry.Category != "code reviewing" {
		t.Fatalf("category = %q, want it kept verbatim", entry.Category)
	}
}

func TestSendHeartbeatIdentityFileOverridesEditor(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), "local-checkout")
	mustMkdirAll(t, filepath.Join(projectDir, ".git"))
	mustWriteFile(t, filepath.Join(projectDir, ".tokitoki"), "stable-dashboard-name\nstable-branch\n")
	entity := filepath.Join(projectDir, "src", "main.go")

	entry := sendAndQueue(t, Heartbeat{
		Entity:      entity,
		Editor:      "vscode",
		Project:     "editor-detected-name",
		ProjectPath: filepath.Dir(entity),
		Branch:      "editor-branch",
	})
	if entry.Project != "stable-dashboard-name" || entry.ProjectPath != projectDir || entry.Branch != "stable-branch" {
		t.Fatalf("identity = %q %q %q, want the identity file's", entry.Project, entry.ProjectPath, entry.Branch)
	}
}

// Editors that read the branch themselves (Sakura) send it, but the checkout
// is where the branch lives; what the editor says only fills in when the
// checkout cannot say.
func TestSendHeartbeatCheckoutBranchWinsOverEditor(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "payments-api")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustWriteFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/dev\n")

	entry := sendAndQueue(t, Heartbeat{
		Entity:      filepath.Join(repo, "main.go"),
		Editor:      "sakura",
		ProjectPath: repo,
		Branch:      "editor-branch",
	})
	if entry.Branch != "dev" {
		t.Fatalf("branch = %q, want the checkout's dev", entry.Branch)
	}
}

func TestSendHeartbeatCarriesTheCheckoutsRemote(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "payments-api")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustWriteFile(t, filepath.Join(repo, ".git", "config"), "[remote \"origin\"]\n\turl = git@github.com:acme/payments-api.git\n")

	entry := sendAndQueue(t, Heartbeat{
		Entity:      filepath.Join(repo, "src", "main.go"),
		Editor:      "vscode",
		ProjectPath: repo,
	})
	if entry.GitRemote != "git@github.com:acme/payments-api.git" {
		t.Fatalf("remote = %q, want origin's", entry.GitRemote)
	}
}

// An editor opened on a monorepo package reports the package folder; the
// work is in the repository, the same project the AI agents there report.
func TestSendHeartbeatEditorFolderInsideRepositoryIsTheRepository(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "cps-dev")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	folder := filepath.Join(repo, "apps", "web")

	entry := sendAndQueue(t, Heartbeat{
		Entity:      filepath.Join(folder, "src", "page.tsx"),
		Editor:      "vscode",
		ProjectPath: folder,
		Branch:      "main",
	})
	if entry.Project != "cps-dev" || entry.ProjectPath != repo || entry.Branch != "main" {
		t.Fatalf("identity = %q %q %q, want cps-dev at %q on main", entry.Project, entry.ProjectPath, entry.Branch, repo)
	}
}

// An editor opened on a folder of repositories reports that folder; the
// file edited says which repository the work is in.
func TestSendHeartbeatEntityRepositoryWinsOverEditorFolder(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "tracklm")
	repo := filepath.Join(workspace, "tokitoki-cli")
	mustMkdirAll(t, filepath.Join(repo, ".git"))

	entry := sendAndQueue(t, Heartbeat{
		Entity:      filepath.Join(repo, "cmd", "main.go"),
		Editor:      "vscode",
		ProjectPath: workspace,
	})
	if entry.Project != "tokitoki-cli" || entry.ProjectPath != repo {
		t.Fatalf("identity = %q %q, want tokitoki-cli at %q", entry.Project, entry.ProjectPath, repo)
	}
}

func TestSendHeartbeatFolderOutsideRepositoryNamesItself(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "notes")

	entry := sendAndQueue(t, Heartbeat{
		Entity:      filepath.Join(folder, "todo.md"),
		Editor:      "jetbrains",
		ProjectPath: folder,
	})
	if entry.Project != "notes" || entry.ProjectPath != folder {
		t.Fatalf("identity = %q %q, want notes at %q", entry.Project, entry.ProjectPath, folder)
	}
}

// IntelliJ and Eclipse builds released before repositories counted send their
// IDE project name as Project and ask `today --project` for that same name.
// The shared CLI is replaced under them by other editors' updates, so their
// heartbeats must keep landing under that name.
func TestSendHeartbeatExplicitProjectKeepsOlderEditorsWorking(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "cps-dev")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	folder := filepath.Join(repo, "apps", "web")

	entry := sendAndQueue(t, Heartbeat{
		Entity:      filepath.Join(folder, "src", "page.tsx"),
		Editor:      "IntelliJ IDEA",
		Project:     "Web App",
		ProjectPath: folder,
	})
	if entry.Project != "Web App" || entry.ProjectPath != folder {
		t.Fatalf("identity = %q %q, want the editor's Web App at %q", entry.Project, entry.ProjectPath, folder)
	}
}

// sendAndQueue sends one heartbeat from a fresh client and returns the event
// it queued.
func sendAndQueue(t *testing.T, heartbeat Heartbeat) usage.Entry {
	t.Helper()
	client := newTestClient(t)
	if err := client.SendHeartbeat(context.Background(), heartbeat); err != nil {
		t.Fatalf("SendHeartbeat() = %v", err)
	}
	usageDB, err := usagedb.Open(store.UsageDBPath(client.DataDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()
	pending, err := usageDB.PendingEvents(time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending events = %d, want 1", len(pending))
	}
	return pending[0]
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func mustWriteFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newTestClient(t *testing.T) *Client {
	t.Helper()
	client, err := New(Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestSetAndGetHostname(t *testing.T) {
	t.Setenv("TOKITOKI_HOSTNAME", "")
	client := newTestClient(t)

	if err := client.SetHostname(" studio "); err != nil {
		t.Fatal(err)
	}
	name, err := client.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if name != "studio" {
		t.Fatalf("Hostname() = %q, want stored override", name)
	}

	// Clearing the override hands the label back to the system.
	if err := client.SetHostname(""); err != nil {
		t.Fatal(err)
	}
	name, err = client.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if name == "studio" {
		t.Fatal("Hostname() still returns the cleared override")
	}
}

// pendingOne sends one heartbeat and returns the one event it queued.
func pendingOne(t *testing.T, heartbeat Heartbeat) usage.Entry {
	t.Helper()
	client := newTestClient(t)
	if err := client.SendHeartbeat(context.Background(), heartbeat); err != nil {
		t.Fatalf("SendHeartbeat() = %v", err)
	}
	usageDB, err := usagedb.Open(store.UsageDBPath(client.DataDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()
	pending, err := usageDB.PendingEvents(time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending events = %d, want 1", len(pending))
	}
	return pending[0]
}

func TestSendHeartbeatQueuesAnAppAsItsOwnSource(t *testing.T) {
	at := time.Date(2026, 10, 16, 9, 30, 0, 250_000_000, time.UTC)
	entry := pendingOne(t, Heartbeat{
		SourceType: usage.SourceTypeApp,
		Provider:   " com.microsoft.VSCode ",
		Client:     "Visual Studio Code",
		Category:   "public.app-category.developer-tools",
		Plugin:     "tokitoki-macos/0.2.0",
		Timestamp:  at,
	})

	// The bundle id is kept as sent, case included: it is already one
	// spelling per app, and the server stores it unslugged.
	if entry.SourceType != usage.SourceTypeApp || entry.Provider != "com.microsoft.VSCode" || entry.Client != "Visual Studio Code" {
		t.Fatalf("source = %q %q %q, want app / com.microsoft.VSCode / Visual Studio Code",
			entry.SourceType, entry.Provider, entry.Client)
	}
	if !entry.Timestamp.Equal(at) || entry.EventKind != usage.EventKindHeartbeat {
		t.Fatalf("time %v kind %q, want %v heartbeat", entry.Timestamp, entry.EventKind, at)
	}
	// The category is the app's own declaration, as reported — never the
	// "coding" an editor heartbeat defaults to.
	if entry.Category != "public.app-category.developer-tools" {
		t.Fatalf("category = %q, want the declared one", entry.Category)
	}
	// An app is about no project and no file: both stay empty, not the
	// "Unknown" an agent's or editor's unnamed one is.
	if entry.Project != "" {
		t.Fatalf("project = %q, want none", entry.Project)
	}
	if entry.Entity != "" || entry.Language != "" || entry.IsWrite != nil {
		t.Fatalf("file fields = %q %q %v, want empty, empty, nil", entry.Entity, entry.Language, entry.IsWrite)
	}
	if len(entry.Raw) != 1 || entry.Raw["plugin"] != "tokitoki-macos/0.2.0" {
		t.Fatalf("raw = %v, want the plugin alone", entry.Raw)
	}
	// A plugin string with no app half names no version — and the
	// reporter's own is never taken for the app's.
	if entry.ProviderVersion != "" {
		t.Fatalf("provider version = %q, want none", entry.ProviderVersion)
	}
	// One formula for every heartbeat; an app's entity and write flag are
	// simply empty in it.
	want := usage.StableID("app", "com.microsoft.VSCode", "", at.Format(time.RFC3339Nano), "false")
	if entry.ID != want {
		t.Fatalf("id = %q, want %q", entry.ID, want)
	}
}

// An app's version travels the way an editor's does: as the host half of
// the plugin string. It does not enter the key — the same app at the same
// instant is one heartbeat whichever version it was.
func TestSendHeartbeatReportsTheAppsVersion(t *testing.T) {
	at := time.Date(2026, 10, 16, 9, 30, 0, 0, time.UTC)
	entry := pendingOne(t, Heartbeat{
		SourceType: usage.SourceTypeApp,
		Provider:   "com.tinyspeck.slackmacgap",
		Client:     "Slack",
		Plugin:     "Slack/4.41.105 tokitoki-macos/0.1.9",
		Timestamp:  at,
	})
	if entry.ProviderVersion != "4.41.105" {
		t.Fatalf("provider version = %q, want the app's 4.41.105", entry.ProviderVersion)
	}
	if entry.Raw["plugin"] != "Slack/4.41.105 tokitoki-macos/0.1.9" {
		t.Fatalf("raw plugin = %v, want the string as sent", entry.Raw["plugin"])
	}
	want := usage.StableID("app", "com.tinyspeck.slackmacgap", "", at.Format(time.RFC3339Nano), "false")
	if entry.ID != want {
		t.Fatalf("id = %q, want the version-free key %q", entry.ID, want)
	}
}

// An anonymous app heartbeat carries when, and nothing about which app —
// even when its client sends a name along.
func TestSendHeartbeatKeepsAnAnonymousAppAnonymous(t *testing.T) {
	at := time.Date(2026, 10, 16, 9, 30, 0, 0, time.UTC)
	entry := pendingOne(t, Heartbeat{
		SourceType: usage.SourceTypeApp,
		Provider:   usage.AnonymousAppProvider,
		Client:     "WeChat",
		Category:   "public.app-category.social-networking",
		Plugin:     "WeChat/4.0.6 tokitoki-macos/0.1.9",
		Timestamp:  at,
	})
	if entry.Provider != usage.AnonymousAppProvider || entry.SourceType != usage.SourceTypeApp {
		t.Fatalf("source = %q %q, want app / the anonymous provider", entry.SourceType, entry.Provider)
	}
	if entry.Client != "" || entry.Category != "" || entry.ProviderVersion != "" {
		t.Fatalf("client %q category %q version %q, want all empty", entry.Client, entry.Category, entry.ProviderVersion)
	}
	if len(entry.Raw) != 1 || entry.Raw["plugin"] != "tokitoki-macos/0.1.9" {
		t.Fatalf("raw = %v, want the reporter alone", entry.Raw)
	}
	want := usage.StableID("app", usage.AnonymousAppProvider, "", at.Format(time.RFC3339Nano), "false")
	if entry.ID != want {
		t.Fatalf("id = %q, want %q", entry.ID, want)
	}
}

// Merging app heartbeats into SendHeartbeat must not move an editor
// heartbeat's key: the same file at the same instant is the same event it
// always was, or a resend would count twice.
func TestSendHeartbeatKeepsTheEditorKey(t *testing.T) {
	file := filepath.Join(t.TempDir(), "main.go")
	at := time.Date(2026, 10, 16, 9, 30, 0, 0, time.UTC)
	entry := pendingOne(t, Heartbeat{Entity: file, Editor: "Visual Studio Code", Timestamp: at, IsWrite: true})

	want := usage.StableID("ide", "visual studio code", file, at.Format(time.RFC3339Nano), "true")
	if entry.ID != want || entry.SourceType != usage.SourceTypeIDE || entry.Client != "Visual Studio Code" || entry.Category != "coding" {
		t.Fatalf("editor heartbeat = %q %q %q %q, want the key, type, client and category it always had",
			entry.ID, entry.SourceType, entry.Client, entry.Category)
	}
}

// The same key as a literal, read off the queue of the CLI built before app
// heartbeats existed (b2b84f3^). The test above recomputes the key with
// StableID; this one also catches a change to StableID itself — which would
// make every editor plugin still in the field upload its history twice.
func TestSendHeartbeatEditorKeyIsThePreAppOne(t *testing.T) {
	at := time.Date(2026, 10, 16, 9, 30, 0, 0, time.UTC)
	entry := pendingOne(t, Heartbeat{Entity: "/repo/main.go", Editor: "Visual Studio Code", Timestamp: at, IsWrite: true})

	const want = "2e403bd1bb35e97addd4d3d2bbd4a5e61267e3a8e788bd411ebe0d4eda9566a0"
	if entry.ID != want {
		t.Fatalf("editor key = %q, want %q", entry.ID, want)
	}
}

func TestSendHeartbeatRefusesWhatItCannotName(t *testing.T) {
	client := newTestClient(t)
	cases := map[string]Heartbeat{
		"app without a provider": {SourceType: usage.SourceTypeApp, Client: "Slack"},
		"editor without a file":  {Editor: "vscode"},
		"unknown source type":    {SourceType: "ai", Provider: "claude"},
	}
	for name, heartbeat := range cases {
		if err := client.SendHeartbeat(context.Background(), heartbeat); err == nil {
			t.Errorf("%s: SendHeartbeat() = nil, want an error", name)
		}
	}
}

// The editor's or the app's version is the one a heartbeat reports; the
// plugin's is who reported it, and stays out.
func TestHostVersionComesFromThePluginString(t *testing.T) {
	for plugin, want := range map[string]string{
		"Visual Studio Code/1.105.0 tokitoki-vscode/0.4.2": "1.105.0",
		"IntelliJ IDEA/2026.2.1 tokitoki-jetbrains/0.3.0":  "2026.2.1",
		"vim/9.1 tokitoki-vim/0.2.0":                       "9.1",
		"Slack/4.41.105 tokitoki-macos/0.1.9":              "4.41.105",
		"Google Chrome/131.0.6778.86 tokitoki-macos/0.1.9": "131.0.6778.86",
		"AC/DC/1.0 tokitoki-macos/0.1.9":                   "1.0",
		"Example/1.0 (beta) tokitoki-macos/0.1.9":          "",
		"tokitoki-macos/0.1.9":                             "",
		"  Cursor/2.3.0  tokitoki-vscode/0.4.2 ":           "2.3.0",
		"tokitoki-vscode/0.4.2":                            "",
		"Visual Studio Code tokitoki-vscode/0.4.2":         "",
		"Editor/unknown tokitoki-vscode/0.4.2":             "",
		"":                                                 "",
	} {
		if got := hostVersion(plugin); got != want {
			t.Errorf("hostVersion(%q) = %q, want %q", plugin, got, want)
		}
	}
}

func TestWSLHomesAddEachScannedProvidersLinuxDirs(t *testing.T) {
	home := filepath.Join("wsl", "Ubuntu", "home", "me")
	dirs := map[usage.Provider][]string{
		usage.ProviderClaude: {"/native/.claude"},
		usage.ProviderCursor: {"/native/cursor"},
	}
	addWSLDirs(dirs, []wsl.Home{{Distro: "Ubuntu", Path: home}})
	addWSLDirs(dirs, []wsl.Home{{Distro: "Ubuntu", Path: home}}) // a second pass adds nothing

	wantClaude := []string{"/native/.claude", filepath.Join(home, ".claude"), filepath.Join(home, ".config", "Claude"), filepath.Join(home, ".config", "claude")}
	if !slices.Equal(dirs[usage.ProviderClaude], wantClaude) {
		t.Errorf("claude dirs = %q, want %q", dirs[usage.ProviderClaude], wantClaude)
	}
	wantCursor := []string{"/native/cursor", filepath.Join(home, ".config", "Cursor", "User", "globalStorage")}
	if !slices.Equal(dirs[usage.ProviderCursor], wantCursor) {
		t.Errorf("cursor dirs = %q, want %q", dirs[usage.ProviderCursor], wantCursor)
	}
	if _, ok := dirs[usage.ProviderCodex]; ok {
		t.Error("a provider not being scanned must not be added")
	}
}

func TestWSLHomeWithItsOwnTokitokiIsLeftToIt(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	dataDir := filepath.Join(home, config.DataDirName)
	if hasOwnTokitoki(home, now) {
		t.Fatal("a home without Tokitoki owns nothing")
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	db := store.UsageDBPath(dataDir)
	if err := os.WriteFile(db, []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if hasOwnTokitoki(home, now) {
		t.Fatal("an install that is not signed in uploads nothing, so it owns nothing")
	}
	if err := os.WriteFile(filepath.Join(dataDir, "config", "api_key"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !hasOwnTokitoki(home, now) {
		t.Fatal("a signed-in install that scanned just now owns its home")
	}
	if hasOwnTokitoki(home, now.Add(ownInstallFresh+time.Hour)) {
		t.Fatal("an install that stopped scanning days ago owns nothing")
	}
	if err := os.WriteFile(db+"-wal", []byte("wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-ownInstallFresh - time.Hour)
	if err := os.Chtimes(db, old, old); err != nil {
		t.Fatal(err)
	}
	if !hasOwnTokitoki(home, now) {
		t.Fatal("a write still in the write-ahead log counts as a scan")
	}
}

func TestDefaultProviderDirsFollowToolSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "/a/claude, /b/claude")
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	t.Setenv("CODEX_HOME", "/c/codex")
	t.Setenv("COPILOT_HOME", "")
	dirs := DefaultProviderDirs()
	for _, want := range []string{filepath.Join(home, ".claude"), "/a/claude", "/b/claude", "/xdg/claude"} {
		if !slices.Contains(dirs[ProviderClaude], want) {
			t.Errorf("claude dirs %q lack %q", dirs[ProviderClaude], want)
		}
	}
	if !slices.Equal(dirs[ProviderCodex], []string{filepath.Join(home, ".codex"), "/c/codex"}) {
		t.Errorf("codex dirs = %q", dirs[ProviderCodex])
	}
}

func TestDefaultProviderDirsFollowDataHomeSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", "/data")
	t.Setenv("GOOSE_PATH_ROOT", "/goose-root")
	t.Setenv("HERMES_HOME", "/h/hermes")
	dirs := DefaultProviderDirs()
	for provider, wants := range map[Provider][]string{
		ProviderOpenCode: {filepath.Join(home, ".local", "share", "opencode"), filepath.Clean("/data/opencode")},
		ProviderKilo:     {filepath.Clean("/data/kilo")},
		ProviderGoose: {
			filepath.Join(home, ".local", "share", "goose", "sessions", "sessions.db"),
			filepath.Join(home, "AppData", "Roaming", "Block", "goose", "data", "sessions", "sessions.db"),
			filepath.Clean("/data/goose/sessions/sessions.db"),
			filepath.Clean("/goose-root/data/sessions/sessions.db"),
		},
		ProviderHermes: {filepath.Join(home, ".hermes"), filepath.Clean("/h/hermes")},
	} {
		for _, want := range wants {
			if !slices.Contains(dirs[provider], want) {
				t.Errorf("%s dirs %q lack %q", provider, dirs[provider], want)
			}
		}
	}
	t.Setenv("XDG_DATA_HOME", "relative")
	if dirs := DefaultProviderDirs(); slices.Contains(dirs[ProviderKilo], filepath.Clean("relative/kilo")) {
		t.Error("a relative XDG_DATA_HOME must be ignored, as the tools ignore it")
	}
}

// TestWSLIsOffUnlessSwitchedOn: no WSL home is read by default, nor with any
// value but "on".
func TestWSLIsOffUnlessSwitchedOn(t *testing.T) {
	for value, want := range map[string]bool{"": false, "off": false, "1": false, "true": false, "on": true, " ON ": true} {
		t.Setenv("TOKITOKI_WSL", value)
		if got := wslEnabled(); got != want {
			t.Errorf("TOKITOKI_WSL=%q: enabled = %v, want %v", value, got, want)
		}
	}
}
