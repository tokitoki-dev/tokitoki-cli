package main

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/config"
	"github.com/tokitoki-dev/tokitoki-cli/internal/store"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usageupload"
	"github.com/tokitoki-dev/tokitoki-cli/pkg/agentlib"
)

func TestParseRunFlagsDefaultsToProviderDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	flags, ok := parseRunFlags(nil)
	if !ok {
		t.Fatal("parseRunFlags() ok = false, want true")
	}
	if got := flags.providerDirs[agentlib.ProviderClaude]; len(got) == 0 || got[0] != filepath.Join(home, ".claude") || !slices.Contains(got, filepath.Join(home, "AppData", "Roaming", "Claude")) {
		t.Fatalf("claude dirs = %#v, want the default home dir, then the desktop app's", got)
	}
	if got := flags.providerDirs[agentlib.ProviderCodex]; len(got) != 1 || got[0] != filepath.Join(home, ".codex") {
		t.Fatalf("codex dirs = %#v, want default home dir", got)
	}
	if got := flags.providerDirs[agentlib.ProviderAmp]; len(got) != 1 || got[0] != filepath.Join(home, ".local", "share", "amp") {
		t.Fatalf("amp dirs = %#v, want default home dir", got)
	}
}

func TestParseRunFlagsRejectsEmptyProviderDir(t *testing.T) {
	if _, ok := parseRunFlags([]string{"--provider-dir", "claude="}); ok {
		t.Fatal("parseRunFlags() ok = true, want false")
	}
}

func TestParseRunFlagsUsesExplicitProviderDirs(t *testing.T) {
	flags, ok := parseRunFlags([]string{
		"--provider-dir", "claude=/tmp/claude",
		"--provider-dir", "codex=/tmp/codex",
	})
	if !ok {
		t.Fatal("parseRunFlags() ok = false, want true")
	}
	if got := flags.providerDirs[agentlib.ProviderClaude]; len(got) != 1 || got[0] != "/tmp/claude" {
		t.Fatalf("claude dirs = %#v, want explicit dir", got)
	}
	if got := flags.providerDirs[agentlib.ProviderCodex]; len(got) != 1 || got[0] != "/tmp/codex" {
		t.Fatalf("codex dirs = %#v, want explicit dir", got)
	}
}

func TestRunSetKeyWritesAPIKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	if code := run([]string{"set", "key", "tokitoki_test_key"}); code != 0 {
		t.Fatalf("run(set key) = %d, want 0", code)
	}

	path := filepath.Join(home, config.DataDirName, "config", "api_key")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "tokitoki_test_key\n" {
		t.Fatalf("api_key = %q, want saved key", string(data))
	}
}

func TestRunSetKeyRejectsMissingKey(t *testing.T) {
	if code := run([]string{"set", "key"}); code != 2 {
		t.Fatalf("run(set key) = %d, want 2", code)
	}
}

// A missing key exits with its own code so front-ends can prompt for one
// without pattern-matching the error text.
func TestRunGetKeyReturnsNoAPIKeyCodeWhenMissing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	if code := run([]string{"get", "key"}); code != exitNoAPIKey {
		t.Fatalf("run(get key) = %d, want %d", code, exitNoAPIKey)
	}
}

func TestRunGetKeyRejectsExtraArgs(t *testing.T) {
	if code := run([]string{"get", "key", "extra"}); code != 2 {
		t.Fatalf("run(get key extra) = %d, want 2", code)
	}
}

func TestRunUpdate(t *testing.T) {
	originalVersion := version
	version = "dev"
	t.Cleanup(func() { version = originalVersion })

	if code := run([]string{"update"}); code != 0 {
		t.Errorf("run(update) = %d, want 0", code)
	}
}

func TestRunRejectsRemovedUpgradeCommand(t *testing.T) {
	if code := run([]string{"upgrade"}); code != 2 {
		t.Errorf("run(upgrade) = %d, want 2", code)
	}
}

func TestRunUpdateRejectsArguments(t *testing.T) {
	if code := run([]string{"update", "extra"}); code != 2 {
		t.Fatalf("run(update extra) = %d, want 2", code)
	}
}

func TestRunHeartbeatUploadsUnifiedIDEEvent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if code := run([]string{"set", "key", "tokitoki_test_key"}); code != 0 {
		t.Fatalf("run(set key) = %d, want 0", code)
	}

	var payload usageupload.Payload
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/usage-events/batch" {
			t.Errorf("path = %q, want usage batch endpoint", r.URL.Path)
		}
		// Handle gzip-compressed request bodies.
		body := r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gr, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			defer gr.Close()
			body = gr
		}
		if err := json.NewDecoder(body).Decode(&payload); err != nil {
			t.Error(err)
		}
		accepted := []string{}
		if len(payload.Events) == 1 {
			accepted = append(accepted, payload.Events[0].ID)
		}
		_ = json.NewEncoder(w).Encode(usageupload.Response{OK: true, Accepted: accepted, Duplicate: []string{}, Rejected: []usageupload.Reject{}})
	}))
	defer server.Close()
	previousServer := config.ServerURL
	config.ServerURL = server.URL
	t.Cleanup(func() { config.ServerURL = previousServer })

	code := run([]string{
		"heartbeat",
		"--entity", "/repo/src/App.java",
		"--time", "1784188800.25",
		"--project", "repo",
		"--project-folder", "/repo",
		"--editor", "eclipse",
		"--plugin", "eclipse/4.40 tokitoki-eclipse/0.1.0",
		"--write",
		"--lineno", "7",
	})
	if code != 0 {
		t.Fatalf("run(heartbeat) = %d, want 0", code)
	}
	if len(payload.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(payload.Events))
	}
	event := payload.Events[0]
	if event.SourceType != "ide" || event.Provider != "eclipse" || event.EventKind != "heartbeat" {
		t.Fatalf("source fields = %+v, want Eclipse IDE heartbeat", event)
	}
	// The entity is uploaded relative to the project folder: the absolute
	// path would leak the machine layout that project_path_hash hides.
	if event.Entity != "src/App.java" || event.Language != "Java" {
		t.Fatalf("entity/language = %q/%q, want Java file", event.Entity, event.Language)
	}
	if event.IsWrite == nil || !*event.IsWrite {
		t.Fatalf("is_write = %v, want true", event.IsWrite)
	}
	if got := event.Raw["line_number"]; got != float64(7) && got != 7 {
		t.Fatalf("line_number = %#v, want 7", got)
	}
}

// The app in front goes through the same command as an editor's file. What
// is an editor's alone must not leak into it: "coding" is no app's category.
func TestRunHeartbeatUploadsAnAppEvent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if code := run([]string{"set", "key", "tokitoki_test_key"}); code != 0 {
		t.Fatalf("run(set key) = %d, want 0", code)
	}

	var payload usageupload.Payload
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			gr, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			defer gr.Close()
			body = gr
		}
		if err := json.NewDecoder(body).Decode(&payload); err != nil {
			t.Error(err)
		}
		accepted := []string{}
		for _, event := range payload.Events {
			accepted = append(accepted, event.ID)
		}
		_ = json.NewEncoder(w).Encode(usageupload.Response{OK: true, Accepted: accepted, Duplicate: []string{}, Rejected: []usageupload.Reject{}})
	}))
	defer server.Close()
	previousServer := config.ServerURL
	config.ServerURL = server.URL
	t.Cleanup(func() { config.ServerURL = previousServer })

	code := run([]string{
		"heartbeat",
		"--source-type", "app",
		"--provider", "com.tinyspeck.slackmacgap",
		"--client", "Slack",
		"--category", "public.app-category.business",
		"--time", "1784188800.25",
		"--plugin", "tokitoki-macos/0.1.8",
	})
	if code != 0 {
		t.Fatalf("run(heartbeat --source-type app) = %d, want 0", code)
	}
	if len(payload.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(payload.Events))
	}
	event := payload.Events[0]
	if event.SourceType != "app" || event.Provider != "com.tinyspeck.slackmacgap" || event.Client != "Slack" {
		t.Fatalf("source fields = %q %q %q, want app / bundle id / Slack", event.SourceType, event.Provider, event.Client)
	}
	if event.Category != "public.app-category.business" {
		t.Fatalf("category = %q, want the app's declared one", event.Category)
	}
	if event.Project != "" {
		t.Fatalf("project = %q, want none: an app is in no project", event.Project)
	}
	if event.Entity != "" || event.Language != "" || event.IsWrite != nil {
		t.Fatalf("file fields = %q %q %v, want all empty on an app heartbeat",
			event.Entity, event.Language, event.IsWrite)
	}

	// An app heartbeat must name its app.
	if code := run([]string{"heartbeat", "--source-type", "app", "--client", "Slack"}); code != 2 {
		t.Fatalf("run(heartbeat --source-type app without --provider) = %d, want 2", code)
	}
}

// recordUploads serves the upload endpoint, accepting everything, and records
// each request's events as the raw JSON objects they arrived as — so a test
// can tell a field left out from one sent empty.
func recordUploads(t *testing.T) *[][]map[string]any {
	t.Helper()
	uploads := &[][]map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			gr, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			defer gr.Close()
			body = gr
		}
		var payload struct {
			Events []map[string]any `json:"events"`
		}
		if err := json.NewDecoder(body).Decode(&payload); err != nil {
			t.Error(err)
		}
		*uploads = append(*uploads, payload.Events)
		accepted := []string{}
		for _, event := range payload.Events {
			accepted = append(accepted, event["id"].(string))
		}
		_ = json.NewEncoder(w).Encode(usageupload.Response{OK: true, Accepted: accepted, Duplicate: []string{}, Rejected: []usageupload.Reject{}})
	}))
	t.Cleanup(server.Close)
	previousServer := config.ServerURL
	config.ServerURL = server.URL
	t.Cleanup(func() { config.ServerURL = previousServer })
	return uploads
}

// An app is about no project and no file: the upload leaves both fields
// out rather than send the "Unknown" an agent's unnamed project is.
func TestRunHeartbeatSendsNoProjectOrLanguageForAnApp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if code := run([]string{"set", "key", "tokitoki_test_key"}); code != 0 {
		t.Fatalf("run(set key) = %d, want 0", code)
	}
	uploads := recordUploads(t)

	if code := run([]string{"heartbeat", "--source-type", "app", "--provider", "com.tinyspeck.slackmacgap"}); code != 0 {
		t.Fatalf("run(heartbeat) = %d, want 0", code)
	}
	if len(*uploads) != 1 || len((*uploads)[0]) != 1 {
		t.Fatalf("uploads = %v, want one request with one event", *uploads)
	}
	event := (*uploads)[0][0]
	for _, field := range []string{"project", "language", "project_path_hash", "entity"} {
		if value, sent := event[field]; sent {
			t.Errorf("%s = %v, want it left out of an app event", field, value)
		}
	}
}

// App heartbeats come every minute; they set off an upload at most every
// AppUploadInterval, and what they queue in between goes with the next
// upload anything sets off — here an editor heartbeat, which never waits.
func TestRunHeartbeatThrottlesAppUploadsOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if code := run([]string{"set", "key", "tokitoki_test_key"}); code != 0 {
		t.Fatalf("run(set key) = %d, want 0", code)
	}
	uploads := recordUploads(t)

	app := func(at string) {
		t.Helper()
		if code := run([]string{"heartbeat", "--source-type", "app", "--provider", "com.tinyspeck.slackmacgap", "--time", at}); code != 0 {
			t.Fatalf("run(app heartbeat) = %d, want 0", code)
		}
	}
	app("1784188800")
	app("1784188860")
	app("1784188920")
	if len(*uploads) != 1 {
		t.Fatalf("requests after three app heartbeats = %d, want 1: the first uploads, the rest wait", len(*uploads))
	}

	file := filepath.Join(t.TempDir(), "main.go")
	if code := run([]string{"heartbeat", "--entity", file, "--editor", "vscode"}); code != 0 {
		t.Fatalf("run(editor heartbeat) = %d, want 0", code)
	}
	if len(*uploads) != 2 {
		t.Fatalf("requests after an editor heartbeat = %d, want 2: an editor's uploads at once", len(*uploads))
	}
	if got := len((*uploads)[1]); got != 3 {
		t.Fatalf("events in the editor's upload = %d, want 3: the two waiting app heartbeats and its own", got)
	}
}

func TestRunHeartbeatAppliesProjectIdentityFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if code := run([]string{"set", "key", "tokitoki_test_key"}); code != 0 {
		t.Fatalf("run(set key) = %d, want 0", code)
	}

	projectDir := filepath.Join(t.TempDir(), "payments-api")
	entity := filepath.Join(projectDir, "src", "main.go")
	if err := os.MkdirAll(filepath.Dir(entity), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(projectDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entity, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(projectDir, ".tokitoki"),
		[]byte("my-company/{project}\nrelease/2026\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	var payload usageupload.Payload
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Handle gzip-compressed request bodies.
		body := r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gr, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			defer gr.Close()
			body = gr
		}
		if err := json.NewDecoder(body).Decode(&payload); err != nil {
			t.Error(err)
		}
		accepted := []string{}
		if len(payload.Events) == 1 {
			accepted = append(accepted, payload.Events[0].ID)
		}
		_ = json.NewEncoder(w).Encode(usageupload.Response{OK: true, Accepted: accepted, Duplicate: []string{}, Rejected: []usageupload.Reject{}})
	}))
	defer server.Close()
	previousServer := config.ServerURL
	config.ServerURL = server.URL
	t.Cleanup(func() { config.ServerURL = previousServer })

	code := run([]string{
		"heartbeat",
		"--entity", entity,
		"--project", "editor-project",
		"--project-folder", filepath.Dir(entity),
		"--branch", "editor-branch",
		"--editor", "sakura",
	})
	if code != 0 {
		t.Fatalf("run(heartbeat) = %d, want 0", code)
	}
	if len(payload.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(payload.Events))
	}
	event := payload.Events[0]
	if event.Project != "my-company/payments-api" {
		t.Fatalf("project = %q, want my-company/payments-api", event.Project)
	}
	if event.Branch != "release/2026" {
		t.Fatalf("branch = %q, want release/2026", event.Branch)
	}
}

func TestRunRejectsDaemonCommand(t *testing.T) {
	if code := run([]string{"daemon"}); code != 2 {
		t.Fatalf("run(daemon) = %d, want 2", code)
	}
}

func TestParseWorkerFlagsDefaultsToProviderDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	flags, ok := parseWorkerFlags("tokitoki __service-run", []string{"--interval", "30s"})
	if !ok {
		t.Fatal("parseWorkerFlags() ok = false, want true")
	}
	if flags.interval != 30*time.Second {
		t.Fatalf("interval = %s, want 30s", flags.interval)
	}
	if got := flags.providerDirs[agentlib.ProviderClaude]; len(got) == 0 || got[0] != filepath.Join(home, ".claude") || !slices.Contains(got, filepath.Join(home, "AppData", "Roaming", "Claude")) {
		t.Fatalf("claude dirs = %#v, want the default home dir, then the desktop app's", got)
	}
	if got := flags.providerDirs[agentlib.ProviderCodex]; len(got) != 1 || got[0] != filepath.Join(home, ".codex") {
		t.Fatalf("codex dirs = %#v, want default home dir", got)
	}
	if got := flags.providerDirs[agentlib.ProviderAmp]; len(got) != 1 || got[0] != filepath.Join(home, ".local", "share", "amp") {
		t.Fatalf("amp dirs = %#v, want default home dir", got)
	}
}

func TestParseServiceFlagsSupportsSystemInstall(t *testing.T) {
	flags, userService, ok := parseServiceFlags([]string{
		"--system",
		"--provider-dir", "claude=/tmp/claude",
		"--provider-dir", "codex=/tmp/codex",
		"--interval", "1m",
	})
	if !ok {
		t.Fatal("parseServiceFlags() ok = false, want true")
	}
	if userService {
		t.Fatal("userService = true, want false with --system")
	}
	if got := flags.providerDirs[agentlib.ProviderClaude]; len(got) != 1 || got[0] != "/tmp/claude" {
		t.Fatalf("claude dirs = %#v, want explicit dir", got)
	}
	if got := flags.providerDirs[agentlib.ProviderCodex]; len(got) != 1 || got[0] != "/tmp/codex" {
		t.Fatalf("codex dirs = %#v, want explicit dir", got)
	}
	if flags.interval != time.Minute {
		t.Fatalf("interval = %s, want 1m", flags.interval)
	}
}

func TestRunServiceRejectsUnknownAction(t *testing.T) {
	if code := run([]string{"service", "bogus"}); code != 2 {
		t.Fatalf("run(service bogus) = %d, want 2", code)
	}
}

func TestRunSetHostnameWritesFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	if code := run([]string{"set", "hostname", "studio"}); code != 0 {
		t.Fatalf("run(set hostname) = %d, want 0", code)
	}
	data, err := os.ReadFile(filepath.Join(home, config.DataDirName, "config", "hostname"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "studio\n" {
		t.Fatalf("hostname = %q, want saved name", string(data))
	}
	if code := run([]string{"get", "hostname"}); code != 0 {
		t.Fatalf("run(get hostname) = %d, want 0", code)
	}
}

func TestRunSetRejectsUnknownSetting(t *testing.T) {
	if code := run([]string{"set", "colour", "blue"}); code != 2 {
		t.Fatalf("run(set colour) = %d, want 2", code)
	}
	if code := run([]string{"get", "colour"}); code != 2 {
		t.Fatalf("run(get colour) = %d, want 2", code)
	}
}

// An editor opened on a monorepo package asks for its window's project and
// gets the repository its heartbeats are filed under.
func TestRunProjectPrintsRepositoryOfFolder(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "payments-api")
	folder := filepath.Join(repo, "apps", "web")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}

	code, stdout := runCapturingStdout(t, []string{"project", "--project-folder", folder})
	if code != 0 {
		t.Fatalf("run(project) = %d, want 0", code)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("output %q: %v", stdout, err)
	}
	if got["project"] != "payments-api" || got["project_path"] != repo {
		t.Fatalf("output = %v, want payments-api at %q", got, repo)
	}
}

func TestRunProjectRequiresAPath(t *testing.T) {
	if code := run([]string{"project", "--project", "web"}); code != 2 {
		t.Fatalf("run(project --project) = %d, want 2", code)
	}
}

func runCapturingStdout(t *testing.T, args []string) (int, string) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = writer
	code := run(args)
	os.Stdout = stdout
	writer.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return code, string(data)
}

// --editor has no default. An editor heartbeat names its editor — by --editor,
// or by --provider — or it is refused; it is never filed under an editor it
// did not name. Every editor plugin has always passed --editor.
func TestRunHeartbeatNamesNoEditorItWasNotGiven(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// No key, so nothing should be sent; a server that fails on any request
	// proves it, and keeps the test off the development server either way.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}))
	defer server.Close()
	previousServer := config.ServerURL
	config.ServerURL = server.URL
	t.Cleanup(func() { config.ServerURL = previousServer })

	if code := run([]string{"heartbeat", "--entity", "/repo/main.go"}); code != 2 {
		t.Fatalf("run(heartbeat without --editor or --provider) = %d, want 2", code)
	}
	if code := run([]string{"heartbeat", "--entity", "/repo/main.go", "--provider", "vscode"}); code != 0 {
		t.Fatalf("run(heartbeat --provider vscode) = %d, want 0", code)
	}

	dataDir, err := store.InitializeDataDir()
	if err != nil {
		t.Fatal(err)
	}
	usageDB, err := usagedb.Open(store.UsageDBPath(dataDir))
	if err != nil {
		t.Fatal(err)
	}
	defer usageDB.Close()
	pending, err := usageDB.PendingEvents(time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Provider != "vscode" || pending[0].Client != "" {
		t.Fatalf("queued = %+v, want one vscode heartbeat with no client — never \"eclipse\"", pending)
	}
}
