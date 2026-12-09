// Package configtest keeps test binaries off real servers. config.ServerURL
// starts as production, and a test that sends something without pointing the
// binary at a fake of its own would send it there.
package configtest

import "github.com/tokitoki-dev/tokitoki-cli/internal/config"

// Unreachable is the server a test binary reports to until a test points it
// at a fake of its own: a closed port on loopback, so a test that never
// thought about the server reaches nothing at all — not production, and not
// a development server with a real database behind it either.
const Unreachable = "http://127.0.0.1:1"

// Stamp points the test binary at Unreachable. Call it from TestMain, in
// every package whose tests can reach the network.
func Stamp() {
	config.ServerURL = Unreachable
}
