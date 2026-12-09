// Package config carries the build-time identity of this binary's local
// state. It has no dependencies beyond the standard library so any package
// can read it without an import cycle.
package config

import (
	"fmt"
	"net/url"
	"strings"
)

// A build has an identity: the directory, under the user's home, where it
// keeps its state. It is a build parameter, never read from the environment
// at run time — a binary launched from an app, an editor plugin, a systemd
// unit or a bare shell must be the same binary in every case, and an
// override that lives in the environment is exactly what is missing in one
// of them. `tokitoki data-dir` prints what a binary was built with.
//
// The default is the DEVELOPMENT directory, so that a build which forgets the
// stamp — `go test`, `go run`, an IDE — can never touch a user's installed
// state. The release targets claim .tokitoki out loud:
//
//	-ldflags "-X .../internal/config.DataDirName=.tokitoki"
//
// and the release workflow runs the built binary and refuses to publish one
// that reports anything else.

// DefaultServerURL is the server a binary reports to unless its data
// directory says otherwise: production.
const DefaultServerURL = "https://tokitoki.dev"

// ServerURL is the Tokitoki server this binary talks to — usage uploads,
// update checks, key verification, the dashboard link, all of it. It starts
// as DefaultServerURL; at startup the command line replaces it with the one
// in the data directory's config/server_url when that file is there, which is
// how a development or test install points at its own server. Read the
// value through usageupload.BaseURL.
var ServerURL = DefaultServerURL

// DataDirName is the hidden directory, under the user's home directory, where
// this binary keeps all of its state: filepath.Join(os.UserHomeDir(),
// config.DataDirName) on macOS, Windows, and Linux alike.
//
// Nothing in the code knows which values are meaningful, and nothing branches
// on the value it finds — binaries stamped with different names simply share
// no state: not the API key, not the event queue, not the locks. That is the
// whole mechanism, and it is why any number of builds coexist on one machine.
var DataDirName = ".tokitoki-dev"

// Validate reports whether DataDirName is a usable directory name. The value
// arrives from a build command line, where a typo — an absolute path, a stray
// quote, an empty value — would otherwise produce a binary that quietly keeps
// its state somewhere nobody looks. Callers resolve the data directory
// through it so that mistake surfaces as a startup error instead.
//
// It judges the shape of the name, never the name itself: which directory a
// build should own is the build's business, not this package's.
func Validate() error {
	if DataDirName == "" {
		return fmt.Errorf("data directory name is empty; check the -X config.DataDirName build stamp")
	}
	if strings.ContainsAny(DataDirName, `/\`) || DataDirName == "." || DataDirName == ".." {
		return fmt.Errorf("data directory name %q must be a single directory name, not a path; check the -X config.DataDirName build stamp", DataDirName)
	}
	return nil
}

// ValidServerURL reports whether value can be the server: an http(s) URL with
// a host.
func ValidServerURL(value string) error {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("server URL %q must be an http(s) URL with a host", value)
	}
	return nil
}
