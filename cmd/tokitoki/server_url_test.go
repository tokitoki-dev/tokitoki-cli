package main

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/config"
	"github.com/tokitoki-dev/tokitoki-cli/internal/config/configtest"
	"github.com/tokitoki-dev/tokitoki-cli/internal/store"
)

// writeServerURL writes the install's config/server_url.
func writeServerURL(t *testing.T, home, value string) {
	t.Helper()
	dir := filepath.Join(home, config.DataDirName, "config")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, store.ServerURLFile), []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

// keepServerURL restores the process-wide server after a test whose run()
// replaced it from a config/server_url file.
func keepServerURL(t *testing.T) {
	t.Helper()
	previous := config.ServerURL
	t.Cleanup(func() { config.ServerURL = previous })
}

// config/server_url is how a development or test install reports to its own
// server: everything the run sends goes there instead of production.
func TestServerURLFileRedirectsTheRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeClaudeTranscript(t, home)
	if code := run([]string{"set", "key", "tokitoki_test_key"}); code != 0 {
		t.Fatalf("run(set key) = %d, want 0", code)
	}

	var requests atomic.Int64
	countingUploadServer(t, &requests)
	// The server is reachable only through the file.
	fake := config.ServerURL
	config.ServerURL = configtest.Unreachable
	keepServerURL(t)
	writeServerURL(t, home, fake+"/\n")

	if code := run([]string{"sync"}); code != 0 {
		t.Fatalf("run(sync) = %d, want 0", code)
	}
	if requests.Load() == 0 {
		t.Fatal("no upload reached the server named in config/server_url")
	}
	if got := pendingEvents(t, home); got != 0 {
		t.Fatalf("pending events = %d after sync, want all uploaded", got)
	}
}

// Without the file the run keeps the server it started with — production in
// a real binary.
func TestNoServerURLFileKeepsTheDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	keepServerURL(t)
	before := config.ServerURL

	if code := run([]string{"server-url"}); code != 0 {
		t.Fatalf("run(server-url) = %d, want 0", code)
	}
	if config.ServerURL != before {
		t.Fatalf("server = %q with no config/server_url, want %q", config.ServerURL, before)
	}
}

// A file naming no usable server stops the run instead of falling back to
// production: whoever wrote it meant to report somewhere else.
func TestBadServerURLFileStopsTheRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	keepServerURL(t)
	writeServerURL(t, home, "localhost:9093")

	if code := run([]string{"server-url"}); code != 1 {
		t.Fatalf("run(server-url) = %d with a bad config/server_url, want 1", code)
	}
	if code := run([]string{"sync"}); code != 1 {
		t.Fatalf("run(sync) = %d with a bad config/server_url, want 1", code)
	}
}
