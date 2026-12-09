package usageupload

import (
	"os"
	"testing"

	"github.com/tokitoki-dev/tokitoki-cli/internal/config/configtest"
)

// TestMain keeps the tests off real servers; see configtest.
func TestMain(m *testing.M) {
	configtest.Stamp()
	os.Exit(m.Run())
}
