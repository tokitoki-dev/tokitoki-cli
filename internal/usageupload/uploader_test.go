package usageupload

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokitoki-dev/tokitoki-cli/internal/agent"
	"github.com/tokitoki-dev/tokitoki-cli/internal/config"
	"github.com/tokitoki-dev/tokitoki-cli/internal/machineid"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usage"
	"github.com/tokitoki-dev/tokitoki-cli/internal/usagedb"
)

// The unstamped default is the development server: `go test` builds carry no
// stamp, and a test that forgets to point itself at a fake must not be able to
// reach production. See config.ServerURL.
func TestUnstampedServerURLIsDevelopment(t *testing.T) {
	if config.ServerURL != "http://localhost:9093" {
		t.Fatalf("config.ServerURL = %q, want http://localhost:9093", config.ServerURL)
	}
}

func TestBaseURLIsTheStampedServerWithoutTrailingSlash(t *testing.T) {
	pointAt(t, " https://tokitoki.example.com/ ")

	if got := BaseURL(); got != "https://tokitoki.example.com" {
		t.Fatalf("BaseURL() = %q, want stamped URL without trailing slash", got)
	}
}

// The environment must not move a binary to another server: every front-end
// that launches it would have to agree on the variable, and the one that
// forgets it reports to production.
func TestBaseURLIgnoresEnvironment(t *testing.T) {
	pointAt(t, "https://tokitoki.example.com")
	t.Setenv("TOKITOKI_BASE_URL", "https://elsewhere.example.com")

	if got := BaseURL(); got != "https://tokitoki.example.com" {
		t.Fatalf("BaseURL() = %q, environment must not override the build stamp", got)
	}
}

// pointAt directs this process at url for the rest of the test, the way a
// build stamp would.
func pointAt(t *testing.T, url string) {
	t.Helper()
	previous := config.ServerURL
	config.ServerURL = url
	t.Cleanup(func() { config.ServerURL = previous })
}

func TestUploadUsesStampedServer(t *testing.T) {
	var called bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.URL.Path != "/api/usage-events/batch" {
			t.Fatalf("request path = %q, want /api/usage-events/batch", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Fatalf("authorization header = %q, want bearer token", got)
		}
		// Absent on a machine with no identity, never present and empty.
		if got, sent := r.Header.Get(machineid.Header), len(r.Header.Values(machineid.Header)) > 0; got != machineid.ID() || sent != (machineid.ID() != "") {
			t.Fatalf("machine id header = %q (sent %v), want %q", got, sent, machineid.ID())
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(Response{
			OK:       true,
			BatchID:  "batch-1",
			Accepted: []string{"event-1"},
		}); err != nil {
			t.Fatal(err)
		}
	}))
	defer server.Close()
	pointAt(t, server.URL+"/")

	resp, err := Upload(context.Background(), agent.Settings{APIKey: "test-key"}, []usage.Entry{{
		ID:        "event-1",
		Provider:  usage.ProviderCodex,
		Timestamp: time.Date(2026, 7, 1, 1, 2, 3, 0, time.UTC),
		Project:   "tracklm",
		Language:  "Go",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("test server was not called")
	}
	if resp.BatchID != "batch-1" || len(resp.Accepted) != 1 || resp.Accepted[0] != "event-1" {
		t.Fatalf("response = %+v, want accepted event", resp)
	}
}

func TestRelativeEntityHidesMachineLayout(t *testing.T) {
	tests := []struct {
		projectPath string
		entity      string
		want        string
	}{
		{"/Users/me/repo", "/Users/me/repo/pkg/a.go", "pkg/a.go"},
		{"/Users/me/repo", "/Users/me/repo/a.go", "a.go"},
		{"/Users/me/repo", "/Users/me/elsewhere/b.go", "b.go"},
		{"", "/Users/me/repo/c.go", "c.go"},
		{"/Users/me/repo", "", ""},
	}
	for _, tt := range tests {
		if got := relativeEntity(tt.projectPath, tt.entity); got != tt.want {
			t.Fatalf("relativeEntity(%q, %q) = %q, want %q", tt.projectPath, tt.entity, got, tt.want)
		}
	}
}

func TestRelativeFilesStripsMachineLayout(t *testing.T) {
	files := relativeFiles("/Users/me/repo", []usage.FileChange{
		{Path: "/Users/me/repo/pkg/a.go", LinesAdded: 2},
		{Path: "/Users/me/other/b.go", LinesRemoved: 1},
	})
	if files[0].Path != "pkg/a.go" || files[0].LinesAdded != 2 {
		t.Fatalf("files[0] = %+v, want pkg/a.go +2", files[0])
	}
	if files[1].Path != "b.go" || files[1].LinesRemoved != 1 {
		t.Fatalf("files[1] = %+v, want b.go -1", files[1])
	}
	if relativeFiles("/p", nil) != nil {
		t.Fatal("relativeFiles(nil) should be nil")
	}
}

// TestSyncPendingKeepsRejectionsVisible pins the queue's memory of what the
// server threw away. Recording rejections as uploaded once hid a server that
// refused every event from a whole provider: the sync looked clean and the
// data simply never appeared.
func TestSyncPendingKeepsRejectionsVisible(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Response{
			OK:       true,
			Accepted: []string{"keep-me"},
			Rejected: []Reject{{ID: "drop-me", Reason: "AI provider must be claude or codex"}},
		})
	}))
	defer server.Close()
	pointAt(t, server.URL)

	path := filepath.Join(t.TempDir(), "usage.db")
	db, err := usagedb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	if _, err := db.InsertEvents([]usage.Entry{
		{ID: "keep-me", Provider: usage.ProviderClaude, Timestamp: now, Project: "demo"},
		{ID: "drop-me", Provider: usage.ProviderOpenCode, Timestamp: now, Project: "demo"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := SyncPending(context.Background(), agent.Settings{APIKey: "test-key"}, db); err != nil {
		t.Fatal(err)
	}

	// Neither event may be retried: one landed, the other was refused for good.
	pending, err := db.PendingEvents(now.Add(24*time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending = %+v, want none", pending)
	}

	// Each event carries its own outcome.
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for id, want := range map[string]string{"keep-me": "uploaded", "drop-me": "rejected"} {
		var status string
		if err := raw.QueryRow(`SELECT status FROM usage_events WHERE id = ?`, id).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != want {
			t.Fatalf("status of %s = %q, want %q", id, status, want)
		}
	}
	// The rejected event is still queued as rejected rather than gone or retried.
	if _, err := db.InsertEvents([]usage.Entry{
		{ID: "drop-me", Provider: usage.ProviderOpenCode, Timestamp: now, Project: "demo"},
	}); err != nil {
		t.Fatal(err)
	}
	pending, err = db.PendingEvents(now.Add(48*time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending = %+v, want none — a rejected event must not come back", pending)
	}
}

// The label falls through env, stored override, system hostname — and the
// system name loses its domain, because "studio.lan" and "studio.local" are
// one machine on two networks.
func TestDeviceNameOverridesThenShortHostname(t *testing.T) {
	t.Setenv(HostnameEnv, "")

	system, _ := os.Hostname()
	system, _, _ = strings.Cut(system, ".")
	if got := DeviceName(agent.Settings{}); got != strings.TrimSpace(system) {
		t.Fatalf("DeviceName() = %q, want short system hostname %q", got, system)
	}
	if strings.Contains(DeviceName(agent.Settings{}), ".") {
		t.Fatal("DeviceName() kept a domain suffix")
	}

	// A stored override is used as written — dots and all.
	if got := DeviceName(agent.Settings{Hostname: " build.corp "}); got != "build.corp" {
		t.Fatalf("DeviceName(override) = %q, want build.corp", got)
	}

	t.Setenv(HostnameEnv, "ci-runner")
	if got := DeviceName(agent.Settings{Hostname: "build.corp"}); got != "ci-runner" {
		t.Fatalf("DeviceName(env) = %q, want env to win", got)
	}
}

// No name means no name: the server records unknown, and is never told the
// software's name in place of the machine's.
func TestDevicePayloadOmitsEmptyName(t *testing.T) {
	body, err := json.Marshal(Payload{Device: DevicePayload{}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), `"name"`) {
		t.Fatalf("payload = %s, want no device name", body)
	}
}

// The remote goes up under its wire name, and an event without one carries
// no empty field for the server to mistake for "no remote any more".
func TestEventCarriesGitRemote(t *testing.T) {
	for remote, want := range map[string]string{
		"git@github.com:acme/payments-api.git": `"git_remote":"git@github.com:acme/payments-api.git"`,
		"":                                     "",
	} {
		body, err := json.Marshal(convertEvent(usage.Entry{ID: "e", GitRemote: remote}, ""))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(body), `"git_remote"`); got != (want != "") || !strings.Contains(string(body), want) {
			t.Fatalf("event = %s, want %s", body, want)
		}
	}
}

func TestEventCarriesEffortBesideTheModel(t *testing.T) {
	body, err := json.Marshal(convertEvent(usage.Entry{ID: "e", Model: "claude-sonnet-5-5-low", ReasoningEffort: "low"}, ""))
	if err != nil {
		t.Fatal(err)
	}
	var sent map[string]any
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatal(err)
	}
	if sent["model"] != "claude-sonnet-5-5-low" || sent["reasoning_effort"] != "low" {
		t.Errorf("sent model %v and effort %v; the name goes as recorded, the level beside it", sent["model"], sent["reasoning_effort"])
	}

	body, err = json.Marshal(convertEvent(usage.Entry{ID: "e", Model: "gpt-6.2-sol"}, ""))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "reasoning_effort") {
		t.Errorf("an event with no level sent one: %s", body)
	}
}
