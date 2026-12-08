package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// The data directory defaults to the development one. Stamps get forgotten —
// by `go test`, `go run`, an IDE, a front-end's build script — and what a
// forgetful build touches has to be the development directory, never a
// user's installed state. The installed identity is claimed explicitly by the
// release targets and checked by the release workflow.
func TestUnstampedDataDirIsTheDevelopmentOne(t *testing.T) {
	if DataDirName != ".tokitoki-dev" {
		t.Fatalf("DataDirName = %q by default, want .tokitoki-dev: an unstamped build must not own installed state", DataDirName)
	}
}

// With no config/server_url, an install reports to production.
func TestDefaultServerIsProduction(t *testing.T) {
	if DefaultServerURL != "https://tokitoki.dev" {
		t.Fatalf("DefaultServerURL = %q, want https://tokitoki.dev", DefaultServerURL)
	}
}

func TestValidServerURL(t *testing.T) {
	for _, url := range []string{"", "  ", "tokitoki.dev", "ftp://tokitoki.dev", "https://"} {
		if err := ValidServerURL(url); err == nil {
			t.Errorf("ValidServerURL(%q) = nil, want a rejection", url)
		}
	}
	for _, url := range []string{"https://tokitoki.dev", "http://localhost:9093", " http://10.0.0.5:9093/ "} {
		if err := ValidServerURL(url); err != nil {
			t.Errorf("ValidServerURL(%q) = %v, want nil", url, err)
		}
	}
}

// The name is a build parameter, so any well-formed directory name has to be
// accepted — the package must not have opinions about which ones are real.
func TestValidateAcceptsAnyWellFormedName(t *testing.T) {
	original := DataDirName
	t.Cleanup(func() { DataDirName = original })

	for _, name := range []string{
		".tokitoki",
		".tokitoki-dev",
		".tokitoki-staging",
		".tokitoki-pr-1234",
		"tokitoki",
	} {
		DataDirName = name
		if err := Validate(); err != nil {
			t.Errorf("Validate() error = %v for %q, want nil", err, name)
		}
	}
}

// A stamp is typed by hand on a build command line. Every way of getting it
// wrong must be rejected at startup rather than silently keeping state in
// some path nobody will look in.
func TestValidateRejectsUnusableStamps(t *testing.T) {
	original := DataDirName
	t.Cleanup(func() { DataDirName = original })

	for _, name := range []string{
		"",
		".",
		"..",
		"/absolute/path",
		".tokitoki/nested",
		`.tokitoki\windows`,
	} {
		DataDirName = name
		if err := Validate(); err == nil {
			t.Errorf("Validate() error = nil for %q, want a rejection", name)
		}
	}
}

// The error must name the build flag: whoever sees it is looking at a
// mis-stamped binary, not a broken machine.
func TestValidateErrorPointsAtTheBuildStamp(t *testing.T) {
	original := DataDirName
	t.Cleanup(func() { DataDirName = original })

	DataDirName = filepath.Join("a", "b")
	err := Validate()
	if err == nil {
		t.Fatal("Validate() error = nil, want a rejection")
	}
	if !strings.Contains(err.Error(), "DataDirName") {
		t.Fatalf("error = %q, want it to name the build stamp", err)
	}
}
