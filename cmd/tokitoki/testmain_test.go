package main

import (
	"os"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/config/configtest"
)

// TestMain fences the whole package off from the machine it runs on.
//
// A test binary carries no build stamps. It gets the development data
// directory by default (config.DataDirName), and configtest.Stamp swaps the
// production server for one that cannot be reached. ~/.tokitoki-dev is still a developer's real key
// and queue, and these tests run whole commands, which write a run log and,
// after `set key`, ping the server unthrottled. So: a throwaway home, and no
// telemetry. Tests that need a home of their own keep setting one with
// t.Setenv; this is the floor beneath the ones that never thought about it.
func TestMain(m *testing.M) {
	configtest.Stamp()
	home, err := os.MkdirTemp("", "tokitoki-cmd-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home)
	os.Setenv("TOKITOKI_NO_TELEMETRY", "1")
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
